package terminal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// gateAnswer is what a client learns from one request.
type gateAnswer struct {
	code, message, retryAfter string
	status                    int
}

func askRoute(t *testing.T, m *SessionManager, method, path string) gateAnswer {
	t.Helper()
	mux := http.NewServeMux()
	m.MountAPI(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, http.NoBody))
	var body struct{ Code, Message string }
	if rec.Code >= http.StatusBadRequest {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s = %d with no envelope: %v", method, path, rec.Code, err)
		}
	}
	return gateAnswer{status: rec.Code, code: body.Code, message: body.Message, retryAfter: rec.Header().Get("Retry-After")}
}

func gateManager(t *testing.T, opts ...ManagerOption) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithManagerLogger(nil)}, opts...)...)
	t.Cleanup(func() { shutdownManager(t, m) })
	return m
}

const layoutPath = SessionsSubtreePath + "layout"

// TestCreateRate_holdsTheRouteAlone pins the burst, what a refused client is told, and
// that neither the host's own creates nor other routes spend from it.
func TestCreateRate_holdsTheRouteAlone(t *testing.T) {
	m := gateManager(t, WithCreateRate(2, 90*time.Second))
	for range 3 {
		if _, err := m.Create(); err != nil {
			t.Fatalf("the host's Create: %v", err)
		}
		if got := askRoute(t, m, http.MethodGet, SessionsPath); got.status != http.StatusOK {
			t.Fatalf("list = %+v", got)
		}
	}
	for i := range 2 {
		if got := askRoute(t, m, http.MethodPost, SessionsPath); got.status != http.StatusCreated {
			t.Fatalf("create %d = %+v, want 201", i+1, got)
		}
	}
	got := askRoute(t, m, http.MethodPost, SessionsPath)
	if got.status != http.StatusTooManyRequests || got.code != "session_rate_limited" || got.retryAfter != "90" {
		t.Errorf("create past the burst = %+v, want 429 session_rate_limited and Retry-After 90", got)
	}
	if n := len(m.List()); n != 5 {
		t.Errorf("%d sessions, want the 5 that were allowed", n)
	}
}

// TestCreateRate_default pins what a manager nobody configured allows, which zero values
// mean too, and that only the named value lifts it.
func TestCreateRate_default(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []ManagerOption
		want int // creates of 8 in a row that pass
	}{
		"no option":   {nil, 6},
		"zero values": {[]ManagerOption{WithCreateRate(0, 0)}, 6},
		"no limit":    {[]ManagerOption{WithCreateRate(NoCreateRate, 0)}, 8},
	} {
		t.Run(name, func(t *testing.T) {
			m := gateManager(t, tc.opts...)
			passed := 0
			for range 8 {
				switch got := askRoute(t, m, http.MethodPost, SessionsPath); got.status {
				case http.StatusCreated:
					passed++
				case http.StatusTooManyRequests:
					if got.retryAfter != "1" {
						t.Errorf("Retry-After = %q, want 1", got.retryAfter)
					}
				default:
					t.Errorf("create = %+v", got)
				}
			}
			if passed != tc.want {
				t.Errorf("%d of 8 creates in a row passed, want %d", passed, tc.want)
			}
		})
	}
}

// TestCreateRate_refills pins that the limit is a rate and no total.
func TestCreateRate_refills(t *testing.T) {
	m := gateManager(t, WithCreateRate(1, 300*time.Millisecond))
	if got := askRoute(t, m, http.MethodPost, SessionsPath); got.status != http.StatusCreated {
		t.Fatalf("first create = %+v", got)
	}
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(20 * time.Millisecond) {
		got := askRoute(t, m, http.MethodPost, SessionsPath)
		if got.status == http.StatusCreated {
			return
		}
		if got.code != "session_rate_limited" || time.Now().After(deadline) {
			t.Fatalf("a later create = %+v, want 201", got)
		}
	}
}

// TestCreateRate_anotherRefusalSpendsNothing pins that a client at the session limit can
// create as soon as there is room.
func TestCreateRate_anotherRefusalSpendsNothing(t *testing.T) {
	m := gateManager(t, WithMaxSessions(1), WithCreateRate(1, time.Hour))
	id, err := m.Create()
	if err != nil {
		t.Fatal(err)
	}
	if got := askRoute(t, m, http.MethodPost, SessionsPath); got.code != "session_limit" {
		t.Fatalf("create at the limit = %+v, want session_limit", got)
	}
	m.Close(id)
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(5 * time.Millisecond) {
		got := askRoute(t, m, http.MethodPost, SessionsPath)
		if got.status == http.StatusCreated {
			return
		}
		if got.code != "session_limit" || time.Now().After(deadline) {
			t.Fatalf("create after there is room = %+v, want 201", got)
		}
	}
}

// TestReady_holdsNewSessions pins what waits while the host is not ready, and what it
// says: a new session always, the layout only for a restore, and no other route.
func TestReady_holdsNewSessions(t *testing.T) {
	restoring := gateAnswer{status: http.StatusServiceUnavailable, code: "session_restoring", message: RestoringMessage, retryAfter: "1"}
	installing := gateAnswer{status: http.StatusServiceUnavailable, code: "session_not_ready", message: "tools installing", retryAfter: "5"}
	slow, slowRestore := installing, restoring
	slow.retryAfter, slowRestore.retryAfter = "20", "20"
	for name, tc := range map[string]struct {
		why            *NotReady
		create, layout gateAnswer
	}{
		"ready":                       {nil, gateAnswer{status: http.StatusCreated}, gateAnswer{status: http.StatusOK}},
		"installing":                  {&NotReady{Message: "tools installing"}, installing, gateAnswer{status: http.StatusOK}},
		"installing for long":         {&NotReady{Message: "tools installing", RetryAfter: 20 * time.Second}, slow, gateAnswer{status: http.StatusOK}},
		"a restore to come":           {&NotReady{Restoring: true}, restoring, restoring},
		"a slow restore to come":      {&NotReady{Restoring: true, RetryAfter: 20 * time.Second}, slowRestore, slowRestore},
		"installing before a restore": {&NotReady{Restoring: true, Message: "tools installing"}, installing, installing},
	} {
		t.Run(name, func(t *testing.T) {
			m := gateManager(t, WithReady(func() *NotReady { return tc.why }))
			if got := askRoute(t, m, http.MethodPost, SessionsPath); got != tc.create {
				t.Errorf("create = %+v, want %+v", got, tc.create)
			}
			if got := askRoute(t, m, http.MethodGet, layoutPath); got != tc.layout {
				t.Errorf("layout = %+v, want %+v", got, tc.layout)
			}
			if got := askRoute(t, m, http.MethodGet, SessionsPath); got.status != http.StatusOK {
				t.Errorf("list = %+v, want 200", got)
			}
			if n := len(m.List()); (n == 1) != (tc.why == nil) {
				t.Errorf("%d sessions after it", n)
			}
		})
	}
}

// TestCreateGate_isAskedWithTheRestoreUnderOneLock pins that a restore which begins after
// the route has asked the host still stops the create.
func TestCreateGate_isAskedWithTheRestoreUnderOneLock(t *testing.T) {
	var m *SessionManager
	m = gateManager(t, WithReady(func() *NotReady {
		m.mu.Lock()
		m.restoring = true // a RestoreSessionSet that begins right now
		m.mu.Unlock()
		return nil
	}))
	got := askRoute(t, m, http.MethodPost, SessionsPath)
	if got.code != "session_restoring" || len(m.List()) != 0 {
		t.Errorf("create = %+v with %d sessions, want session_restoring and none", got, len(m.List()))
	}
}

// TestCreateGate_aRestoreTakesInNoStranger pins the moment between the gate and the
// insertion: a session the route was creating does not land in a set being restored.
func TestCreateGate_aRestoreTakesInNoStranger(t *testing.T) {
	m := gateManager(t, WithMaxSessions(1))
	prev := createStartedHook
	t.Cleanup(func() { createStartedHook = prev })
	createStartedHook = func() {
		m.mu.Lock()
		m.restoring = true // a RestoreSessionSet that begins right now
		m.mu.Unlock()
	}
	got := askRoute(t, m, http.MethodPost, SessionsPath)
	if got.code != "session_restoring" || len(m.List()) != 0 {
		t.Errorf("create = %+v with %d sessions, want session_restoring and none", got, len(m.List()))
	}
	createStartedHook = prev
	m.mu.Lock()
	m.restoring = false
	m.mu.Unlock()
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(5 * time.Millisecond) {
		if got = askRoute(t, m, http.MethodPost, SessionsPath); got.status == http.StatusCreated {
			return // it gave its place back
		}
		if got.code != "session_limit" || time.Now().After(deadline) {
			t.Fatalf("the next create = %+v, want 201", got)
		}
	}
}
