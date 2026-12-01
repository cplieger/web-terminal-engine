//go:build linux

package terminal

import (
	"os"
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
		tok, pid, outside := h.resume.token, headPID(h), os.Getpid()
		for name, report := range map[string][]byte{
			"a report under another token":       resumeReport("other", pid, time.Now().Unix(), resumeArgv("a")),
			"a clear with no record to end":      resumeReport(tok, pid, time.Now().Unix(), "clear=1"),
			"a command from outside the session": resumeReport(tok, outside, time.Now().Unix(), resumeArgv("a")),
			"a clear from outside the session":   resumeReport(tok, outside, time.Now().Unix(), "clear=1"),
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

	t.Run("an owner's exit ends its record", func(t *testing.T) {
		opt, calls := changeSignal()
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`, opt)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("prog")))
		drain(calls)
		killPID(t, kid)
		if rec, ok := awaitChange(t, h, calls, "after the owner's grace"); ok {
			t.Fatalf("record at the call = %+v; want none once the grace passed", rec)
		}
	})

	t.Run("the first process's exit ends every record", func(t *testing.T) {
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
