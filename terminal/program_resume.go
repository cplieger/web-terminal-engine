package terminal

import (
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

// programResumeGrace is how long a record outlives the first process's exit.
// The spec counts an owner that exited shortly before the terminal ended as
// running, so a host-wide shutdown that reaches the program before the server
// keeps its record, and calls "a second or two" enough; longer brings back a
// program the user just quit. A var so tests can set it.
var programResumeGrace = time.Second

// ProgramResume is an OSC 7577 record: the command a program in the session
// asked to be resumed with. The engine never runs it.
type ProgramResume struct {
	// Expires is when the record ends unless the session is closed first:
	// the first process exited on its own, and the record lasts the grace
	// from that exit. Zero while the process runs and once a close kept the
	// record. ParseSessionSet and RestoreSessionSet drop a record past it,
	// so a set saved inside the grace cannot outlive it.
	Expires time.Time `json:"expires,omitzero"`
	// uid is the effective user id the record was accepted under, or the
	// saved set's for a record ParseSessionSet decoded; nil when none.
	// CaptureSessionSet stores the record only under that same user.
	uid *int
	// Cwd is the absolute working directory the program asked for; "" when
	// it named none.
	Cwd string `json:"cwd,omitempty"`
	// Argv is the command, one element per argument, the first the program.
	Argv []string `json:"argv"`
}

func (r ProgramResume) clone() ProgramResume {
	r.Argv = slices.Clone(r.Argv)
	return r
}

// expiredAt reports whether r has ended by now.
func (r *ProgramResume) expiredAt(now time.Time) bool {
	return !r.Expires.IsZero() && now.After(r.Expires)
}

// UnmarshalJSON refuses an argv element or cwd that is not a JSON string of
// Unicode scalar values. encoding/json would read a null as "", and a byte
// that is not UTF-8 or an unpaired surrogate escape as U+FFFD, a command no
// writer stored.
func (r *ProgramResume) UnmarshalJSON(data []byte) error {
	var raw struct {
		Expires time.Time         `json:"expires"`
		Cwd     json.RawMessage   `json:"cwd"`
		Argv    []json.RawMessage `json:"argv"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := ProgramResume{Expires: raw.Expires}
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
// UTF-8 string whose \u escapes all decode to Unicode scalar values.
func scalarJSONString(raw json.RawMessage) bool {
	if len(raw) < 2 || raw[0] != '"' || !utf8.Valid(raw) {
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
// resumed from a saved record does; the record then ends like any other
// (docs/program-resume.md). It has no effect without WithProgramResume(true),
// when rec breaks vt.ValidProgramResumeCommand, when its Expires has passed,
// or when rec came from a set saved under another effective user id than the
// one the session is created and launched under. A record the host built
// itself counts as the creating user's.
func WithRestoredProgram(rec ProgramResume) Option {
	rec = rec.clone()
	return func(c *handlerConfig) { c.restoredProgram = &rec }
}

// WithProgramResume makes the session accept Program Resume Protocol (OSC
// 7577) reports when on is true. The engine then gives the first process a
// fresh random OSC7577_TOKEN and keeps one record, the command of the last
// report it accepted, read through Handler.ProgramResume. Off by default,
// since a resumed command runs with the server's rights. With it on or off,
// an OSC7577_TOKEN in the server's environment or in WithEnv never reaches
// the child.
func WithProgramResume(on bool) Option {
	return func(c *handlerConfig) { c.programResume = on }
}

// resumeRecords is a session's OSC 7577 state: one record, last write wins,
// as the spec allows a terminal that cannot look up processes. A pid in /proc
// is no identity in a container (hidepid, another pid namespace, reuse), so
// the record's lifetime is bound to the first process the session spawned
// and reaps. Reports are applied under the handler's lock, in PTY order. A
// read begun before Close froze the set applies its reports; a later one
// applies none.
type resumeRecords struct {
	// frozenAt is when the session was closed: from then on no report
	// applies and the first process's exit no longer ends the record.
	frozenAt time.Time
	// exitedAt is when the first process exited before any close; zero
	// otherwise. The record lasts programResumeGrace from it.
	exitedAt time.Time
	log      *slog.Logger
	// principal is the effective user id the first process launched under
	// (the creating one until then), nil where the platform has none.
	principal *int
	rec       *ProgramResume
	// pub is the record last saved, which a saving manager's readers see
	// (durable); pubSeq is the seq it was captured at.
	pub *ProgramResume
	// wake is the saving manager's change signal, nil without one. It never
	// blocks, so it is called under mu.
	wake    func() uint64
	expiry  *time.Timer
	token   string
	session SessionID
	// lastTime is the time of the last accepted report: the spec's per-pid
	// ordering rule, kept session-wide because every pid names one record.
	lastTime int64
	// seq counts changes to rec and to its liveness.
	seq     uint64
	pubSeq  uint64
	mu      sync.Mutex
	durable bool
	// revoked is set once the server's effective user id left the
	// principal: the token no longer authorizes any report.
	revoked bool
}

// newResumeRecords returns the session's record set, or nil when cfg leaves
// program resume off.
func newResumeRecords(cfg *handlerConfig) *resumeRecords {
	if !cfg.programResume {
		return nil
	}
	r := &resumeRecords{
		log:       cfg.logger,
		token:     rand.Text(),
		session:   cfg.containmentID,
		principal: ownUID(),
	}
	if rec := cfg.restoredProgram; rec != nil && vt.ValidProgramResumeCommand(rec.Argv, rec.Cwd) && !rec.expiredAt(time.Now()) {
		uid := rec.uid
		if uid == nil {
			uid = r.principal
		}
		if sameUID(uid, r.principal) {
			r.rec = &ProgramResume{Argv: rec.Argv, Cwd: rec.Cwd, uid: uid}
		}
	}
	return r
}

// sameUID reports whether a and b name one effective user id, or both none.
func sameUID(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// launched binds the session's resume authority to before, the effective
// user id read just before the first process was forked, and after, the one
// read just after. A restored record from another user is dropped; if the
// two reads differ the principal is unknown and the authority ends.
func (r *resumeRecords) launched(before, after *int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.principal = before
	if !sameUID(before, after) {
		r.revokeLocked()
		return
	}
	if r.rec != nil && !sameUID(r.rec.uid, before) {
		r.rec = nil
		r.changedLocked()
	}
}

// revokeLocked ends the session's resume authority and drops its record.
func (r *resumeRecords) revokeLocked() {
	r.revoked = true
	if r.rec != nil {
		r.rec = nil
		r.changedLocked()
	}
}

// changedLocked counts a change to the record and signals a saving manager.
func (r *resumeRecords) changedLocked() {
	r.seq++
	if r.wake != nil {
		r.wake()
	}
}

// envPair returns the token assignment for the first process's environment,
// or "" for a nil set.
func (r *resumeRecords) envPair() string {
	if r == nil {
		return ""
	}
	return programResumeTokenEnv + "=" + r.token
}

// headExited records that the session's first process exited or never
// started, unless the session was closed first: the record then ends after
// the grace, and a save stores that end (ProgramResume.Expires).
func (r *resumeRecords) headExited(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.frozenAt.IsZero() || !r.exitedAt.IsZero() {
		return
	}
	r.exitedAt = now
	if r.rec != nil {
		r.changedLocked()
	}
	if r.wake != nil {
		// liveLocked keeps a record at exactly the grace, so fire just past it.
		r.expiry = time.AfterFunc(time.Until(now.Add(programResumeGrace))+time.Millisecond, r.expired)
	}
}

// expired marks the record's end at the grace as a change, unless the
// session was closed first: freeze stops the timer, and the check under mu
// covers a timer that fired as freeze ran.
func (r *resumeRecords) expired() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozenAt.IsZero() {
		r.seq++
		r.wake()
	}
}

// attachSaver makes r report its changes through wake and publish only what
// a save committed. The record it holds now, a restored one, came from the
// stored set and counts as saved. Called before the session starts.
func (r *resumeRecords) attachSaver(wake func() uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wake, r.durable = wake, true
	if r.rec != nil {
		pub := r.rec.clone()
		r.pub = &pub
	}
}

// applied returns a copy of the record a save would store at now, nil when
// none, and the seq it reflects.
func (r *resumeRecords) applied(now time.Time) (rec *ProgramResume, seq uint64) {
	if r == nil {
		return nil, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.capturedLocked(now), r.seq
}

// capturedLocked is a copy of the record as it stands at now, with its
// Expires while an exit before any close bounds it; nil when none.
func (r *resumeRecords) capturedLocked(now time.Time) *ProgramResume {
	if r.rec == nil || !r.liveLocked(now) {
		return nil
	}
	c := r.rec.clone()
	if !r.exitedAt.IsZero() && r.frozenAt.IsZero() {
		c.Expires = r.exitedAt.Add(programResumeGrace).Round(0)
	}
	return &c
}

// publish makes rec, captured at seq, the record readers see, unless a later
// capture was already published.
func (r *resumeRecords) publish(seq uint64, rec *ProgramResume) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq < r.pubSeq {
		return
	}
	r.pubSeq, r.pub = seq, nil
	if rec != nil {
		pub := rec.clone()
		r.pub = &pub
	}
}

// open reports whether the session is not yet closed. The reader asks it
// before each read and passes the answer to apply. A nil set is open.
func (r *resumeRecords) open() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frozenAt.IsZero()
}

// freeze records that the session was closed at now; the first call wins. A
// record whose first process exited inside the grace is kept, without its
// Expires.
func (r *resumeRecords) freeze(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozenAt.IsZero() {
		r.frozenAt = now
		if r.rec != nil && !r.exitedAt.IsZero() {
			r.seq++
		}
	}
	if r.expiry != nil {
		r.expiry.Stop()
	}
}

// dropUnseenExit removes the record when Close finds the first process
// already terminated though the monitor has not seen it: that exit preceded
// the close by a time no one observed, which may exceed the grace.
func (r *resumeRecords) dropUnseenExit() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozenAt.IsZero() && r.exitedAt.IsZero() && r.rec != nil {
		r.rec = nil
		r.seq++
	}
}

// liveLocked reports whether a record still counts at now: the first process
// runs, or exited no more than the grace before now, or before the close.
func (r *resumeRecords) liveLocked(now time.Time) bool {
	if r.exitedAt.IsZero() {
		return true
	}
	if !r.frozenAt.IsZero() {
		now = r.frozenAt
	}
	return now.Sub(r.exitedAt) <= programResumeGrace
}

// apply applies the report bodies the reader just took from the screen and
// reports whether the record changed. The reader calls it under the handler's
// lock with open from before its read; reports of a read begun after the
// close are ignored.
func (r *resumeRecords) apply(bodies []string, now time.Time, open bool) (changed bool) {
	if r == nil || len(bodies) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !open {
		r.log.Debug("terminal: program resume report not accepted",
			"session", LogID(r.session), "reason", "session closed", "reports", len(bodies))
		return false
	}
	for _, body := range bodies {
		reason, did := r.applyLocked(body, now)
		changed = changed || did
		if reason != "" {
			r.log.Debug("terminal: program resume report not accepted",
				"session", LogID(r.session), "reason", reason)
		}
	}
	if changed {
		r.changedLocked()
	}
	return changed
}

// applyLocked applies one report and returns why it was not accepted, or "",
// and whether it stored or removed the record. A rejected report with a
// usable pid removes the record, since every pid names it. A report read
// once the server's effective user id left the principal revokes the
// session's authority: the token was handed to a process of another user.
func (r *resumeRecords) applyLocked(body string, now time.Time) (reason string, changed bool) {
	if r.revoked {
		return "effective user id changed since launch", false
	}
	if !sameUID(ownUID(), r.principal) {
		changed = r.rec != nil
		r.revoked, r.rec = true, nil
		return "effective user id changed since launch", changed
	}
	rep, verdict := vt.ParseProgramResume(body, r.token, now)
	switch {
	case verdict == vt.ProgramResumeIgnored:
		return rep.Reason, false
	case rep.PID == 0:
		return rep.Reason, false // no owner, so nothing to remove
	case rep.Time < r.lastTime:
		return "time earlier than the last accepted report", false
	}
	if !r.liveLocked(now) {
		r.rec = nil
	}
	if verdict == vt.ProgramResumeAccepted {
		r.lastTime = rep.Time
	}
	if verdict == vt.ProgramResumeRejected || rep.Clear {
		changed = r.rec != nil
		r.rec = nil
		return rep.Reason, changed
	}
	if !r.liveLocked(now) {
		return "session process exited", false
	}
	r.rec = &ProgramResume{Argv: rep.Argv, Cwd: rep.Cwd, uid: r.principal}
	return "", true
}

// chosen returns a copy of the record a resume would use at now.
func (r *resumeRecords) chosen(now time.Time) (ProgramResume, bool) {
	if r == nil {
		return ProgramResume{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.durable {
		if r.pub == nil {
			return ProgramResume{}, false
		}
		return r.pub.clone(), true
	}
	rec := r.capturedLocked(now)
	if rec == nil {
		return ProgramResume{}, false
	}
	return *rec, true
}

// ProgramResume returns the session's OSC 7577 record, a copy the caller
// owns; false when the session holds none or was built without
// WithProgramResume(true). In a manager with WithSessionSetSave it is the
// record last saved. docs/program-resume.md describes how long a record
// lasts.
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
