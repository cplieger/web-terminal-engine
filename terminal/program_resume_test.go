//go:build linux

package terminal

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Program Resume Protocol (OSC 7577 rev 0.5) records:
// https://www.superlogical.com/rex/docs/build/program-resume

// resumeBody builds a signed OSC 7577 body for pid at time t, with pairs
// after pid and time, as a reporting program computes it.
func resumeBody(token string, pid int, t int64, pairs string) string {
	return signResumeBody(token, fmt.Sprintf("pid=%d:time=%d:%s", pid, t, pairs))
}

// signResumeBody appends the mac of signed under token.
func signResumeBody(token, signed string) string {
	sum := sha256.Sum256([]byte(signed + ":" + token))
	return signed + ":mac=" + hex.EncodeToString(sum[:])
}

// resumeReport wraps resumeBody in its escape sequence.
func resumeReport(token string, pid int, t int64, pairs string) []byte {
	return []byte("\x1b]7577;" + resumeBody(token, pid, t, pairs) + "\x1b\\")
}

// resumeArgv encodes a command as an argv value.
func resumeArgv(args ...string) string {
	els := make([]string, len(args))
	for i, a := range args {
		els[i] = base64.StdEncoding.EncodeToString([]byte(a))
	}
	return "argv=" + strings.Join(els, ",")
}

func resumeCwd(dir string) string { return "cwd=" + base64.StdEncoding.EncodeToString([]byte(dir)) }

// startResumeSession starts script under /bin/sh with program resume on, in
// a fresh working directory it returns.
func startResumeSession(t *testing.T, script string, opts ...Option) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	base := []Option{WithLogger(nil), WithWorkDir(dir), WithProgramResume(true)}
	h := NewHandler([]string{"/bin/sh", "-c", script}, append(base, opts...)...)
	shutdownOnCleanup(t, h)
	if err := h.StartEager(); err != nil {
		t.Fatalf("StartEager() = %v, want nil", err)
	}
	return h, dir
}

// awaitPIDs polls file in dir until it lists n pids, one per line.
func awaitPIDs(t *testing.T, dir, file string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		b, _ := os.ReadFile(filepath.Join(dir, file)) // #nosec G304 -- test temp dir
		var pids []int
		for f := range strings.FieldsSeq(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		if len(pids) >= n {
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s listed %d pids within %v, want %d", file, len(pids), waitPatience, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitResume polls h until its record satisfies ok, and fails with the last
// record read.
func awaitResume(t *testing.T, h *Handler, what string, ok func(ProgramResume, bool) bool) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		rec, held := h.ProgramResume()
		if ok(rec, held) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("record never %s within %v; last %+v held=%v", what, waitPatience, rec, held)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func headPID(h *Handler) int { return h.cmd.Process.Pid }

func assertResume(t *testing.T, h *Handler, want ProgramResume) {
	t.Helper()
	got, ok := h.ProgramResume()
	if !ok || !slices.Equal(got.Argv, want.Argv) || got.Cwd != want.Cwd || got.PID != want.PID {
		t.Fatalf("ProgramResume() = %+v, %v; want %+v, true", got, ok, want)
	}
}

func assertNoResume(t *testing.T, h *Handler) {
	t.Helper()
	if got, ok := h.ProgramResume(); ok {
		t.Fatalf("ProgramResume() = %+v, true; want none", got)
	}
}

// TestProgramResume_childReportsWithTheInjectedToken runs the spec's report
// wrapper in the session's first process: it computes the mac from
// $OSC7577_TOKEN with sha256sum, so the record proves the token reached it.
func TestProgramResume_childReportsWithTheInjectedToken(t *testing.T) {
	script := `args=$(printf prog | base64)
body=$(printf 'pid=%s:time=%s:argv=%s' "$$" "$(date +%s)" "$args")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\033\\' "$body" "$mac"
exec sleep 60`
	h, _ := startResumeSession(t, script)
	awaitResume(t, h, "accepted", func(r ProgramResume, ok bool) bool { return ok })
	assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: headPID(h)})
}

func TestProgramResume_records(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	tok, pid, now := h.resume.token, headPID(h), time.Now().Unix()
	h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("/usr/bin/prog", "-s", "a b")+":"+resumeCwd("/srv/w")))
	want := ProgramResume{Argv: []string{"/usr/bin/prog", "-s", "a b"}, Cwd: "/srv/w", PID: pid}
	assertResume(t, h, want)

	t.Run("a copy", func(t *testing.T) {
		got, _ := h.ProgramResume()
		got.Argv[0] = "changed"
		assertResume(t, h, want)
	})
	t.Run("ignored reports change nothing", func(t *testing.T) {
		h.handlePTYData(resumeReport("another-token-of-26-chars0", pid, now, resumeArgv("x")))
		h.handlePTYData(resumeReport(tok, pid, now-61, resumeArgv("x")))
		h.handlePTYData(resumeReport(tok, pid, now-1, resumeArgv("x")))
		h.handlePTYData(resumeReport(tok, pid, now-1, resumeArgv("x")+":"+resumeCwd("rel")))
		h.handlePTYData(resumeReport(tok, pid, now-1, "clear=1"))
		assertResume(t, h, want)
	})
	t.Run("unauthenticated sequences change nothing", func(t *testing.T) {
		h.handlePTYData([]byte("\x1bc\x1b[?1049h\x1b[2J\x1b[?1049l\x1b[3J\x1b]133;A\a\x1b[!p"))
		assertResume(t, h, want)
	})
	t.Run("another owner's rejection changes nothing", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, os.Getpid(), now, resumeArgv("x")))
		h.handlePTYData(resumeReport(tok, 1, now, resumeArgv("x")))
		assertResume(t, h, want)
	})
	t.Run("a replacement", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog", "2")))
		want = ProgramResume{Argv: []string{"prog", "2"}, PID: pid}
		assertResume(t, h, want)
	})
	t.Run("a rejection removes the owner's record", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog")+":"+resumeCwd("relative")))
		assertNoResume(t, h)
	})
	t.Run("a clear removes it", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog")))
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: pid})
		h.handlePTYData(resumeReport(tok, pid, now, "clear=1"))
		assertNoResume(t, h)
	})
}

// TestProgramResume_everyReportOfAReadApplies: an owner's clear behind a
// burst of other reports in one PTY read still withdraws its record.
func TestProgramResume_everyReportOfAReadApplies(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	tok, pid, now := h.resume.token, headPID(h), time.Now().Unix()
	h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog")))
	var read []byte
	for range 20 {
		read = append(read, resumeReport("another-token-of-26-chars0", pid, now, resumeArgv("x"))...)
	}
	read = append(read, resumeReport(tok, pid, now, "clear=1")...)
	if len(read) > ptyReadBuf {
		t.Fatalf("the burst is %d bytes, more than one %d-byte read", len(read), ptyReadBuf)
	}
	h.handlePTYData(read)
	assertNoResume(t, h)
	if ptyReadBuf > 4096 {
		t.Errorf("ptyReadBuf = %d, past the 4096-byte Write the screen queues whole", ptyReadBuf)
	}
}

func TestProgramResume_ownerOutsideTheSessionIsRejected(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	now := time.Now().Unix()
	for _, pid := range []int{1, os.Getpid(), 2147483647} {
		h.handlePTYData(resumeReport(h.resume.token, pid, now, resumeArgv("prog")))
		assertNoResume(t, h)
	}
}

// TestProgramResume_ancestorIsPreferred: the spec's record choice for a
// terminal aware of process hierarchies.
func TestProgramResume_ancestorIsPreferred(t *testing.T) {
	h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; sleep 60 & echo $! >> kids; wait`)
	kids := awaitPIDs(t, dir, "kids", 2)
	tok, head, now := h.resume.token, headPID(h), time.Now().Unix()

	h.handlePTYData(resumeReport(tok, kids[0], now, resumeArgv("first")))
	assertResume(t, h, ProgramResume{Argv: []string{"first"}, PID: kids[0]})
	h.handlePTYData(resumeReport(tok, kids[1], now, resumeArgv("second")))
	assertResume(t, h, ProgramResume{Argv: []string{"second"}, PID: kids[1]})

	h.handlePTYData(resumeReport(tok, head, now, resumeArgv("parent")))
	assertResume(t, h, ProgramResume{Argv: []string{"parent"}, PID: head})
	h.handlePTYData(resumeReport(tok, kids[0], now, resumeArgv("first", "again")))
	assertResume(t, h, ProgramResume{Argv: []string{"parent"}, PID: head})

	h.handlePTYData(resumeReport(tok, head, now, "clear=1"))
	assertResume(t, h, ProgramResume{Argv: []string{"first", "again"}, PID: kids[0]})
}

func TestProgramResume_ownerCap(t *testing.T) {
	h, dir := startResumeSession(t, fmt.Sprintf(`for i in $(seq %d); do sleep 60 & echo $! >> kids; done; wait`, resumeMaxOwners+1))
	kids := awaitPIDs(t, dir, "kids", resumeMaxOwners+1)
	tok, now := h.resume.token, time.Now().Unix()
	for _, pid := range kids[:resumeMaxOwners] {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("kid")))
	}
	h.handlePTYData(resumeReport(tok, kids[resumeMaxOwners], now, resumeArgv("one", "more")))
	assertResume(t, h, ProgramResume{Argv: []string{"kid"}, PID: kids[resumeMaxOwners-1]})
	if n := len(h.resume.owners); n != resumeMaxOwners {
		t.Errorf("owners = %d, want %d: the extra report evicted or joined", n, resumeMaxOwners)
	}
}

// TestProgramResume_expiredOwnersFreeTheCap: owners gone past the grace stop
// counting against the owner cap, though no owner is left running to wake
// the exit poll.
func TestProgramResume_expiredOwnersFreeTheCap(t *testing.T) {
	h, dir := startResumeSession(t, fmt.Sprintf(`for i in $(seq %d); do sleep 60 & echo $! >> kids; done; wait`, resumeMaxOwners+1))
	kids := awaitPIDs(t, dir, "kids", resumeMaxOwners+1)
	tok, now := h.resume.token, time.Now().Unix()
	for _, pid := range kids[:resumeMaxOwners] {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("kid")))
		killPID(t, pid)
	}
	awaitResume(t, h, "dropped after every owner exited", func(_ ProgramResume, ok bool) bool { return !ok })
	next := kids[resumeMaxOwners]
	h.handlePTYData(resumeReport(tok, next, time.Now().Unix(), resumeArgv("next")))
	assertResume(t, h, ProgramResume{Argv: []string{"next"}, PID: next})
}

// TestProgramResume_reportingPIDCap: the per-pid times the ordering rule keeps
// are bounded, and a time older than the window frees its slot.
func TestProgramResume_reportingPIDCap(t *testing.T) {
	h, _ := startResumeSession(t, "exec sleep 60")
	tok, head := h.resume.token, headPID(h)
	at := time.Now()
	var fill []string
	for i := range resumeMaxPIDs {
		fill = append(fill, resumeBody(tok, 1_000_000+i, at.Unix(), "clear=1"))
	}
	h.resume.apply(fill, at)
	h.resume.apply([]string{resumeBody(tok, head, at.Unix(), resumeArgv("prog"))}, at)
	assertNoResume(t, h)

	later := at.Add(61 * time.Second)
	h.resume.apply([]string{resumeBody(tok, head, later.Unix(), resumeArgv("prog"))}, later)
	assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: head})

	t.Run("a pruned owner's clear at the cap removes its record", func(t *testing.T) {
		last := later.Add(61 * time.Second)
		fill = fill[:0]
		for i := range resumeMaxPIDs {
			fill = append(fill, resumeBody(tok, 2_000_000+i, last.Unix(), "clear=1"))
		}
		h.resume.apply(fill, last)
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: head})
		h.resume.apply([]string{resumeBody(tok, head, last.Unix(), "clear=1")}, last)
		assertNoResume(t, h)
	})
}

func TestProgramResume_optionOff(t *testing.T) {
	h := NewHandler([]string{"/bin/sh", "-c", "exec sleep 60"}, WithLogger(nil), WithWorkDir("/"))
	shutdownOnCleanup(t, h)
	if err := h.StartEager(); err != nil {
		t.Fatalf("StartEager() = %v, want nil", err)
	}
	for _, token := range []string{"", "x"} {
		h.handlePTYData(resumeReport(token, headPID(h), time.Now().Unix(), resumeArgv("prog")))
	}
	assertNoResume(t, h)
	if slices.ContainsFunc(h.childEnv(nil), func(kv string) bool { return strings.HasPrefix(kv, programResumeTokenEnv+"=") }) {
		t.Error("the child environment carries a token with program resume off")
	}
}

// TestProgramResume_tokenEnvironment: the first process gets the session's own
// token, never one from the server's environment or from WithEnv. Serial: it
// sets the process environment.
func TestProgramResume_tokenEnvironment(t *testing.T) {
	t.Setenv(programResumeTokenEnv, "outer-token-from-the-server-env")
	consumer := WithEnv([]string{programResumeTokenEnv + "=consumer-token-from-with-env", "KEEP=1"})
	tokenRE := regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("option %v", on), func(t *testing.T) {
			h := NewHandler([]string{"/bin/true"}, WithProgramResume(on), consumer)
			var tokens []string
			for _, kv := range h.childEnv(nil) {
				if v, ok := strings.CutPrefix(kv, programResumeTokenEnv+"="); ok {
					tokens = append(tokens, v)
				}
			}
			if !slices.Contains(h.childEnv(nil), "KEEP=1") {
				t.Error("WithEnv's other keys were dropped")
			}
			if !on {
				if len(tokens) != 0 {
					t.Errorf("tokens = %q with the option off, want none", tokens)
				}
				return
			}
			if len(tokens) != 1 || tokens[0] != h.resume.token || !tokenRE.MatchString(tokens[0]) {
				t.Errorf("tokens = %d, want only the session's own, of 22-64 [A-Za-z0-9_-]", len(tokens))
			}
		})
	}
	t.Run("spawned", func(t *testing.T) {
		h, dir := startResumeSession(t, `printf '%s' "$OSC7577_TOKEN" > token; exec sleep 60`, consumer)
		deadline := time.Now().Add(waitPatience)
		for {
			b, _ := os.ReadFile(filepath.Join(dir, "token")) // #nosec G304 -- test temp dir
			if len(b) > 0 {
				if string(b) != h.resume.token {
					t.Error("the first process holds a token other than the session's")
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the first process never wrote its token")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	t.Run("one per session", func(t *testing.T) {
		a, b := NewHandler([]string{"/bin/true"}, WithProgramResume(true)), NewHandler([]string{"/bin/true"}, WithProgramResume(true))
		if a.resume.token == b.resume.token {
			t.Error("two sessions share a token")
		}
	})
}

// TestProgramResume_tokenNeverLogged captures the session's debug log through
// accepted, ignored and rejected reports and the process lifecycle.
func TestProgramResume_tokenNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h, _ := startResumeSession(t, "exec sleep 60", WithLogger(logger))
	tok, pid, now := h.resume.token, headPID(h), time.Now().Unix()
	h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog")))
	h.handlePTYData(resumeReport(tok+"x", pid, now, resumeArgv("prog")))
	h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("./prog")))
	h.handlePTYData([]byte("\x1b]7577;pid=1:time=1:mac=" + tok + "\x1b\\"))
	if err := h.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, tok) {
		t.Fatal("the token reached the log")
	}
	if !strings.Contains(out, "program resume report not accepted") {
		t.Errorf("no debug line for the refused reports; log:\n%s", out)
	}
}

// setResumeGrace sets the exit grace for one test; tests calling it stay
// serial.
func setResumeGrace(t *testing.T, d time.Duration) {
	t.Helper()
	old := programResumeGrace
	programResumeGrace = d
	t.Cleanup(func() { programResumeGrace = old })
}

func killPID(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill %d: %v", pid, err)
	}
}

// awaitExitStamped polls until the owner of pid's record was seen gone.
func awaitExitStamped(t *testing.T, h *Handler, pid int) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		h.resume.mu.Lock()
		o, ok := h.resume.owners[pid]
		stamped := ok && !o.exitedAt.IsZero()
		h.resume.mu.Unlock()
		if stamped {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the exit of %d was never seen within %v", pid, waitPatience)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestProgramResume_ownerExit: a record whose owner exits on its own lasts
// the grace and then goes, the spec's pid lifetime rule.
func TestProgramResume_ownerExit(t *testing.T) {
	h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
	kid := awaitPIDs(t, dir, "kids", 1)[0]
	h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("prog")))
	killPID(t, kid)
	assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: kid})
	awaitResume(t, h, "dropped after its owner exited", func(_ ProgramResume, ok bool) bool { return !ok })
}

// TestProgramResume_closeFreezesTheRecords: an owner that exits as the session
// is closed keeps its record; one that exited more than the grace before the
// close does not.
func TestProgramResume_closeFreezesTheRecords(t *testing.T) {
	t.Run("exit inside the grace", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("prog")))
		killPID(t, kid)
		if err := h.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: kid})
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), "clear=1"))
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: kid})
	})
	t.Run("exit before the grace", func(t *testing.T) {
		setResumeGrace(t, 50*time.Millisecond)
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("prog")))
		killPID(t, kid)
		awaitExitStamped(t, h, kid)
		time.Sleep(100 * time.Millisecond) // past the shortened grace
		if err := h.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		assertNoResume(t, h)
	})
}

func TestProgramResume_firstProcessExitEndsEveryRecord(t *testing.T) {
	h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; while [ ! -e stop ]; do sleep 0.05; done`)
	kid := awaitPIDs(t, dir, "kids", 1)[0]
	now := time.Now().Unix()
	h.handlePTYData(resumeReport(h.resume.token, kid, now, resumeArgv("kid")))
	h.handlePTYData(resumeReport(h.resume.token, headPID(h), now, resumeArgv("head")))
	assertResume(t, h, ProgramResume{Argv: []string{"head"}, PID: headPID(h)})
	if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	awaitResume(t, h, "dropped after the first process exited", func(_ ProgramResume, ok bool) bool { return !ok })
}

// awaitNotRunning polls until pid reads as gone or a zombie.
func awaitNotRunning(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		if _, _, st := readProcIdentity(pid); st != procRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still running after %v", pid, waitPatience)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func awaitExited(t *testing.T, h *Handler) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for !h.Exited() {
		if time.Now().After(deadline) {
			t.Fatalf("the first process did not exit within %v", waitPatience)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// exitStamp returns when the owner of pid's record was seen gone.
func exitStamp(h *Handler, pid int) time.Time {
	h.resume.mu.Lock()
	defer h.resume.mu.Unlock()
	if o, ok := h.resume.owners[pid]; ok {
		return o.exitedAt
	}
	return time.Time{}
}

// TestProgramResume_reportReadAfterItsOwnerExited: the spec counts an owner
// that exited shortly before as running, so the last report of a program
// that reports and exits applies, and lasts the grace from the exit.
func TestProgramResume_reportReadAfterItsOwnerExited(t *testing.T) {
	setResumeGrace(t, 3*time.Second)
	t.Run("from a descendant", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		tok := h.resume.token
		h.handlePTYData(resumeReport(tok, kid, time.Now().Unix(), resumeArgv("a")))
		killPID(t, kid)
		awaitExitStamped(t, h, kid)
		stamp := exitStamp(h, kid)
		h.resume.apply([]string{resumeBody(tok, kid, time.Now().Unix(), resumeArgv("b"))}, time.Now())
		assertResume(t, h, ProgramResume{Argv: []string{"b"}, PID: kid})
		if got := exitStamp(h, kid); !got.Equal(stamp) {
			t.Errorf("the replacement's exit stamp = %v, want the owner's %v", got, stamp)
		}
		awaitResume(t, h, "dropped after the grace", func(_ ProgramResume, ok bool) bool { return !ok })
	})
	t.Run("a record past its grace is not renewed", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		tok := h.resume.token
		h.handlePTYData(resumeReport(tok, kid, time.Now().Unix(), resumeArgv("a")))
		killPID(t, kid)
		awaitExitStamped(t, h, kid)
		late := exitStamp(h, kid).Add(programResumeGrace + time.Second)
		h.resume.apply([]string{resumeBody(tok, kid, late.Unix(), resumeArgv("b"))}, late)
		if _, ok := h.resume.chosen(late); ok {
			t.Error("a report read past its owner's grace renewed the record")
		}
	})
	t.Run("from the first process", func(t *testing.T) {
		h, dir := startResumeSession(t, `while [ ! -e stop ]; do sleep 0.05; done`)
		tok, head := h.resume.token, headPID(h)
		h.handlePTYData(resumeReport(tok, head, time.Now().Unix(), resumeArgv("a")))
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitExited(t, h)
		stamp := exitStamp(h, head)
		h.resume.apply([]string{resumeBody(tok, head, time.Now().Unix(), resumeArgv("b"))}, time.Now())
		assertResume(t, h, ProgramResume{Argv: []string{"b"}, PID: head})
		if got := exitStamp(h, head); stamp.IsZero() || !got.Equal(stamp) {
			t.Errorf("the replacement's exit stamp = %v, want the first process's %v", got, stamp)
		}
		awaitResume(t, h, "dropped after the grace", func(_ ProgramResume, ok bool) bool { return !ok })
	})
	t.Run("from a first process that held no record", func(t *testing.T) {
		h, dir := startResumeSession(t, `while [ ! -e stop ]; do sleep 0.05; done`)
		tok, head := h.resume.token, headPID(h)
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitExited(t, h)
		h.resume.mu.Lock()
		exited := h.resume.headGoneAt
		h.resume.mu.Unlock()
		late := exited.Add(programResumeGrace / 2)
		h.resume.apply([]string{resumeBody(tok, head, late.Unix(), resumeArgv("b"))}, late)
		if _, ok := h.resume.chosen(late); !ok {
			t.Fatal("the first process's report read after its exit was not kept")
		}
		if _, ok := h.resume.chosen(exited.Add(programResumeGrace + time.Millisecond)); ok {
			t.Error("the record outlived the grace counted from the first process's exit")
		}
	})
	t.Run("a clear from the exited first process ends the restored record", func(t *testing.T) {
		saved := ProgramResume{Argv: []string{"prog"}}
		h, dir := startResumeSession(t, `while [ ! -e stop ]; do sleep 0.05; done`, WithRestoredProgram(saved))
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitExited(t, h)
		assertResume(t, h, ProgramResume{Argv: saved.Argv, PID: headPID(h)})
		h.resume.apply([]string{resumeBody(h.resume.token, headPID(h), time.Now().Unix(), "clear=1")}, time.Now())
		assertNoResume(t, h)
	})
	t.Run("a pid holding no record is still rejected", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; exec sleep 61`)
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		tok, head, now := h.resume.token, headPID(h), time.Now().Unix()
		h.handlePTYData(resumeReport(tok, head, now, resumeArgv("head")))
		killPID(t, kid)
		awaitNotRunning(t, kid)
		h.resume.apply([]string{resumeBody(tok, kid, now, resumeArgv("kid"))}, time.Now())
		assertResume(t, h, ProgramResume{Argv: []string{"head"}, PID: head})
		h.resume.mu.Lock()
		n := len(h.resume.owners)
		h.resume.mu.Unlock()
		if n != 1 {
			t.Errorf("owners = %d, want only the first process's", n)
		}
	})
}

func TestProcAliveTellsARecycledPID(t *testing.T) {
	line := func(state string, start int) []byte {
		fields := make([]string, 50)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0], fields[1], fields[19] = state, "41", strconv.Itoa(start)
		return []byte("42 (a) (b) c) " + strings.Join(fields, " "))
	}
	cases := []struct {
		name string
		stat []byte
		want procIdentity
		st   procState
		ppid int
	}{
		{"running", line("S", 900), procIdentity{pid: 42, start: 900}, procRunning, 41},
		{"recycled", line("R", 901), procIdentity{pid: 42, start: 901}, procRunning, 41},
		{"zombie", line("Z", 900), procIdentity{pid: 42, start: 900}, procZombie, 41},
		{"dead", line("X", 900), procIdentity{}, procGone, 0},
		{"truncated", []byte("42 (a) S 41"), procIdentity{}, procUnknown, 0},
		{"no comm end", []byte("42 (a S 41"), procIdentity{}, procUnknown, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, ppid, st := parseProcIdentity(42, c.stat)
			if id != c.want || st != c.st || ppid != c.ppid {
				t.Errorf("parseProcIdentity = %+v, %d, %v; want %+v, %d, %v", id, ppid, st, c.want, c.ppid, c.st)
			}
		})
	}
	self, _, st := readProcIdentity(os.Getpid())
	if st != procRunning || procLiveness(self) != procRunning {
		t.Fatal("the test process does not read as alive")
	}
	if procLiveness(procIdentity{pid: self.pid, start: self.start + 1}) != procGone {
		t.Error("a pid with another start time reads as the same process")
	}
}

func TestProgramResume_restoredRecord(t *testing.T) {
	saved := ProgramResume{Argv: []string{"prog", "--resume", "s1"}, Cwd: "/srv"}
	gate := `while [ ! -e go ]; do sleep 0.05; done; exec sleep 60`

	t.Run("held from creation", func(t *testing.T) {
		h := NewHandler([]string{"/bin/true"}, WithProgramResume(true), WithRestoredProgram(saved))
		assertResume(t, h, saved)
		h.Close()
		assertResume(t, h, saved)
	})
	t.Run("ignored without the option or when invalid", func(t *testing.T) {
		for _, h := range []*Handler{
			NewHandler([]string{"/bin/true"}, WithRestoredProgram(saved)),
			NewHandler([]string{"/bin/true"}, WithProgramResume(true), WithRestoredProgram(ProgramResume{Argv: []string{"./prog"}})),
			NewHandler([]string{"/bin/true"}, WithProgramResume(true), WithRestoredProgram(ProgramResume{Argv: []string{"prog"}, Cwd: "rel"})),
			NewHandler([]string{"/bin/true"}, WithProgramResume(true), WithRestoredProgram(ProgramResume{})),
		} {
			assertNoResume(t, h)
		}
	})
	t.Run("owned by the first process through its exec", func(t *testing.T) {
		setResumeGrace(t, 50*time.Millisecond)
		h, dir := startResumeSession(t, gate, WithRestoredProgram(saved))
		want := saved
		want.PID = headPID(h)
		assertResume(t, h, want)
		if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitCmdline(t, headPID(h), "sleep\x0060")
		time.Sleep(2 * resumeOwnerPoll) // the poll has seen the exec'd process
		assertResume(t, h, want)
		h.handlePTYData(resumeReport("another-token-of-26-chars0", headPID(h), time.Now().Unix(), resumeArgv("x")))
		assertResume(t, h, want)
	})
	t.Run("replaced by a descendant's report", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; wait`, WithRestoredProgram(saved))
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("kid")))
		assertResume(t, h, ProgramResume{Argv: []string{"kid"}, PID: kid})
	})
	t.Run("ended by a descendant's rejection", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; wait`, WithRestoredProgram(saved))
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), resumeArgv("./x")))
		assertNoResume(t, h)
	})
	t.Run("ended by a descendant's clear", func(t *testing.T) {
		h, dir := startResumeSession(t, `sleep 60 & echo $! > kids; wait`, WithRestoredProgram(saved))
		kid := awaitPIDs(t, dir, "kids", 1)[0]
		h.handlePTYData(resumeReport(h.resume.token, kid, time.Now().Unix(), "clear=1"))
		assertNoResume(t, h)
	})
	t.Run("kept through reports from no process of the session", func(t *testing.T) {
		h, _ := startResumeSession(t, "exec sleep 60", WithRestoredProgram(saved))
		want := saved
		want.PID = headPID(h)
		tok, now := h.resume.token, time.Now().Unix()
		cases := []struct{ name, body string }{
			{"foreign clear", resumeBody(tok, 999999, now, "clear=1")},
			{"foreign command", resumeBody(tok, os.Getpid(), now, resumeArgv("x"))},
			{"foreign rejection", resumeBody(tok, 999999, now, resumeArgv("./x"))},
			{"no pid", signResumeBody(tok, fmt.Sprintf("time=%d:clear=1", now))},
			{"pid past int32", signResumeBody(tok, fmt.Sprintf("pid=2147483648:time=%d:clear=1", now))},
			{"repeated pid", signResumeBody(tok, fmt.Sprintf("pid=%d:pid=%d:time=%d:clear=1", want.PID, want.PID, now))},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h.resume.apply([]string{c.body}, time.Now())
				assertResume(t, h, want)
			})
		}
	})
	t.Run("ended by the first process's exit", func(t *testing.T) {
		h, dir := startResumeSession(t, `while [ ! -e go ]; do sleep 0.05; done`, WithRestoredProgram(saved))
		if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitResume(t, h, "dropped after the first process exited", func(_ ProgramResume, ok bool) bool { return !ok })
	})
}

// awaitCmdline polls until pid's command line is want.
func awaitCmdline(t *testing.T, pid int, want string) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline") // #nosec G304 -- procfs path from a numeric pid
		if strings.TrimSuffix(string(b), "\x00") == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d cmdline %q, want %q within %v", pid, b, want, waitPatience)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
