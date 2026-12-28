package terminal

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Between the listing and the signal a member can exit and its pid can go to
// another process, which sits in another cgroup.
func TestContainmentTermLiveSparesAPidThatChangedHands(t *testing.T) {
	sc := &sessionCgroup{dir: filepath.Join(t.TempDir(), "wt-closed")}
	stranger := startStranger(t)
	if err := os.Mkdir(sc.dir, 0o700); err != nil {
		t.Fatalf("make the cgroup directory: %v", err)
	}
	listed := strconv.Itoa(stranger.Process.Pid) + "\n"
	if err := os.WriteFile(filepath.Join(sc.dir, "cgroup.procs"), []byte(listed), 0o600); err != nil {
		t.Fatalf("write cgroup.procs: %v", err)
	}

	if got := sc.termLive(); len(got) != 0 {
		t.Errorf("termLive() = %v, want nothing signalled", got)
	}
	requireUntouched(t, stranger)
}

// The directory is named after the cgroup this test runs in, so its child counts
// as a member without a cgroup the test may write to.
func TestContainmentTermLiveEndsAMember(t *testing.T) {
	own, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatalf("read the test's own cgroup: %v", err)
	}
	leaf := filepath.Base(strings.TrimSpace(string(own)))
	if !cgroupWithin(string(own), leaf) || leaf == "/" {
		t.Skipf("the test runs in no named version 2 cgroup: %q", own)
	}
	sc := &sessionCgroup{dir: filepath.Join(t.TempDir(), leaf)}
	if err := os.Mkdir(sc.dir, 0o700); err != nil {
		t.Fatalf("make the cgroup directory: %v", err)
	}
	member := startStranger(t)
	pid := member.Process.Pid
	if err := os.WriteFile(filepath.Join(sc.dir, "cgroup.procs"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatalf("write cgroup.procs: %v", err)
	}

	if got := sc.termLive(); !slices.Equal(got, []int{pid}) {
		t.Fatalf("termLive() = %v, want the member %d", got, pid)
	}
	if got := endedBy(t, member); got != unix.SIGTERM {
		t.Errorf("the member was ended by %v, want SIGTERM", got)
	}
}

func TestCgroupWithin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"the cgroup itself", "0::/wt-abc\n", true},
		{"a sub-cgroup", "0::/wt-abc/sub/deeper\n", true},
		{"seen from the host's namespace", "0::/docker/0123/wt-abc\n", true},
		{"beside version 1 hierarchies", "1:name=systemd:/other\n0::/wt-abc\n", true},
		{"a longer name", "0::/wt-abcd\n", false},
		{"another session", "0::/wt-xyz\n", false},
		{"the root", "0::/\n", false},
		{"named in a version 1 hierarchy only", "1:name=systemd:/wt-abc\n0::/\n", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cgroupWithin(tc.body, "wt-abc"); got != tc.want {
				t.Errorf("cgroupWithin(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

// A process that moves to a sub-cgroup during the walk can stand in both lists.
func TestLiveProcsNamesEachPidOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatalf("make the sub-cgroup: %v", err)
	}
	for file, pids := range map[string]string{"cgroup.procs": "30\n10\n", "sub/cgroup.procs": "10\n20\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(pids), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
	if got := (&sessionCgroup{dir: dir}).liveProcs(); !slices.Equal(got, []int{10, 20, 30}) {
		t.Errorf("liveProcs() = %v, want 10, 20 and 30 once each", got)
	}
}

// A session can start under an id whose last session is still being ended, which
// works by path. A plain folder stands in for the cgroup root.
func TestContainmentCreateKeepsTwoSessionsOfOneNameApart(t *testing.T) {
	t.Parallel()
	c := &Containment{root: t.TempDir(), prefix: "wt-", log: slog.New(slog.DiscardHandler)}
	create := func() *sessionCgroup {
		t.Helper()
		sc, err := c.create("tab")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(sc.releaseFD)
		return sc
	}
	ending, next, third := create(), create(), create()
	if ending.dir != c.path("tab") {
		t.Errorf("the first session's cgroup is %s, want the plain name %s", ending.dir, c.path("tab"))
	}
	if err := ending.killAll(); err != nil {
		t.Fatalf("end the first session: %v", err)
	}
	for _, sc := range []*sessionCgroup{next, third} {
		if _, err := os.Stat(filepath.Join(sc.dir, "cgroup.kill")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ending the first session reached %s (%v)", sc.dir, err)
		}
	}
	if err := os.Remove(filepath.Join(ending.dir, "cgroup.kill")); err != nil {
		t.Fatalf("empty the stand-in: %v", err)
	}
	ending.remove()
	for _, sc := range []*sessionCgroup{next, third} {
		if _, err := os.Stat(sc.dir); err != nil {
			t.Errorf("removing the first session's cgroup took %s along: %v", sc.dir, err)
		}
	}
	if again := create(); again.dir != ending.dir {
		t.Errorf("a name that is free again gave %s, want %s", again.dir, ending.dir)
	}
}

// TestSanitizeCgroupName pins the whitelist. A sanitized id becomes a directory
// name under a root the server owns, so a traversal or an absolute path must be
// impossible rather than unlikely; these cases are the ones that would matter.
func TestSanitizeCgroupName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "abc123", "abc123"},
		{"dash and underscore kept", "a-b_c", "a-b_c"},
		{"parent traversal stripped", "../../etc/passwd", "etcpasswd"},
		{"absolute path stripped", "/sys/fs/cgroup/evil", "sysfscgroupevil"},
		{"dot segments stripped", "..", ""},
		{"single slash", "/", ""},
		{"empty", "", ""},
		{"nul byte", "ab\x00cd", "abcd"},
		{"newline injection", "id\nother", "idother"},
		{"space", "a b", "ab"},
		{"unicode dropped", "sessioné☃", "session"},
		{"only separators", "///...///", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitizeCgroupName(tc.in); got != tc.want {
				t.Fatalf("sanitizeCgroupName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSanitizeCgroupNameBounded checks the length cap, so a hostile id cannot
// produce an unbounded path component.
func TestSanitizeCgroupNameBounded(t *testing.T) {
	t.Parallel()
	got := sanitizeCgroupName(strings.Repeat("a", containMaxIDLen*4))
	if len(got) != containMaxIDLen {
		t.Fatalf("length %d, want %d", len(got), containMaxIDLen)
	}
}

// TestNewContainmentRejectsNonCgroupRoot is the degradation contract: a host that
// cannot support containment must produce a typed error the consumer can log and
// continue past, never a panic and never a partial setup.
func TestNewContainmentRejectsNonCgroupRoot(t *testing.T) {
	t.Parallel()
	c, err := NewContainment(CgroupRoot(t.TempDir()), "wt-", slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("expected an error for a non-cgroup2 root")
	}
	if !errors.Is(err, errContainmentUnsupported) {
		t.Fatalf("error %v does not wrap errContainmentUnsupported", err)
	}
	if c != nil {
		t.Fatal("expected a nil Containment alongside the error")
	}
}

// TestNewContainmentRejectsEmptyArgs guards the two arguments that would other-
// wise produce directories at a path nobody intended.
func TestNewContainmentRejectsEmptyArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		root   CgroupRoot
		prefix string
	}{
		{"", "wt-"},
		{CgroupRoot(t.TempDir()), ""},
	} {
		if _, err := NewContainment(tc.root, tc.prefix, nil); err == nil {
			t.Fatalf("NewContainment(%q, %q) succeeded, want an error", tc.root, tc.prefix)
		}
	}
}

// TestContainmentOptionsDefaultOff checks that containment is opt-in.
func TestContainmentOptionsDefaultOff(t *testing.T) {
	t.Parallel()
	h := NewHandler([]string{"true"})
	if h.cfg.containment != nil || h.cfg.containmentID != "" || h.cfg.containSample != 0 {
		t.Fatalf("containment defaults are not off: %+v", h.cfg)
	}
	if h.contain != nil {
		t.Fatal("handler has a session cgroup before start")
	}
}

// TestWithContainmentNilIsNoop covers the shape a consumer actually writes: pass
// the result of NewContainment straight through without branching on whether the
// host supported it.
func TestWithContainmentNilIsNoop(t *testing.T) {
	t.Parallel()
	h := NewHandler([]string{"true"}, WithContainment(nil, "sess-1"))
	if h.cfg.containment != nil {
		t.Fatal("nil Containment should stay nil")
	}
	// The nil handle's methods must be safe, since ensureStarted calls
	// releaseFD/teardown unconditionally on the failure path.
	h.contain.releaseFD()
	h.contain.teardown()
	if mem, pids := h.contain.peaks(); mem != 0 || pids != 0 {
		t.Fatalf("nil peaks = (%d, %d), want (0, 0)", mem, pids)
	}
}

// TestUncontainedSessionIsSilent pins that a session without containment logs
// no cgroup attempt and no cost line. Not parallel: it captures the logger.
func TestUncontainedSessionIsSilent(t *testing.T) {
	var buf bytes.Buffer
	h := NewHandler([]string{"/bin/cat"},
		WithLogger(slog.New(slog.NewTextHandler(&buf, nil))),
		WithContainmentSampleInterval(10*time.Millisecond))
	defer h.Close()
	if err := h.StartEager(); err != nil {
		t.Fatalf("StartEager: %v", err)
	}
	// Long enough that a live sampler at 10ms would have logged many times.
	time.Sleep(250 * time.Millisecond)

	if got := buf.String(); strings.Contains(got, "containment unavailable for session") {
		t.Errorf("an unconfigured handler reported containment unavailable; log: %s", got)
	}
	if got := buf.String(); strings.Contains(got, "terminal: session cost") {
		t.Errorf("an uncontained session logged a cost line; log: %s", got)
	}
}
