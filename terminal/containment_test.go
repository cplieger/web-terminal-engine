package terminal

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The cgroup path looks again before it signals, as the marker path does: a pid
// its cgroup.procs no longer lists belongs to somebody else.
func TestContainmentSignalSparesAPidThatLeft(t *testing.T) {
	sc := &sessionCgroup{dir: t.TempDir()}
	list := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sc.dir, "cgroup.procs"), []byte(content), 0o600); err != nil {
			t.Fatalf("write cgroup.procs: %v", err)
		}
	}
	p := startStranger(t)

	list("")
	if signalMember(p.Process.Pid, unix.SIGTERM, sc.holds) {
		t.Error("the signal was reported as sent to a pid the cgroup does not list")
	}
	time.Sleep(100 * time.Millisecond) // a delivered signal needs a moment to act
	requireRunning(t, p)

	list(strconv.Itoa(p.Process.Pid) + "\n")
	if !signalMember(p.Process.Pid, unix.SIGTERM, sc.holds) {
		t.Error("no signal reached a pid the cgroup lists")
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
