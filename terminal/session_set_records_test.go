//go:build linux

package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// quitOnTerm builds a resume session whose first process exits 0 on SIGTERM.
func quitOnTerm(t *testing.T) func(SessionID) *Handler {
	t.Helper()
	return func(id SessionID) *Handler {
		h := NewHandler([]string{"/bin/sh", "-c", `trap "exit 0" TERM; while :; do sleep 0.05; done`},
			WithLogger(nil), WithWorkDir("/"), WithProgramResume(true), WithContainment(nil, id))
		shutdownOnCleanup(t, h)
		return h
	}
}

// awaitCaught polls /proc until pid has a handler installed for sig.
func awaitCaught(t *testing.T, pid int, sig syscall.Signal) {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		status, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status") // #nosec G304 -- procfs path built from a numeric pid
		for line := range strings.Lines(string(status)) {
			if mask, ok := strings.CutPrefix(line, "SigCgt:"); ok {
				if n, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64); err == nil && n&(1<<(sig-1)) != 0 {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d never caught %v within %v", pid, sig, waitPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCaptureSessionSet_cleanQuitInsideTheGrace: a first process that
// reports, then exits 0 on a shutdown signal without clearing, keeps its tab,
// record and pane while the grace lasts; after it, or after a clear, the tab
// is left out as any clean exit is.
func TestCaptureSessionSet_cleanQuitInsideTheGrace(t *testing.T) {
	setResumeGrace(t, waitPatience)
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	quit := func(alias string, clear bool) SessionID {
		t.Helper()
		info, err := m.CreateWith(CreateSpec{Alias: alias, Build: quitOnTerm(t)})
		if err != nil {
			t.Fatalf("CreateWith: %v", err)
		}
		h := handlerOf(t, m, info.ID)
		now := time.Now().Unix()
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), now, resumeArgv("prog", "--session", alias)))
		if clear {
			h.handlePTYData(resumeReport(h.resume.token, headPID(h), now, "clear=1"))
		}
		awaitCaught(t, headPID(h), syscall.SIGTERM)
		if err := syscall.Kill(headPID(h), syscall.SIGTERM); err != nil {
			t.Fatalf("kill: %v", err)
		}
		waitExited(t, h)
		if exited, crashed := h.exitOutcome(); !exited || crashed {
			t.Fatalf("exitOutcome = %v, %v; want a clean exit", exited, crashed)
		}
		return info.ID
	}
	kept := quit("alias-kept", false)
	quit("alias-cleared", true)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-live"}); err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	setLayout(t, m, PaneLayout{Left: new(kept), Selected: PaneLeft, Handle: 0.5})

	set := m.CaptureSessionSet(nil)
	want := []SessionSetEntry{
		{Alias: "alias-kept", Exited: true, ProgramResume: &ProgramResume{Argv: []string{"prog", "--session", "alias-kept"}}},
		{Alias: "alias-live"},
	}
	if !slices.EqualFunc(set.Sessions, want, sameSetEntry) {
		t.Errorf("inside the grace: Sessions = %+v, want %+v", set.Sessions, want)
	}
	if l := set.Layout.Left; l == nil || *l != 0 {
		t.Errorf("inside the grace: Layout.Left = %v, want the kept tab's index 0", l)
	}

	setResumeGrace(t, 0)
	set = m.CaptureSessionSet(nil)
	if want := []SessionSetEntry{{Alias: "alias-live"}}; !slices.EqualFunc(set.Sessions, want, sameSetEntry) {
		t.Errorf("after the grace: Sessions = %+v, want %+v", set.Sessions, want)
	}
}

// TestSessionSet_callbacksGetTheirOwnRecord: a capture or restore callback
// that edits the record it was handed changes nothing it did not own.
func TestSessionSet_callbacksGetTheirOwnRecord(t *testing.T) {
	t.Run("capture", func(t *testing.T) {
		rec := ProgramResume{Argv: []string{"prog", "s-1"}, uid: ownUID()}
		list := []SessionInfo{{ID: "id-0", Alias: "alias-0", ProgramResume: &rec}}
		set := captureSessionSet(list, []bool{false}, PaneLayout{Left: new(list[0].ID), Selected: PaneLeft, Handle: 0.5},
			func(info SessionInfo) string {
				info.ProgramResume.Argv[0] = ""
				return "token"
			})
		if got := set.Sessions[0].ProgramResume; got == nil || !slices.Equal(got.Argv, []string{"prog", "s-1"}) {
			t.Fatalf("stored record = %+v, want the one held before the callback ran", got)
		}
		if err := sessionSetRoundTrip(set); err != nil {
			t.Errorf("the captured set fails its own parser: %v", err)
		}
	})
	t.Run("restore", func(t *testing.T) {
		m := NewSessionManager(catFactory)
		t.Cleanup(func() { shutdownManager(t, m) })
		set := SessionSet{
			UID:      ownUID(),
			Version:  SessionSetVersion,
			Sessions: []SessionSetEntry{{Alias: "alias-0", ProgramResume: &ProgramResume{Argv: []string{"prog", "s-1"}}}},
			Layout:   SessionSetLayout{Selected: PaneLeft, Handle: 0.5},
		}
		if _, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
			e.ProgramResume.Argv[0] = "changed"
			return CreateSpec{}, false
		}); err != nil {
			t.Fatalf("RestoreSessionSet: %v", err)
		}
		if got := set.Sessions[0].ProgramResume.Argv[0]; got != "prog" {
			t.Errorf("the caller's set now holds argv[0] %q, want %q", got, "prog")
		}
	})
}

func sessionSetRoundTrip(set SessionSet) error {
	data, err := json.Marshal(set)
	if err != nil {
		return err
	}
	_, err = ParseSessionSet(data)
	return err
}

// TestParseSessionSet_recordTextAsStored: a stored argv element or cwd that
// is not a string, or holds an unpaired surrogate escape, is refused rather
// than read as "" or U+FFFD; an empty argument and escaped text still read.
func TestParseSessionSet_recordTextAsStored(t *testing.T) {
	set := func(rec string) []byte {
		return []byte(`{"version":1,"uid":` + strconv.Itoa(processUID()) + `,"sessions":[{"alias":"a","programResume":` + rec + `}],` +
			`"layout":{"left":0,"selected":"left","handle":0.5,"open":false}}`)
	}
	for _, rec := range []string{
		`{"argv":["prog",null]}`, `{"argv":["prog",7]}`, `{"argv":["prog"],"cwd":null}`,
		`{"argv":["prog","\ud800"]}`, `{"argv":["prog","\udc00x"]}`, `{"argv":["prog","\ud800\u0041"]}`,
		`{"argv":["prog","\ud800\\u0041"]}`, `{"argv":["prog"],"cwd":"/w\udfff"}`,
	} {
		t.Run("refuses "+rec, func(t *testing.T) {
			if got, err := ParseSessionSet(set(rec)); !errors.Is(err, ErrInvalidSessionSet) {
				t.Errorf("ParseSessionSet = %+v, %v; want an ErrInvalidSessionSet refusal", got.Sessions, err)
			}
		})
	}
	for rec, want := range map[string]ProgramResume{
		`{"argv":["prog",""]}`:                                {Argv: []string{"prog", ""}},
		`{"argv":["prog","\ud83d\ude00","\u00e9","\\u0041"]}`: {Argv: []string{"prog", "\U0001F600", "é", `\u0041`}},
		`{"argv":["prog"],"cwd":"/w"}`:                        {Argv: []string{"prog"}, Cwd: "/w"},
	} {
		t.Run("accepts "+rec, func(t *testing.T) {
			got, err := ParseSessionSet(set(rec))
			if err != nil {
				t.Fatalf("ParseSessionSet = %v, want nil", err)
			}
			if r := got.Sessions[0].ProgramResume; r == nil || !slices.Equal(r.Argv, want.Argv) || r.Cwd != want.Cwd {
				t.Errorf("record = %+v, want %+v", r, want)
			}
		})
	}
}
