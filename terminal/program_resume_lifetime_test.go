//go:build linux

package terminal

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// newTestRecords returns a record set with no handler, so a test drives
// every step itself and no watcher polls behind it.
func newTestRecords(t *testing.T, restored *ProgramResume) *resumeRecords {
	t.Helper()
	r := newResumeRecords(&handlerConfig{
		programResume:   true,
		restoredProgram: restored,
		logger:          slog.New(slog.DiscardHandler),
	})
	if r == nil {
		t.Fatal("newResumeRecords = nil")
	}
	return r
}

// spawn starts argv as the session's first process and reaps it at cleanup.
func spawn(t *testing.T, argv ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- fixed test commands
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", argv, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// awaitZombie polls until pid has exited and is not yet reaped.
func awaitZombie(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		stat, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- procfs path built from a numeric pid
		if _, after, ok := bytes.CutLast(stat, []byte(")")); ok && bytes.HasPrefix(bytes.TrimSpace(after), []byte("Z")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d never became a zombie within %v", pid, waitPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestProgramResume_reportVerifiedBeforeTheFirstProcessExits: the first
// process exits between a report's /proc check and its store; the record
// still ends with the grace counted from that exit.
func TestProgramResume_reportVerifiedBeforeTheFirstProcessExits(t *testing.T) {
	head := spawn(t, "sleep", "60").Process.Pid
	r := newTestRecords(t, nil)
	r.started(head)
	now := time.Now()
	v := r.verify(resumeBody(r.token, head, now.Unix(), resumeArgv("prog")), now)
	r.headExited(now)
	r.mu.Lock()
	reason, _ := r.applyLocked(&v, now)
	r.mu.Unlock()
	if reason != "" {
		t.Fatalf("applyLocked = %q, want accepted", reason)
	}
	if _, ok := r.chosen(now); !ok {
		t.Fatal("the record is not held inside the grace")
	}
	if rec, ok := r.chosen(now.Add(programResumeGrace + time.Millisecond)); ok {
		t.Errorf("chosen after the grace = %+v, want none", rec)
	}
}

// TestProgramResume_firstProcessAlreadyAZombie: a first process that
// reported and exited before its identity was read still owns the session,
// so its clear ends the restored record.
func TestProgramResume_firstProcessAlreadyAZombie(t *testing.T) {
	head := spawn(t, "true").Process.Pid
	awaitZombie(t, head)
	r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}})
	r.started(head)
	r.mu.Lock()
	got := r.head.pid
	r.mu.Unlock()
	if got != head {
		t.Fatalf("head pid = %d, want the zombie %d", got, head)
	}
	now := time.Now()
	r.headExited(now)
	r.apply([]string{resumeBody(r.token, head, now.Unix(), "clear=1")}, now)
	if rec, ok := r.chosen(now); ok {
		t.Errorf("chosen after the first process's clear = %+v, want none", rec)
	}
}

// failProcStat makes every /proc stat read fail with err until the test ends.
func failProcStat(t *testing.T, err error) {
	t.Helper()
	old := readProcStat
	readProcStat = func(int) ([]byte, error) { return nil, err }
	t.Cleanup(func() { readProcStat = old })
}

// TestProgramResume_unreadableProcIsNotAnExit: a failed /proc read neither
// ends a running owner's record nor validates a new owner.
func TestProgramResume_unreadableProcIsNotAnExit(t *testing.T) {
	t.Run("a running owner keeps its record", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, nil)
		r.started(head)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), resumeArgv("prog"))}, now)
		read := readProcStat
		readProcStat = func(int) ([]byte, error) { return nil, syscall.EMFILE }
		r.check(now)
		readProcStat = read
		later := now.Add(3 * programResumeGrace)
		r.check(later)
		if _, ok := r.chosen(later); !ok {
			t.Error("one failed /proc read ended a running owner's record")
		}
	})
	t.Run("the first process's clear still ends the restored record", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}})
		r.started(head)
		failProcStat(t, syscall.EMFILE)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), "clear=1")}, now)
		if rec, ok := r.chosen(now); ok {
			t.Errorf("chosen = %+v, want the restored record ended", rec)
		}
	})
	t.Run("the first process's rejected report still ends the restored record", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}})
		r.started(head)
		failProcStat(t, syscall.EMFILE)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), resumeArgv("prog")+":"+resumeCwd("relative"))}, now)
		if rec, ok := r.chosen(now); ok {
			t.Errorf("chosen = %+v, want the restored record ended", rec)
		}
	})
	t.Run("the first process's command still ends the restored record", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}})
		r.started(head)
		failProcStat(t, syscall.EMFILE)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), resumeArgv("other"))}, now)
		if rec, ok := r.chosen(now); ok {
			t.Errorf("chosen = %+v, want the restored record ended and the command rejected", rec)
		}
	})
	t.Run("a new owner is not validated", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, nil)
		r.started(head)
		failProcStat(t, syscall.EMFILE)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), resumeArgv("prog"))}, now)
		if rec, ok := r.chosen(now); ok {
			t.Errorf("chosen = %+v, want no record from an unreadable owner", rec)
		}
	})
}

// failProcStatOnce makes the next /proc stat read fail with EMFILE.
func failProcStatOnce(t *testing.T) {
	t.Helper()
	old := readProcStat
	failed := false
	readProcStat = func(pid int) ([]byte, error) {
		if !failed {
			failed = true
			return nil, syscall.EMFILE
		}
		return old(pid)
	}
	t.Cleanup(func() { readProcStat = old })
}

// TestProgramResume_unreadableFirstProcessIsReadAgain: a failed read of the
// first process when it starts leaves it to be read at the next report.
func TestProgramResume_unreadableFirstProcessIsReadAgain(t *testing.T) {
	t.Run("a later command from it is accepted", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, nil)
		failProcStatOnce(t)
		r.started(head)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), resumeArgv("prog"))}, now)
		if _, ok := r.chosen(now); !ok {
			t.Error("the first process's command was not accepted")
		}
	})
	t.Run("a later clear from it ends the restored record", func(t *testing.T) {
		head := spawn(t, "sleep", "60").Process.Pid
		r := newTestRecords(t, &ProgramResume{Argv: []string{"prog"}})
		failProcStatOnce(t)
		r.started(head)
		now := time.Now()
		r.apply([]string{resumeBody(r.token, head, now.Unix(), "clear=1")}, now)
		if rec, ok := r.chosen(now); ok {
			t.Errorf("chosen = %+v, want the restored record ended", rec)
		}
	})
}
