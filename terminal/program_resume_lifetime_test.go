//go:build linux

package terminal

import (
	"fmt"
	"log/slog"
	"testing"
	"time"
)

// newTestRecords returns a record set with no handler, so a test drives
// every step itself.
func newTestRecords(t *testing.T, restored *ProgramResume) *resumeRecords {
	t.Helper()
	r := newResumeRecords(&handlerConfig{
		programResume:   true,
		restoredProgram: restored,
		logger:          slog.New(slog.DiscardHandler),
	})
	if r == nil {
		t.Fatal("newResumeRecords = nil")
	}
	return r
}

// recordArgv0 is the first argv element of the record chosen at now, or ""
// when none is.
func recordArgv0(r *resumeRecords, now time.Time) string {
	rec, ok := r.chosen(now)
	if !ok {
		return ""
	}
	return rec.Argv[0]
}

// TestProgramResume_lifetime: every report kind against every state of the
// session's first process, from no record, a restored one and a reported
// one. The spec's rules: a record is the last accepted report's command; a
// rejection or clear with a usable pid removes it; an ignored report or one
// with no usable pid changes nothing; a first process that exits on its own
// ends the record once the grace after its exit has passed, and counts as
// running inside it; a closed session applies nothing and keeps its record.
func TestProgramResume_lifetime(t *testing.T) {
	const head = 4242
	base := time.Now()
	grace := programResumeGrace
	states := []struct {
		enter func(r *resumeRecords) time.Time // returns when the report is read
		name  string
		// want per kind: "new" the report's command, "none", or "start" the
		// record held before the report.
		want  map[string]string
		lasts bool // the record outlives a read long after the report
	}{
		{
			name:  "running",
			enter: func(*resumeRecords) time.Time { return base },
			want:  map[string]string{"command": "new", "clear": "none", "rejected": "none", "need rejected": "none", "malformed after the mac": "none", "ignored": "start", "no usable pid": "start"},
			lasts: true,
		},
		{
			name: "exited inside the grace",
			enter: func(r *resumeRecords) time.Time {
				r.headExited(base)
				return base.Add(grace / 2)
			},
			want: map[string]string{"command": "new", "clear": "none", "rejected": "none", "need rejected": "none", "malformed after the mac": "none", "ignored": "start", "no usable pid": "start"},
		},
		{
			name: "exited past the grace",
			enter: func(r *resumeRecords) time.Time {
				r.headExited(base)
				return base.Add(grace + time.Millisecond)
			},
			want: map[string]string{"command": "none", "clear": "none", "rejected": "none", "need rejected": "none", "malformed after the mac": "none", "ignored": "none", "no usable pid": "none"},
		},
		{
			name: "closed, then exited",
			enter: func(r *resumeRecords) time.Time {
				r.freeze(base)
				r.headExited(base.Add(time.Millisecond))
				return base.Add(grace / 2)
			},
			want:  map[string]string{"command": "start", "clear": "start", "rejected": "start", "need rejected": "start", "malformed after the mac": "start", "ignored": "start", "no usable pid": "start"},
			lasts: true,
		},
	}
	starts := []struct {
		build func(t *testing.T) *resumeRecords
		name  string
		argv0 string
	}{
		{name: "no record", build: func(t *testing.T) *resumeRecords { return newTestRecords(t, nil) }},
		{name: "restored", argv0: "restored", build: func(t *testing.T) *resumeRecords {
			return newTestRecords(t, &ProgramResume{Argv: []string{"restored"}})
		}},
		{name: "reported", argv0: "held", build: func(t *testing.T) *resumeRecords {
			r := newTestRecords(t, nil)
			r.apply([]string{resumeBody(r.token, head, base.Unix()-5, resumeArgv("held"))}, base, r.open())
			return r
		}},
	}
	at := base.Unix()
	kinds := []struct {
		body func(token string) string
		name string
	}{
		{name: "command", body: func(tok string) string { return resumeBody(tok, head+1, at, resumeArgv("new")) }},
		{name: "clear", body: func(tok string) string { return resumeBody(tok, head+1, at, "clear=1") }},
		{name: "rejected", body: func(tok string) string {
			return resumeBody(tok, head+1, at, resumeArgv("new")+":"+resumeCwd("relative"))
		}},
		{name: "need rejected", body: func(tok string) string { return resumeBody(tok, head+1, at, resumeArgv("new")+":need=zzz") }},
		{name: "malformed after the mac", body: func(tok string) string { return resumeBody(tok, head+1, at, resumeArgv("new")+":junk") }},
		{name: "ignored", body: func(string) string { return resumeBody("another-token-of-26-chars0", head, at, "clear=1") }},
		{name: "no usable pid", body: func(tok string) string { return signResumeBody(tok, fmt.Sprintf("time=%d:clear=1", at)) }},
	}
	for _, st := range states {
		for _, s := range starts {
			for _, k := range kinds {
				t.Run(st.name+", "+s.name+", "+k.name, func(t *testing.T) {
					r := s.build(t)
					r.started(head)
					now := st.enter(r)
					before := recordArgv0(r, now)
					changed := r.apply([]string{k.body(r.token)}, now, r.open())
					want := st.want[k.name]
					switch want {
					case "start":
						want = s.argv0
					case "none":
						want = ""
					}
					got := recordArgv0(r, now)
					if got != want {
						t.Errorf("record = %q, want %q", got, want)
					}
					if changed != (got != before) {
						t.Errorf("apply reported changed = %v; the record went from %q to %q", changed, before, got)
					}
					later := base.Add(10 * grace)
					wantLater := ""
					if st.lasts {
						wantLater = want
					}
					if got := recordArgv0(r, later); got != wantLater {
						t.Errorf("record long after = %q, want %q", got, wantLater)
					}
				})
			}
		}
	}
}

// TestProgramResume_restoredRecordTakesTheFirstPID: a restored record names
// the session's first process once it starts.
func TestProgramResume_restoredRecordTakesTheFirstPID(t *testing.T) {
	r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}, PID: 77})
	if rec, _ := r.chosen(time.Now()); rec.PID != 0 {
		t.Errorf("PID before the start = %d, want 0", rec.PID)
	}
	r.started(4242)
	if rec, _ := r.chosen(time.Now()); rec.PID != 4242 {
		t.Errorf("PID = %d, want the first process's 4242", rec.PID)
	}
}
