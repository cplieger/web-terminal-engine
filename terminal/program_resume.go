package terminal

import (
	"crypto/rand"
	"log/slog"
	"slices"
	"sync"
	"time"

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
	// the spec's ordering rule; a report from one more pid is ignored.
	resumeMaxPIDs = 64
	// resumeMaxHops bounds the parent walk from an owner to the session's
	// first process.
	resumeMaxHops = 64
	// resumeTimeWindow matches the parser's time window: a kept time older
	// than it can order no report the parser still lets through.
	resumeTimeWindow = 60
)

// ProgramResume is an OSC 7577 record: the command a program in the session
// asked to be resumed with. The engine never runs it.
type ProgramResume struct {
	// Cwd is the absolute working directory the program asked for; "" when
	// it named none.
	Cwd string `json:"cwd,omitempty"`
	// Argv is the command, one element per argument, the first the program.
	Argv []string `json:"argv"`
	// PID is the owning process; 0 when no running process owns the record.
	PID int `json:"-"`
}

func (r ProgramResume) clone() ProgramResume {
	r.Argv = slices.Clone(r.Argv)
	return r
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

// procIdentity names one process across pid reuse: its pid and its start
// time in clock ticks since boot.
type procIdentity struct {
	pid   int
	start uint64
}

// resumeOwner is one owner's record.
type resumeOwner struct {
	// chain is the owner's ancestors at acceptance, its parent first and the
	// session's first process last; empty when the owner is that process.
	chain []procIdentity
	rec   ProgramResume
	id    procIdentity
	seq   uint64
}

// resumeRecords is a session's OSC 7577 state. Reports are applied on the
// PTY read goroutine, in arrival order; mu guards everything below token.
type resumeRecords struct {
	log     *slog.Logger
	owners  map[int]*resumeOwner
	last    map[int]int64 // per pid, the time of its last accepted report
	token   string
	session SessionID
	head    procIdentity
	seq     uint64
	mu      sync.Mutex
}

// newResumeRecords returns the session's record set, or nil when cfg leaves
// program resume off or the platform cannot validate owners.
func newResumeRecords(cfg *handlerConfig) *resumeRecords {
	if !cfg.programResume || !programResumeSupported {
		return nil
	}
	return &resumeRecords{
		log:     cfg.logger,
		token:   rand.Text(),
		session: cfg.containmentID,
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

// started records the session's first process, the ancestor every owner must
// descend from.
func (r *resumeRecords) started(pid int) {
	if r == nil {
		return
	}
	id, _, ok := readProcIdentity(pid)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.head = id
	}
}

// apply verifies and applies report bodies in order. It reads /proc and so
// must not run under the handler's lock.
func (r *resumeRecords) apply(bodies []string, now time.Time) {
	if r == nil {
		return
	}
	for _, body := range bodies {
		if reason := r.handle(body, now); reason != "" {
			r.log.Debug("terminal: program resume report not accepted",
				"session", LogID(r.session), "reason", reason)
		}
	}
}

// handle applies one report and returns why it was not accepted, or "".
func (r *resumeRecords) handle(body string, now time.Time) string {
	v := r.verify(body, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applyLocked(&v, now)
}

// resumeVerdict is one report after the parse and, for a command, the owner
// check.
type resumeVerdict struct {
	chain   []procIdentity
	rep     vt.ProgramResumeReport
	owner   procIdentity
	verdict vt.ProgramResumeVerdict
}

// verify parses body and validates a command's owner through /proc, outside
// r.mu.
func (r *resumeRecords) verify(body string, now time.Time) resumeVerdict {
	rep, verdict := vt.ParseProgramResume(body, r.token, now)
	v := resumeVerdict{rep: rep, verdict: verdict}
	if verdict != vt.ProgramResumeAccepted || rep.Clear {
		return v
	}
	r.mu.Lock()
	head := r.head
	r.mu.Unlock()
	var reason string
	if v.owner, v.chain, reason = validateResumeOwner(rep.PID, head); reason != "" {
		v.verdict, v.rep.Reason = vt.ProgramResumeRejected, reason
	}
	return v
}

// applyLocked applies a verified report and returns why it was not accepted,
// or "".
func (r *resumeRecords) applyLocked(v *resumeVerdict, now time.Time) string {
	rep := &v.rep
	if v.verdict == vt.ProgramResumeIgnored {
		return rep.Reason
	}
	if last, ok := r.last[rep.PID]; ok && rep.Time < last {
		return "time earlier than the owner's last accepted report"
	}
	_, held := r.owners[rep.PID]
	if v.verdict == vt.ProgramResumeAccepted && !rep.Clear && !held && len(r.owners) >= resumeMaxOwners {
		v.verdict, rep.Reason = vt.ProgramResumeRejected, "too many owners"
	}
	if v.verdict == vt.ProgramResumeRejected {
		delete(r.owners, rep.PID)
		return rep.Reason
	}
	if !r.noteTimeLocked(rep.PID, rep.Time, now) {
		return "too many reporting pids"
	}
	if rep.Clear {
		delete(r.owners, rep.PID)
		return ""
	}
	r.seq++
	if r.owners == nil {
		r.owners = make(map[int]*resumeOwner)
	}
	r.owners[rep.PID] = &resumeOwner{
		id:    v.owner,
		chain: v.chain,
		rec:   ProgramResume{Argv: rep.Argv, Cwd: rep.Cwd, PID: rep.PID},
		seq:   r.seq,
	}
	return ""
}

// noteTimeLocked keeps t as pid's last accepted report time, first dropping
// times too old to order any report; false when pid is new and the set is
// full.
func (r *resumeRecords) noteTimeLocked(pid int, t int64, now time.Time) bool {
	if _, known := r.last[pid]; !known {
		for p, kept := range r.last {
			if kept < now.Unix()-resumeTimeWindow {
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
		return procIdentity{}, nil, "session process unknown"
	}
	id, ppid, ok := readProcIdentity(pid)
	if !ok {
		return procIdentity{}, nil, "owner not running"
	}
	if id == head {
		return id, nil, ""
	}
	for range resumeMaxHops {
		parent, next, ok := readProcIdentity(ppid)
		if !ok {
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

// chosen returns the record a resume would use: among records whose owner
// has no recorded ancestor, the most recently accepted.
func (r *resumeRecords) chosen() (ProgramResume, bool) {
	if r == nil {
		return ProgramResume{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var best *resumeOwner
	for _, o := range r.owners {
		if r.hasRecordedAncestorLocked(o) {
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

func (r *resumeRecords) hasRecordedAncestorLocked(o *resumeOwner) bool {
	for _, a := range o.chain {
		if p, ok := r.owners[a.pid]; ok && p.id == a {
			return true
		}
	}
	return false
}

// ProgramResume returns the session's chosen OSC 7577 record, a copy the
// caller owns; false when the session holds none or was built without
// WithProgramResume(true). docs/program-resume.md describes which record is
// chosen and how long it lasts.
func (h *Handler) ProgramResume() (ProgramResume, bool) {
	return h.resume.chosen()
}
