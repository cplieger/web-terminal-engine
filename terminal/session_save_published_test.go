package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

// nearCapSet is a valid set of resumable entries whose save beside one live
// session named "live" comes within 150 bytes of MaxSessionSetBytes.
func nearCapSet(t *testing.T) SessionSet {
	t.Helper()
	own := processUID()
	set := SessionSet{UID: &own, Version: SessionSetVersion, Layout: SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5}}
	size := func() int {
		probe := set
		probe.Sessions = append(slices.Clone(set.Sessions), SessionSetEntry{ID: NewTerminalID(), Alias: "live"})
		data, err := json.Marshal(probe)
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	entry := func(n int) SessionSetEntry {
		return SessionSetEntry{
			ID:            NewTerminalID(),
			Alias:         fmt.Sprintf("e%03d", len(set.Sessions)),
			ProgramResume: &ProgramResume{Argv: []string{strings.Repeat("x", n)}},
		}
	}
	const target, full = MaxSessionSetBytes - 150, 4000
	one, err := json.Marshal(entry(full))
	if err != nil {
		t.Fatal(err)
	}
	for range (target-size())/(len(one)+1) - 1 {
		set.Sessions = append(set.Sessions, entry(full))
	}
	for {
		set.Sessions = append(set.Sessions, entry(1))
		last := set.Sessions[len(set.Sessions)-1].ProgramResume
		if room := target - size(); room < full {
			last.Argv[0] = strings.Repeat("x", 1+room)
			break
		}
		last.Argv[0] = strings.Repeat("x", full)
	}
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseSessionSet(data)
	if err != nil || slices.ContainsFunc(back.Sessions, func(e SessionSetEntry) bool { return e.ProgramResume == nil }) {
		t.Fatalf("ParseSessionSet(nearCapSet) = %d entries, %v; want every record kept", len(back.Sessions), err)
	}
	return set
}

// TestSessionSetSave_staleCommitReachesTheReplacingSession: a save captured
// before a restore replaced an entry, which trimmed that entry's record,
// leaves the replacing session reporting no record once it commits, even
// while every later save fails.
func TestSessionSetSave_staleCommitReachesTheReplacingSession(t *testing.T) {
	stored := nearCapSet(t)
	last := len(stored.Sessions) - 1
	l := newSaveLog()
	var trap atomic.Bool
	held, release, failed := make(chan SessionSet, 1), make(chan struct{}), make(chan struct{}, 64)
	var heldOnce atomic.Bool
	save := func(ctx context.Context, set SessionSet) error {
		if !trap.Load() {
			return l.save(ctx, set)
		}
		if heldOnce.CompareAndSwap(false, true) {
			held <- set
			<-release
			return nil
		}
		select {
		case failed <- struct{}{}:
		default:
		}
		return errors.New("disk full")
	}
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(save, nil), WithPendingRestore(&stored))
	t.Cleanup(func() { shutdownManager(t, m) })
	t.Cleanup(func() { trap.Store(false) })
	live, err := m.CreateWith(CreateSpec{Alias: "live"})
	if err != nil {
		t.Fatal(err)
	}
	saved := l.awaitSaved(t, "the pre-restore save", func(s SessionSet) bool { return len(s.Sessions) == last+2 })
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if slack := MaxSessionSetBytes - len(data); slack <= 0 || slack > 300 || saved.Sessions[last].ProgramResume == nil {
		t.Fatalf("pre-restore save: %d bytes under the cap, last record kept %v; want 1 to 300 and kept", slack, saved.Sessions[last].ProgramResume != nil)
	}

	trap.Store(true)
	m.SetSessionPinnedTitle(live.ID, strings.Repeat("字", maxPinnedTitleRunes))
	if s := <-held; s.Sessions[last].ProgramResume != nil {
		t.Fatal("the held save kept the last stored record; want it trimmed")
	}
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		spec := specFor(e)
		spec.Defer = i != last
		spec.Build = resumeFactory(t)
		return spec, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %d restored, %v; want the last entry restored", len(res.Restored), err)
	}
	h := handlerOf(t, m, res.Restored[0].Info.ID)
	if _, ok := h.ProgramResume(); !ok {
		t.Fatal("before the held save commits, the restored session reports no record; the last committed save holds one")
	}
	m.SetSessionPinnedTitle(live.ID, "changed") // so the next save is not skipped as unchanged
	close(release)
	select {
	case <-failed: // the worker committed the held save and captured again
	case <-time.After(waitPatience):
		t.Fatal("no save after the held one")
	}
	assertNoResume(t, h)
}

// TestSessionSetSave_reapedSessionReportsNoRecord: once a save without the
// reaped sessions commits, a handler the host kept reports no record.
func TestSessionSetSave_reapedSessionReportsNoRecord(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithIdleReaper(time.Hour))
	t.Cleanup(func() { shutdownManager(t, m) })
	id := reportedSession(t, m, "alias-r", "a")
	h := handlerOf(t, m, id)
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	assertResume(t, h, ProgramResume{Argv: []string{"a"}, Cwd: "/srv"})
	m.forceIdleSince(time.Now().Add(-2 * time.Hour))
	m.maybeReap()
	if !m.saver.awaitSaved(t.Context(), m.saver.gen.Load()) {
		t.Fatal("no save after the reap committed")
	}
	assertNoResume(t, h)
}

// TestSessionSetSave_failingStoreReleasesClosedSessions: while every save
// fails, a closed session's resume state is not kept by the manager.
func TestSessionSetSave_failingStoreReleasesClosedSessions(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	l.fail.Store(true)
	t.Cleanup(func() { l.fail.Store(false) })
	closed := make([]weak.Pointer[resumeRecords], 3)
	for i := range closed {
		closed[i] = openAndClose(t, m)
	}
	released := false
	for range 10 {
		runtime.GC()
		if released = !slices.ContainsFunc(closed, func(p weak.Pointer[resumeRecords]) bool { return p.Value() != nil }); released {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	runtime.KeepAlive(m)
	if !released {
		t.Error("the manager still holds a closed session's resume state while saves fail")
	}
}

// openAndClose creates a program-resume session, closes it, waits for its
// teardown and returns a weak pointer to its resume state.
func openAndClose(t *testing.T, m *SessionManager) weak.Pointer[resumeRecords] {
	t.Helper()
	info, err := m.CreateWith(CreateSpec{Build: func(id SessionID) *Handler {
		return NewHandler([]string{"/bin/sh", "-c", "exec sleep 60"},
			WithLogger(nil), WithWorkDir("/"), WithProgramResume(true), WithContainment(nil, id))
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := handlerOf(t, m, info.ID)
	p := weak.Make(h.resume)
	m.Close(info.ID)
	if done := h.teardownDone(); done != nil {
		select {
		case <-done:
		case <-time.After(waitPatience):
			t.Fatal("the closed session's teardown did not finish")
		}
	}
	return p
}

// TestSessionSetSave_timedOutLastSaveReleasesItsCapture: a Shutdown whose
// budget ends while an ordinary save holds the worker leaves no capture of
// the closed sessions behind once that save returns. A worker offered both a
// queued hand-off and its cancellation picks at random, so it runs 8 times.
func TestSessionSetSave_timedOutLastSaveReleasesItsCapture(t *testing.T) {
	for range 8 {
		l := newSaveLog()
		l.ignores = true
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		reportedSession(t, m, "alias-r", "a")
		l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
		release := l.hold(t)
		info, err := m.CreateWith(CreateSpec{Alias: "alias-held", Build: func(id SessionID) *Handler {
			return NewHandler([]string{"/bin/sh", "-c", "exec sleep 60"},
				WithLogger(nil), WithWorkDir("/"), WithProgramResume(true), WithContainment(nil, id))
		}})
		if err != nil {
			t.Fatal(err)
		}
		// The handler stays inside this closure, so nothing in the test keeps
		// its resume state reachable once the closure returns.
		p, done := func() (weak.Pointer[resumeRecords], chan struct{}) {
			h := handlerOf(t, m, info.ID)
			h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv("b")+":"+resumeCwd("/srv")))
			l.awaitHeld(t, "stuck on the second session", holdsTab("alias-held"))
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if err := m.Shutdown(ctx); !errors.Is(err, ErrSaveUnfinished) {
				t.Fatalf("Shutdown = %v, want ErrSaveUnfinished", err)
			}
			return weak.Make(h.resume), h.teardownDone()
		}()
		release()
		for _, ch := range []chan struct{}{m.saver.done, done} {
			select {
			case <-ch:
			case <-time.After(waitPatience):
				t.Fatal("the worker or the session's teardown did not finish")
			}
		}
		released := false
		for range 10 {
			runtime.GC()
			if released = p.Value() == nil; released {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		runtime.KeepAlive(m)
		if !released {
			t.Fatal("the manager still holds the timed-out last save's capture")
		}
	}
}

// TestSessionSetSave_staleCommitWithAPlainReplacingSession: a save captured
// before a restore replaced an entry with a session built without program
// resume commits, and the saver keeps saving.
func TestSessionSetSave_staleCommitWithAPlainReplacingSession(t *testing.T) {
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion, Layout: SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5},
		Sessions: []SessionSetEntry{
			{Alias: "e0", ProgramResume: &ProgramResume{Argv: []string{"p0"}}},
			{Alias: "e1", ProgramResume: &ProgramResume{Argv: []string{"p1"}}},
		},
	}
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithPendingRestore(&stored))
	t.Cleanup(func() { shutdownManager(t, m) })
	live, err := m.CreateWith(CreateSpec{Alias: "live"})
	if err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "the pre-restore save", func(s SessionSet) bool { return len(s.Sessions) == 3 })
	release := l.hold(t)
	m.SetSessionPinnedTitle(live.ID, "held")
	l.awaitHeld(t, "the held save", holdsTab("live"))
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		spec := specFor(e)
		spec.Defer = i != 0
		return spec, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %d restored, %v; want the first entry restored", len(res.Restored), err)
	}
	release()
	m.SetSessionPinnedTitle(live.ID, "after")
	l.awaitSaved(t, "after the held save", func(s SessionSet) bool {
		return slices.ContainsFunc(s.Sessions, func(e SessionSetEntry) bool { return e.PinnedTitle == "after" })
	})
}
