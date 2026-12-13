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
// when rec breaks vt.ValidProgramResumeCommand, or when its Expires has
// passed. Whether rec may run as this process's user is the host's call;
// RestoreSessionSet hands plan only records of a set saved under it.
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
	rec      *ProgramResume
	// pub is the record last saved, which a saving manager's readers see
	// (durable); pubSeq is the seq it was captured at.
	pub *ProgramResume
	// wake is the saving manager's change signal, nil without one. It never
	// blocks, so it is called under mu.
	wake func() uint64
	// saved reports the highest change gen a save committed.
	saved  func() uint64
	expiry *time.Timer
	// settled closes once the session is closed and no read begun before the
	// close is left to apply.
	settled chan struct{}
	token   string
	session SessionID
	// lastTime is the time of the last accepted report: the spec's per-pid
	// ordering rule, kept session-wide because every pid names one record.
	lastTime int64
	// seq counts changes to rec and to its liveness.
	seq    uint64
	pubSeq uint64
	// removedGen is the gen of the session's removal from the manager, 0
	// while it is listed.
	removedGen uint64
	mu         sync.Mutex
	durable    bool
	// void is set by endUnseen: no report applies from then on.
	void bool
	// reading is whether the reader is in a read begun before the close
	// whose reports have not applied yet.
	reading bool
}

// newResumeRecords returns the session's record set, or nil when cfg leaves
// program resume off.
func newResumeRecords(cfg *handlerConfig) *resumeRecords {
	if !cfg.programResume {
		return nil
	}
	r := &resumeRecords{
		log:     cfg.logger,
		token:   rand.Text(),
		session: cfg.containmentID,
		settled: make(chan struct{}),
	}
	if rec := cfg.restoredProgram; rec != nil && vt.ValidProgramResumeCommand(rec.Argv, rec.Cwd) && !rec.expiredAt(time.Now()) {
		r.rec = &ProgramResume{Argv: rec.Argv, Cwd: rec.Cwd}
	}
	return r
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
// a save committed, saved reporting the highest gen one covered: a record it
// starts with stays unpublished until then. Called before the session starts.
func (r *resumeRecords) attachSaver(wake, saved func() uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wake, r.saved, r.durable = wake, saved, true
}

// removed records that the manager removed the session at change gen: once a
// save covering gen commits, the stored set holds no record for it.
func (r *resumeRecords) removed(gen uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removedGen = gen
}

// publishStored makes rec, the record of the stored entry a restore replaces
// with this session, the one readers see until a save commits the session's
// own: the stored set still holds it, Expires included. Called before the
// session is listed, so no capture has published yet.
func (r *resumeRecords) publishStored(rec *ProgramResume) {
	if r == nil || rec == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.durable {
		pub := rec.clone()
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

// publish makes rec, captured at seq and owned by r from now on, the record
// readers see, unless a later capture was already published.
func (r *resumeRecords) publish(seq uint64, rec *ProgramResume) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq < r.pubSeq {
		return
	}
	r.pubSeq, r.pub = seq, rec
}

// beginRead starts a read and reports whether the session is not yet closed;
// the reader passes the answer to apply, and an open read stays unsettled
// until then. One read is tracked at a time: a second beginRead or its apply
// settles the first read early. A nil set is open.
func (r *resumeRecords) beginRead() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reading = r.frozenAt.IsZero()
	r.settleLocked()
	return r.reading
}

// settleLocked closes settled once the session is closed and no read begun
// before the close is left to apply.
func (r *resumeRecords) settleLocked() {
	if r.frozenAt.IsZero() || r.reading {
		return
	}
	select {
	case <-r.settled:
	default:
		close(r.settled)
	}
}

// settledChan returns the channel that closes once every report of a read
// begun before the close has applied; nil, never ready, for a nil set.
func (r *resumeRecords) settledChan() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.settled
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
			r.changedLocked()
		}
		r.settleLocked()
	}
	if r.expiry != nil {
		r.expiry.Stop()
	}
}

// endUnseen ends the record for good when the first process may have ended
// before the close at a time no one observed, which may exceed the grace:
// Close found it terminated though the monitor had not seen it, or could not
// probe it and it then died otherwise than by Close's kill. A report of a
// read begun before the close no longer applies either.
func (r *resumeRecords) endUnseen() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.void = true
	if r.rec != nil && r.exitedAt.IsZero() {
		r.rec = nil
		r.changedLocked()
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
// reports whether the record changed and why each refused report was not
// accepted. The reader calls it under the handler's lock with beginRead's answer
// for that read; reports of a read begun after the close are ignored. The reasons
// go to logRefused once that lock is released: a logger that blocks must not
// hold the locks Close and every record reader need.
func (r *resumeRecords) apply(bodies []string, now time.Time, open bool) (changed bool, refused []string) {
	if r == nil || (!open && len(bodies) == 0) {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if open {
		r.reading = false
		defer r.settleLocked()
	}
	if len(bodies) == 0 {
		return false, nil
	}
	if !open || r.void {
		for range bodies {
			refused = append(refused, "session closed")
		}
		return false, refused
	}
	for _, body := range bodies {
		reason, did := r.applyLocked(body, now)
		changed = changed || did
		if reason != "" {
			refused = append(refused, reason)
		}
	}
	if changed {
		r.changedLocked()
	}
	return changed, refused
}

// logRefused logs the reasons apply returned. It holds no lock.
func (r *resumeRecords) logRefused(refused []string) {
	for _, reason := range refused {
		r.log.Debug("terminal: program resume report not accepted",
			"session", LogID(r.session), "reason", reason)
	}
}

// applyLocked applies one report and returns why it was not accepted, or "",
// and whether it stored or removed the record. A rejected report with a
// usable pid removes the record, since every pid names it.
func (r *resumeRecords) applyLocked(body string, now time.Time) (reason string, changed bool) {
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
	r.rec = &ProgramResume{Argv: rep.Argv, Cwd: rep.Cwd}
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
		if r.pub == nil || r.pub.expiredAt(now) || r.removedGen != 0 && r.saved() >= r.removedGen {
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
// record last saved, until its Expires. docs/program-resume.md describes how
// long a record lasts.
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
