//go:build unix

package terminal

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cplieger/go/httpserver/v3"
)

// The attach line's message and LogID's cut are contracts operators' log
// queries key on, so they are spelled here, not read from the code.
const (
	wantAttachMsg = "terminal attach attempt"
	// attachSessionID is long enough that LogID must cut it.
	attachSessionID = "0123456789abcdef0123456789abcdef" // gitleaks:allow
	// wantAttachSession is LogID's documented cut: 8 bytes and an ellipsis.
	wantAttachSession = "01234567\u2026"
)

func attachRecords(rec *recordingHandler) []struct {
	attrs map[string]string
	level slog.Level
} {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var out []struct {
		attrs map[string]string
		level slog.Level
	}
	for _, r := range rec.records {
		if r.Message != wantAttachMsg {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		out = append(out, struct {
			attrs map[string]string
			level slog.Level
		}{attrs, r.Level})
	}
	return out
}

// attachServer serves a manager's routes through mw, behind httpserver's
// request logging, which mints the request id the line carries.
func attachServer(t *testing.T, mw func(http.Handler) http.Handler, opts ...ManagerOption) *httptest.Server {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithManagerLogger(nil)}, opts...)...)
	t.Cleanup(func() { shutdownManager(t, m) })
	mux := http.NewServeMux()
	m.MountAPI(mux)
	srv := httptest.NewServer(httpserver.Logging(httpserver.WithLogger(slog.New(slog.DiscardHandler)))(mw(mux)))
	t.Cleanup(srv.Close)
	return srv
}

func handshake(t *testing.T, srv *httptest.Server, path, session string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path+"?session="+session, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==") // RFC 6455 section 1.3's sample, gitleaks:allow
	req.Header.Set("Origin", srv.URL)
	return req
}

func sendHandshake(t *testing.T, srv *httptest.Server, req *http.Request) int {
	t.Helper()
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestAttachLog_recordsTheAttemptFields(t *testing.T) {
	t.Run("caller resolver", func(t *testing.T) {
		rec := &recordingHandler{}
		srv := attachServer(t, AttachLog(slog.New(rec), func(*http.Request) string { return "203.0.113.9" }))
		resp, err := srv.Client().Do(handshake(t, srv, WSPath, attachSessionID))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()

		lines := attachRecords(rec)
		if len(lines) != 1 {
			t.Fatalf("%d attach lines, want 1", len(lines))
		}
		got := lines[0]
		if got.level != slog.LevelInfo {
			t.Errorf("level = %v, want INFO", got.level)
		}
		if got.attrs["session"] != wantAttachSession {
			t.Errorf("session = %q, want %q", got.attrs["session"], wantAttachSession)
		}
		if got.attrs["client_ip"] != "203.0.113.9" {
			t.Errorf("client_ip = %q, want the resolver's answer verbatim", got.attrs["client_ip"])
		}
		if want := resp.Header.Get(httpserver.HeaderRequestID); want == "" || got.attrs["request_id"] != want {
			t.Errorf("request_id = %q, want the response's %s %q", got.attrs["request_id"], httpserver.HeaderRequestID, want)
		}
		if len(got.attrs) != 3 {
			t.Errorf("attrs = %v, want exactly session, client_ip and request_id", got.attrs)
		}
		for k, v := range got.attrs {
			if strings.Contains(v, attachSessionID) {
				t.Errorf("attr %s = %q carries the whole session id", k, v)
			}
		}
	})

	// A nil resolver trusts no forwarding header: the peer address is logged.
	t.Run("nil resolver", func(t *testing.T) {
		rec := &recordingHandler{}
		srv := attachServer(t, AttachLog(slog.New(rec), nil))
		req := handshake(t, srv, WSPath, attachSessionID)
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		sendHandshake(t, srv, req)

		lines := attachRecords(rec)
		if len(lines) != 1 {
			t.Fatalf("%d attach lines, want 1", len(lines))
		}
		if got := lines[0].attrs["client_ip"]; got != "127.0.0.1" {
			t.Errorf("client_ip = %q, want the peer 127.0.0.1", got)
		}
	})

	// Run under -race: applying one middleware value must write no shared state.
	t.Run("one value applied concurrently", func(t *testing.T) {
		mw := AttachLog(slog.New(slog.DiscardHandler), nil)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { mw(http.NotFoundHandler()) })
		}
		wg.Wait()
	})
}

func TestAttachLog_recordsAnAttemptAGateRefuses(t *testing.T) {
	for name, status := range map[string]int{"host refused": http.StatusForbidden, "unauthenticated": http.StatusUnauthorized, "throttled": http.StatusTooManyRequests} {
		t.Run(name, func(t *testing.T) {
			rec := &recordingHandler{}
			gate := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
			srv := httptest.NewServer(AttachLog(slog.New(rec), nil)(gate))
			t.Cleanup(srv.Close)
			if got := sendHandshake(t, srv, handshake(t, srv, WSPath, attachSessionID)); got != status {
				t.Fatalf("status = %d, want the gate's %d", got, status)
			}
			lines := attachRecords(rec)
			if len(lines) != 1 {
				t.Fatalf("%d attach lines for an attempt the gate refused, want 1", len(lines))
			}
			if got := lines[0].attrs["session"]; got != wantAttachSession {
				t.Errorf("session = %q, want %q", got, wantAttachSession)
			}
		})
	}
}

func TestAttachLog_onlyTheWebSocketPath(t *testing.T) {
	for _, path := range []string{WSPath + "/", WSPath + "x", SessionsPath, "/"} {
		t.Run(strings.ReplaceAll(path, "/", "_"), func(t *testing.T) {
			rec := &recordingHandler{}
			var reached atomic.Bool
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached.Store(true)
				w.WriteHeader(http.StatusNoContent)
			})
			srv := httptest.NewServer(AttachLog(slog.New(rec), nil)(next))
			t.Cleanup(srv.Close)
			sendHandshake(t, srv, handshake(t, srv, path, attachSessionID))
			if n := len(attachRecords(rec)); n != 0 {
				t.Errorf("%d attach lines for an upgrade to %s, want 0", n, path)
			}
			if !reached.Load() {
				t.Error("next was not called")
			}
		})
	}
}

// wroteSpy's Unwrap lets the WebSocket library reach the hijacker underneath.
type wroteSpy struct {
	http.ResponseWriter
	wrote *atomic.Bool
}

func (s wroteSpy) WriteHeader(code int) {
	s.wrote.Store(true)
	s.ResponseWriter.WriteHeader(code)
}

func (s wroteSpy) Unwrap() http.ResponseWriter { return s.ResponseWriter }

type orderHandler struct {
	wrote *atomic.Bool
	seen  chan bool
}

func (orderHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h orderHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == wantAttachMsg {
		h.seen <- h.wrote.Load()
	}
	return nil
}

func (h orderHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h orderHandler) WithGroup(string) slog.Handler      { return h }

func TestAttachLog_loggedBeforeTheUpgrade(t *testing.T) {
	for name, live := range map[string]bool{"live session": true, "unknown session": false} {
		t.Run(name, func(t *testing.T) {
			wrote := new(atomic.Bool)
			lg := orderHandler{wrote: wrote, seen: make(chan bool, 1)}
			m := NewSessionManager(catFactory, WithManagerLogger(nil))
			t.Cleanup(func() { shutdownManager(t, m) })
			mux := http.NewServeMux()
			m.MountAPI(mux)
			h := AttachLog(slog.New(lg), nil)(mux)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(wroteSpy{w, wrote}, r)
			}))
			t.Cleanup(srv.Close)

			id := SessionID(attachSessionID)
			if live {
				var err error
				if id, err = m.Create(); err != nil {
					t.Fatal(err)
				}
			}
			dialWS(t, "ws"+strings.TrimPrefix(srv.URL, "http")+WSPath+"?session="+string(id))

			select {
			case before := <-lg.seen:
				if before {
					t.Error("the attach line was logged after the response status was written, want before the upgrade")
				}
			default:
				t.Fatal("an upgraded attach left no attach line")
			}
			if !wrote.Load() {
				t.Fatal("the spy saw no status written; the ordering check above proves nothing")
			}
		})
	}
}

// TestAttachLog_matchesTheLibraryUpgradeHeaders: the line is logged exactly
// when coder/websocket's Accept (v1.8.16 verifyClientRequest) accepts the
// Connection and Upgrade headers: each holds its token in any field line, as a
// comma-list element, trimmed, compared case-insensitively. Every other part
// of the handshake is valid, so the handshake's 101 is the second oracle.
func TestAttachLog_matchesTheLibraryUpgradeHeaders(t *testing.T) {
	cases := map[string]struct {
		upgrade    []string
		connection []string
		want       bool
	}{
		"canonical":                    {[]string{"websocket"}, []string{"Upgrade"}, true},
		"connection comma list":        {[]string{"websocket"}, []string{"keep-alive, Upgrade"}, true},
		"upgrade comma list":           {[]string{"h2c, websocket"}, []string{"upgrade"}, true},
		"repeated field lines":         {[]string{"h2c", "websocket"}, []string{"keep-alive", "Upgrade"}, true},
		"padded and mixed case":        {[]string{"  WebSocket  "}, []string{" UPGRADE "}, true},
		"empty list elements":          {[]string{" , websocket"}, []string{",, upgrade ,"}, true},
		"upgrade only":                 {[]string{"websocket"}, nil, false},
		"connection only":              {nil, []string{"Upgrade"}, false},
		"neither":                      {nil, nil, false},
		"upgrade token superstring":    {[]string{"websocket-v2"}, []string{"Upgrade"}, false},
		"connection token superstring": {[]string{"websocket"}, []string{"upgrader"}, false},
		"another protocol":             {[]string{"h2c"}, []string{"Upgrade"}, false},
		"tokens joined without comma":  {[]string{"websocket h2c"}, []string{"keep-alive upgrade"}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recordingHandler{}
			srv := attachServer(t, AttachLog(slog.New(rec), nil))
			req := handshake(t, srv, WSPath, attachSessionID)
			req.Header.Del("Upgrade")
			req.Header.Del("Connection")
			for _, v := range tc.upgrade {
				req.Header.Add("Upgrade", v)
			}
			for _, v := range tc.connection {
				req.Header.Add("Connection", v)
			}
			status := sendHandshake(t, srv, req)

			if logged := len(attachRecords(rec)) == 1; logged != tc.want {
				t.Errorf("attach line logged = %v, want %v", logged, tc.want)
			}
			if upgraded := status == http.StatusSwitchingProtocols; upgraded != tc.want {
				t.Errorf("handshake status %d (upgraded=%v), want upgraded=%v: the library's header rule moved", status, upgraded, tc.want)
			}
		})
	}
}

// A refusal after the header check still saw the session id presented.
func TestAttachLog_recordsARefusedHandshake(t *testing.T) {
	cases := map[string]struct {
		edit   func(*http.Request)
		status int
	}{
		"foreign origin": {func(r *http.Request) { r.Header.Set("Origin", "https://attacker.example") }, http.StatusForbidden},
		"no key":         {func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") }, http.StatusBadRequest},
		"old version":    {func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "8") }, http.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recordingHandler{}
			srv := attachServer(t, AttachLog(slog.New(rec), nil))
			req := handshake(t, srv, WSPath, attachSessionID)
			tc.edit(req)
			if got := sendHandshake(t, srv, req); got != tc.status {
				t.Fatalf("status = %d, want %d", got, tc.status)
			}
			if n := len(attachRecords(rec)); n != 1 {
				t.Errorf("%d attach lines for a refused handshake, want 1", n)
			}
		})
	}
}

func TestAttachLog_off(t *testing.T) {
	t.Run("route without the middleware", func(t *testing.T) {
		rec := &recordingHandler{}
		srv := attachServer(t, func(h http.Handler) http.Handler { return h }, WithManagerLogger(slog.New(rec)))
		sendHandshake(t, srv, handshake(t, srv, WSPath, attachSessionID))
		if n := len(attachRecords(rec)); n != 0 {
			t.Errorf("%d attach lines in the manager logger, want 0: the route logs no attach itself", n)
		}
	})

	// Not parallel: it swaps the process-wide default logger.
	t.Run("nil logger", func(t *testing.T) {
		def := &recordingHandler{}
		prev := slog.Default()
		slog.SetDefault(slog.New(def))
		t.Cleanup(func() { slog.SetDefault(prev) })

		next := http.NewServeMux()
		if got := AttachLog(nil, nil)(next); got != http.Handler(next) {
			t.Errorf("AttachLog(nil, nil) wrapped next as %T, want next unchanged", got)
		}
		srv := attachServer(t, AttachLog(nil, nil))
		sendHandshake(t, srv, handshake(t, srv, WSPath, attachSessionID))
		if n := len(attachRecords(def)); n != 0 {
			t.Errorf("%d attach lines in slog.Default() with a nil logger, want 0", n)
		}
	})
}
