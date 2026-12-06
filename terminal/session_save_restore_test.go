//go:build linux

package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func aliasesOf(set SessionSet) []string {
	out := make([]string, len(set.Sessions))
	for i, e := range set.Sessions {
		out[i] = e.Alias
	}
	return out
}

func aliasAt(set SessionSet, i *int) string {
	if i == nil {
		return ""
	}
	return set.Sessions[*i].Alias
}

// TestSessionSetSave_deferredEntryFollowsAClientReorder: a client order set
// after the restore places the live sessions in the client's order around
// the deferred entry's stored position, and the panes keep their sessions
// through a restart.
func TestSessionSetSave_deferredEntryFollowsAClientReorder(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{
			{Alias: "a"},
			{Alias: "d", ProgramResume: &ProgramResume{Argv: []string{"prog"}}},
			{Alias: "b"},
		},
		Layout: SessionSetLayout{Left: new(0), Right: new(2), Selected: PaneRight, Handle: 0.4, Open: true},
	}
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Alias: e.Alias, Defer: i == 1}, true
	})
	if err != nil || len(res.Restored) != 2 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 2 restored", res, err)
	}
	ids := restoredIDs(res)
	if !m.SetSessionOrder([]SessionID{ids[2], ids[0]}) {
		t.Fatal("SetSessionOrder(b, a) refused")
	}
	want := []string{"b", "d", "a"}
	saved := l.awaitSaved(t, "in the client's order around the deferred entry", func(s SessionSet) bool {
		return slices.Equal(aliasesOf(s), want)
	})
	if left, right := aliasAt(saved, saved.Layout.Left), aliasAt(saved, saved.Layout.Right); left != "a" || right != "b" {
		t.Errorf("saved panes left %q right %q, want a and b", left, right)
	}
	if !holdsArgv(saved, "d", "prog") {
		t.Errorf("saved %+v, want the deferred entry's record", saved)
	}

	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseSessionSet(data)
	if err != nil {
		t.Fatal(err)
	}
	m2 := savingManager(t, newSaveLog())
	res2, err := m2.RestoreSessionSet(t.Context(), &back, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		return specFor(e), true
	})
	if err != nil || len(res2.Restored) != 3 {
		t.Fatalf("restart RestoreSessionSet = %+v, %v; want 3 restored", res2, err)
	}
	alias := make(map[SessionID]string)
	var order []string
	for _, info := range m2.List() {
		alias[info.ID] = info.Alias
		order = append(order, info.Alias)
	}
	if !slices.Equal(order, want) {
		t.Errorf("order after the restart %v, want %v", order, want)
	}
	if lay := m2.PaneLayout(); lay.Left == nil || lay.Right == nil || alias[*lay.Left] != "a" || alias[*lay.Right] != "b" {
		t.Errorf("panes after the restart %+v, want a left and b right", lay)
	}
}

// TestRestoreSessionSet_retryWithNothingRetained: a restore that retained
// nothing for the saves leaves the manager free to restore again.
func TestRestoreSessionSet_retryWithNothingRetained(t *testing.T) {
	own := processUID()
	first := SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "first-0"}, {Alias: "first-1"}}}
	second := SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "second"}}}
	stopAfterFirst := func(cancel context.CancelFunc) RestorePlan {
		return func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
			cancel()
			return specFor(e), true
		}
	}
	for _, tc := range []struct {
		name  string
		saves bool
		first func(m *SessionManager) error
	}{
		{"a manager that does not save, stopped after one entry", false, func(m *SessionManager) error {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := m.RestoreSessionSet(ctx, &first, stopAfterFirst(cancel))
			return err
		}},
		{"a manager that does not save, run to the end", false, func(m *SessionManager) error {
			_, err := m.RestoreSessionSet(t.Context(), &first, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
				return specFor(e), true
			})
			return err
		}},
		{"a saving manager, cancelled before planning an entry", true, func(m *SessionManager) error {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := m.RestoreSessionSet(ctx, &first, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
				t.Error("plan called under a cancelled ctx")
				return CreateSpec{}, false
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newSaveLog()
			var m *SessionManager
			if tc.saves {
				m = savingManager(t, l)
			} else {
				m = NewSessionManager(catFactory, WithManagerLogger(nil))
				t.Cleanup(func() { shutdownManager(t, m) })
			}
			if err := tc.first(m); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("first RestoreSessionSet = %v", err)
			}
			res, err := m.RestoreSessionSet(t.Context(), &second, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
				return specFor(e), true
			})
			if err != nil || len(res.Restored) != 1 {
				t.Fatalf("retry RestoreSessionSet = %+v, %v; want the second set restored", res, err)
			}
			if tc.saves {
				l.awaitSaved(t, "holding the retried set", func(s SessionSet) bool {
					return slices.Equal(aliasesOf(s), []string{"second"})
				})
			}
		})
	}
}

// TestSessionSetSave_failedEntryBesideRestored: an entry whose create failed
// stays saved, record, pin and pane included, when a sibling was restored or
// deferred, so a restart brings it back.
func TestSessionSetSave_failedEntryBesideRestored(t *testing.T) {
	for _, deferLast := range []bool{false, true} {
		name := "beside a restored sibling"
		if deferLast {
			name = "beside a restored and a deferred sibling"
		}
		t.Run(name, func(t *testing.T) {
			l := newSaveLog()
			m := savingManager(t, l)
			own := processUID()
			stored := SessionSet{
				UID: &own, Version: SessionSetVersion,
				Sessions: []SessionSetEntry{
					{Alias: "a"},
					{Alias: "b", PinnedTitle: "pin", ProgramResume: &ProgramResume{Argv: []string{"prog"}}},
					{Alias: "c"},
				},
				Layout: SessionSetLayout{Left: new(0), Right: new(1), Selected: PaneRight, Handle: 0.4, Open: true},
			}
			failing := func(SessionID) *Handler { return NewHandler(missingCmd, WithLogger(nil)) }
			res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
				spec := specFor(e)
				if i == 1 {
					spec.Build = failing
				}
				spec.Defer = deferLast && i == 2
				return spec, true
			})
			if err != nil || len(res.Restored) == 0 || res.Failed != 1 {
				t.Fatalf("RestoreSessionSet = %+v, %v; want a restored entry and 1 failed", res, err)
			}
			if _, err := m.CreateWith(CreateSpec{Alias: "later"}); err != nil {
				t.Fatal(err)
			}
			saved := l.awaitSaved(t, "keeping the failed entry beside a later session", func(s SessionSet) bool {
				return slices.Equal(aliasesOf(s), []string{"a", "b", "c", "later"})
			})
			data, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			back, err := ParseSessionSet(data)
			if err != nil {
				t.Fatal(err)
			}
			if b := back.Sessions[1]; b.PinnedTitle != "pin" || !holdsArgv(back, "b", "prog") {
				t.Errorf("saved b = %+v, want its pin and record", b)
			}
			if right := aliasAt(back, back.Layout.Right); right != "b" {
				t.Errorf("saved right pane %q, want b", right)
			}
		})
	}
}

// TestRestoreSessionSet_planEditsDoNotPublish: while saves are held, a
// restored session reports the stored record, not the plan's edit of its
// copy, and the caller's set is unchanged.
func TestRestoreSessionSet_planEditsDoNotPublish(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	l.hold(t)
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "a", ProgramResume: &ProgramResume{Argv: []string{"prog-a"}}}},
	}
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		e.ProgramResume.Argv[0] = "prog-b"
		spec := specFor(e)
		spec.Build = resumeFactory(t)
		return spec, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 1 restored", res, err)
	}
	h := handlerOf(t, m, res.Restored[0].Info.ID)
	if rec, ok := h.ProgramResume(); !ok || rec.Argv[0] != "prog-a" {
		t.Errorf("ProgramResume() = %+v, %v; want the stored prog-a", rec, ok)
	}
	if infos := m.List(); len(infos) != 1 || infos[0].ProgramResume == nil || infos[0].ProgramResume.Argv[0] != "prog-a" {
		t.Errorf("List() = %+v; want the stored prog-a", infos)
	}
	if got := stored.Sessions[0].ProgramResume.Argv[0]; got != "prog-a" {
		t.Errorf("the caller's set changed to %q", got)
	}
}

// TestRestoreSessionSet_pendingRecordTrimmed: when the pre-restore save
// trimmed a stored record to fit MaxSessionSetBytes, a restore of
// WithPendingRestore's set publishes only the records that save holds.
func TestRestoreSessionSet_pendingRecordTrimmed(t *testing.T) {
	stored := nearCapSet(t)
	last := len(stored.Sessions) - 1
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithPendingRestore(&stored))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.CreateWith(CreateSpec{Alias: "live", PinnedTitle: strings.Repeat("字", maxPinnedTitleRunes)}); err != nil {
		t.Fatal(err)
	}
	saved := l.awaitSaved(t, "the pre-restore save", func(s SessionSet) bool { return len(s.Sessions) == last+2 })
	if !m.saver.awaitSaved(t.Context(), m.saver.gen.Load()) {
		t.Fatal("the pre-restore save did not commit")
	}
	if saved.Sessions[0].ProgramResume == nil || saved.Sessions[last].ProgramResume != nil {
		t.Fatalf("pre-restore save records: first=%v last=%v; want the first only", saved.Sessions[0].ProgramResume != nil, saved.Sessions[last].ProgramResume != nil)
	}
	l.hold(t)
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		spec := specFor(e)
		spec.Defer = i != 0 && i != last
		spec.Build = resumeFactory(t)
		return spec, true
	})
	if err != nil || len(res.Restored) != 2 {
		t.Fatalf("RestoreSessionSet = %d restored, %v; want the first and last entries", len(res.Restored), err)
	}
	for _, r := range res.Restored {
		_, ok := handlerOf(t, m, r.Info.ID).ProgramResume()
		if want := saved.Sessions[r.Index].ProgramResume != nil; ok != want {
			t.Errorf("index %d: ProgramResume ok = %v; want %v, as the last save holds", r.Index, ok, want)
		}
	}
}

// TestRestoreSessionSet_otherSetThanPending: a restore of a set other than
// WithPendingRestore's, of the same length, reports its own records.
func TestRestoreSessionSet_otherSetThanPending(t *testing.T) {
	own := processUID()
	setOf := func(argv string) SessionSet {
		return SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{
			{Alias: "a", ProgramResume: &ProgramResume{Argv: []string{argv}}},
		}}
	}
	pending, other := setOf("pending-a"), setOf("other-a")
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithPendingRestore(&pending))
	t.Cleanup(func() { shutdownManager(t, m) })
	l.hold(t)
	res, err := m.RestoreSessionSet(t.Context(), &other, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		spec := specFor(e)
		spec.Build = resumeFactory(t)
		return spec, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 1 restored", res, err)
	}
	if rec, ok := handlerOf(t, m, res.Restored[0].Info.ID).ProgramResume(); !ok || rec.Argv[0] != "other-a" {
		t.Errorf("ProgramResume() = %+v, %v; want the restored set's other-a", rec, ok)
	}
}

// restoreAll is a RestorePlan creating every entry with a resumable program.
func restoreAll(t *testing.T) RestorePlan {
	return func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		spec := specFor(e)
		spec.Build = resumeFactory(t)
		return spec, true
	}
}

// cancelledRestore runs a restore of set that stops before its first entry.
func cancelledRestore(t *testing.T, m *SessionManager, set *SessionSet) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if res, err := m.RestoreSessionSet(ctx, set, restoreAll(t)); !errors.Is(err, context.Canceled) || len(res.Restored) != 0 {
		t.Fatalf("cancelled RestoreSessionSet = %+v, %v; want nothing restored, context.Canceled", res, err)
	}
}

// TestRestoreSessionSet_reusedSetLonger: a restore stopped before its first
// entry, then retried with the same variable holding more entries, restores
// each entry with its own record.
func TestRestoreSessionSet_reusedSetLonger(t *testing.T) {
	own := processUID()
	rec := func(argv string) *ProgramResume { return &ProgramResume{Argv: []string{argv}} }
	set := SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "a", ProgramResume: rec("prog-a")}}}
	l := newSaveLog()
	m := savingManager(t, l)
	cancelledRestore(t, m, &set)
	set.Sessions = []SessionSetEntry{
		{Alias: "a", ProgramResume: rec("prog-a")},
		{Alias: "b", ProgramResume: rec("prog-b")},
		{Alias: "c", ProgramResume: rec("prog-c")},
	}
	l.hold(t)
	res, err := m.RestoreSessionSet(t.Context(), &set, restoreAll(t))
	if err != nil || len(res.Restored) != 3 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 3 restored", res, err)
	}
	for _, r := range res.Restored {
		want := set.Sessions[r.Index].ProgramResume.Argv[0]
		if got, ok := handlerOf(t, m, r.Info.ID).ProgramResume(); !ok || got.Argv[0] != want {
			t.Errorf("index %d: ProgramResume() = %+v, %v; want %s", r.Index, got, ok, want)
		}
	}
}

// TestRestoreSessionSet_reusedSetOtherUser: a retry with the same variable
// and the same entries, now saved under another user, resumes no record.
func TestRestoreSessionSet_reusedSetOtherUser(t *testing.T) {
	own := processUID()
	set := SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{
		{Alias: "a", ProgramResume: &ProgramResume{Argv: []string{"prog-a"}}},
	}}
	l := newSaveLog()
	m := savingManager(t, l)
	cancelledRestore(t, m, &set)
	set.UID = new(own + 1)
	l.hold(t)
	res, err := m.RestoreSessionSet(t.Context(), &set, restoreAll(t))
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 1 restored", res, err)
	}
	if rec, ok := handlerOf(t, m, res.Restored[0].Info.ID).ProgramResume(); ok {
		t.Errorf("ProgramResume() = %+v; want none for another user's set", rec)
	}
}
