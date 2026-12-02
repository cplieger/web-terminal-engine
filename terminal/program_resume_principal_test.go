//go:build linux

package terminal

import (
	"context"
	"testing"
	"time"
)

// A session's token authorizes reports only while the server runs as the
// user its first process launched under: a report read after a change of
// effective user id is not accepted, and the session's authority does not
// come back when the user changes back.
func TestProgramResume_principalChangedBeforeAcceptance(t *testing.T) {
	for _, tt := range []struct {
		name string
		to   int
	}{
		{name: "changed to root", to: 0},
		{name: "changed to another user", to: 1001},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withProcessUID(t, 1000)
			h, _ := startResumeSession(t, "exec sleep 60")
			tok, pid := h.resume.token, headPID(h)
			withProcessUID(t, tt.to)
			h.handlePTYData(resumeReport(tok, pid, time.Now().Unix(), resumeArgv("prog", "a")))
			assertNoResume(t, h)
			withProcessUID(t, 1000)
			h.handlePTYData(resumeReport(tok, pid, time.Now().Unix(), resumeArgv("prog", "b")))
			assertNoResume(t, h)
		})
	}
	t.Run("a record accepted before the change ends at the next report", func(t *testing.T) {
		withProcessUID(t, 1000)
		h, _ := startResumeSession(t, "exec sleep 60")
		tok, pid := h.resume.token, headPID(h)
		h.handlePTYData(resumeReport(tok, pid, time.Now().Unix(), resumeArgv("prog", "a")))
		assertResume(t, h, ProgramResume{Argv: []string{"prog", "a"}})
		withProcessUID(t, 0)
		h.handlePTYData(resumeReport(tok, pid, time.Now().Unix(), resumeArgv("prog", "b")))
		assertNoResume(t, h)
	})
}

// An effective user id read differently just before and just after the fork
// leaves the first process's user unknown, so its token authorizes nothing.
func TestProgramResume_principalChangedAcrossTheLaunch(t *testing.T) {
	withProcessUID(t, 1000)
	r := newTestRecords(t, &ProgramResume{Argv: []string{"prog", "r"}})
	r.launched(new(1000), new(0))
	now := time.Now()
	if recordArgv0(r, now) != "" {
		t.Error("the restored record survived a launch across a user change")
	}
	r.apply([]string{resumeBody(r.token, 7, now.Unix(), resumeArgv("prog", "a"))}, now, true)
	if got := recordArgv0(r, now); got != "" {
		t.Errorf("record %q accepted after a launch across a user change", got)
	}
}

// A seed decoded from a saved set carries the set's user: a session created
// or launched under another effective user id starts without it.
func TestProgramResume_seedOfAnotherPrincipal(t *testing.T) {
	withProcessUID(t, 1000)
	set, err := ParseSessionSet([]byte(`{"version":1,"uid":1000,"sessions":[{"alias":"a","programResume":{"argv":["prog","s-1"]}}],` +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`))
	if err != nil || set.Sessions[0].ProgramResume == nil {
		t.Fatalf("ParseSessionSet = %+v, %v; want the record", set, err)
	}
	rec := *set.Sessions[0].ProgramResume
	newSeeded := func(t *testing.T) *Handler {
		t.Helper()
		h := NewHandler([]string{"/bin/sh", "-c", "exec sleep 60"},
			WithLogger(nil), WithWorkDir(t.TempDir()), WithProgramResume(true), WithRestoredProgram(rec))
		shutdownOnCleanup(t, h)
		return h
	}
	t.Run("the same user", func(t *testing.T) {
		h := newSeeded(t)
		if err := h.StartEager(); err != nil {
			t.Fatal(err)
		}
		assertResume(t, h, ProgramResume{Argv: []string{"prog", "s-1"}})
	})
	t.Run("created under another user", func(t *testing.T) {
		withProcessUID(t, 0)
		assertNoResume(t, newSeeded(t))
	})
	t.Run("launched under another user", func(t *testing.T) {
		h := newSeeded(t)
		assertResume(t, h, ProgramResume{Argv: []string{"prog", "s-1"}})
		withProcessUID(t, 0)
		if err := h.StartEager(); err != nil {
			t.Fatal(err)
		}
		assertNoResume(t, h)
	})
}

// RestoreSessionSet reads the user per entry: a change of effective user id
// while plan runs keeps every later entry's record from plan.
func TestRestoreSessionSet_principalChangesBetweenEntries(t *testing.T) {
	withProcessUID(t, 1000)
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	rec := ProgramResume{Argv: []string{"prog", "s-1"}}
	set := SessionSet{
		UID:      new(1000),
		Version:  SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "alias-a", ProgramResume: &rec}, {Alias: "alias-b", ProgramResume: &rec}},
		Layout:   SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5},
	}
	var seen []*ProgramResume
	res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		seen = append(seen, e.ProgramResume)
		if i == 0 {
			withProcessUID(t, 0)
		}
		return CreateSpec{Alias: e.Alias, Build: catFactory}, true
	})
	if err != nil || len(res.Restored) != 2 || len(seen) != 2 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want both tabs restored", res, err)
	}
	if seen[0] == nil {
		t.Error("plan got no record for the entry restored before the change")
	}
	if seen[1] != nil {
		t.Errorf("plan got record %+v after the user changed to root", seen[1])
	}
}
