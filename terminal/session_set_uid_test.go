//go:build linux

package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// withProcessUID makes the process's effective user id read as uid for one test.
func withProcessUID(t *testing.T, uid int) {
	t.Helper()
	old := processUID
	processUID = func() int { return uid }
	t.Cleanup(func() { processUID = old })
}

// A record runs as the user who accepted it: a set saved under another user,
// or with no user, restores its tabs and layout with no record.
func TestRestoreSessionSet_recordOfAnotherUser(t *testing.T) {
	withProcessUID(t, 1000)
	rec := ProgramResume{Argv: []string{"prog", "--session", "s-1"}, Cwd: "/srv"}
	for _, tt := range []struct {
		uid      *int
		name     string
		resumes  bool
		platform int
	}{
		{name: "the same user", uid: new(1000), platform: 1000, resumes: true},
		{name: "saved as root, restored as 1000", uid: new(0), platform: 1000},
		{name: "saved as 1000, restored as root", uid: new(1000), platform: 0},
		{name: "no user saved", platform: 1000},
		{name: "no user on this platform", uid: new(0), platform: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withProcessUID(t, tt.platform)
			m := NewSessionManager(catFactory)
			t.Cleanup(func() { shutdownManager(t, m) })
			set := SessionSet{
				UID:     tt.uid,
				Version: SessionSetVersion,
				Sessions: []SessionSetEntry{
					{Alias: "alias-a", PinnedTitle: "pin", ProgramResume: &rec},
					{Alias: "alias-b", ProgramResume: &rec},
				},
				Layout: SessionSetLayout{Left: new(1), Right: new(0), Selected: PaneRight, Handle: 0.3, Open: true},
			}
			var seen []*ProgramResume
			res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
				seen = append(seen, e.ProgramResume)
				return CreateSpec{Alias: e.Alias, PinnedTitle: e.PinnedTitle, Build: catFactory}, true
			})
			if err != nil || len(res.Restored) != 2 {
				t.Fatalf("RestoreSessionSet = %+v, %v; want both tabs restored", res, err)
			}
			for i, r := range seen {
				if got := r != nil && slices.Equal(r.Argv, rec.Argv); got != tt.resumes {
					t.Errorf("plan saw entry %d's record %+v, want it handed over = %v", i, r, tt.resumes)
				}
			}
			if set.Sessions[0].ProgramResume != &rec {
				t.Error("the restore changed the caller's set")
			}
			layout := m.PaneLayout()
			if layout.Left == nil || *layout.Left != res.Restored[1].Info.ID ||
				layout.Right == nil || *layout.Right != res.Restored[0].Info.ID || !layout.Open {
				t.Errorf("layout = %+v, want the stored split over both restored tabs", layout)
			}
			if pin := listedInfo(t, m, res.Restored[0].Info.ID).PinnedTitle; pin != "pin" {
				t.Errorf("pinned title = %q, want it kept", pin)
			}
		})
	}
}

// The capture names the user its records were accepted under, and a platform
// with no user id stores none.
func TestCaptureSessionSet_namesTheUser(t *testing.T) {
	withProcessUID(t, 1000)
	list := []SessionInfo{{ID: "id-0", Alias: "alias-0"}}
	set := captureSessionSet(list, []bool{false}, PaneLayout{Left: new(SessionID("id-0"))}, nil)
	if set.UID == nil || *set.UID != 1000 {
		t.Fatalf("captured uid = %v, want 1000", set.UID)
	}
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseSessionSet(data)
	if err != nil || back.UID == nil || *back.UID != 1000 {
		t.Fatalf("ParseSessionSet(%s) uid = %v, %v; want 1000", data, back.UID, err)
	}
	withProcessUID(t, -1)
	if set := captureSessionSet(list, []bool{false}, PaneLayout{}, nil); set.UID != nil {
		t.Errorf("captured uid = %d with no user id, want none", *set.UID)
	}
	if _, err := ParseSessionSet([]byte(`{"version":1,"uid":-1,"sessions":[],"layout":{"selected":"left","handle":0.5}}`)); !errors.Is(err, ErrInvalidSessionSet) {
		t.Errorf("ParseSessionSet with uid -1 = %v, want ErrInvalidSessionSet", err)
	}
}

// A record carries the user it was accepted under: a server that changes its
// effective user id between acceptance and capture stores no record, while
// the tab, a record accepted or restored under the capture's user, and the
// set's uid stay.
func TestCaptureSessionSet_uidChangedSinceAcceptance(t *testing.T) {
	withProcessUID(t, 1000)
	now := time.Now()
	accepted := newTestRecords(t, nil)
	accepted.apply([]string{resumeBody(accepted.token, 7, now.Unix(), resumeArgv("prog", "a"))}, now, true)
	restored := newTestRecords(t, &ProgramResume{Argv: []string{"prog", "r"}})
	for _, tt := range []struct {
		name    string
		capture int
		kept    bool
	}{
		{name: "the same user", capture: 1000, kept: true},
		{name: "changed to root", capture: 0},
		{name: "changed to another user", capture: 1001},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withProcessUID(t, tt.capture)
			var list []SessionInfo
			for i, r := range []*resumeRecords{accepted, restored} {
				rec, ok := r.chosen(now)
				if !ok {
					t.Fatalf("record %d not held", i)
				}
				list = append(list, SessionInfo{ID: SessionID(fmt.Sprintf("id-%d", i)), Alias: fmt.Sprintf("alias-%d", i), ProgramResume: &rec})
			}
			set := captureSessionSet(list, []bool{false, true}, PaneLayout{Left: new(list[0].ID)}, nil)
			if set.UID == nil || *set.UID != tt.capture {
				t.Errorf("captured uid = %v, want %d", set.UID, tt.capture)
			}
			wantTabs := 2
			if !tt.kept {
				wantTabs = 1 // the cleanly exited tab had only its record to keep it
			}
			if len(set.Sessions) != wantTabs {
				t.Fatalf("captured %d tabs, want %d", len(set.Sessions), wantTabs)
			}
			for i, e := range set.Sessions {
				if got := e.ProgramResume != nil; got != tt.kept {
					t.Errorf("entry %d record stored = %v, want %v", i, got, tt.kept)
				}
			}
		})
	}
}

// A record that names no accepting user is stored by no server, root
// included, while its tab stays.
func TestCaptureSessionSet_recordWithNoAcceptingUser(t *testing.T) {
	for _, uid := range []int{0, 1000} {
		t.Run(fmt.Sprint("uid ", uid), func(t *testing.T) {
			withProcessUID(t, uid)
			list := []SessionInfo{{ID: "id-0", Alias: "alias-0", ProgramResume: &ProgramResume{Argv: []string{"prog", "a"}}}}
			set := captureSessionSet(list, []bool{false}, PaneLayout{Left: new(list[0].ID)}, nil)
			if len(set.Sessions) != 1 || set.Sessions[0].ProgramResume != nil {
				t.Errorf("captured %+v, want the tab with no record", set.Sessions)
			}
		})
	}
}

// A record no one may resume is not read: in another user's set, a set with
// no user, or bytes the host does not trust, a malformed record, a null or a
// byte that is not UTF-8 inside its argv, costs no tab, pin or pane, and a
// valid one is dropped. The process's own set still refuses a malformed
// record.
func TestParseSessionSet_recordsNoOneMayResume(t *testing.T) {
	for name, bad := range map[string]string{"null argv element": `null`, "argv byte not UTF-8": "\"s\xff1\""} {
		t.Run(name, func(t *testing.T) { testRecordsNoOneMayResume(t, bad) })
	}
}

func testRecordsNoOneMayResume(t *testing.T, bad string) {
	withProcessUID(t, 1000)
	set := func(uid string) []byte {
		return []byte(`{"version":1` + uid + `,"sessions":[` +
			`{"alias":"a","pinnedTitle":"pin a","programResume":{"argv":["prog",` + bad + `]}},` +
			`{"alias":"b","pinnedTitle":"pin b","programResume":{"argv":["prog","s-1"]}}],` +
			`"layout":{"left":1,"right":0,"selected":"right","handle":0.3,"open":true}}`)
	}
	want := SessionSet{
		Version:  SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "a", PinnedTitle: "pin a"}, {Alias: "b", PinnedTitle: "pin b"}},
		Layout:   SessionSetLayout{Left: new(1), Right: new(0), Selected: PaneRight, Handle: 0.3, Open: true},
	}
	for _, tt := range []struct {
		parse func([]byte) (SessionSet, error)
		name  string
		uid   string
	}{
		{name: "another user's set", uid: `,"uid":0`, parse: ParseSessionSet},
		{name: "a set with no user", parse: ParseSessionSet},
		{name: "untrusted bytes of this user", uid: `,"uid":1000`, parse: ParseUntrustedSessionSet},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.parse(set(tt.uid))
			if err != nil {
				t.Fatalf("parse = %v, want the tabs and layout kept", err)
			}
			if !sameSessionSet(got, want) {
				t.Errorf("parse = %+v, want %+v", got, want)
			}
		})
	}
	t.Run("this user's set", func(t *testing.T) {
		if got, err := ParseSessionSet(set(`,"uid":1000`)); !errors.Is(err, ErrInvalidSessionSet) {
			t.Errorf("ParseSessionSet = %+v, %v; want the malformed record refused", got, err)
		}
	})
}
