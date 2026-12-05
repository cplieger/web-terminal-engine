//go:build linux

package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// unstartedResumeHandler is a session holding rec that never starts.
func unstartedResumeHandler(t *testing.T, s *sessionSaver, rec *ProgramResume) *Handler {
	t.Helper()
	h := NewHandler([]string{"/bin/true"}, WithLogger(nil), WithProgramResume(true))
	h.resume.attachSaver(s.changed, s.saved.Load)
	if rec != nil {
		c := rec.clone()
		h.resume.rec = &c
	}
	return h
}

// assertReadersMatchStored checks each handler's ProgramResume against the
// record the committed set's bytes hold for its alias, none when left out.
func assertReadersMatchStored(t *testing.T, set SessionSet, handlers map[string]*Handler) {
	t.Helper()
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	var stored SessionSet
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	for alias, h := range handlers {
		want, _ := recordOf(stored, alias)
		got, ok := h.ProgramResume()
		switch {
		case want == nil && ok:
			t.Errorf("%s: ProgramResume() holds %q; the stored set holds no record for it", alias, got.Argv[0])
		case want != nil && (!ok || !slices.Equal(got.Argv, want.Argv) || got.Cwd != want.Cwd):
			t.Errorf("%s: ProgramResume() = %v (argv[0] %q); the stored set holds argv[0] %q", alias, ok, firstArg(got), want.Argv[0])
		}
	}
}

func firstArg(r ProgramResume) string {
	if len(r.Argv) == 0 {
		return ""
	}
	return r.Argv[0]
}

// TestSessionSetSave_publishesTheSerializedRecords: what a session publishes
// once a save returned nil is the record the saved bytes hold for it: none
// for a session past the session cap, a record the byte fit dropped or an
// undrained reader, and not a token callback's edit of its copy.
func TestSessionSetSave_publishesTheSerializedRecords(t *testing.T) {
	newSaver := func(resume func(SessionInfo) string) *sessionSaver {
		return newSessionSaver(&managerConfig{
			save:   func(context.Context, SessionSet) error { return nil },
			logger: slog.New(slog.DiscardHandler), saveResume: resume,
		})
	}
	build := func(t *testing.T, s *sessionSaver, n int, rec ProgramResume) ([]listItem, map[string]*Handler) {
		t.Helper()
		items := make([]listItem, n)
		handlers := make(map[string]*Handler, n)
		for i := range items {
			alias := fmt.Sprintf("alias-%03d", i)
			h := unstartedResumeHandler(t, s, &rec)
			items[i] = listItem{handler: h, info: SessionInfo{ID: SessionID(fmt.Sprintf("id-%03d", i)), Alias: alias}, rank: i}
			handlers[alias] = h
		}
		return items, handlers
	}
	commitJob := func(t *testing.T, s *sessionSaver, items []listItem, undrained map[*Handler]bool) SessionSet {
		t.Helper()
		m := &SessionManager{saver: s}
		var cleanExit []bool
		list := finishList(items, &cleanExit)
		job := m.saveJobOf(list, cleanExit, items, PaneLayout{Selected: PaneLeft, Handle: 0.5}, nil, undrained)
		if err := s.commit(1, job, false); err != nil {
			t.Fatal(err)
		}
		return job.set
	}

	t.Run("past the session cap", func(t *testing.T) {
		s := newSaver(nil)
		items, handlers := build(t, s, MaxSessionSetSessions+1, ProgramResume{Argv: []string{"prog"}})
		set := commitJob(t, s, items, nil)
		if len(set.Sessions) != MaxSessionSetSessions {
			t.Fatalf("saved %d sessions, want %d", len(set.Sessions), MaxSessionSetSessions)
		}
		assertReadersMatchStored(t, set, handlers)
	})
	t.Run("dropped by the byte fit", func(t *testing.T) {
		s := newSaver(nil)
		items, handlers := build(t, s, MaxSessionSetSessions, ProgramResume{Argv: []string{"prog", strings.Repeat("<", 4000)}})
		set := commitJob(t, s, items, nil)
		if rec, _ := recordOf(set, fmt.Sprintf("alias-%03d", MaxSessionSetSessions-1)); rec != nil {
			t.Fatal("the fit kept the last record; the case needs it dropped")
		}
		assertReadersMatchStored(t, set, handlers)
	})
	t.Run("token callback edits its copy", func(t *testing.T) {
		s := newSaver(func(info SessionInfo) string {
			if info.ProgramResume != nil {
				info.ProgramResume.Argv[0] = "edited"
			}
			return "token"
		})
		items, handlers := build(t, s, 2, ProgramResume{Argv: []string{"prog"}})
		assertReadersMatchStored(t, commitJob(t, s, items, nil), handlers)
	})
	t.Run("undrained reader", func(t *testing.T) {
		s := newSaver(nil)
		items, handlers := build(t, s, 2, ProgramResume{Argv: []string{"prog"}})
		commitJob(t, s, items, nil)
		set := commitJob(t, s, items, map[*Handler]bool{items[0].handler: true})
		assertReadersMatchStored(t, set, handlers)
	})
}

// TestSessionSetSave_seedUnpublishedUntilSaved: a session created holding a
// record shows none while no save holding it returned nil; a restored one
// shows its stored entry, deadline included, until then.
func TestSessionSetSave_seedUnpublishedUntilSaved(t *testing.T) {
	t.Run("host-built seed", func(t *testing.T) {
		setSaveRetry(t, 50*time.Millisecond)
		l := newSaveLog()
		l.fail.Store(true)
		m := savingManager(t, l)
		t.Cleanup(func() { l.fail.Store(false) })
		info, err := m.CreateWith(CreateSpec{Alias: "alias-b", Build: resumeFactory(t, WithRestoredProgram(ProgramResume{Argv: []string{"b"}}))})
		if err != nil {
			t.Fatal(err)
		}
		h := handlerOf(t, m, info.ID)
		l.awaitCall(t, "after the create", holdsTab("alias-b"))
		if info.ProgramResume != nil {
			t.Errorf("CreateWith = %+v before any save held it", info.ProgramResume)
		}
		if rec := listedInfo(t, m, info.ID).ProgramResume; rec != nil {
			t.Errorf("List = %+v before any save held it", rec)
		}
		assertNoResume(t, h)
		l.fail.Store(false)
		l.awaitSaved(t, "holding b", func(s SessionSet) bool { return holdsArgv(s, "alias-b", "b") })
		awaitResume(t, h, "published once saved", func(r ProgramResume, ok bool) bool { return ok && r.Argv[0] == "b" })
	})
	t.Run("restored seed keeps its deadline", func(t *testing.T) {
		l := newSaveLog()
		l.fail.Store(true)
		m := savingManager(t, l)
		t.Cleanup(func() { l.fail.Store(false) })
		expires := time.Now().Add(time.Hour).Round(0)
		set := SessionSet{UID: ownUID(), Version: SessionSetVersion, Sessions: []SessionSetEntry{
			{Alias: "alias-a", ProgramResume: &ProgramResume{Argv: []string{"a"}, Expires: expires}},
		}, Layout: SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5}}
		res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
			return CreateSpec{Alias: e.Alias, Build: resumeFactory(t, WithRestoredProgram(*e.ProgramResume))}, true
		})
		if err != nil || len(res.Restored) != 1 {
			t.Fatalf("RestoreSessionSet = %+v, %v", res, err)
		}
		got, ok := handlerOf(t, m, res.Restored[0].Info.ID).ProgramResume()
		if !ok || got.Argv[0] != "a" || !got.Expires.Equal(expires) {
			t.Fatalf("ProgramResume() = %+v, %v before any save; want the stored record expiring %v", got, ok, expires)
		}
	})
}

// installingStore is a save that writes its set, then may report an error.
type installingStore struct {
	installed []SessionSet
	mu        sync.Mutex
	failAfter bool
}

func (s *installingStore) save(_ context.Context, set SessionSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installed = append(s.installed, set)
	if s.failAfter {
		s.failAfter = false
		return errors.New("rename landed, sync failed")
	}
	return nil
}

func (s *installingStore) last() SessionSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.installed[len(s.installed)-1]
}

// TestSessionSetSave_uncertainWriteIsRewritten: a save that installed its set
// and then failed leaves nothing known on disk, so DELETE of the tab it added
// answers 204 only after a set without it was written.
func TestSessionSetSave_uncertainWriteIsRewritten(t *testing.T) {
	setSaveRetry(t, 200*time.Millisecond)
	st := &installingStore{}
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(st.save, nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-y"}); err != nil {
		t.Fatal(err)
	}
	holds := func(set SessionSet, alias string) bool {
		return slices.ContainsFunc(set.Sessions, func(e SessionSetEntry) bool { return e.Alias == alias })
	}
	deadline := time.Now().Add(waitPatience)
	for {
		st.mu.Lock()
		n := len(st.installed)
		st.mu.Unlock()
		if n > 0 && holds(st.last(), "alias-y") && !holds(st.last(), "alias-x") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("[alias-y] never saved")
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.mu.Lock()
	st.failAfter = true
	st.mu.Unlock()
	x, err := m.CreateWith(CreateSpec{Alias: "alias-x"})
	if err != nil {
		t.Fatal(err)
	}
	for !holds(st.last(), "alias-x") {
		if time.Now().After(deadline) {
			t.Fatal("[alias-y alias-x] never installed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(x.ID), nil)
	req.SetPathValue("id", string(x.ID))
	rec := httptest.NewRecorder()
	m.handleDelete(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", rec.Code)
	}
	if holds(st.last(), "alias-x") {
		t.Fatalf("DELETE answered 204 while the store still holds the deleted tab: %+v", st.last().Sessions)
	}
}
