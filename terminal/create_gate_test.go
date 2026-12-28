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

// TestCreateRate_default pins that a manager nobody configured is limited too, and that
// 0 lifts it.
func TestCreateRate_default(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []ManagerOption
		want int
	}{
		"default":  {nil, http.StatusTooManyRequests},
		"no limit": {[]ManagerOption{WithCreateRate(0, 0)}, http.StatusCreated},
	} {
		t.Run(name, func(t *testing.T) {
			m := gateManager(t, tc.opts...)
			var last gateAnswer
			for range defaultCreateBurst + 1 {
				last = askRoute(t, m, http.MethodPost, SessionsPath)
			}
			if last.status != tc.want {
				t.Errorf("create %d in a row = %+v, want %d", defaultCreateBurst+1, last, tc.want)
			}
		})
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
	slow := installing
	slow.retryAfter = "20"
	for name, tc := range map[string]struct {
		why            *NotReady
		create, layout gateAnswer
	}{
		"ready":                       {nil, gateAnswer{status: http.StatusCreated}, gateAnswer{status: http.StatusOK}},
		"installing":                  {&NotReady{Message: "tools installing"}, installing, gateAnswer{status: http.StatusOK}},
		"installing for long":         {&NotReady{Message: "tools installing", RetryAfter: 20 * time.Second}, slow, gateAnswer{status: http.StatusOK}},
		"a restore to come":           {&NotReady{Restoring: true}, restoring, restoring},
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
