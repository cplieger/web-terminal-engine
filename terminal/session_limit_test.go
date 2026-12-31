package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// limitedManager keeps at most n sessions and is shut down with the test.
func limitedManager(t *testing.T, n int, opts ...ManagerOption) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithMaxSessions(n), WithManagerLogger(nil)}, opts...)...)
	t.Cleanup(func() { shutdownManager(t, m) })
	return m
}

func TestSessionLimit_refusesTheOneBeyond(t *testing.T) {
	m := limitedManager(t, 2)
	first, err := m.Create()
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if _, err := m.CreateWith(CreateSpec{}); err != nil {
		t.Fatalf("second create: %v", err)
	}
	if _, err := m.Create(); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("third Create = %v, want ErrSessionLimit", err)
	}
	if n := len(m.List()); n != 2 {
		t.Errorf("%d sessions after the refusal, want 2", n)
	}

	// A closed session's place is free once its processes are gone.
	m.mu.Lock()
	h := m.sessions[first].handler
	m.mu.Unlock()
	m.Close(first)
	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	if err := h.wait(ctx); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if _, err := m.Create(); err != nil {
		t.Errorf("Create after a close = %v, want a session", err)
	}
}

// TestSessionLimit_countsASessionStillEnding: a page that closes and opens tabs in a
// loop would otherwise pile up processes past the limit.
func TestSessionLimit_countsASessionStillEnding(t *testing.T) {
	m := limitedManager(t, 1)
	id, err := m.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	m.mu.Lock()
	h := m.sessions[id].handler
	m.mu.Unlock()
	h.wg.Add(1) // one of its goroutines is not done yet
	m.Close(id)
	if _, err := m.Create(); !errors.Is(err, ErrSessionLimit) {
		t.Errorf("Create while the closed session ends = %v, want ErrSessionLimit", err)
	}
	h.wg.Done()
	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	if err := h.wait(ctx); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if _, err := m.Create(); err != nil {
		t.Errorf("Create after it ended = %v, want a session", err)
	}
}

// TestSessionLimit_aFailedCreateGivesItsPlaceBack: neither a process that does not
// start nor a factory that panics costs a place.
func TestSessionLimit_aFailedCreateGivesItsPlaceBack(t *testing.T) {
	m := limitedManager(t, 1)
	if _, err := m.CreateWith(CreateSpec{Build: func(SessionID) *Handler {
		return NewHandler([]string{"/nonexistent/program"}, WithLogger(nil))
	}}); err == nil || errors.Is(err, ErrSessionLimit) {
		t.Fatalf("create of a missing program = %v, want its start error", err)
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = m.CreateWith(CreateSpec{Build: func(SessionID) *Handler { panic("factory") }})
	}()
	if _, err := m.Create(); err != nil {
		t.Errorf("Create after two failed ones = %v, want a session", err)
	}
}

func TestSessionLimit_holdsUnderManyCreatesAtOnce(t *testing.T) {
	const limit, callers = 3, 24
	m := limitedManager(t, limit)
	var made, refused atomic.Int32
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			switch _, err := m.Create(); {
			case err == nil:
				made.Add(1)
			case errors.Is(err, ErrSessionLimit):
				refused.Add(1)
			default:
				t.Errorf("Create: %v", err)
			}
		})
	}
	wg.Wait()
	if made.Load() != limit || refused.Load() != callers-limit {
		t.Errorf("%d made and %d refused, want %d and %d", made.Load(), refused.Load(), limit, callers-limit)
	}
}

func TestSessionLimit_defaultAndNone(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	if m.maxSessions != 50 {
		t.Errorf("limit without the option = %d, want 50", m.maxSessions)
	}
	for _, n := range []int{0, -1} {
		m := limitedManager(t, n)
		m.mu.Lock()
		m.trackLocked(2 * DefaultMaxSessions)
		m.mu.Unlock()
		_, err := m.buildHandler(nil, createByHost, nil)
		if err != nil {
			t.Errorf("create with WithMaxSessions(%d) = %v, want no limit", n, err)
		}
		m.mu.Lock()
		m.ending = nil
		m.mu.Unlock()
	}
}

// TestSessionLimit_onTheRoute: 409, because the page waits a 503 out and asks again.
func TestSessionLimit_onTheRoute(t *testing.T) {
	m := limitedManager(t, 1)
	if _, err := m.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	rec := httptest.NewRecorder()
	m.handleCreate(rec, httptest.NewRequest(http.MethodPost, "/api/sessions", http.NoBody))
	var body struct {
		Code, Message, Remediation string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if rec.Code != http.StatusConflict || body.Code != "session_limit" {
		t.Errorf("answer = %d %q, want 409 session_limit", rec.Code, body.Code)
	}
	if !strings.Contains(body.Message, "at most 1 ") || body.Remediation == "" {
		t.Errorf("message %q, remediation %q: want the limit named and a way out", body.Message, body.Remediation)
	}
}

// TestSessionLimit_standsInBothLists: a page offers no new tab where the server takes none.
func TestSessionLimit_standsInBothLists(t *testing.T) {
	for limit, header := range map[int]string{3: "3", 0: ""} {
		m := limitedManager(t, limit)
		rec := httptest.NewRecorder()
		m.handleList(rec, httptest.NewRequest(http.MethodGet, "/api/sessions", http.NoBody))
		if got := rec.Header().Get("Session-Limit"); got != header {
			t.Errorf("limit %d: Session-Limit = %q, want %q", limit, got, header)
		}
		if list, err := m.Terminals(); err != nil || list.Limit != limit {
			t.Errorf("limit %d: Terminals() = %+v, %v", limit, list, err)
		}
	}
}

// TestSessionLimit_restoreTakesNoSessionAway: whoever has more tabs than a limit that
// came with an update keeps them, and opens a new one once enough are closed.
func TestSessionLimit_restoreTakesNoSessionAway(t *testing.T) {
	set := SessionSet{Version: SessionSetVersion, Sessions: []SessionSetEntry{
		{Alias: "aaaaaaaaaaaa", PinnedTitle: "one"},
		{Alias: "bbbbbbbbbbbb", PinnedTitle: "two"},
		{Alias: "cccccccccccc", PinnedTitle: "three"},
	}}
	m := limitedManager(t, 2)
	res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Alias: e.Alias, PinnedTitle: e.PinnedTitle}, true
	})
	if err != nil || len(res.Restored) != 3 {
		t.Fatalf("restored %d of 3 (%v)", len(res.Restored), err)
	}
	if _, err := m.Create(); !errors.Is(err, ErrSessionLimit) {
		t.Errorf("Create beyond the limit = %v, want ErrSessionLimit", err)
	}
}

func TestSetIdleReaper_beginsAndEndsWithoutARestart(t *testing.T) {
	t.Parallel()
	m := NewSessionManager(catFactory, WithManagerLogger(nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	create := func() {
		t.Helper()
		if _, err := m.Create(); err != nil {
			t.Fatal(err)
		}
	}
	create()
	m.SetIdleReaper(time.Millisecond)
	for deadline := time.Now().Add(waitPatience); len(m.List()) > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nobody has a page open, and the terminal stays")
		}
	}
	m.SetIdleReaper(0)
	create()
	m.forceIdleSince(time.Now().Add(-time.Hour))
	m.maybeReap()
	if len(m.List()) != 1 {
		t.Error("a terminal ends with the reaper off")
	}
}

func TestSetMaxSessions_opensAndHoldsWithoutARestart(t *testing.T) {
	m := terminalsManager(t, WithMaxSessions(2))
	quiet(m)
	told := make(chan struct{}, 8)
	t.Cleanup(m.OnTerminals(func(list, _ bool) {
		if list {
			told <- struct{}{}
		}
	}))
	openTerminal(t, m)
	openTerminal(t, m)
	hears := func() {
		t.Helper()
		select {
		case <-told:
		case <-time.After(waitPatience):
			t.Fatal("no page hears of the change")
		}
	}
	// limit changes it while nothing else does, so that what a page hears is the limit.
	limit := func(to, want int) {
		t.Helper()
		for len(told) > 0 {
			<-told
		}
		m.SetMaxSessions(to)
		hears()
		if all, err := m.Terminals(); err != nil || all.Limit != want {
			t.Fatalf("the page reads the limit %d, %v, want %d", all.Limit, err, want)
		}
	}
	limit(3, 3)
	openTerminal(t, m)
	limit(1, 1)
	if _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false); !errors.Is(err, ErrSessionLimit) {
		t.Errorf("an open past the lowered limit = %v, want %v", err, ErrSessionLimit)
	}
	if all, _ := m.Terminals(); len(all.Terminals) != 3 {
		t.Errorf("%d terminals are left, want all three", len(all.Terminals))
	}
	limit(-1, 0)
	openTerminal(t, m)
}

func TestSetKeptInBrowser_everyPageHearsOfIt(t *testing.T) {
	m := terminalsManager(t)
	quiet(m)
	told := make(chan struct{}, 8)
	t.Cleanup(m.OnTerminals(func(list, _ bool) {
		if list {
			told <- struct{}{}
		}
	}))
	if all, err := m.Terminals(); err != nil || !all.KeptInBrowser {
		t.Fatalf("a new manager says %v, %v, want that a page may keep lines", all.KeptInBrowser, err)
	}
	for _, may := range []bool{false, true} {
		m.SetKeptInBrowser(may)
		select {
		case <-told:
		case <-time.After(waitPatience):
			t.Fatal("no page hears of the change")
		}
		if all, err := m.Terminals(); err != nil || all.KeptInBrowser != may {
			t.Errorf("the page reads %v, %v, want %v", all.KeptInBrowser, err, may)
		}
	}
}

// A restore takes its time, and no page can show what it has brought back before it is over.
func TestReaper_leavesARestoreAlone(t *testing.T) {
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithIdleReaper(time.Hour))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.Create(); err != nil {
		t.Fatal(err)
	}
	wait := func(on bool) {
		m.mu.Lock()
		m.waitLocked(on, false)
		m.mu.Unlock()
	}
	wait(true)
	m.forceIdleSince(time.Now().Add(-2 * time.Hour))
	m.maybeReap()
	if len(m.List()) != 1 {
		t.Fatal("the reaper took a session out of a restore")
	}
	wait(false)
	m.maybeReap()
	if len(m.List()) != 1 {
		t.Error("nobody had time to open what the restore brought back")
	}
}

// A shorter time counts from when the last page left.
func TestSetIdleReaper_countsTheTimeThatHasPassed(t *testing.T) {
	for name, options := range map[string][]ManagerOption{"from an hour": {WithIdleReaper(time.Hour)}, "from none": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := NewSessionManager(catFactory, append(options, WithManagerLogger(nil))...)
			t.Cleanup(func() { shutdownManager(t, m) })
			if _, err := m.Create(); err != nil {
				t.Fatal(err)
			}
			m.forceIdleSince(time.Now().Add(-10 * time.Minute))
			m.SetIdleReaper(time.Minute) // its own look comes after 30 seconds
			for deadline := time.Now().Add(waitPatience); len(m.List()) > 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("a session that nobody has open for ten minutes stays, with a time of one")
				}
			}
		})
	}
}

func TestSetIdleReaper_afterAShutdownStartsNothing(t *testing.T) {
	m := NewSessionManager(catFactory, WithManagerLogger(nil))
	shutdownManager(t, m)
	m.SetIdleReaper(time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reaperCancel != nil {
		t.Error("a loop runs that nobody ends any more")
	}
}
