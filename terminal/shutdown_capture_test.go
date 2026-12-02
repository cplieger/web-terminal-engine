//go:build linux

package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestShutdownCapture_readInFlight: a report the reader already read when
// the shutdown starts, but has not yet applied, is in the returned set.
func TestShutdownCapture_readInFlight(t *testing.T) {
	cases := []struct {
		name   string
		second string
		want   *ProgramResume
	}{
		{"a clear", "clear=1", nil},
		{"a replacement", resumeArgv("next"), &ProgramResume{Argv: []string{"next"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := `report() {
body=$(printf 'pid=%s:time=%s:%s' "$$" "$(date +%s)" "$1")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\007' "$body" "$mac"
}
report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report '` + tc.second + `'
exec sleep 60`
			m := NewSessionManager(catFactory)
			t.Cleanup(func() { shutdownManager(t, m) })
			info, err := m.CreateWith(CreateSpec{Alias: "alias-r", Build: func(id SessionID) *Handler {
				h := NewHandler([]string{"/bin/sh", "-c", script},
					WithLogger(nil), WithWorkDir(dir), WithProgramResume(true), WithContainment(nil, id))
				shutdownOnCleanup(t, h)
				return h
			}})
			if err != nil {
				t.Fatalf("CreateWith: %v", err)
			}
			if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
				t.Fatalf("CreateWith: %v", err)
			}
			h := handlerOf(t, m, info.ID)
			awaitResume(t, h, "stored", func(_ ProgramResume, ok bool) bool { return ok })

			type result struct {
				set SessionSet
				err error
			}
			done := make(chan result, 1)
			var armed atomic.Bool
			hold := func() {
				if !armed.CompareAndSwap(true, false) {
					return
				}
				go func() {
					set, err := m.ShutdownCapture(t.Context(), nil)
					done <- result{set, err}
				}()
				for deadline := time.Now().Add(waitPatience); h.resume.open() && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
			}
			testPTYReadHold.Store(&hold)
			t.Cleanup(func() { testPTYReadHold.Store(nil) })
			armed.Store(true)
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var got result
			select {
			case got = <-done:
			case <-time.After(2 * waitPatience):
				t.Fatal("ShutdownCapture never ran: the second report was never read")
			}
			if got.err != nil {
				t.Fatalf("ShutdownCapture: %v", got.err)
			}
			want := []SessionSetEntry{{Alias: "alias-r", ProgramResume: tc.want}, {Alias: "alias-plain"}}
			if !slices.EqualFunc(got.set.Sessions, want, sameSetEntry) {
				t.Fatalf("Sessions = %+v, want %+v", got.set.Sessions, want)
			}
		})
	}
}

// TestShutdownCapture_asCaptured: the returned set is the one
// CaptureSessionSet took just before, and the manager is shut down.
func TestShutdownCapture_asCaptured(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	reportedSession(t, m, "alias-r", "prog", "--session", "s-1")
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	before := m.CaptureSessionSet(nil)
	got, err := m.ShutdownCapture(t.Context(), nil)
	if err != nil {
		t.Fatalf("ShutdownCapture: %v", err)
	}
	if !sameSessionSet(got, before) {
		t.Fatalf("ShutdownCapture = %+v, want %+v", got, before)
	}
	if list := m.List(); len(list) != 0 {
		t.Errorf("List after ShutdownCapture = %d sessions, want 0", len(list))
	}
	if _, err := m.CreateWith(CreateSpec{}); err == nil {
		t.Error("CreateWith after ShutdownCapture succeeded, want ErrManagerClosed")
	}
}
