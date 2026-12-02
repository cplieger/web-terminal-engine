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
	"sync/atomic"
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
	t.Run("any pid's command replaces it", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, 1, now, resumeArgv("other")))
		assertResume(t, h, ProgramResume{Argv: []string{"other"}, PID: 1})
	})
	t.Run("a replacement", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, pid, now, resumeArgv("prog", "2")))
		want = ProgramResume{Argv: []string{"prog", "2"}, PID: pid}
		assertResume(t, h, want)
	})
	t.Run("any pid's rejection removes it", func(t *testing.T) {
		h.handlePTYData(resumeReport(tok, 1, now, resumeArgv("prog")+":"+resumeCwd("relative")))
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

func TestProgramResume_restoredRecord(t *testing.T) {
	saved := ProgramResume{Argv: []string{"prog", "--resume", "s1"}, Cwd: "/srv"}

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
	t.Run("replaced by any pid's command", func(t *testing.T) {
		h, _ := startResumeSession(t, "exec sleep 60", WithRestoredProgram(saved))
		h.handlePTYData(resumeReport(h.resume.token, 999999, time.Now().Unix(), resumeArgv("other")))
		assertResume(t, h, ProgramResume{Argv: []string{"other"}, PID: 999999})
	})
	t.Run("ended by any pid's rejection", func(t *testing.T) {
		h, _ := startResumeSession(t, "exec sleep 60", WithRestoredProgram(saved))
		h.handlePTYData(resumeReport(h.resume.token, 999999, time.Now().Unix(), resumeArgv("./x")))
		assertNoResume(t, h)
	})
	t.Run("ended by any pid's clear", func(t *testing.T) {
		h, _ := startResumeSession(t, "exec sleep 60", WithRestoredProgram(saved))
		h.handlePTYData(resumeReport(h.resume.token, 999999, time.Now().Unix(), "clear=1"))
		assertNoResume(t, h)
	})
	t.Run("kept through reports with no usable owner", func(t *testing.T) {
		h, _ := startResumeSession(t, "exec sleep 60", WithRestoredProgram(saved))
		want := saved
		want.PID = headPID(h)
		tok, now := h.resume.token, time.Now().Unix()
		cases := []struct{ name, body string }{
			{"another token", resumeBody("another-token-of-26-chars0", want.PID, now, "clear=1")},
			{"no pid", signResumeBody(tok, fmt.Sprintf("time=%d:clear=1", now))},
			{"pid past int32", signResumeBody(tok, fmt.Sprintf("pid=2147483648:time=%d:clear=1", now))},
			{"repeated pid", signResumeBody(tok, fmt.Sprintf("pid=%d:pid=%d:time=%d:clear=1", want.PID, want.PID, now))},
			{"malformed pid after the valid one", signResumeBody(tok, fmt.Sprintf("pid=%d:pid=bad!:time=%d:clear=1", want.PID, now))},
			{"malformed pid before the valid one", signResumeBody(tok, fmt.Sprintf("pid=bad!:pid=%d:time=%d:clear=1", want.PID, now))},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h.handlePTYData([]byte("\x1b]7577;" + c.body + "\x1b\\"))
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

// TestProgramResume_lastReportOfAnExitingProgram: a first process that
// reports and exits keeps its record for the grace from the exit, though the
// reader takes the report after the exit was seen.
func TestProgramResume_lastReportOfAnExitingProgram(t *testing.T) {
	setResumeGrace(t, 3*time.Second)
	script := `args=$(printf prog | base64)
body=$(printf 'pid=%s:time=%s:argv=%s' "$$" "$(date +%s)" "$args")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\033\\' "$body" "$mac"`
	h, _ := startResumeSession(t, script)
	awaitExited(t, h)
	assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: headPID(h)})
	awaitResume(t, h, "dropped after the grace", func(_ ProgramResume, ok bool) bool { return !ok })
}

// TestProgramResume_readInFlightAtClose: a clear the reader already read
// when Close runs still applies, so the close cannot keep the cleared record.
func TestProgramResume_readInFlightAtClose(t *testing.T) {
	var armed atomic.Bool
	var h *Handler
	hold := func() {
		if armed.CompareAndSwap(true, false) {
			h.Close()
		}
	}
	testPTYReadHold.Store(&hold)
	t.Cleanup(func() { testPTYReadHold.Store(nil) })
	script := `report() {
body=$(printf 'pid=%s:time=%s:%s' "$$" "$(date +%s)" "$1")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\007' "$body" "$mac"
}
report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report clear=1
exec sleep 60`
	var dir string
	h, dir = startResumeSession(t, script)
	awaitResume(t, h, "stored", func(_ ProgramResume, ok bool) bool { return ok })
	armed.Store(true)
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	awaitResume(t, h, "cleared by the read in flight at the close", func(_ ProgramResume, ok bool) bool { return !ok })
	if armed.Load() {
		t.Fatal("the clear was never read")
	}
}

// TestProgramResume_closeKeepsTheRecord: a session the server closes keeps
// its record whatever exits after; one whose first process exited on its own
// more than the grace before the close does not.
func TestProgramResume_closeKeepsTheRecord(t *testing.T) {
	t.Run("closed while the first process runs", func(t *testing.T) {
		setResumeGrace(t, 50*time.Millisecond)
		h, _ := startResumeSession(t, "exec sleep 60")
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv("prog")))
		if err := h.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		time.Sleep(100 * time.Millisecond) // past the shortened grace
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: headPID(h)})
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), "clear=1"))
		assertResume(t, h, ProgramResume{Argv: []string{"prog"}, PID: headPID(h)})
	})
	t.Run("first process exited past the grace before the close", func(t *testing.T) {
		setResumeGrace(t, 50*time.Millisecond)
		h, dir := startResumeSession(t, `while [ ! -e stop ]; do sleep 0.05; done`)
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv("prog")))
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitExited(t, h)
		time.Sleep(100 * time.Millisecond) // past the shortened grace
		if err := h.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		assertNoResume(t, h)
	})
}
