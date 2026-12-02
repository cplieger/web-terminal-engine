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
