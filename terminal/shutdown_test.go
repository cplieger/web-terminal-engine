package terminal

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// heldExitHandler returns a handler whose onProcessExit callback parks until the
// returned release channel is closed, plus a channel that closes when the
// callback is entered.
//
// The callback is the monitor's last statement, so parking there holds a
// finished teardown open for as long as the test wants.
func heldExitHandler(t *testing.T) (h *Handler, entered <-chan struct{}, release chan struct{}) {
	t.Helper()
	enteredCh := make(chan struct{})
	release = make(chan struct{})
	h = NewHandler([]string{"/bin/sh", "-c", "exit 0"},
		WithWorkDir("/"), WithLogger(nil),
		WithOnProcessExit(func(error) {
			close(enteredCh)
			<-release
		}),
	)
	if err := h.StartEager(); err != nil {
		t.Fatalf("StartEager: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	return h, enteredCh, release
}

// TestShutdownWaitsForTeardown is the contract this whole pair exists for: when
// Shutdown returns nil, the handler's teardown is over. Close is the opposite
// promise and is asserted in the same test, because the two are only meaningful
// against each other.
func TestShutdownWaitsForTeardown(t *testing.T) {
	h, entered, release := heldExitHandler(t)

	// Close must NOT wait: it is what an HTTP DELETE handler and the idle reaper
	// call, and neither can block on a teardown of unbounded duration.
	closeReturned := make(chan struct{})
	go func() {
		h.Close()
		close(closeReturned)
	}()
	select {
	case <-closeReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not return within 5s; it must never wait for teardown")
	}

	<-entered // the monitor is now parked inside teardown

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shutdownReturned := make(chan error, 1)
	go func() { shutdownReturned <- h.Shutdown(ctx) }()

	// Negative half: while teardown is parked, Shutdown must still be blocked.
	select {
	case err := <-shutdownReturned:
		t.Fatalf("Shutdown(ctx) = %v while teardown was still running; want it to block", err)
	case <-time.After(250 * time.Millisecond):
	}

	close(release)
	if err := <-shutdownReturned; err != nil {
		t.Errorf("Shutdown(ctx) = %v, want nil once teardown finished", err)
	}
}

// Shutdown must return a deadline error while teardown is still blocked.
func TestShutdownReportsAnExpiredBudget(t *testing.T) {
	h, entered, release := heldExitHandler(t)
	h.Close()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := h.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown(expired ctx) = %v, want an error wrapping context.DeadlineExceeded", err)
	}
	close(release)
}

// TestShutdownOnAnUnstartedHandlerReturnsNil covers the documented "safe even if
// the process was never started" case. There is no goroutine to wait for, so the
// wait must be a no-op rather than a block on a nil channel, which would hang
// forever.
func TestShutdownOnAnUnstartedHandlerReturnsNil(t *testing.T) {
	h := NewHandler([]string{"/bin/sh"}, WithLogger(nil))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.Shutdown(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown(ctx) on an unstarted handler = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown(ctx) on an unstarted handler blocked; want an immediate nil")
	}
}

// TestManagerShutdownWaitsForEverySession pins the fan-in. One slow session must
// hold the manager's Shutdown, or a caller that waits learns nothing about the
// sessions it was waiting for.
func TestManagerShutdownWaitsForEverySession(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var opened bool
	m := NewSessionManager(func(SessionID) *Handler {
		// Only the first session parks; the rest tear down normally, so the test
		// also covers Shutdown waiting on a MIX rather than on one uniform case.
		if opened {
			return NewHandler([]string{"/bin/sh", "-c", "exit 0"}, WithWorkDir("/"), WithLogger(nil))
		}
		opened = true
		return NewHandler([]string{"/bin/sh", "-c", "exit 0"}, WithWorkDir("/"), WithLogger(nil),
			WithOnProcessExit(func(error) {
				close(entered)
				<-release
			}))
	})
	for range 3 {
		if _, err := m.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- m.Shutdown(ctx) }()
	select {
	case err := <-returned:
		t.Fatalf("Shutdown(ctx) = %v with a session still tearing down; want it to block", err)
	case <-time.After(250 * time.Millisecond):
	}

	close(release)
	if err := <-returned; err != nil {
		t.Errorf("Shutdown(ctx) = %v, want nil once every session finished", err)
	}
}

// TestManagerShutdownNamesTheOutstandingCount checks the error carries the count,
// not just the cause. "2 of 3 unfinished" tells an operator whether one session
// wedged or the whole teardown never ran, and those have different answers.
func TestManagerShutdownNamesTheOutstandingCount(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	entered := make(chan struct{}, 2)
	m := NewSessionManager(func(SessionID) *Handler {
		return NewHandler([]string{"/bin/sh", "-c", "exit 0"}, WithWorkDir("/"), WithLogger(nil),
			WithOnProcessExit(func(error) {
				entered <- struct{}{}
				<-release
			}))
	})
	for range 2 {
		if _, err := m.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}
	<-entered
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := m.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown(expired ctx) = %v, want an error wrapping context.DeadlineExceeded", err)
	}
	if !errors.Is(err, ErrTeardownUnfinished) {
		t.Errorf("Shutdown(expired ctx) = %v, want an error wrapping ErrTeardownUnfinished", err)
	}
	if errors.Is(err, ErrSaveUnfinished) {
		t.Errorf("Shutdown(expired ctx) = %v with no saver, want no ErrSaveUnfinished", err)
	}
	if want := "2 of 2 sessions"; !strings.Contains(err.Error(), want) {
		t.Errorf("Shutdown(expired ctx) error = %q, want it to contain %q", err.Error(), want)
	}
}

// TestShutdownReportsSuccessAfterCompletion pins the answer a finished teardown
// must give when the caller's budget has ALSO expired: success, every time.
//
// This is the fatal-path shape (httpserver's teardown hook runs mgr.Shutdown, then
// the error branch above it runs it again, often with the same spent context). A
// bare two-case select would satisfy it about half the time, so the loop is the
// assertion: 30 iterations put the odds of a broken implementation passing at
// under one in a billion.
func TestShutdownReportsSuccessAfterCompletion(t *testing.T) {
	h := NewHandler([]string{"/bin/sh", "-c", "exit 0"}, WithWorkDir("/"), WithLogger(nil))
	if err := h.StartEager(); err != nil {
		t.Fatalf("StartEager: %v", err)
	}
	settle, cancelSettle := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSettle()
	if err := h.Shutdown(settle); err != nil {
		t.Fatalf("Shutdown(ctx) = %v, want nil", err)
	}

	spent, cancelSpent := context.WithCancel(context.Background())
	cancelSpent() // already expired before the call
	for i := range 30 {
		if err := h.Shutdown(spent); err != nil {
			t.Fatalf("Shutdown(expired ctx) after teardown finished = %v on iteration %d, want nil", err, i)
		}
	}
}

// TestManagerShutdownIsIdempotent covers the double-call an app hits on its fatal
// path: httpserver's teardown hook runs mgr.Shutdown, and the error branch above it
// runs it again. The second call has no sessions and no live loops, so it must
// report success rather than an expiry against an already-closed wait.
func TestManagerShutdownIsIdempotent(t *testing.T) {
	m := NewSessionManager(catFactory)
	if _, err := m.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	shutdownManager(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown(ctx) = %v, want nil", err)
	}
}

// TestStartAfterShutdown_spawnsNothing covers a handler shut down before its
// first child: a later start path must spawn nothing, since Shutdown has
// already reported every goroutine returned.
func TestStartAfterShutdown_spawnsNothing(t *testing.T) {
	// Unregistered client states: no flush loop writes to them.
	starts := map[string]func(h *Handler) error{
		"StartEager": (*Handler).StartEager,
		"resize": func(h *Handler) error {
			h.handleResize(newClientState(nil), 80, 24)
			return nil
		},
		"binary input": func(h *Handler) error {
			h.handleBinaryFrame(t.Context(), nil, newClientState(nil), []byte("x"), false, true, nil)
			return nil
		},
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			logs := &lockedBuffer{}
			h := NewHandler([]string{"/bin/sleep", "30"}, WithWorkDir("/"),
				WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
			ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
			defer cancel()
			if err := h.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown on an unstarted handler = %v, want nil", err)
			}
			// Kills the child a failing run spawned.
			shutdownOnCleanup(t, h)

			err := start(h)
			if name == "StartEager" && err == nil {
				t.Errorf("StartEager after Shutdown = nil, want an error")
			}
			if h.started.Load() {
				t.Errorf("a child started after Shutdown returned")
			}
			if out := logs.String(); strings.Contains(out, "terminal.program.start_failed") {
				t.Errorf("start after Shutdown logged an error:\n%s", out)
			}
		})
	}
}

// TestCloseBeforeStart_endsTheSockets covers clients of a handler closed before
// its first child: no process exit will ever close their sockets, so Close must,
// whether they wait for the start or attach afterwards. None of them sends
// anything.
func TestCloseBeforeStart_endsTheSockets(t *testing.T) {
	h, wsURL := fenceHandler(t, []string{"/bin/sleep", "30"}, withStartBound(time.Hour))
	waiting := dialWS(t, wsURL)
	if !awaitAttached(h, 1) {
		t.Fatal("setup: the first client never attached")
	}
	h.Close()
	late := dialWS(t, wsURL)
	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	for name, ws := range map[string]*websocket.Conn{"waiting": waiting, "late": late} {
		for {
			_, _, err := ws.Read(ctx)
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				t.Fatalf("%s client: socket still open after %v; Close must end it", name, waitPatience)
			}
			if got := websocket.CloseStatus(err); got != statusProcessExited {
				t.Errorf("%s client: close status %v (err %v), want %v as for a session that ran", name, got, err, statusProcessExited)
			}
			break
		}
	}
	if err := h.StartEager(); err == nil {
		t.Error("StartEager after Close = nil, want an error")
	}
}

// TestManagerShutdownWaitsForSessionsOutsideTheSet covers the sessions a Shutdown
// does not find in the set: each still has a process or a teardown of its own, and
// a host that exits on Shutdown's nil would leave it behind.
func TestManagerShutdownWaitsForSessionsOutsideTheSet(t *testing.T) {
	received := func(t *testing.T, what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(waitPatience):
			t.Fatalf("%s not reached within %v", what, waitPatience)
		}
	}
	// leave takes the manager's one session out of the set; its teardown is held.
	for name, leave := range map[string]func(t *testing.T, m *SessionManager, id SessionID){
		"closed": func(t *testing.T, m *SessionManager, id SessionID) {
			if !m.Close(id) {
				t.Fatal("Close = false, want true")
			}
		},
		"reaped when idle": func(_ *testing.T, m *SessionManager, _ SessionID) {
			m.mu.Lock()
			m.idleWindow, m.idleSince = time.Nanosecond, time.Time{}
			m.mu.Unlock()
			m.maybeReap()
		},
	} {
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseOnce)
			m := NewSessionManager(func(SessionID) *Handler {
				return NewHandler([]string{"/bin/sleep", "30"}, WithWorkDir("/"), WithLogger(nil),
					WithOnProcessExit(func(error) {
						close(entered)
						<-release
					}))
			})
			id, err := m.Create()
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			leave(t, m, id)
			received(t, "the exit callback", entered)
			if n := len(m.List()); n != 0 {
				t.Fatalf("List() has %d sessions, want the one gone", n)
			}
			assertShutdownWaits(t, m, releaseOnce)
		})
	}

	t.Run("removed and not yet closed", func(t *testing.T) {
		m := NewSessionManager(catFactory)
		id, err := m.Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		removed, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		prev := closeRemovedHook
		t.Cleanup(func() { closeRemovedHook = prev })
		closeRemovedHook = func() {
			close(removed)
			<-release
		}
		closed := make(chan bool, 1)
		go func() { closed <- m.Close(id) }()
		received(t, "the removal", removed)
		assertShutdownWaits(t, m, releaseOnce)
		if !<-closed {
			t.Error("Close = false, want true")
		}
	})

	t.Run("create under way", func(t *testing.T) {
		m := NewSessionManager(catFactory)
		started, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		prev := createStartedHook
		t.Cleanup(func() { createStartedHook = prev })
		createStartedHook = func() {
			close(started)
			<-release
		}
		created := make(chan error, 1)
		go func() {
			_, err := m.Create()
			created <- err
		}()
		received(t, "the fork", started)
		assertShutdownWaits(t, m, releaseOnce)
		if err := <-created; !errors.Is(err, ErrManagerClosed) {
			t.Errorf("Create across Shutdown = %v, want ErrManagerClosed", err)
		}
	})
}

// assertShutdownWaits requires that m's Shutdown gives up on a short budget while
// one session outside the set is held, and returns nil once it is released.
func assertShutdownWaits(t *testing.T, m *SessionManager, release func()) {
	t.Helper()
	for _, call := range []string{"first", "repeated"} {
		short, cancelShort := context.WithTimeout(t.Context(), 100*time.Millisecond)
		err := m.Shutdown(short)
		cancelShort()
		if !errors.Is(err, ErrTeardownUnfinished) || !strings.Contains(err.Error(), "1 of 1 sessions") {
			t.Errorf("%s Shutdown while the session is held = %v, want ErrTeardownUnfinished naming 1 of 1 sessions", call, err)
		}
	}
	release()
	shutdownManager(t, m)
}

// TestManagerForgetsFinishedTeardowns: a host that opens and closes sessions for
// months keeps nothing of them.
func TestManagerForgetsFinishedTeardowns(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	for range 5 {
		id, err := m.Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		m.mu.Lock()
		h := m.sessions[id].handler
		m.mu.Unlock()
		m.Close(id)
		ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
		if err := h.wait(ctx); err != nil {
			t.Fatalf("teardown = %v, want done within %v", err, waitPatience)
		}
		cancel()
		m.mu.Lock()
		n := len(m.ending)
		m.mu.Unlock()
		if n > 1 {
			t.Fatalf("%d teardowns kept, want at most the newest", n)
		}
	}
}
