package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"
)

// withProcessUID makes the process's real and effective user ids read as uid
// for one test.
func withProcessUID(t *testing.T, uid int) {
	t.Helper()
	old := processUID
	processUID = func() int { return uid }
	t.Cleanup(func() { processUID = old })
	withRealUID(t, uid)
}

// withRealUID makes the process's real user id read as uid for one test.
func withRealUID(t *testing.T, uid int) {
	t.Helper()
	old := processRealUID
	processRealUID = func() int { return uid }
	t.Cleanup(func() { processRealUID = old })
}

// A setuid process does not decide which user a spawned shell runs as (dash
// resets the effective id to the real one), so it owns no user id: its own
// set's records are dropped, and its captures name no user and hold none.
func TestSessionSet_realAndEffectiveUserDiffer(t *testing.T) {
	withProcessUID(t, 0)
	withRealUID(t, 1000)
	rec := ProgramResume{Argv: []string{"prog", "s-1"}}
	data := []byte(`{"version":1,"uid":0,"sessions":[{"alias":"a","exited":true,"programResume":{"argv":["prog","s-1"]}}],` +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`)
	parsed, err := ParseSessionSet(data)
	if err != nil {
		t.Fatal(err)
	}
	if e := parsed.Sessions[0]; e.ProgramResume != nil || e.Exited {
		t.Errorf("ParseSessionSet kept %+v, want a fresh entry", e)
	}
	built := SessionSet{
		UID: new(0), Version: SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "a", ProgramResume: &rec}},
		Layout:   SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5},
	}
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	res, err := m.RestoreSessionSet(t.Context(), &built, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		if e.ProgramResume != nil {
			t.Errorf("plan got the record %+v, want none", e.ProgramResume)
		}
		return CreateSpec{Alias: e.Alias, Build: catFactory}, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want the tab restored", res, err)
	}
	list := []SessionInfo{{ID: "id-0", Alias: "alias-0", ProgramResume: &rec}}
	set := captureSessionSet(list, []bool{false}, PaneLayout{Left: new(SessionID("id-0"))}, nil)
	if set.UID != nil || set.Sessions[0].ProgramResume != nil {
		t.Errorf("captured uid %v and record %+v, want neither", set.UID, set.Sessions[0].ProgramResume)
	}
}

// A record runs as the user who accepted it: a set saved under another user,
// or with no user, restores its tabs and layout with no record.
func TestRestoreSessionSet_recordOfAnotherUser(t *testing.T) {
	withProcessUID(t, 1000)
	rec := ProgramResume{Argv: []string{"prog", "--session", "s-1"}, Cwd: "/srv"}
	for _, tt := range []struct {
		uid     *int
		name    string
		resumes bool
		procUID int
	}{
		{name: "the same user", uid: new(1000), procUID: 1000, resumes: true},
		{name: "saved as root, restored as 1000", uid: new(0), procUID: 1000},
		{name: "saved as 1000, restored as root", uid: new(1000), procUID: 0},
		{name: "no user saved", procUID: 1000},
		{name: "restored with an id that reads negative", uid: new(math.MinInt32), procUID: math.MinInt32},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withProcessUID(t, tt.procUID)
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

// The capture names the process effective user id, and an id that reads
// negative, as one above MaxInt32 does in a 32-bit build, stores no uid.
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
	withProcessUID(t, math.MinInt32)
	if set := captureSessionSet(list, []bool{false}, PaneLayout{}, nil); set.UID != nil {
		t.Errorf("captured uid = %d with a negative user id, want none", *set.UID)
	}
	if _, err := ParseSessionSet([]byte(`{"version":1,"uid":-1,"sessions":[],"layout":{"selected":"left","handle":0.5}}`)); !errors.Is(err, ErrInvalidSessionSet) {
		t.Errorf("ParseSessionSet with uid -1 = %v, want ErrInvalidSessionSet", err)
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

// A record dropped because its set belongs to another user takes its entry's
// Exited with it: the tab and its pane come back as a fresh start.
func TestRestoreSessionSet_foreignRecordKeepsItsTab(t *testing.T) {
	withProcessUID(t, 1000)
	data := []byte(`{"version":1,"uid":0,"sessions":[{"alias":"a"},` +
		`{"alias":"b","exited":true,"programResume":{"argv":["prog","s-1"]}}],` +
		`"layout":{"left":0,"right":1,"selected":"right","handle":0.5,"open":true}}`)
	parsed, err := ParseSessionSet(data)
	if err != nil {
		t.Fatal(err)
	}
	untrusted, err := ParseUntrustedSessionSet(bytes.ReplaceAll(data, []byte(`"uid":0`), []byte(`"uid":1000`)))
	if err != nil {
		t.Fatal(err)
	}
	rec := ProgramResume{Argv: []string{"prog", "s-1"}}
	built := SessionSet{
		UID:      new(0),
		Version:  SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "a"}, {Alias: "b", Exited: true, ProgramResume: &rec}},
		Layout:   SessionSetLayout{Left: new(0), Right: new(1), Selected: PaneRight, Handle: 0.5, Open: true},
	}
	for name, set := range map[string]SessionSet{"parsed": parsed, "untrusted": untrusted, "built": built} {
		t.Run(name, func(t *testing.T) {
			m := NewSessionManager(catFactory)
			t.Cleanup(func() { shutdownManager(t, m) })
			res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
				if e.ProgramResume != nil || e.Exited {
					t.Errorf("plan got %+v, want a fresh entry", e)
				}
				return CreateSpec{Alias: e.Alias, Build: catFactory}, true
			})
			if err != nil || len(res.Restored) != 2 {
				t.Fatalf("RestoreSessionSet = %+v, %v; want both tabs restored", res, err)
			}
			layout := m.PaneLayout()
			if layout.Right == nil || *layout.Right != res.Restored[1].Info.ID || !layout.Open {
				t.Errorf("layout = %+v, want the right pane on the second tab", layout)
			}
		})
	}
}

// A save before the restore keeps another user's entry as a fresh start, not
// as an exited entry no restore would open.
func TestSessionSetSave_pendingForeignEntryStaysFresh(t *testing.T) {
	withProcessUID(t, 1000)
	stored := SessionSet{
		UID: new(0), Version: SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "alias-0", Exited: true, ProgramResume: &ProgramResume{Argv: []string{"zero"}}}},
		Layout:   SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5},
	}
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithPendingRestore(&stored))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
		t.Fatal(err)
	}
	set := l.awaitSaved(t, "the stored entry beside a new session", func(s SessionSet) bool { return len(s.Sessions) == 2 })
	if e := set.Sessions[0]; e.Alias != "alias-0" || e.Exited || e.ProgramResume != nil {
		t.Errorf("saved %+v, want alias-0 as a fresh entry", e)
	}
}
