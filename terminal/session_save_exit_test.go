package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// holdOnce installs a hold on seam that blocks its first caller until
// released, and returns a channel closed once that caller is held.
func holdOnce(t *testing.T, seam interface{ Store(*func()) }) (held <-chan struct{}, release func()) {
	t.Helper()
	heldCh, unblock := make(chan struct{}), make(chan struct{})
	var holding, releaseOnce sync.Once
	hold := func() { holding.Do(func() { close(heldCh); <-unblock }) }
	seam.Store(&hold)
	release = func() { releaseOnce.Do(func() { close(unblock) }) }
	t.Cleanup(func() { seam.Store(nil); release() })
	return heldCh, release
}

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func awaitHeld(t *testing.T, held <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-held:
	case <-time.After(waitPatience):
		t.Fatalf("%s within %v", what, waitPatience)
	}
}

// releaseAtClose runs release once h's first Close has begun. Close marks the
// shutdown under h.mu and latchExit takes h.mu after its hold, so a monitor
// held between the reap and its latch latches after the close.
func releaseAtClose(t *testing.T, h *Handler, release ...func()) {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for !h.shutdownRequested.Load() {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
		for _, r := range release {
			r()
		}
	}()
}

// TestSessionSetSave_quitSeenDuringTheDrain: a program that clears its
// record and exits 0 is a quit, even when Shutdown captures the set while
// the monitor is still draining its PTY.
func TestSessionSetSave_quitSeenDuringTheDrain(t *testing.T) {
	l := newSaveLog()
	var atSave atomic.Pointer[func(SessionSet)]
	save := func(ctx context.Context, set SessionSet) error {
		err := l.save(ctx, set)
		if f := atSave.Load(); f != nil {
			(*f)(set)
		}
		return err
	}
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(save, nil))
	h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report 'clear=1'
while [ ! -e quit ]; do sleep 0.05; done
exit 0`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	touch(t, dir, "go")
	l.awaitSaved(t, "after the clear", func(s SessionSet) bool {
		rec, ok := recordOf(s, "alias-r")
		return ok && rec == nil
	})
	held, release := holdOnce(t, &testExitDrainHold)
	touch(t, dir, "quit")
	awaitHeld(t, held, "the monitor never reached the drain")
	if h.Exited() {
		t.Fatal("Exited() before the drain; the fixture holds nothing")
	}
	// A save that finds the shutdown marked is Shutdown's own: closeLocked
	// stopped the save loop before any Close.
	releaseAfterShutdownSave := func(SessionSet) {
		if h.shutdownRequested.Load() {
			release()
		}
	}
	atSave.Store(&releaseAfterShutdownSave)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	set, _ := l.last()
	if _, kept := recordOf(set, "alias-r"); kept {
		t.Fatalf("the last save keeps the tab the user quit: %+v", set.Sessions)
	}
}

// TestSessionSetSave_exitUnseenAtClose: a first process that ended before
// the close, while its monitor was descheduled, ended at a time no one saw,
// so its record is not kept as an orderly close would keep it.
func TestSessionSetSave_exitUnseenAtClose(t *testing.T) {
	setResumeGrace(t, 200*time.Millisecond)
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
exit 0`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	held, release := holdOnce(t, &testWaitHold)
	touch(t, dir, "go")
	awaitHeld(t, held, "the first process was never reaped")
	time.Sleep(3 * programResumeGrace)
	releaseAtClose(t, h, release)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	set, _ := l.last()
	rec, kept := recordOf(set, "alias-r")
	if rec != nil {
		t.Errorf("the last save holds %+v for a process that exited %v before the close", rec, 3*programResumeGrace)
	}
	if kept {
		t.Errorf("the last save keeps the tab of a clean exit: %+v", set.Sessions)
	}
}

// TestSessionSetSave_exitRecoveredFromDisk: the set saved after the first
// process exited carries the record's end, so a restart past the grace whose
// disk missed the expiry resumes nothing: a clean quit's tab is gone and a
// crashed tab comes back fresh. A close inside the grace keeps the record.
func TestSessionSetSave_exitRecoveredFromDisk(t *testing.T) {
	const script = reportFn + `report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
exit $CODE`
	for _, tc := range []struct {
		name, code string
		restored   bool
	}{
		{name: "clean exit", code: "0"},
		{name: "crash", code: "3", restored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setResumeGrace(t, 400*time.Millisecond)
			l := newSaveLog()
			// The save that would end the record never lands, as when the
			// engine is killed while it waits to write.
			var cut atomic.Bool
			cut.Store(true)
			save := func(ctx context.Context, set SessionSet) error {
				if rec, _ := recordOf(set, "alias-r"); rec == nil && cut.Load() {
					return errors.New("killed before the write")
				}
				return l.save(ctx, set)
			}
			m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(save, nil))
			t.Cleanup(func() { cut.Store(false); shutdownManager(t, m) })
			h, dir := scriptedSession(t, m, "alias-r", "CODE="+tc.code+"\n"+script)
			l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
			touch(t, dir, "go")
			awaitExited(t, h)
			time.Sleep(2 * programResumeGrace)
			image, _ := l.last()

			data, err := json.Marshal(image)
			if err != nil {
				t.Fatal(err)
			}
			boot, err := ParseSessionSet(data)
			if err != nil {
				t.Fatalf("ParseSessionSet: %v", err)
			}
			planned := map[string]*ProgramResume{}
			next := NewSessionManager(catFactory, WithManagerLogger(nil))
			t.Cleanup(func() { shutdownManager(t, next) })
			if _, err := next.RestoreSessionSet(t.Context(), &boot, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
				planned[e.Alias] = e.ProgramResume
				return CreateSpec{}, false
			}); err != nil {
				t.Fatalf("RestoreSessionSet: %v", err)
			}
			rec, reached := planned["alias-r"]
			if reached != tc.restored {
				t.Errorf("the tab reached the restore = %v, want %v", reached, tc.restored)
			}
			if rec != nil {
				t.Errorf("restart past the grace resumes %+v", rec)
			}
		})
	}

	t.Run("closed inside the grace", func(t *testing.T) {
		setResumeGrace(t, 5*time.Second)
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		h, dir := scriptedSession(t, m, "alias-r", "CODE=0\n"+script)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		touch(t, dir, "go")
		awaitExited(t, h)
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		set, _ := l.last()
		rec, _ := recordOf(set, "alias-r")
		if rec == nil || !rec.Expires.IsZero() {
			t.Fatalf("the last save holds %+v, want the record kept with no end", rec)
		}
	})
}
