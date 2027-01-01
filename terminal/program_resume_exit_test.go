package terminal

import (
	"context"
	"testing"
	"time"
)

const exitScript = reportFn + `report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
exit 0`

// TestSessionSetSave_lateLatchGrantsNoGrace: a monitor descheduled between
// the reap and its latch counts the grace from the reap, so a close just
// after a late latch does not keep a record whose program ended long before.
func TestSessionSetSave_lateLatchGrantsNoGrace(t *testing.T) {
	setResumeGrace(t, 200*time.Millisecond)
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	h, dir := scriptedSession(t, m, "alias-r", exitScript)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	held, release := holdOnce(t, &testWaitHold)
	touch(t, dir, "go")
	awaitHeld(t, held, "the first process was never reaped")
	time.Sleep(3 * programResumeGrace)
	release()
	awaitHeld(t, h.exitLatched, "the exit never latched")
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	set, _ := l.last()
	if rec, _ := recordOf(set, "alias-r"); rec != nil {
		t.Fatalf("the last save holds %+v for a process reaped %v before the close", rec, 3*programResumeGrace)
	}
}

// dropHeadProbe makes Close unable to probe h's first process, as when
// pidfd_open failed.
func dropHeadProbe(h *Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.head.close()
	h.head = nil
}

// TestSessionSetSave_unprobedExitAtClose: when Close cannot probe the first
// process, an exit the monitor had not seen ends the record unless the
// process died of Close's own kill; the tab is kept, fresh.
func TestSessionSetSave_unprobedExitAtClose(t *testing.T) {
	t.Run("exited before the close", func(t *testing.T) {
		setResumeGrace(t, 200*time.Millisecond)
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		h, dir := scriptedSession(t, m, "alias-r", exitScript)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		dropHeadProbe(h)
		held, release := holdOnce(t, &testWaitHold)
		touch(t, dir, "go")
		awaitHeld(t, held, "the first process was never reaped")
		time.Sleep(3 * programResumeGrace)
		time.AfterFunc(300*time.Millisecond, release)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		set, _ := l.last()
		rec, kept := recordOf(set, "alias-r")
		if rec != nil {
			t.Errorf("the last save holds %+v for an exit no one placed before the close", rec)
		}
		if !kept {
			t.Errorf("the last save drops the tab: %+v", set.Sessions)
		}
	})

	t.Run("killed before the close", func(t *testing.T) {
		setResumeGrace(t, 200*time.Millisecond)
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
kill -KILL $$`)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		dropHeadProbe(h)
		held, release := holdOnce(t, &testWaitHold)
		touch(t, dir, "go")
		awaitHeld(t, held, "the first process was never reaped")
		time.Sleep(3 * programResumeGrace)
		time.AfterFunc(300*time.Millisecond, release)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		set, _ := l.last()
		rec, kept := recordOf(set, "alias-r")
		if rec != nil {
			t.Errorf("the last save holds %+v for a process killed and reaped %v before the close", rec, 3*programResumeGrace)
		}
		if !kept {
			t.Errorf("the last save drops the tab: %+v", set.Sessions)
		}
	})

	// The last save waits for the exit to latch and then reads the record.
	t.Run("latched only once the record has ended", func(t *testing.T) {
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		h, dir := scriptedSession(t, m, "alias-r", exitScript)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		dropHeadProbe(h)
		held, release := holdOnce(t, &testWaitHold)
		touch(t, dir, "go")
		awaitHeld(t, held, "the first process was never reaped")
		h.Close()
		h.resume.mu.Lock() // the monitor stops where it ends the record
		release()
		select {
		case <-h.exitLatched:
			t.Error("the exit latched while the record still stood")
		case <-time.After(200 * time.Millisecond):
		}
		h.resume.mu.Unlock()
		awaitHeld(t, h.exitLatched, "the exit never latched")
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	})

	t.Run("running at the close", func(t *testing.T) {
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		h, _ := scriptedSession(t, m, "alias-r", exitScript)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		dropHeadProbe(h)
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		set, _ := l.last()
		if !holdsArgv(set, "alias-r", "prog") {
			t.Fatalf("the last save lost the record of a program Close killed: %+v", set.Sessions)
		}
	})
}

// TestSessionSetSave_heldReportAfterUnseenExit: once Close ends a record for
// an exit no one placed, a report of a read begun before the close does not
// bring a command back.
func TestSessionSetSave_heldReportAfterUnseenExit(t *testing.T) {
	setResumeGrace(t, 200*time.Millisecond)
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	_, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report "argv=$(printf late | base64)"
exit 0`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	readHeld, releaseRead := holdOnce(t, &testPTYReadHold)
	waitHeld, releaseWait := holdOnce(t, &testWaitHold)
	touch(t, dir, "go")
	awaitHeld(t, readHeld, "the reader never read the late report")
	awaitHeld(t, waitHeld, "the first process was never reaped")
	time.Sleep(3 * programResumeGrace)
	time.AfterFunc(300*time.Millisecond, func() { releaseRead(); releaseWait() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	set, _ := l.last()
	if rec, _ := recordOf(set, "alias-r"); rec != nil {
		t.Fatalf("the last save holds %+v after an exit no one placed before the close", rec)
	}
}

// awaitPublished polls h.ProgramResume until ok holds.
func awaitPublished(t *testing.T, h *Handler, what string, ok func(ProgramResume, bool) bool) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		rec, has := h.ProgramResume()
		if ok(rec, has) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ProgramResume never %s within %v; last %+v %v", what, waitPatience, rec, has)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSessionSetSave_readerEnforcesTheSavedEnd: a saved record's end holds
// for readers even when the save removing it keeps failing, as it does for
// a restart that parses the same bytes.
func TestSessionSetSave_readerEnforcesTheSavedEnd(t *testing.T) {
	setResumeGrace(t, 300*time.Millisecond)
	setSaveRetry(t, 50*time.Millisecond)
	l := newSaveLog()
	m := savingManager(t, l)
	h, dir := scriptedSession(t, m, "alias-r", "CODE=3\n"+reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
exit $CODE`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	touch(t, dir, "go")
	awaitPublished(t, h, "published the record's end", func(rec ProgramResume, has bool) bool {
		return has && !rec.Expires.IsZero()
	})
	l.fail.Store(true)
	t.Cleanup(func() { l.fail.Store(false) })
	rec, _ := h.ProgramResume()
	time.Sleep(time.Until(rec.Expires) + 100*time.Millisecond)
	if got, has := h.ProgramResume(); has {
		t.Fatalf("ProgramResume() = %+v past its saved end %v", got, rec.Expires)
	}
}

// TestSessionSetSave_closeInsideTheGraceIsSaved: a Close inside the grace
// keeps the record with no end, and that change reaches the store.
func TestSessionSetSave_closeInsideTheGraceIsSaved(t *testing.T) {
	setResumeGrace(t, 30*time.Second)
	l := newSaveLog()
	m := savingManager(t, l)
	h, dir := scriptedSession(t, m, "alias-r", "CODE=3\n"+reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
exit $CODE`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	touch(t, dir, "go")
	awaitPublished(t, h, "published the record's end", func(rec ProgramResume, has bool) bool {
		return has && !rec.Expires.IsZero()
	})
	h.Close()
	l.awaitSaved(t, "keeping the record with no end", func(s SessionSet) bool {
		rec, _ := recordOf(s, "alias-r")
		return rec != nil && rec.Expires.IsZero()
	})
	awaitPublished(t, h, "dropped the end", func(rec ProgramResume, has bool) bool {
		return has && rec.Expires.IsZero()
	})
}

// TestSessionSetSave_repeatCloseKeepsTheRecord: a second Close before the
// monitor latches the kill the first one dealt finds the process gone, and
// still keeps the record the first Close kept.
func TestSessionSetSave_repeatCloseKeepsTheRecord(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	h, _ := scriptedSession(t, m, "alias-r", exitScript)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	held, release := holdOnce(t, &testWaitHold)
	h.Close()
	awaitHeld(t, held, "the killed process was never reaped")
	h.Close()
	release()
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	set, _ := l.last()
	if !holdsArgv(set, "alias-r", "prog") {
		t.Fatalf("the last save lost the record of a program Close killed: %+v", set.Sessions)
	}
}
