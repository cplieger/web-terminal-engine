package terminal

// These tests use real processes, not a fake /proc: the claim is what the
// kernel does with an inherited environment across setsid() and re-parenting.
// A zombie's environ reads empty, so "gone" never depends on ambient reaping.

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// newTestReap builds a reap domain with a captured logger, matching what
// newSessionReap produces without needing a started Handler.
func newTestReap(t *testing.T) (*sessionReap, *recordingHandler) {
	t.Helper()
	rec := &recordingHandler{}
	h := &Handler{cfg: handlerConfig{
		logger:        slog.New(rec),
		containmentID: "reap-test",
	}}
	s := h.newSessionReap()
	if s == nil {
		t.Fatal("newSessionReap returned nil with reaping enabled")
	}
	if s.marker == "" {
		t.Fatal("reap domain has an empty marker")
	}
	return s, rec
}

// requireSetsid skips when util-linux's setsid is unavailable, since the escape
// case cannot be staged without it.
func requireSetsid(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skipf("setsid not available: %v", err)
	}
}

// startMarked spawns a shell carrying the domain's marker and returns the head.
// The caller reaps the head itself, exactly as the engine's monitor does.
//
// The environment comes from production childEnv, never a hand-built copy,
// which drifts: an ambient marker would win and stage an unmarked tree. A bare
// Handler has no WithEnv, so the domain's marker is the key's only assignment.
func startMarked(t *testing.T, s *sessionReap, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = (&Handler{}).childEnv(s)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start marked tree: %v", err)
	}
	t.Cleanup(func() {
		// Debian's dash 0.5.12 forks even a lone `sleep 60`, so a one-pass
		// kill races the shell's fork and orphans the sleep.
		s.killUntilGone(s.kill)
		if left := s.members(); len(left) != 0 {
			t.Errorf("marked tree still alive after cleanup: %v", left)
		}
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

// waitForMembers polls until the domain has at least n members, so no test races
// the shell's own forking.
func waitForMembers(t *testing.T, s *sessionReap, n int) []int {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		members := s.members()
		if len(members) >= n {
			return members
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d marked processes appeared within %v, want at least %d", len(members), waitPatience, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sessionAndGroupOf reads a pid's session and process-group ids, tolerating a
// process that exited mid-scan.
//
// Deliberately not the package's sidOf helper: that one calls t.Fatalf on an
// unreadable stat file, which is correct for a one-shot assertion and wrong
// inside a poll loop, where a member exiting between the scan and the read is
// ordinary rather than a test failure.
func sessionAndGroupOf(pid int) (sid, pgid int, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	s := string(b)
	_, afterComm, found := strings.CutLast(s, ")")
	if !found {
		return 0, 0, false
	}
	f := strings.Fields(afterComm)
	if len(f) < 4 {
		return 0, 0, false
	}
	pgid, err1 := strconv.Atoi(f[2])
	sid, err2 := strconv.Atoi(f[3])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return sid, pgid, true
}

// waitForEscapee waits for two distinct sessions in the marked tree.
// Counting processes can return as soon as a child forks, before it enters
// its own session.
func waitForEscapee(t *testing.T, s *sessionReap) []int {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		members := s.members()
		sessions := map[int]bool{}
		for _, pid := range members {
			if sid, _, ok := sessionAndGroupOf(pid); ok {
				sessions[sid] = true
			}
		}
		if len(sessions) >= 2 {
			return members
		}
		if time.Now().After(deadline) {
			t.Fatalf("the marked tree never spanned more than one session (%d members); the setsid escapee is the case this domain exists for, so the fixture is invalid",
				len(members))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The load-bearing property: the marker crosses setsid(), so the domain spans a
// tree that no process-group kill could reach in one call.
func TestReapMarkerCrossesSetsid(t *testing.T) {
	t.Parallel()
	requireSetsid(t)
	s, _ := newTestReap(t)
	head := startMarked(t, s, "setsid sleep 60 & sleep 60 & wait")

	members := waitForEscapee(t, s)

	if !slices.Contains(members, head.Process.Pid) {
		t.Errorf("the head pid %d is not in its own domain", head.Process.Pid)
	}
	// A group kill would reach one group; the domain has to span more than one.
	groups := map[int]bool{}
	for _, pid := range members {
		if _, pgid, ok := sessionAndGroupOf(pid); ok {
			groups[pgid] = true
		}
	}
	if len(groups) < 2 {
		t.Errorf("the marked tree spans %d process group(s); a kill(-pgid) would have reached all of it, so the domain buys nothing here", len(groups))
	}
}

func TestReapTeardownReclaimsTheWholeTree(t *testing.T) {
	t.Parallel()
	requireSetsid(t)
	s, rec := newTestReap(t)
	head := startMarked(t, s, "setsid sleep 60 & sleep 60 & wait")
	waitForEscapee(t, s)

	// Exactly what exec.CommandContext's default Cancel does: SIGKILL the head
	// and nothing else. Everything still standing afterwards is an escapee.
	if err := head.Process.Kill(); err != nil {
		t.Fatalf("kill head: %v", err)
	}
	_, _ = head.Process.Wait()
	if len(s.members()) == 0 {
		t.Fatal("the tree died with the head, so this test is not exercising the escape case")
	}

	s.teardown()

	if left := s.members(); len(left) != 0 {
		t.Fatalf("teardown left %d marked process(es) alive: %v", len(left), left)
	}
	attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
	if !ok {
		t.Fatal("no reclaim WARN logged for a session that had survivors")
	}
	if got, _ := attrs["survivors"].(int64); got < 1 {
		t.Errorf("survivors = %v, want >= 1", attrs["survivors"])
	}
	if _, present := attrs["resident_bytes"]; !present {
		t.Error("reclaim WARN is missing resident_bytes, the field that says what the session was still holding")
	}
}

// A tree that ended on its own must cost one scan and produce no log line, since
// that is the overwhelmingly common case and a WARN per session would be noise.
func TestReapTeardownIsSilentWhenTheTreeEndedItself(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	head := startMarked(t, s, "true")
	_, _ = head.Process.Wait()

	s.teardown()

	if _, ok := rec.find("terminal: session reap reclaimed escaped processes"); ok {
		t.Fatal("a tree that exited on its own must not produce a reclaim WARN")
	}
}

// The escalation half: a survivor that discards SIGTERM can only be ended by the
// SIGKILL round, and the WARN must say so rather than reporting a clean reclaim.
func TestReapTeardownEscalatesToKillForASIGTERMIgnorer(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	// The IGNORER has to be the survivor, not the head: the head is SIGKILLed
	// below, so a trap on it would prove nothing.
	head := startMarked(t, s, `sh -c 'trap "" TERM; sleep 60' & wait`)
	waitForMembers(t, s, 2)
	if err := head.Process.Kill(); err != nil {
		t.Fatalf("kill head: %v", err)
	}
	_, _ = head.Process.Wait()

	s.teardown()

	if left := s.members(); len(left) != 0 {
		t.Fatalf("a SIGTERM-ignoring tree survived teardown: %v", left)
	}
	attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
	if !ok {
		t.Fatal("no reclaim WARN for an escalated teardown")
	}
	if forced, _ := attrs["kill_forced"].(int64); forced < 1 {
		t.Errorf("kill_forced = %v, want >= 1 for a tree that discards SIGTERM", attrs["kill_forced"])
	}
}

// A survivor that keeps forking outruns any single scan: children born between
// the SIGKILL round's scan and the forker's own kill are in no snapshot. The
// unpaced loop makes that window certain rather than likely; `sleep 1` bounds
// what a failed run leaves behind. Not parallel: the loop holds about a
// thousand processes, which would slow every sibling's /proc scan.
func TestReapTeardownKillsChildrenForkedAfterItsScan(t *testing.T) {
	s, rec := newTestReap(t)
	head := startMarked(t, s, `sh -c 'trap "" TERM; while :; do sleep 1 & done' & wait`)
	waitForMembers(t, s, 3)
	if err := head.Process.Kill(); err != nil {
		t.Fatalf("kill head: %v", err)
	}
	_, _ = head.Process.Wait()

	s.teardown()

	if left := s.members(); len(left) != 0 {
		t.Fatalf("teardown left %d marked process(es) a forking survivor spawned after a scan: %v", len(left), left)
	}
	attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
	if !ok {
		t.Fatal("no reclaim WARN for an escalated teardown")
	}
	if forced, _ := attrs["kill_forced"].(int64); forced < 1 {
		t.Errorf("kill_forced = %v, want >= 1 for a tree that discards SIGTERM", attrs["kill_forced"])
	}
}

// A SIGTERM handler can fork before it exits, so the SIGTERM step's snapshot
// draining says nothing about the domain: the handler's child is in no earlier
// scan. The counts pin that the two members that did exit on SIGTERM are
// reclaimed, and only the newborn is forced. Not parallel: the counts need dash
// to run its trap inside one containGrace window.
func TestReapTeardownKillsWhatASIGTERMHandlerForks(t *testing.T) {
	s, rec := newTestReap(t)
	head := startMarked(t, s, `sh -c 'trap "sleep 60 & exit 0" TERM; sleep 60 & wait' & wait`)
	waitForMembers(t, s, 3)
	if err := head.Process.Kill(); err != nil {
		t.Fatalf("kill head: %v", err)
	}
	_, _ = head.Process.Wait()

	s.teardown()

	if left := s.members(); len(left) != 0 {
		t.Fatalf("teardown returned with the SIGTERM handler's child alive: %v", left)
	}
	attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
	if !ok {
		t.Fatal("no reclaim WARN for an escalated teardown")
	}
	if got, _ := attrs["term_reclaimed"].(int64); got != 2 {
		t.Errorf("term_reclaimed = %v, want 2: the shell and its sleep both ended on SIGTERM", attrs["term_reclaimed"])
	}
	if got, _ := attrs["kill_forced"].(int64); got != 1 {
		t.Errorf("kill_forced = %v, want 1: only the handler's child needed SIGKILL", attrs["kill_forced"])
	}
}

// A survivor that forks during the settle window owes its child SIGTERM: a
// SIGTERM step reusing the first scan would skip it and leave it to SIGKILL.
// The shell catches TERM, then waits once more and exits, so with every member
// termed nothing is forced. Not parallel: the fork must land inside the window,
// 100 ms after the shell starts and before containGrace runs out.
func TestReapTeardownSIGTERMsAChildBornInTheSettleWindow(t *testing.T) {
	s, rec := newTestReap(t)
	head := startMarked(t, s, `sh -c 'trap : TERM; sleep 0.1; sleep 60 & wait; wait' & wait`)
	waitForMembers(t, s, 3)
	if err := head.Process.Kill(); err != nil {
		t.Fatalf("kill head: %v", err)
	}
	_, _ = head.Process.Wait()

	s.teardown()

	if left := s.members(); len(left) != 0 {
		t.Fatalf("teardown left marked process(es): %v", left)
	}
	attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
	if !ok {
		t.Fatal("no reclaim WARN for an escalated teardown")
	}
	if got, _ := attrs["term_reclaimed"].(int64); got != 2 {
		t.Errorf("term_reclaimed = %v, want 2: the shell and the sleep it forked in the window both ended on SIGTERM", attrs["term_reclaimed"])
	}
	if got, _ := attrs["kill_forced"].(int64); got != 0 {
		t.Errorf("kill_forced = %v, want 0: nothing ignored SIGTERM", attrs["kill_forced"])
	}
}

// A failed SIGKILL send must leave the pid owed, or the process stays alive.
func TestReapKillRetriesAFailedSend(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	startMarked(t, s, `exec sleep 60`)
	pid := waitForMembers(t, s, 1)[0]

	attempts := 0
	forced := s.killUntilGone(func(p int) bool {
		attempts++
		if attempts == 1 {
			return false
		}
		return s.kill(p)
	})

	if left := s.members(); len(left) != 0 {
		t.Fatalf("killUntilGone returned with %v alive after one failed send", left)
	}
	if _, ok := forced[pid]; !ok || len(forced) != 1 {
		t.Errorf("forced = %v, want only %d, whose second send succeeded", forced, pid)
	}
	if _, ok := rec.find("terminal: session reap could not end escaped processes"); ok {
		t.Error("logged a failure for a process the retry ended")
	}
}

// A member every send fails on is reported, not silently left running, and
// counts as forced, or term_reclaimed would credit SIGTERM with it.
func TestReapKillLogsWhatItCouldNotEnd(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	startMarked(t, s, `exec sleep 60`)
	pid := waitForMembers(t, s, 1)[0]

	forced := s.killUntilGone(func(int) bool { return false })

	if _, ok := forced[pid]; !ok || len(forced) != 1 {
		t.Errorf("forced = %v, want only %d, which SIGTERM did not end", forced, pid)
	}
	if got := termReclaimed([]int{pid}, forced); got != 0 {
		t.Errorf("termReclaimed = %d, want 0 for a member still alive", got)
	}
	attrs, ok := rec.find("terminal: session reap could not end escaped processes")
	if !ok {
		t.Fatal("no WARN for a member that outlived every round")
	}
	if got, _ := attrs["remaining"].(int64); got != 1 {
		t.Errorf("remaining = %v, want 1", attrs["remaining"])
	}
}

// An accepted SIGKILL is not an exit: a task in an uninterruptible wait takes
// the signal and stays alive. The fake accepts every send and ends nothing,
// which stages that task without a hung mount.
func TestReapKillReportsAMemberThatOutlivesAnAcceptedKill(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	startMarked(t, s, `exec sleep 60`)
	pid := waitForMembers(t, s, 1)[0]

	sends := 0
	forced := s.killUntilGone(func(int) bool {
		sends++
		return true
	})

	if _, ok := forced[pid]; !ok || len(forced) != 1 {
		t.Errorf("forced = %v, want only %d", forced, pid)
	}
	if sends != reapKillRounds {
		t.Errorf("sends = %d, want one in each of %d rounds: a new member can have a killed one's pid", sends, reapKillRounds)
	}
	attrs, ok := rec.find("terminal: session reap could not end escaped processes")
	if !ok {
		t.Fatal("no WARN for a member still alive after its kill was accepted")
	}
	if got, _ := attrs["remaining"].(int64); got != 1 {
		t.Errorf("remaining = %v, want 1", attrs["remaining"])
	}
}

func TestTermReclaimed(t *testing.T) {
	t.Parallel()
	forced := map[int]struct{}{20: {}, 99: {}}
	t.Run("a child born after SIGTERM hides no reclaimed member", func(t *testing.T) {
		if got := termReclaimed([]int{10, 11, 20}, forced); got != 2 {
			t.Errorf("termReclaimed = %d, want 2: 10 and 11 exited, 20 was forced, 99 was never termed", got)
		}
	})
	t.Run("nothing termed", func(t *testing.T) {
		if got := termReclaimed(nil, forced); got != 0 {
			t.Errorf("termReclaimed = %d, want 0", got)
		}
	})
}

// Two sessions must be mutually invisible, or one tab's teardown ends another's
// work. This is why the marker is random per session rather than derived from the
// session id.
func TestReapDomainsDoNotSeeEachOther(t *testing.T) {
	t.Parallel()
	a, _ := newTestReap(t)
	b, _ := newTestReap(t)
	if a.marker == b.marker {
		t.Fatal("two sessions were minted the same marker")
	}
	startMarked(t, a, "sleep 60")
	waitForMembers(t, a, 1)

	if found := b.members(); len(found) != 0 {
		t.Fatalf("domain b matched %d of domain a's processes: %v", len(found), found)
	}
	b.teardown()
	if len(a.members()) == 0 {
		t.Fatal("tearing down an unrelated domain killed this one's tree")
	}
}

// A consumer's WithEnv is appended after the engine's own variables, and os/exec
// keeps the LAST value for a repeated key — so without the strip in the spawn
// path, a consumer setting this key would replace the engine's marker and switch
// reaping off for that session without a word. Driven through the real spawn path
// rather than a hand-built env, because the strip is part of that path.
func TestReapMarkerSurvivesADuplicateKeyFromWithEnv(t *testing.T) {
	t.Parallel()
	h := NewHandler([]string{"/bin/sleep", "60"},
		WithWorkDir("/"),
		WithLogger(nil),
		WithEnv([]string{reapMarkerEnv + "=consumer-supplied"}),
	)
	if err := h.ensureStarted(80, 24); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	defer h.Close()

	if h.reap == nil {
		t.Fatal("no reap domain was minted for a session with reaping on by default")
	}
	if h.reap.marker == "consumer-supplied" {
		t.Fatal("the consumer's value became the domain's marker")
	}
	members := waitForMembers(t, h.reap, 1)
	if !slices.Contains(members, h.cmd.Process.Pid) {
		t.Fatalf("a consumer setting %s displaced the engine's marker: session pid %d is outside its own domain (members=%v)",
			reapMarkerEnv, h.cmd.Process.Pid, members)
	}
}

// A server started inside a session inherits its live marker, which without
// the strip would silently disable reaping. t.Setenv (so no t.Parallel) makes
// the ambient marker a fixture, so the test also fails on a clean runner.
func TestReapMarkerSurvivesAnInheritedMarker(t *testing.T) {
	t.Setenv(reapMarkerEnv, "inherited-from-an-outer-session")

	h := NewHandler([]string{"/bin/sleep", "60"}, WithWorkDir("/"), WithLogger(nil))
	if err := h.ensureStarted(80, 24); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	defer h.Close()

	if h.reap == nil {
		t.Fatal("no reap domain was minted for a session with reaping on by default")
	}
	if h.reap.marker == "inherited-from-an-outer-session" {
		t.Fatal("the inherited value became the domain's marker")
	}
	members := waitForMembers(t, h.reap, 1)
	if !slices.Contains(members, h.cmd.Process.Pid) {
		t.Fatalf("an inherited %s displaced the engine's marker: session pid %d is outside its own domain (members=%v)",
			reapMarkerEnv, h.cmd.Process.Pid, members)
	}
	// The child must carry exactly ONE assignment to the key. Two would mean the
	// strip ran but the prepend did not dedup, leaving the scan's answer dependent
	// on which copy execve kept.
	env := h.childEnv(h.reap)
	assignments := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, reapMarkerEnv+"=") {
			assignments++
		}
	}
	if assignments != 1 {
		t.Errorf("child env carries %d assignments to %s, want exactly 1", assignments, reapMarkerEnv)
	}
	if len(env) == 0 || env[0] != h.reap.envPair() {
		t.Errorf("marker is not the first entry; the bounded environ read depends on it")
	}
}

func TestStripEngineKeys(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, nil},
		{"no marker", []string{"A=1", "B=2"}, []string{"A=1", "B=2"}},
		{"drops the marker", []string{"A=1", reapMarkerEnv + "=x", "B=2"}, []string{"A=1", "B=2"}},
		{"drops every occurrence", []string{reapMarkerEnv + "=x", reapMarkerEnv + "=y"}, nil},
		{"empty value still drops", []string{reapMarkerEnv + "="}, nil},
		{"a longer key that merely starts the same is kept", []string{reapMarkerEnv + "_EXTRA=x"}, []string{reapMarkerEnv + "_EXTRA=x"}},
		{"drops the resume token", []string{"A=1", programResumeTokenEnv + "=outer", programResumeTokenEnv + "="}, []string{"A=1"}},
		{"keeps a key that only starts with the token's", []string{programResumeTokenEnv + "X=1"}, []string{programResumeTokenEnv + "X=1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := stripEngineKeys(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Errorf("stripEngineKeys(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// The strip must not mutate the consumer's slice: handlerConfig.env is the
// caller's backing array, and a session that quietly edited it would corrupt
// every later session built from the same options.
func TestStripEngineKeysDoesNotMutateItsInput(t *testing.T) {
	t.Parallel()
	in := []string{"A=1", reapMarkerEnv + "=x", "B=2"}
	original := slices.Clone(in)
	_ = stripEngineKeys(in)
	if !slices.Equal(in, original) {
		t.Errorf("stripEngineKeys mutated its input: %q, want %q", in, original)
	}
}

// The pid-recycle guard: reapAlive re-checks the marker rather than testing mere
// existence, so an unrelated process that inherits a recycled pid is not ours.
func TestReapAliveRejectsAPidOutsideTheDomain(t *testing.T) {
	t.Parallel()
	s, _ := newTestReap(t)
	if reapAlive(os.Getpid(), s.marker) {
		t.Fatal("the test process matched a domain it never joined")
	}
	if reapAlive(1, s.marker) {
		t.Fatal("pid 1 matched a session domain")
	}
	if reapAlive(os.Getpid(), "") {
		t.Fatal("an empty marker matched a process; that would make every domain universal")
	}
}

// startStranger runs a process no session owns: it carries no marker, as a
// process that took over a member's pid does.
func startStranger(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start stranger: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

// requireUntouched fails when a signal reached cmd's process. It ends the
// process with SIGUSR1 and reads what ended it: the first fatal signal counts.
func requireUntouched(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Signal(unix.SIGUSR1); err != nil {
		t.Fatalf("signal the stranger: %v", err)
	}
	if got := endedBy(t, cmd); got != unix.SIGUSR1 {
		t.Errorf("a process of another owner was ended by %v", got)
	}
}

// endedBy waits for cmd's process and returns the signal that ended it.
func endedBy(t *testing.T, cmd *exec.Cmd) unix.Signal {
	t.Helper()
	_ = cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		t.Fatalf("the process ended with %v, want a signal", cmd.ProcessState)
	}
	return status.Signal()
}

// pidfdsOf counts the descriptors of this process that pin pid.
func pidfdsOf(pid int) int {
	files, _ := filepath.Glob("/proc/self/fdinfo/*")
	n := 0
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "\nPid:\t"+strconv.Itoa(pid)+"\n") {
			n++
		}
	}
	return n
}

// Between the scan and the signal a member can exit and its pid can go to
// another process. The signal must look again, or it ends that one.
func TestReapSignalSparesAPidThatChangedHands(t *testing.T) {
	s, _ := newTestReap(t)
	for name, signal := range map[string]func(int) bool{
		"SIGTERM": s.term,
		"SIGKILL": s.kill,
	} {
		t.Run(name, func(t *testing.T) {
			stranger := startStranger(t)
			if signal(stranger.Process.Pid) {
				t.Error("the signal was reported as sent")
			}
			requireUntouched(t, stranger)
		})
	}
}

// Asked before the pidfd is open, membership could be about a process that is
// gone when the pidfd opens on its pid's next owner.
func TestSignalMemberPinsBeforeItAsks(t *testing.T) {
	p := startStranger(t)
	pid := p.Process.Pid
	before := pidfdsOf(pid) // os/exec holds one of its own
	during := 0
	sent := signalMember(pid, unix.SIGTERM, func(int) bool {
		during = pidfdsOf(pid)
		return false
	})
	if during != before+1 {
		t.Errorf("pidfds while membership is asked = %d, want %d", during, before+1)
	}
	if after := pidfdsOf(pid); after != before {
		t.Errorf("pidfds afterwards = %d, want %d: one is left open", after, before)
	}
	if sent {
		t.Error("the signal was reported as sent")
	}
	requireUntouched(t, p)
}

// A read that failed because this process had no descriptor left says nothing
// about the pid: taken for "outside", a member would be left running.
func TestReadFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want reapState
	}{
		{unix.ENOENT, reapOutside},
		{unix.ESRCH, reapOutside},
		{unix.EACCES, reapOutside},
		{unix.EPERM, reapOutside},
		{unix.EMFILE, reapUnsettled},
		{unix.ENFILE, reapUnsettled},
		{unix.ENOMEM, reapUnsettled},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			if got := readFailed(&os.PathError{Op: "open", Path: "/proc/1/environ", Err: tc.err}); got != tc.want {
				t.Errorf("readFailed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReapNilDomainIsNoop(t *testing.T) {
	t.Parallel()
	var s *sessionReap
	if got := s.envPair(); got != "" {
		t.Fatalf("nil domain envPair = %q, want empty", got)
	}
	s.teardown() // must not panic
}

// TestReapingIsUnconditional pins that a zero-configured handler mints a reap
// domain: newSessionReap returns nil only for a failed marker mint.
func TestReapingIsUnconditional(t *testing.T) {
	t.Parallel()
	s := (&Handler{cfg: handlerConfig{}}).newSessionReap()
	if s == nil {
		t.Fatal("newSessionReap returned no domain for a zero config: reaping must be unconditional (an unreaped tree holds its memory for the container's lifetime)")
	}
	if s.marker == "" {
		t.Fatal("reap domain has an empty marker")
	}
}

func TestReapResidentReportsBytesForALiveTree(t *testing.T) {
	t.Parallel()
	s, _ := newTestReap(t)
	startMarked(t, s, "sleep 60")
	members := waitForMembers(t, s, 1)
	if got := reapResident(members); got == 0 {
		t.Fatal("reapResident returned 0 for a live tree; the reclaim WARN would understate the leak")
	}
	if got := reapResident(nil); got != 0 {
		t.Errorf("reapResident(nil) = %d, want 0", got)
	}
	// The unit is BYTES, which is what the resident_bytes field name promises and
	// what makes the number comparable to a container's memory limit. procfs
	// reports kB, so a missing conversion still yields a plausible-looking
	// non-zero figure — off by three orders of magnitude. This process is a Go
	// test binary, whose own resident set is far above a mebibyte.
	if got := reapResident([]int{os.Getpid()}); got < 1<<20 {
		t.Errorf("reapResident(self) = %d, want at least %d bytes: procfs reports kB and the field is bytes", got, 1<<20)
	}
}

// The crash-then-close sequence calls teardown from more than one place, so the
// ladder must run exactly once.
func TestReapTeardownIsIdempotentUnderConcurrency(t *testing.T) {
	t.Parallel()
	s, rec := newTestReap(t)
	head := startMarked(t, s, `sh -c 'sleep 60' & wait`)
	waitForMembers(t, s, 2)
	_ = head.Process.Kill()
	_, _ = head.Process.Wait()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(s.teardown)
	}
	wg.Wait()

	rec.mu.Lock()
	count := 0
	for _, r := range rec.records {
		if r.Message == "terminal: session reap reclaimed escaped processes" {
			count++
		}
	}
	rec.mu.Unlock()
	if count > 1 {
		t.Fatalf("teardown ran its ladder %d times; sync.Once should make that exactly one", count)
	}
}

// statusFieldKB is the shared procfs field reader; a missing field must be a
// clean miss rather than a zero that reads as a real measurement.
func TestStatusFieldKB(t *testing.T) {
	t.Parallel()
	self := "/proc/" + strconv.Itoa(os.Getpid()) + "/status"
	if _, ok := statusFieldKB(self, "VmRSS:"); !ok {
		t.Error("VmRSS not found in this process's own status file")
	}
	if _, ok := statusFieldKB(self, "NoSuchField:"); ok {
		t.Error("a missing field reported ok")
	}
	if _, ok := statusFieldKB("/proc/nonexistent-pid/status", "VmRSS:"); ok {
		t.Error("an unreadable status file reported ok")
	}
}

// TestReapTeardownWarnSplitsTermFromKill pins the two numbers the reclaim WARN
// exists to separate. Without the split an operator cannot tell a runtime nobody
// had signalled from one that ignored the signal, and those call for opposite
// actions: wire up the runtime's own shutdown, or stop trusting it to have one.
//
// Both fixtures leave exactly ONE survivor, so the counts are exact rather than
// dependent on how the shell forked.
func TestReapTeardownWarnSplitsTermFromKill(t *testing.T) {
	t.Run("a survivor that honours SIGTERM is reclaimed, not forced", func(t *testing.T) {
		t.Parallel()
		s, rec := newTestReap(t)
		// The head forks one child and waits. Killing the head leaves that child
		// behind (reaping a process does not reap its children), and it is the
		// only survivor.
		head := startMarked(t, s, "sleep 60 & wait")
		waitForMembers(t, s, 2)
		if err := head.Process.Kill(); err != nil {
			t.Fatalf("kill head: %v", err)
		}
		if _, err := head.Process.Wait(); err != nil {
			t.Fatalf("wait head: %v", err)
		}

		s.teardown()

		if left := s.members(); len(left) != 0 {
			t.Fatalf("teardown left %d marked process(es) alive: %v", len(left), left)
		}
		attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
		if !ok {
			t.Fatal("no reclaim WARN logged for a session that had a survivor")
		}
		if got, _ := attrs["survivors"].(int64); got != 1 {
			t.Errorf("survivors = %v, want 1", attrs["survivors"])
		}
		if got, _ := attrs["term_reclaimed"].(int64); got != 1 {
			t.Errorf("term_reclaimed = %v, want 1: the survivor ended on SIGTERM", attrs["term_reclaimed"])
		}
		if got, _ := attrs["kill_forced"].(int64); got != 0 {
			t.Errorf("kill_forced = %v, want 0: nothing had to be killed", attrs["kill_forced"])
		}
	})

	t.Run("a survivor that ignores SIGTERM is forced, not reclaimed", func(t *testing.T) {
		t.Parallel()
		s, rec := newTestReap(t)
		// `trap "" TERM` then `exec` leaves ONE process that ignores SIGTERM: an
		// ignore disposition survives exec, so the sleep inherits it and the
		// shell does not linger as a second member.
		head := startMarked(t, s, `sh -c 'trap "" TERM; exec sleep 60' & wait`)
		waitForMembers(t, s, 2)
		if err := head.Process.Kill(); err != nil {
			t.Fatalf("kill head: %v", err)
		}
		if _, err := head.Process.Wait(); err != nil {
			t.Fatalf("wait head: %v", err)
		}

		s.teardown()

		if left := s.members(); len(left) != 0 {
			t.Fatalf("a SIGTERM-ignoring tree survived teardown: %v", left)
		}
		attrs, ok := rec.find("terminal: session reap reclaimed escaped processes")
		if !ok {
			t.Fatal("no reclaim WARN logged for an escalated teardown")
		}
		if got, _ := attrs["survivors"].(int64); got != 1 {
			t.Errorf("survivors = %v, want 1", attrs["survivors"])
		}
		if got, _ := attrs["term_reclaimed"].(int64); got != 0 {
			t.Errorf("term_reclaimed = %v, want 0: the survivor discarded SIGTERM, so nothing was reclaimed by it", attrs["term_reclaimed"])
		}
		if got, _ := attrs["kill_forced"].(int64); got != 1 {
			t.Errorf("kill_forced = %v, want 1: only SIGKILL could end it", attrs["kill_forced"])
		}
	})
}

// Without a free descriptor the clean-up can read neither /proc nor a process,
// and silence would say that nothing was left. Serial: the limit is the whole
// test process's.
func TestReapSaysWhenItCouldNotLook(t *testing.T) {
	const msg = "terminal: session reap could not look at every process"
	clean, cleanRec := newTestReap(t)
	clean.teardown()
	if attrs, ok := cleanRec.find(msg); ok {
		t.Errorf("a look at every process logged %v", attrs)
	}

	s, rec := newTestReap(t)
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatalf("read the descriptor limit: %v", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 0, Max: limit.Max}); err != nil {
		t.Fatalf("lower the descriptor limit: %v", err)
	}
	s.teardown()
	s.members() // a second blind look, as the later steps of an escalation take
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatalf("restore the descriptor limit: %v", err)
	}

	attrs, ok := rec.find(msg)
	if !ok {
		t.Fatal("a clean-up with no descriptor to look with logged nothing")
	}
	if err, _ := attrs["error"].(error); !errors.Is(err, unix.EMFILE) {
		t.Errorf("error = %v, want the reason %v", attrs["error"], unix.EMFILE)
	}
	if n := len(rec.records); n != 1 {
		t.Errorf("two blind looks logged %d lines, want one", n)
	}
}

func statLine(comm string, state byte, flags, envEnd string) []byte {
	f := make([]string, 50)
	for i := range f {
		f[i] = "1"
	}
	f[0] = string(state)
	f[6] = flags
	f[48] = envEnd
	return []byte("4242 (" + comm + ") " + strings.Join(f, " ") + "\n")
}

// An empty environ read is only an exec in flight for a live, non-exiting user
// task whose env_end is still zero; every other empty read is not a member.
func TestStatExecPhase(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		stat []byte
		want execPhase
	}{
		{"live task with environ bounds", statLine("sh", 'S', "4194560", "140724796252137"), phaseSettled},
		{"live task mid-execve", statLine("sh", 'R', "4194560", "0"), phaseExecing},
		{"zombie", statLine("sh", 'Z', "4194560", "0"), phaseGone},
		{"dead", statLine("sh", 'X', "4194560", "0"), phaseGone},
		{"exiting task", statLine("sh", 'R', strconv.Itoa(0x400100|pfExiting), "0"), phaseGone},
		{"kernel thread", statLine("kworker/0:1", 'I', strconv.Itoa(pfKthread), "0"), phaseGone},
		{"comm with a fake state after a paren", statLine("a) Z (b", 'R', "0", "0"), phaseExecing},
		{"line ending one field before env_end", []byte("4242 (sh) R" + strings.Repeat(" 0", 47)), phaseGone},
		{"no closing paren", []byte("4242 (sh R 1"), phaseGone},
		{"unparseable flags", statLine("sh", 'R', "x", "0"), phaseGone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := statExecPhase(tc.stat); got != tc.want {
				t.Errorf("statExecPhase(%q) = %d, want %d", tc.stat, got, tc.want)
			}
		})
	}
}

// Field 51 is read off the real kernel's layout: this process has an
// environment, so its own stat must classify as settled, not as an exec.
func TestStatExecPhaseOnThisProcess(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatalf("read own stat: %v", err)
	}
	if got := statExecPhase(b); got != phaseSettled {
		t.Fatalf("statExecPhase(own stat) = %d, want phaseSettled (%d): field 51 is not env_end here", got, phaseSettled)
	}
}

// A pid caught mid-execve is re-polled until it settles, and is a member only
// if its settled image carries the marker; one that never settles is left out
// once the budget is spent, and a settled verdict is never re-polled.
func TestCollectMembersRepollsOnlyPidsMidExec(t *testing.T) {
	t.Parallel()
	script := map[int][]reapState{
		1: {reapMember},
		2: {reapOutside},
		3: {reapUnsettled, reapUnsettled, reapMember},
		4: {reapUnsettled, reapOutside},
		5: {reapUnsettled},
	}
	calls := map[int]int{}
	classify := func(pid int) reapState {
		seq := script[pid]
		st := seq[min(calls[pid], len(seq)-1)]
		calls[pid]++
		return st
	}

	got, err := collectMembers([]int{1, 2, 3, 4, 5}, classify, 5*reapPoll)

	slices.Sort(got)
	if !slices.Equal(got, []int{1, 3}) {
		t.Errorf("collectMembers = %v, want [1 3]: the settled member and the pid that settled as one on its third read", got)
	}
	if err == nil || !strings.Contains(err.Error(), "1 of 5") {
		t.Errorf("collectMembers error = %v, want it to say that 1 of 5 stayed unknown: pid 5 never settled", err)
	}
	for _, pid := range []int{1, 2} {
		if calls[pid] != 1 {
			t.Errorf("pid %d classified %d times, want 1: a settled verdict is final", pid, calls[pid])
		}
	}
	if calls[3] != 3 || calls[4] != 2 {
		t.Errorf("calls = %v, want pid 3 read 3 times and pid 4 twice: re-polling stops once a pid settles", calls)
	}
	if calls[5] < 3 {
		t.Errorf("a pid that never settles was read %d times, want it re-polled until the budget ran out", calls[5])
	}
}

func TestCollectMembersDoesNotWaitWhenNothingIsMidExec(t *testing.T) {
	t.Parallel()
	start := time.Now()
	got, err := collectMembers([]int{1, 2}, func(pid int) reapState {
		if pid == 1 {
			return reapMember
		}
		return reapOutside
	}, waitPatience)
	if !slices.Equal(got, []int{1}) || err != nil {
		t.Errorf("collectMembers = %v, %v, want [1] and no error", got, err)
	}
	if elapsed := time.Since(start); elapsed >= waitPatience/2 {
		t.Errorf("collectMembers took %v with nothing to re-poll, want it to return without spending its %v budget", elapsed, waitPatience)
	}
}
