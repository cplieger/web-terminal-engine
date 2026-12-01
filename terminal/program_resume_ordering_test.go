//go:build linux

package terminal

import (
	"sync"
	"testing"
	"time"
)

// TestProgramResume_closeKeepsAReportAlreadyRead: Close lands after the
// reader took a clear from the screen and before the clear applied. The clear
// still applies, and a read of the closed session waits for it.
func TestProgramResume_closeKeepsAReportAlreadyRead(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	tok, head := h.resume.token, headPID(h)
	h.handlePTYData(resumeReport(tok, head, time.Now().Unix(), resumeArgv("prog")))
	assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: head})

	taken, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hold := func() {
		once.Do(func() { close(taken) })
		<-release
	}
	testResumeCommitHold.Store(&hold)
	t.Cleanup(func() {
		testResumeCommitHold.Store(nil)
		select {
		case <-release:
		default:
			close(release)
		}
	})
	read := make(chan struct{})
	go func() {
		defer close(read)
		h.handlePTYData(resumeReport(tok, head, time.Now().Unix(), "clear=1"))
	}()
	<-taken
	testResumeCommitHold.Store(nil)
	h.Close()

	got := make(chan bool, 1)
	go func() {
		_, ok := h.ProgramResume()
		got <- ok
	}()
	select {
	case ok := <-got:
		t.Fatalf("ProgramResume() returned held=%v before the clear read ahead of Close applied", ok)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-read
	if ok := <-got; ok {
		t.Fatal("the clear read before Close was dropped; the record stayed")
	}
	assertNoResume(t, h)
}

// TestProgramResume_clockSetBackAfterAPrune: a pid's last time is dropped
// once it is older than the window, then the clock goes back; the pid's
// earlier report still cannot replace its newer record, and a report at the
// dropped second still applies.
func TestProgramResume_clockSetBackAfterAPrune(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	tok, head := h.resume.token, headPID(h)
	base := time.Now()
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }

	h.resume.apply([]string{resumeBody(tok, head, at(100).Unix(), resumeArgv("new"))}, at(100))
	h.resume.apply([]string{resumeBody(tok, 1_000_000, at(161).Unix(), "clear=1")}, at(161))
	h.resume.mu.Lock()
	_, kept := h.resume.last[head]
	h.resume.mu.Unlock()
	if kept {
		t.Fatal("the head's time was not pruned; the test does not reach the case")
	}

	h.resume.apply([]string{resumeBody(tok, head, at(99).Unix(), resumeArgv("old"))}, at(105))
	assertResume(t, h, ProgramResume{Argv: []string{"new"}, PID: head})

	h.resume.apply([]string{resumeBody(tok, head, at(100).Unix(), resumeArgv("same second"))}, at(105))
	assertResume(t, h, ProgramResume{Argv: []string{"same second"}, PID: head})
}
