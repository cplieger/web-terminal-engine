package terminal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// programResumeTokenEnv names the Program Resume Protocol token in the first
// process's environment.
const programResumeTokenEnv = "OSC7577_TOKEN" // #nosec G101 -- a variable name, not a credential

const (
	// resumeMaxOwners caps the records a session holds. A report for one more
	// owner is rejected, so a descendant flooding reports can never evict an
	// ancestor's record.
	resumeMaxOwners = 16
	// resumeMaxPIDs caps the pids whose last accepted report time is kept for
	// the spec's ordering rule; a report from one more pid is rejected.
	resumeMaxPIDs = 64
	// resumeMaxHops bounds the parent walk from an owner to the session's
	// first process.
	resumeMaxHops = 64
	// resumeOwnerPoll is how often owners are checked for an exit while any
	// is running; the lag only lengthens the grace below.
	resumeOwnerPoll = 250 * time.Millisecond
	// resumeOwnerGone is the reason validateResumeOwner gives for a pid that
	// is not running; classifyOwner then looks the pid up in the session.
	resumeOwnerGone = "owner not running"
	// resumeOwnerUnreadable is the reason for a pid /proc could not be read
	// for; it proves neither that the pid runs nor that it is gone.
	resumeOwnerUnreadable = "owner unreadable"
	// resumeHeadUnknown is the reason for any pid while the first process's
	// identity has not been read.
	resumeHeadUnknown = "session process unknown"
)

// programResumeGrace is how long a record outlives its owner's exit. The
// spec counts an owner that exited shortly before the terminal ended as
// running, so a host-wide shutdown that reaches the program before the server
// keeps its record, and calls "a second or two" enough; longer brings back a
// program the user just quit. A var so tests can set it.
var programResumeGrace = time.Second

// ProgramResume is an OSC 7577 record: the command a program in the session
// asked to be resumed with. The engine never runs it.
type ProgramResume struct {
	// Cwd is the absolute working directory the program asked for; "" when
	// it named none.
	Cwd string `json:"cwd,omitempty"`
	// Argv is the command, one element per argument, the first the program.
	Argv []string `json:"argv"`
	// PID is the owning process when the report was accepted, which may
	// since have exited; 0 for a restored record before its session starts.
	PID int `json:"-"`
}

func (r ProgramResume) clone() ProgramResume {
	r.Argv = slices.Clone(r.Argv)
	return r
}

// UnmarshalJSON refuses an argv element or cwd that is not a JSON string of
// Unicode scalar values. encoding/json would read a null as "" and an
// unpaired surrogate escape as U+FFFD, a command no writer stored.
func (r *ProgramResume) UnmarshalJSON(data []byte) error {
	var raw struct {
		Cwd  json.RawMessage   `json:"cwd"`
		Argv []json.RawMessage `json:"argv"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var out ProgramResume
	if raw.Cwd != nil {
		if !scalarJSONString(raw.Cwd) {
			return errResumeText
		}
		_ = json.Unmarshal(raw.Cwd, &out.Cwd)
	}
	if raw.Argv != nil {
		out.Argv = make([]string, len(raw.Argv))
		for i, a := range raw.Argv {
			if !scalarJSONString(a) {
				return errResumeText
			}
			_ = json.Unmarshal(a, &out.Argv[i])
		}
	}
	*r = out
	return nil
}

var errResumeText = errors.New("program resume argv or cwd is not a string of Unicode scalar values")

// scalarJSONString reports whether raw, one well-formed JSON value, is a
// string whose \u escapes all decode to Unicode scalar values.
func scalarJSONString(raw json.RawMessage) bool {
	if len(raw) < 2 || raw[0] != '"' {
		return false
	}
	s := string(raw[1 : len(raw)-1])
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		i++
		if s[i] != 'u' {
			continue
		}
		r := escapedRune(s[i+1 : i+5])
		i += 4
		if !utf16.IsSurrogate(r) {
			continue
		}
		if !strings.HasPrefix(s[i+1:], `\u`) || utf16.DecodeRune(r, escapedRune(s[i+3:i+7])) == utf8.RuneError {
			return false
		}
		i += 6
	}
	return true
}

// escapedRune decodes the four hex digits of a JSON \u escape.
func escapedRune(hex string) rune {
	n, _ := strconv.ParseUint(hex, 16, 16)
	return rune(n)
}

// WithRestoredProgram makes the session start out holding rec, as a session
// resumed from a saved record does: the record is owned by the session's
// first process until the session accepts or rejects a report whose pid is
// that process or a descendant, or that process exits. rec.PID is ignored.
// It has no effect without WithProgramResume(true), or when rec breaks the
// argv and cwd rules (vt.ValidProgramResumeCommand).
func WithRestoredProgram(rec ProgramResume) Option {
	rec = rec.clone()
	return func(c *handlerConfig) { c.restoredProgram = &rec }
}

// WithProgramResume makes the session accept Program Resume Protocol (OSC
// 7577) reports when on is true. The engine then gives the first process a
// fresh random OSC7577_TOKEN and keeps the record of each report it verifies,
// read through Handler.ProgramResume. Off by default, since a resumed command
// runs with the server's rights; on a platform without /proc it has no
// effect, because owners cannot be validated. With it on or off, an
// OSC7577_TOKEN in the server's environment or in WithEnv never reaches the
// child.
func WithProgramResume(on bool) Option {
	return func(c *handlerConfig) { c.programResume = on }
}

// WithProgramResumeChange calls fn each time the session's chosen record may
// have changed: after reports stored or removed a record, and once a
// record's exit grace has passed. A host that saves the records calls ProgramResume or
// CaptureSessionSet from it, or wakes the goroutine that does. fn runs on the
// PTY reader or a timer goroutine, may run more than once per change, and
// must not block. It has no effect without WithProgramResume(true).
func WithProgramResumeChange(fn func()) Option {
	return func(c *handlerConfig) { c.programResumeChange = fn }
}

// procIdentity names one process across pid reuse: its pid and its start
// time in clock ticks since boot.
type procIdentity struct {
	pid   int
	start uint64
}

// procState is what one /proc read says about a pid.
type procState uint8

const (
	// procUnknown: the read failed for a reason other than the pid's exit.
	procUnknown procState = iota
	procRunning
	// procZombie: exited but unreaped, so its identity still holds.
	procZombie
	procGone
)

// procLiveness reports whether id still runs. A zombie, a gone pid and a pid
// with another start time are procGone; a failed read is procUnknown.
func procLiveness(id procIdentity) procState {
	got, _, st := readProcIdentity(id.pid)
	switch {
	case st == procUnknown:
		return procUnknown
	case st != procRunning || got != id:
		return procGone
	}
	return procRunning
}

// resumeOwner is one owner's record.
type resumeOwner struct {
	// exitedAt is when the owner was first seen gone; zero while it runs.
	exitedAt time.Time
	// chain is the owner's ancestors at acceptance, its parent first and the
	// session's first process last; empty when the owner is that process.
	chain []procIdentity
	rec   ProgramResume
	id    procIdentity
	seq   uint64
}

// resumeRecords is a session's OSC 7577 state. Reports are applied on the
// PTY read goroutine, in arrival order. mu guards every field but log, token,
// session, wake and changed.
type resumeRecords struct {
	// frozenAt is when the session was closed: from then on no report
	// applies and an exit after it no longer removes a record.
	frozenAt time.Time
	log      *slog.Logger
	owners   map[int]*resumeOwner
	last     map[int]int64 // per pid, the time of its last accepted report
	// settled is signalled, on mu, each time an admitted batch is applied.
	settled *sync.Cond
	// restored is the record the session was created with, until it ends.
	restored *resumeOwner
	// headGoneAt is when the first process exited; zero while it runs.
	headGoneAt time.Time
	// wake tells watch a running owner appeared.
	wake chan struct{}
	// changed is WithProgramResumeChange's fn, nil without one.
	changed func()
	token   string
	session SessionID
	head    procIdentity
	// headPID is the first process's pid, kept so learnHead can read its
	// identity again when the read in started fails.
	headPID int
	seq     uint64
	// timeFloor is the latest time noteTimeLocked dropped from last: a
	// report earlier than it may come from a pid whose time was forgotten,
	// so a clock set back could otherwise replay it.
	timeFloor int64
	// pending counts the batches admit let through that commit has not
	// applied yet.
	pending int
	mu      sync.Mutex
}

// newResumeRecords returns the session's record set, or nil when cfg leaves
// program resume off or the platform cannot validate owners.
func newResumeRecords(cfg *handlerConfig) *resumeRecords {
	if !cfg.programResume || !programResumeSupported {
		return nil
	}
	r := &resumeRecords{
		log:     cfg.logger,
		token:   rand.Text(),
		session: cfg.containmentID,
		wake:    make(chan struct{}, 1),
		changed: cfg.programResumeChange,
	}
	r.settled = sync.NewCond(&r.mu)
	if rec := cfg.restoredProgram; rec != nil && vt.ValidProgramResumeCommand(rec.Argv, rec.Cwd) {
		r.restored = &resumeOwner{rec: ProgramResume{Argv: rec.Argv, Cwd: rec.Cwd}}
	}
	return r
}

// envPair returns the token assignment for the first process's environment,
// or "" for a nil set.
func (r *resumeRecords) envPair() string {
	if r == nil {
		return ""
	}
	return programResumeTokenEnv + "=" + r.token
}

// started records the session's first process, the ancestor every owner must
// descend from.
func (r *resumeRecords) started(pid int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.headPID = pid
	r.mu.Unlock()
	r.learnHead()
}

// learnHead reads the first process's identity while it is unknown and
// returns what is known. The process is unreaped until headExited, so its
// pid still names it; a failed read is retried at the next call.
func (r *resumeRecords) learnHead() procIdentity {
	r.mu.Lock()
	head, pid := r.head, r.headPID
	unknown := head.pid == 0 && pid != 0 && r.headGoneAt.IsZero()
	r.mu.Unlock()
	if !unknown {
		return head
	}
	id, _, st := readProcIdentity(pid)
	r.mu.Lock()
	defer r.mu.Unlock()
	if (st != procRunning && st != procZombie) || r.head.pid != 0 || !r.headGoneAt.IsZero() {
		return r.head
	}
	r.head = id
	if r.restored != nil {
		r.restored.id, r.restored.rec.PID = id, pid
		r.poke()
	}
	return id
}

func (r *resumeRecords) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// headExited records that the session's first process exited or never
// started, unless the session was closed first: every record then ends after
// the grace.
func (r *resumeRecords) headExited(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.frozenAt.IsZero() {
		return
	}
	r.headGoneAt = now
	stamped := false
	for _, o := range r.allLocked() {
		if o.exitedAt.IsZero() {
			o.exitedAt = now
			stamped = true
		}
	}
	if stamped {
		r.expiresLocked(now)
	}
}

// expiresLocked has changed called once a record stamped gone at exitedAt
// has passed its grace and no longer counts.
func (r *resumeRecords) expiresLocked(exitedAt time.Time) {
	if r.changed == nil || !r.frozenAt.IsZero() {
		return
	}
	// shownLocked keeps a record at exactly the grace, so fire just past it.
	time.AfterFunc(time.Until(exitedAt.Add(programResumeGrace))+time.Millisecond, r.changed)
}

// freeze records that the session was closed at now; the first call wins.
func (r *resumeRecords) freeze(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozenAt.IsZero() {
		r.frozenAt = now
	}
}

// allLocked returns every record, the restored one included.
func (r *resumeRecords) allLocked() []*resumeOwner {
	all := make([]*resumeOwner, 0, len(r.owners)+1)
	for _, o := range r.owners {
		all = append(all, o)
	}
	if r.restored != nil {
		all = append(all, r.restored)
	}
	return all
}

// shownLocked reports whether o still counts: its owner runs, or exited no
// more than the grace before now, or before the session was closed.
func (r *resumeRecords) shownLocked(o *resumeOwner, now time.Time) bool {
	if o.exitedAt.IsZero() {
		return true
	}
	if !r.frozenAt.IsZero() {
		now = r.frozenAt
	}
	return now.Sub(o.exitedAt) <= programResumeGrace
}

// watch checks running owners every resumeOwnerPoll and stamps the exit of
// each one gone, sleeping while none runs. It returns when ctx ends.
func (r *resumeRecords) watch(ctx context.Context) {
	if r == nil {
		return
	}
	tick := time.NewTicker(resumeOwnerPoll)
	defer tick.Stop()
	for {
		if r.running() == nil {
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		r.check(time.Now())
	}
}

// running returns the identities of the owners not yet seen gone.
func (r *resumeRecords) running() []procIdentity {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []procIdentity
	for _, o := range r.allLocked() {
		if o.exitedAt.IsZero() && o.id.pid != 0 {
			ids = append(ids, o.id)
		}
	}
	return ids
}

// check stamps every owner found gone at now and drops records whose grace
// has passed. An owner whose read failed stays running for the next poll.
func (r *resumeRecords) check(now time.Time) {
	var gone []procIdentity
	for _, id := range r.running() {
		if procLiveness(id) == procGone {
			gone = append(gone, id)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stamped := false
	for _, o := range r.allLocked() {
		if o.exitedAt.IsZero() && slices.Contains(gone, o.id) {
			o.exitedAt = now
			stamped = true
		}
	}
	if stamped {
		r.expiresLocked(now)
	}
	r.sweepLocked(now)
}

// sweepLocked drops the records whose grace has passed at now. watch sleeps
// once no owner runs, so applyLocked sweeps too: otherwise expired owners
// would hold the resumeMaxOwners slots for good.
func (r *resumeRecords) sweepLocked(now time.Time) {
	for pid, o := range r.owners {
		if !r.shownLocked(o, now) {
			delete(r.owners, pid)
		}
	}
	if r.restored != nil && !r.shownLocked(r.restored, now) {
		r.restored = nil
	}
}

// admit takes bodies the reader has just taken from the screen under the
// handler's lock, the lock Close freezes under, so every batch is ordered
// against the freeze. It returns bodies for commit, or nil once the session
// was closed: a batch taken after Close never applies.
func (r *resumeRecords) admit(bodies []string) []string {
	if r == nil || len(bodies) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.frozenAt.IsZero() {
		r.log.Debug("terminal: program resume report not accepted",
			"session", LogID(r.session), "reason", "session closed", "reports", len(bodies))
		return nil
	}
	r.pending++
	return bodies
}

// commit applies a batch admit returned; chosen on a closed session waits
// for it.
func (r *resumeRecords) commit(bodies []string, now time.Time) {
	if len(bodies) == 0 {
		return
	}
	changed := r.apply(bodies, now)
	r.mu.Lock()
	r.pending--
	r.mu.Unlock()
	r.settled.Broadcast()
	if changed && r.changed != nil {
		r.changed()
	}
}

// apply verifies and applies report bodies in order and reports whether any
// stored or removed a record. It reads /proc and so must not run under the
// handler's lock.
func (r *resumeRecords) apply(bodies []string, now time.Time) (changed bool) {
	if r == nil {
		return false
	}
	for _, body := range bodies {
		reason, did := r.handle(body, now)
		changed = changed || did
		if reason != "" {
			r.log.Debug("terminal: program resume report not accepted",
				"session", LogID(r.session), "reason", reason)
		}
	}
	return changed
}

// handle applies one report; see applyLocked.
func (r *resumeRecords) handle(body string, now time.Time) (reason string, changed bool) {
	v := r.verify(body, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applyLocked(&v, now)
}

// resumeVerdict is one report after the parse and the owner check.
type resumeVerdict struct {
	chain   []procIdentity
	rep     vt.ProgramResumeReport
	owner   procIdentity
	verdict vt.ProgramResumeVerdict
	// inSession is set when the report's pid is the session's first process
	// or a descendant, the owners that can end the restored record.
	inSession bool
	// gone is set when the pid no longer runs but is the first process or
	// holds a record: a program's last report is often read after its exit.
	gone bool
}

// ownerClass is what the session can prove about a report's pid.
type ownerClass uint8

const (
	// ownerOutside: not the first process or a descendant, or gone and
	// holding nothing the session knows.
	ownerOutside ownerClass = iota
	// ownerLive: runs, and is the first process or a descendant.
	ownerLive
	// ownerGone: stopped running, and is the first process or a record's
	// owner, so its identity is the one the session holds.
	ownerGone
	// ownerUnreadableHead: /proc cannot read the first process, which its
	// pid still names because it is unreaped until headExited.
	ownerUnreadableHead
	// ownerUnreadable: /proc cannot read the pid or an ancestor, or the
	// first process is not known yet; nothing is proven.
	ownerUnreadable
)

// resumeOwnerID is a report pid's class, with its identity and ancestors
// when live or gone, and otherwise the reason a command from it is rejected.
type resumeOwnerID struct {
	reason string
	chain  []procIdentity
	id     procIdentity
	class  ownerClass
}

// classifyOwner reads pid through /proc, outside r.mu, and classifies it.
func (r *resumeRecords) classifyOwner(pid int) resumeOwnerID {
	id, chain, reason := validateResumeOwner(pid, r.learnHead())
	if reason == "" {
		return resumeOwnerID{id: id, chain: chain, class: ownerLive}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch reason {
	case resumeOwnerGone:
		if r.head.pid != 0 && pid == r.head.pid {
			return resumeOwnerID{id: r.head, class: ownerGone}
		}
		if o, ok := r.owners[pid]; ok {
			return resumeOwnerID{id: o.id, chain: slices.Clone(o.chain), class: ownerGone}
		}
	case resumeOwnerUnreadable, resumeHeadUnknown:
		if pid == r.headPID && r.headGoneAt.IsZero() {
			return resumeOwnerID{reason: resumeOwnerUnreadable, class: ownerUnreadableHead}
		}
		return resumeOwnerID{reason: reason, class: ownerUnreadable}
	}
	return resumeOwnerID{reason: reason, class: ownerOutside}
}

// verify parses body and classifies its pid, outside r.mu. A command is kept
// only from a live or gone owner and is otherwise rejected. Any report from
// the first process or a descendant, including one whose /proc entry cannot
// be read, can end the restored record.
func (r *resumeRecords) verify(body string, now time.Time) resumeVerdict {
	rep, verdict := vt.ParseProgramResume(body, r.token, now)
	v := resumeVerdict{rep: rep, verdict: verdict}
	if verdict == vt.ProgramResumeIgnored || rep.PID == 0 {
		return v
	}
	o := r.classifyOwner(rep.PID)
	v.inSession = o.class == ownerLive || o.class == ownerGone || o.class == ownerUnreadableHead
	v.gone = o.class == ownerGone
	switch {
	case verdict != vt.ProgramResumeAccepted || rep.Clear:
	case o.reason != "":
		v.verdict, v.rep.Reason = vt.ProgramResumeRejected, o.reason
	default:
		v.owner, v.chain = o.id, o.chain
	}
	return v
}

// applyLocked applies a verified report and returns why it was not accepted,
// or "", and whether it stored or removed a record. A rejected report can
// still remove one, so changed is not the same as accepted.
func (r *resumeRecords) applyLocked(v *resumeVerdict, now time.Time) (reason string, changed bool) {
	rep := &v.rep
	switch {
	case v.verdict == vt.ProgramResumeIgnored:
		return rep.Reason, false
	case rep.PID == 0:
		return rep.Reason, false // no owner, so nothing to remove
	}
	if last, ok := r.last[rep.PID]; ok && rep.Time < last {
		return "time earlier than the owner's last accepted report", false
	}
	if rep.Time < r.timeFloor {
		return "time earlier than a forgotten report", false
	}
	r.sweepLocked(now)
	prev := r.recordOfLocked(rep.PID)
	r.limitLocked(v, prev, now)
	if v.verdict == vt.ProgramResumeRejected || rep.Clear {
		return rep.Reason, r.removeLocked(v)
	}
	r.storeLocked(v, prev, now)
	return "", true
}

// limitLocked rejects an accepted report the session's limits refuse; prev
// is the record its pid holds.
func (r *resumeRecords) limitLocked(v *resumeVerdict, prev *resumeOwner, now time.Time) {
	rep := &v.rep
	_, held := r.owners[rep.PID]
	command := v.verdict == vt.ProgramResumeAccepted && !rep.Clear
	switch {
	case command && v.gone && prev == nil && rep.PID != r.head.pid:
		// The record verify found has passed its grace since.
		v.verdict, rep.Reason = vt.ProgramResumeRejected, resumeOwnerGone
	case command && !held && len(r.owners) >= resumeMaxOwners:
		v.verdict, rep.Reason = vt.ProgramResumeRejected, "too many owners"
	}
	if v.verdict == vt.ProgramResumeAccepted && !r.noteTimeLocked(rep.PID, rep.Time, now) {
		v.verdict, rep.Reason = vt.ProgramResumeRejected, "too many reporting pids"
	}
}

// storeLocked makes v's command its owner's record, replacing prev, the
// record the owner held.
func (r *resumeRecords) storeLocked(v *resumeVerdict, prev *resumeOwner, now time.Time) {
	r.restored = nil
	r.seq++
	if r.owners == nil {
		r.owners = make(map[int]*resumeOwner)
	}
	o := &resumeOwner{
		id:    v.owner,
		chain: v.chain,
		rec:   ProgramResume{Argv: v.rep.Argv, Cwd: v.rep.Cwd, PID: v.rep.PID},
		seq:   r.seq,
	}
	if v.gone {
		// Shown for the grace from the exit, never longer.
		o.exitedAt = now
		if prev != nil && !prev.exitedAt.IsZero() {
			o.exitedAt = prev.exitedAt
		}
	}
	// verify read the owner outside r.mu, so headExited may have stamped
	// every record since; a record stored after it must not outlive it.
	if !r.headGoneAt.IsZero() && (o.exitedAt.IsZero() || o.exitedAt.After(r.headGoneAt)) {
		o.exitedAt = r.headGoneAt
	}
	if !o.exitedAt.IsZero() {
		r.expiresLocked(o.exitedAt)
	}
	r.owners[v.rep.PID] = o
	r.poke()
}

// recordOfLocked returns pid's record: its own, or the restored record when
// pid is the first process; nil when it holds none.
func (r *resumeRecords) recordOfLocked(pid int) *resumeOwner {
	if o, ok := r.owners[pid]; ok {
		return o
	}
	if r.restored != nil && r.head.pid != 0 && pid == r.head.pid {
		return r.restored
	}
	return nil
}

// removeLocked removes the records of v's pid, its own and the restored
// record when the pid is in the session, and reports whether it held any.
func (r *resumeRecords) removeLocked(v *resumeVerdict) bool {
	_, held := r.owners[v.rep.PID]
	delete(r.owners, v.rep.PID)
	ended := v.inSession && r.restored != nil
	if v.inSession {
		r.restored = nil
	}
	return held || ended
}

// noteTimeLocked keeps t as pid's last accepted report time, first dropping
// times too old to order any report into timeFloor; false when pid is new
// and the set is full.
func (r *resumeRecords) noteTimeLocked(pid int, t int64, now time.Time) bool {
	if _, known := r.last[pid]; !known {
		for p, kept := range r.last {
			if kept < now.Add(-vt.ProgramResumeWindow).Unix() {
				r.timeFloor = max(r.timeFloor, kept)
				delete(r.last, p)
			}
		}
		if len(r.last) >= resumeMaxPIDs {
			return false
		}
	}
	if r.last == nil {
		r.last = make(map[int]int64)
	}
	r.last[pid] = t
	return true
}

// validateResumeOwner checks that pid is running and is head or descends from
// it, and returns its identity and ancestors, or the reason it fails.
func validateResumeOwner(pid int, head procIdentity) (owner procIdentity, chain []procIdentity, reason string) {
	if head.pid == 0 {
		return procIdentity{}, nil, resumeHeadUnknown
	}
	id, ppid, st := readProcIdentity(pid)
	switch st {
	case procUnknown:
		return procIdentity{}, nil, resumeOwnerUnreadable
	case procZombie, procGone:
		return procIdentity{}, nil, resumeOwnerGone
	}
	if id == head {
		return id, nil, ""
	}
	for range resumeMaxHops {
		parent, next, st := readProcIdentity(ppid)
		if st == procUnknown {
			return procIdentity{}, nil, resumeOwnerUnreadable
		}
		if st == procGone {
			break
		}
		chain = append(chain, parent)
		if parent == head {
			return id, chain, ""
		}
		ppid = next
	}
	return procIdentity{}, nil, "owner not a descendant of the session process"
}

// chosen returns the record a resume would use at now: the restored one
// while it stands, else, among shown records whose owner has no shown
// ancestor record, the most recently accepted. On a closed session it first
// waits for the batches read before the close.
func (r *resumeRecords) chosen(now time.Time) (ProgramResume, bool) {
	if r == nil {
		return ProgramResume{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for !r.frozenAt.IsZero() && r.pending > 0 {
		r.settled.Wait()
	}
	if r.restored != nil && r.shownLocked(r.restored, now) {
		return r.restored.rec.clone(), true
	}
	var best *resumeOwner
	for _, o := range r.owners {
		if !r.shownLocked(o, now) || r.hasRecordedAncestorLocked(o, now) {
			continue
		}
		if best == nil || o.seq > best.seq {
			best = o
		}
	}
	if best == nil {
		return ProgramResume{}, false
	}
	return best.rec.clone(), true
}

func (r *resumeRecords) hasRecordedAncestorLocked(o *resumeOwner, now time.Time) bool {
	for _, a := range o.chain {
		if p, ok := r.owners[a.pid]; ok && p.id == a && r.shownLocked(p, now) {
			return true
		}
	}
	return false
}

// ProgramResume returns the session's chosen OSC 7577 record, a copy the
// caller owns; false when the session holds none or was built without
// WithProgramResume(true). After Close it first waits for the reports read
// before the close to apply. docs/program-resume.md describes which record is
// chosen and how long it lasts.
func (h *Handler) ProgramResume() (ProgramResume, bool) {
	return h.resume.chosen(time.Now())
}

// programResumeInfo is ProgramResume in SessionInfo's form.
func (h *Handler) programResumeInfo() *ProgramResume {
	rec, ok := h.ProgramResume()
	if !ok {
		return nil
	}
	return &rec
}
