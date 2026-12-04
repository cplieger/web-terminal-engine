//go:build linux

package terminal

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// parkingHandler blocks every record whose message contains match until
// release closes, as a synchronous handler on a stalled sink would.
type parkingHandler struct {
	parked  chan struct{}
	release chan struct{}
	once    *sync.Once
	match   string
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

// TestProgramResume_parkedLoggerDoesNotHoldShutdown parks the debug line of a
// refused report and checks that the record stays readable and Shutdown
// returns at its deadline.
func TestProgramResume_parkedLoggerDoesNotHoldShutdown(t *testing.T) {
	ph := parkingHandler{
		parked: make(chan struct{}), release: make(chan struct{}),
		once: new(sync.Once), match: "program resume report not accepted",
	}
	h, _ := startResumeSession(t, "exec sleep 60", WithLogger(slog.New(ph)))
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(ph.release) }) }
	t.Cleanup(release)

	report := resumeReport(h.resume.token+"x", headPID(h), time.Now().Unix(), resumeArgv("prog"))
	go h.handlePTYData(report)
	select {
	case <-ph.parked:
	case <-time.After(waitPatience):
		t.Fatal("the refused report was never logged")
	}

	read := make(chan struct{})
	go func() {
		h.ProgramResume()
		close(read)
	}()
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		stopped <- h.Shutdown(ctx)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("ProgramResume blocked behind the parked logger")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("Shutdown did not return at its deadline behind the parked logger")
	}
}
