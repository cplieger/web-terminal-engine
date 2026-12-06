//go:build linux

package terminal

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// parkingHandler blocks every record whose message contains match until
// free is called, as a synchronous handler on a stalled sink would.
type parkingHandler struct {
	parked  chan struct{}
	release chan struct{}
	once    *sync.Once
	free    func()
	match   string
}

// newParkingHandler's caller registers free as a cleanup after its sessions'
// own, so it runs first and their teardown is not held.
func newParkingHandler(match string) parkingHandler {
	release := make(chan struct{})
	var freed sync.Once
	return parkingHandler{
		parked: make(chan struct{}), release: release, once: new(sync.Once), match: match,
		free: func() { freed.Do(func() { close(release) }) },
	}
}

func (p parkingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (p parkingHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, p.match) {
		p.once.Do(func() { close(p.parked) })
		<-p.release
	}
	return nil
}

func (p parkingHandler) WithAttrs([]slog.Attr) slog.Handler { return p }
func (p parkingHandler) WithGroup(string) slog.Handler      { return p }

func (p parkingHandler) awaitParked(t *testing.T, what string) {
	t.Helper()
	select {
	case <-p.parked:
	case <-time.After(waitPatience):
		t.Fatalf("%s was never logged", what)
	}
}

// TestProgramResume_parkedLoggerKeepsTheSavedRecord: the PTY reader parks
// logging a forged report after the record it left intact was saved; the
// record stays readable and Shutdown's last save still holds it.
func TestProgramResume_parkedLoggerKeepsTheSavedRecord(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	dir := t.TempDir()
	ph := newParkingHandler("program resume report not accepted")
	info, err := m.CreateWith(CreateSpec{Alias: "alias-r", Build: func(id SessionID) *Handler {
		h := NewHandler([]string{"/bin/sh", "-c", reportFn + `report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
OSC7577_TOKEN=forged
report "argv=$(printf other | base64)"
exec sleep 60`},
			WithLogger(slog.New(ph)), WithWorkDir(dir), WithProgramResume(true), WithContainment(nil, id))
		shutdownOnCleanup(t, h)
		return h
	}})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	t.Cleanup(ph.free)
	h := handlerOf(t, m, info.ID)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ph.awaitParked(t, "the forged report")

	read := make(chan []string, 1)
	go func() {
		rec, _ := h.ProgramResume()
		read <- rec.Argv
	}()
	select {
	case argv := <-read:
		if !slices.Equal(argv, []string{"prog"}) {
			t.Fatalf("ProgramResume() argv = %q; want prog", argv)
		}
	case <-time.After(5 * time.Second):
		ph.free()
		t.Fatal("ProgramResume blocked behind the parked logger")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); errors.Is(err, ErrSaveUnfinished) {
		t.Fatalf("Shutdown = %v; the last save must finish", err)
	}
	if set, _ := l.last(); !holdsArgv(set, "alias-r", "prog") {
		t.Fatalf("last save = %+v; want alias-r's record kept", set.Sessions)
	}
}

// TestSessionManager_parkedLoggerDoesNotHoldShutdown: the warning for a
// reader still busy at shutdown goes to a parked logger; Shutdown still
// saves and returns at its deadline.
func TestSessionManager_parkedLoggerDoesNotHoldShutdown(t *testing.T) {
	ph := newParkingHandler("session reader still busy at shutdown")
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(slog.New(ph)), WithSessionSetSave(l.save, nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	_, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report 'clear=1'
exec sleep 60`)
	t.Cleanup(ph.free)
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
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		stopped <- m.Shutdown(ctx)
	}()
	select {
	case err := <-stopped:
		if errors.Is(err, ErrSaveUnfinished) {
			t.Fatalf("Shutdown = %v; the last save must finish", err)
		}
	case <-time.After(8 * time.Second):
		ph.free()
		t.Fatal("Shutdown did not return at its deadline behind the parked logger")
	}
	if set, _ := l.last(); !withoutRecord("alias-r")(set) {
		t.Fatalf("last save = %+v; want the busy tab without its record", set.Sessions)
	}
}
