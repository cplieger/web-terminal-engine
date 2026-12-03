//go:build linux

package terminal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestShutdown_concurrentCallsShareTheLastSave: a Shutdown that starts while
// another is still waiting for a reader saves nothing of its own: the last
// save is the first call's set, every tab kept, and both calls report it.
func TestShutdown_concurrentCallsShareTheLastSave(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	_, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report 'clear=1'
exec sleep 60`)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	held, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hold := func() { once.Do(func() { close(held); <-unblock }) }
	testPTYReadHold.Store(&hold)
	t.Cleanup(func() { testPTYReadHold.Store(nil); close(unblock) })
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(waitPatience):
		t.Fatal("the clear was never read")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- m.Shutdown(ctx) }()
	for deadline := time.Now().Add(waitPatience); len(m.List()) != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the first Shutdown never emptied the manager")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := m.Shutdown(ctx); errors.Is(err, ErrSaveUnfinished) {
		t.Errorf("concurrent Shutdown = %v, want the first call's finished save", err)
	}
	if err := <-first; errors.Is(err, ErrSaveUnfinished) {
		t.Errorf("first Shutdown = %v, want its save finished", err)
	}
	set, _ := l.last()
	if len(set.Sessions) != 2 || set.Sessions[0].Alias != "alias-r" || set.Sessions[1].Alias != "alias-plain" {
		t.Fatalf("last save = %+v, want both tabs", set.Sessions)
	}
}

// TestShutdown_waiterKeepsItsOwnDeadline: a call made while the first call's
// save is still running returns at its own deadline, the first call's save
// unaffected.
func TestShutdown_waiterKeepsItsOwnDeadline(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	for len(l.calls) > 0 {
		<-l.calls
	}
	release := l.hold(t)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatal(err)
	}
	l.awaitCall(t, "held for the new tab")
	first := make(chan error, 1)
	go func() { first <- m.Shutdown(context.Background()) }()
	for deadline := time.Now().Add(waitPatience); len(m.List()) != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the first Shutdown never emptied the manager")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	waiter := make(chan error, 1)
	go func() { waiter <- m.Shutdown(ctx) }()
	select {
	case err := <-waiter:
		if !errors.Is(err, ErrSaveUnfinished) {
			t.Errorf("waiting Shutdown = %v, want ErrSaveUnfinished", err)
		}
	case <-time.After(time.Second):
		t.Error("waiting Shutdown ran past its 100ms budget")
	}
	release()
	select {
	case err := <-first:
		if err != nil {
			t.Errorf("first Shutdown = %v, want nil", err)
		}
	case <-time.After(waitPatience):
		t.Fatal("the first Shutdown never returned")
	}
}

// TestShutdown_repeatReportsTheFailedSave: a Shutdown after one whose last
// save failed reports that failure, not success.
func TestShutdown_repeatReportsTheFailedSave(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	l.fail.Store(true)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(t.Context()); !errors.Is(err, ErrSaveUnfinished) {
		t.Fatalf("Shutdown = %v, want ErrSaveUnfinished", err)
	}
	if err := m.Shutdown(t.Context()); !errors.Is(err, ErrSaveUnfinished) {
		t.Errorf("repeated Shutdown = %v, want the first call's ErrSaveUnfinished", err)
	}
}

// TestShutdown_blockedTokenCallback: a token callback that never returns
// holds Shutdown no longer than its budget, and no save starts after
// Shutdown returned once the callback does return.
func TestShutdown_blockedTokenCallback(t *testing.T) {
	l := newSaveLog()
	var gate atomic.Pointer[chan struct{}]
	resume := func(SessionInfo) string {
		if g := gate.Load(); g != nil {
			<-*g
		}
		return "token"
	}
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, resume))
	reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	block := make(chan struct{})
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(block) }) }
	gate.Store(&block)
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- m.Shutdown(ctx) }()
	var returned time.Time
	select {
	case err := <-done:
		returned = time.Now()
		if !errors.Is(err, ErrSaveUnfinished) {
			t.Errorf("Shutdown = %v, want ErrSaveUnfinished", err)
		}
		if took := returned.Sub(start); took > 2*time.Second {
			t.Errorf("Shutdown took %v past its 300ms budget", took)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown blocked on the token callback past its budget")
	}
	for len(l.calls) > 0 {
		<-l.calls
	}
	release()
	time.Sleep(200 * time.Millisecond)
	select {
	case at := <-l.calls:
		t.Fatalf("a save started %v after Shutdown returned", at.Sub(returned))
	default:
	}
}
