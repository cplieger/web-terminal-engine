//go:build linux

package terminal

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// changeSignal returns a WithProgramResumeChange option and the channel each
// call lands on.
func changeSignal() (Option, chan struct{}) {
	calls := make(chan struct{}, 64)
	return WithProgramResumeChange(func() { calls <- struct{}{} }), calls
}

func drain(calls chan struct{}) {
	for {
		select {
		case <-calls:
		default:
			return
		}
	}
}

// awaitChange waits for the next call and returns the record chosen then.
func awaitChange(t *testing.T, h *Handler, calls chan struct{}, what string) (ProgramResume, bool) {
	t.Helper()
	select {
	case <-calls:
	case <-time.After(waitPatience):
		t.Fatalf("no change call %s within %v", what, waitPatience)
	}
	return h.ProgramResume()
}

// TestProgramResume_changeCallback: the host hears of every change to the
// chosen record without polling, including a record its grace ends.
func TestProgramResume_changeCallback(t *testing.T) {
	setResumeGrace(t, 200*time.Millisecond)

	t.Run("applied reports", func(t *testing.T) {
		opt, calls := changeSignal()
		h, _ := startResumeSession(t, `exec sleep 60`, opt)
		pid := headPID(h)
		h.handlePTYData(resumeReport(h.resume.token, pid, time.Now().Unix(), resumeArgv("a")))
		if rec, ok := awaitChange(t, h, calls, "after a command"); !ok || rec.Argv[0] != "a" {
			t.Fatalf("record at the call = %+v, %v; want argv a", rec, ok)
		}
		h.handlePTYData(resumeReport(h.resume.token, pid, time.Now().Unix(), resumeArgv("b")))
		if rec, ok := awaitChange(t, h, calls, "after a second command"); !ok || rec.Argv[0] != "b" {
			t.Fatalf("record at the call = %+v, %v; want argv b", rec, ok)
		}
		h.handlePTYData(resumeReport(h.resume.token, pid, time.Now().Unix(), "clear=1"))
		if rec, ok := awaitChange(t, h, calls, "after a clear"); ok {
			t.Fatalf("record at the call = %+v; want none after the clear", rec)
		}
	})

	t.Run("reports that change no record make no call", func(t *testing.T) {
		opt, calls := changeSignal()
		h, _ := startResumeSession(t, `exec sleep 60`, opt)
		tok, pid := h.resume.token, headPID(h)
		for name, report := range map[string][]byte{
			"a report under another token":      resumeReport("other", pid, time.Now().Unix(), resumeArgv("a")),
			"a clear with no record to end":     resumeReport(tok, pid, time.Now().Unix(), "clear=1"),
			"a rejection with no record to end": resumeReport(tok, pid, time.Now().Unix(), resumeArgv("./a")),
		} {
			h.handlePTYData(report)
			select {
			case <-calls:
				t.Errorf("%s made a change call", name)
			default:
			}
		}
		h.handlePTYData(resumeReport(tok, pid, time.Now().Unix(), resumeArgv("a")))
		if rec, ok := awaitChange(t, h, calls, "after a command"); !ok || rec.Argv[0] != "a" {
			t.Fatalf("record at the call = %+v, %v; want argv a", rec, ok)
		}
	})

	t.Run("the first process's exit ends the record", func(t *testing.T) {
		opt, calls := changeSignal()
		h, _ := startResumeSession(t, `sleep 0.5; exit 3`, opt)
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv("prog")))
		if _, ok := h.ProgramResume(); !ok {
			t.Fatal("the first process's report was not accepted")
		}
		drain(calls)
		if rec, ok := awaitChange(t, h, calls, "after the first process's grace"); ok {
			t.Fatalf("record at the call = %+v; want none once the grace passed", rec)
		}
	})
}

// TestProgramResume_changeCallbackHoldsTheReader: fn runs on the reader with
// no engine lock held, and the reader reads nothing more until it returns, so
// a host that saves from fn has the change saved before the next output.
func TestProgramResume_changeCallbackHoldsTheReader(t *testing.T) {
	var h atomic.Pointer[Handler]
	seen, release := make(chan ProgramResume, 1), make(chan struct{})
	var once sync.Once
	opt := WithProgramResumeChange(func() {
		once.Do(func() {
			rec, _ := h.Load().ProgramResume()
			seen <- rec
			<-release
		})
	})
	script := `while [ ! -e go ]; do sleep 0.05; done
body=$(printf 'pid=%s:time=%s:%s' "$$" "$(date +%s)" "argv=$(printf prog | base64)")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\007' "$body" "$mac"
sleep 0.3
printf 'NEXT-OUTPUT'
exec sleep 60`
	started, dir := startResumeSession(t, script, opt)
	h.Store(started)
	t.Cleanup(func() { close(release) })
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-seen:
		if len(rec.Argv) != 1 || rec.Argv[0] != "prog" {
			t.Fatalf("record read inside fn = %+v, want argv prog", rec)
		}
	case <-time.After(waitPatience):
		t.Fatalf("fn never ran within %v", waitPatience)
	}
	time.Sleep(time.Second) // the output was written 0.3 s after the report
	if screenContains(started, "NEXT-OUTPUT") {
		t.Fatal("the reader read the next output while fn was still running")
	}
	release <- struct{}{}
	awaitMainScreenText(t, started, "NEXT-OUTPUT")
}
