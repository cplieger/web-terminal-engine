package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/go/httpserver/v3"
)

// OriginPolicy is the terminal socket's ONLY cross-origin gate: a WebSocket
// handshake is a GET, and net/http.CrossOriginProtection returns early for safe
// methods, so no app-level CSRF middleware ever inspects the upgrade. These
// tests therefore cover both the operator-facing validation and the live
// decision, on BOTH accept sites.

func TestNewOriginPolicy_validation(t *testing.T) {
	tests := map[string]struct {
		entry     string
		wantKey   string // "" = the entry must be reported invalid
		wantWhyNo string
		wantSkip  bool // blank entries are skipped, not reported
	}{
		"plain https":           {entry: "https://embed.example.com", wantKey: "https://embed.example.com"},
		"http with port":        {entry: "http://localhost:7681", wantKey: "http://localhost:7681"},
		"ipv6 literal":          {entry: "https://[::1]:7681", wantKey: "https://[::1]:7681"},
		"uppercase host folded": {entry: "https://EMBED.Example.COM", wantKey: "https://embed.example.com"},
		"uppercase scheme folded": {
			entry: "HTTPS://embed.example.com", wantKey: "https://embed.example.com",
		},
		"default https port dropped": {
			entry: "https://embed.example.com:443", wantKey: "https://embed.example.com",
			wantWhyNo: "a browser omits the default port, so keeping it would match nothing",
		},
		"default http port dropped": {
			entry: "http://embed.example.com:80", wantKey: "http://embed.example.com",
		},
		"non-default port kept": {
			entry: "https://embed.example.com:8443", wantKey: "https://embed.example.com:8443",
		},

		"blank skipped":   {entry: "   ", wantSkip: true},
		"no scheme":       {entry: "embed.example.com", wantWhyNo: "a bare host is not an origin"},
		"scheme-relative": {entry: "//embed.example.com", wantWhyNo: "no scheme"},
		"null":            {entry: "null", wantWhyNo: "sandboxed iframes and file:// pages all send null"},
		"ws scheme":       {entry: "ws://embed.example.com", wantWhyNo: "an Origin is never ws://"},
		"file scheme":     {entry: "file://", wantWhyNo: "no host, and not http(s)"},
		"custom scheme":   {entry: "chrome-extension://abcdef", wantWhyNo: "not http(s)"},
		"trailing path":   {entry: "https://embed.example.com/", wantWhyNo: "an origin has no path"},
		"deeper path":     {entry: "https://embed.example.com/app", wantWhyNo: "an origin has no path"},
		"query":           {entry: "https://embed.example.com?x=1", wantWhyNo: "an origin has no query"},
		"fragment":        {entry: "https://embed.example.com#f", wantWhyNo: "an origin has no fragment"},
		"userinfo":        {entry: "https://user@embed.example.com", wantWhyNo: "an origin has no userinfo"},
		"wildcard host":   {entry: "https://*.example.com", wantWhyNo: "no wildcards, by design"},
		"bare wildcard":   {entry: "*", wantWhyNo: "would mean allow-everything"},
		"wildcard with schema": {
			entry: "https://*", wantWhyNo: "would mean allow-every-https-origin",
		},
		"host only with port": {entry: "embed.example.com:8443", wantWhyNo: "parses as scheme 'embed.example.com'"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, invalid := NewOriginPolicy(tc.entry)

			switch {
			case tc.wantSkip:
				if len(invalid) != 0 {
					t.Errorf("blank entry reported invalid %v; it should be skipped silently", invalid)
				}
				if p.Active() {
					t.Error("a blank entry produced an active policy")
				}
			case tc.wantKey == "":
				if len(invalid) != 1 || invalid[0] != tc.entry {
					t.Errorf("invalid = %v, want [%q] (%s)", invalid, tc.entry, tc.wantWhyNo)
				}
				if p.Active() {
					t.Errorf("an all-invalid list produced an ACTIVE policy; it must collapse to same-origin only")
				}
			default:
				if len(invalid) != 0 {
					t.Fatalf("invalid = %v, want none", invalid)
				}
				if !p.Active() {
					t.Fatal("policy is inactive")
				}
				if _, ok := p.allowed[tc.wantKey]; !ok {
					t.Errorf("key = %v, want %q (%s)", keysOf(p), tc.wantKey, tc.wantWhyNo)
				}
			}
		})
	}
}

func keysOf(p *OriginPolicy) []string {
	out := make([]string, 0, len(p.allowed))
	for k := range p.allowed {
		out = append(out, k)
	}
	return out
}

// TestNewOriginPolicy_mixedList pins the drop-and-report contract: the good
// entries survive, the bad ones come back for the caller to warn about, and a
// blank does not count as bad.
func TestNewOriginPolicy_mixedList(t *testing.T) {
	p, invalid := NewOriginPolicy("https://a.example", "", "nonsense", "https://b.example", "*")
	if !p.Active() {
		t.Fatal("policy inactive despite two valid entries")
	}
	if len(p.allowed) != 2 {
		t.Errorf("allowed = %v, want 2 entries", keysOf(p))
	}
	if len(invalid) != 2 || invalid[0] != "nonsense" || invalid[1] != "*" {
		t.Errorf("invalid = %v, want [nonsense *]", invalid)
	}
}

// TestNewOriginPolicy_dedupes proves two spellings of one origin collapse, so a
// count logged at startup is the number of distinct origins.
func TestNewOriginPolicy_dedupes(t *testing.T) {
	p, invalid := NewOriginPolicy("https://a.example", "https://A.EXAMPLE:443")
	if len(invalid) != 0 {
		t.Fatalf("invalid = %v", invalid)
	}
	if len(p.allowed) != 1 {
		t.Errorf("allowed = %v, want 1 entry", keysOf(p))
	}
}

func TestOriginPolicy_Allows(t *testing.T) {
	active, invalid := NewOriginPolicy("https://embed.example.com", "http://localhost:7681")
	if len(invalid) != 0 {
		t.Fatalf("setup: invalid = %v", invalid)
	}

	tests := map[string]struct {
		policy *OriginPolicy
		host   string
		origin string
		why    string
		want   bool
	}{
		"no origin header is a non-browser client": {
			policy: nil, host: "term.example.com", origin: "", want: true,
			why: "a CLI or probe sends no Origin and the header cannot govern it anyway",
		},
		"same origin, nil policy": {
			policy: nil, host: "term.example.com", origin: "https://term.example.com", want: true,
		},
		"same origin, different case": {
			policy: nil, host: "term.example.com", origin: "https://TERM.example.com", want: true,
		},
		"same host with port": {
			policy: nil, host: "term.example.com:8443", origin: "https://term.example.com:8443", want: true,
		},
		"cross origin refused by nil policy": {
			policy: nil, host: "term.example.com", origin: "https://evil.example", want: false,
			why: "the default must be same-origin only",
		},
		"cross origin allowed by policy": {
			policy: active, host: "term.example.com", origin: "https://embed.example.com", want: true,
		},
		"allowed entry with default port omitted by browser": {
			policy: active, host: "term.example.com", origin: "https://embed.example.com:443", want: true,
		},
		"cross origin not in policy": {
			policy: active, host: "term.example.com", origin: "https://other.example", want: false,
		},
		"right host wrong scheme": {
			policy: active, host: "term.example.com", origin: "http://embed.example.com", want: false,
			why: "http and https are different origins; this is the whole reason a scheme is required",
		},
		"right host wrong port": {
			policy: active, host: "term.example.com", origin: "http://localhost:9999", want: false,
		},
		"suffix of an allowed origin": {
			policy: active, host: "term.example.com", origin: "https://evilembed.example.com", want: false,
			why: "matching is exact, so no suffix or glob confusion",
		},
		"subdomain of an allowed origin": {
			policy: active, host: "term.example.com", origin: "https://x.embed.example.com", want: false,
		},
		"null origin": {
			policy: active, host: "term.example.com", origin: "null", want: false,
			why: "every sandboxed iframe and file:// page sends null",
		},
		"unparseable origin": {
			policy: active, host: "term.example.com", origin: "ht tp://%%", want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/ws", nil)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if got := tc.policy.Allows(r); got != tc.want {
				t.Errorf("Allows(host=%q, origin=%q) = %v, want %v (%s)",
					tc.host, tc.origin, got, tc.want, tc.why)
			}
		})
	}
}

// TestOriginPolicy_acceptOptions pins the one place InsecureSkipVerify is set,
// and that it is NOT set on the default path.
func TestOriginPolicy_acceptOptions(t *testing.T) {
	var inactive *OriginPolicy
	if opts := inactive.acceptOptions(); opts != nil {
		t.Errorf("inactive policy = %+v, want nil so coder/websocket's same-origin check stays the gate", opts)
	}

	empty, _ := NewOriginPolicy("nonsense")
	if opts := empty.acceptOptions(); opts != nil {
		t.Errorf("all-invalid policy = %+v, want nil", opts)
	}

	active, _ := NewOriginPolicy("https://embed.example.com")
	opts := active.acceptOptions()
	if opts == nil || !opts.InsecureSkipVerify {
		t.Fatalf("active policy = %+v, want InsecureSkipVerify (Allows has already decided, exactly)", opts)
	}
}

// --- live decision, through both accept sites -----------------------------

// dialWithOrigin dials url with an Origin header and returns the connection plus
// the refusal status (0 when no response arrived). It closes the response body
// itself — coder/websocket nils it on success but returns a real body on a
// refusal, and returning it would push that obligation onto every caller.
func dialWithOrigin(t *testing.T, url, origin string) (conn *websocket.Conn, status int, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	opts.HTTPHeader.Set("Origin", origin)
	conn, resp, err := websocket.Dial(ctx, url, opts)
	if resp != nil {
		if resp.Body != nil {
			resp.Body.Close()
		}
		status = resp.StatusCode
	}
	return conn, status, err
}

// TestOriginPolicy_handlerSocket exercises the per-session Handler upgrade.
func TestOriginPolicy_handlerSocket(t *testing.T) {
	p, invalid := NewOriginPolicy("https://embed.example.com")
	if len(invalid) != 0 {
		t.Fatalf("setup: invalid = %v", invalid)
	}
	h := NewHandler([]string{"/bin/cat"}, WithOriginPolicy(p), WithLogger(nil))
	defer h.Close()

	mux := http.NewServeMux()
	mux.Handle("/ws", h)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	t.Run("allowed origin connects", func(t *testing.T) {
		ws, _, err := dialWithOrigin(t, wsURL, "https://embed.example.com")
		if err != nil {
			t.Fatalf("dial from an allowed origin failed: %v", err)
		}
		ws.Close(websocket.StatusNormalClosure, "")
	})

	t.Run("foreign origin refused 403", func(t *testing.T) {
		ws, status, err := dialWithOrigin(t, wsURL, "https://evil.example")
		if err == nil {
			ws.Close(websocket.StatusNormalClosure, "")
			t.Fatal("dial from a foreign origin succeeded")
		}
		if status != http.StatusForbidden {
			t.Errorf("status = %d, want 403 (err: %v)", status, err)
		}
	})
}

// TestOriginPolicy_managerUnknownSessionSocket pins that the SessionManager's
// unknown-session upgrade applies the configured origin allowlist: an allowed
// origin reaches the definitive 4004 close, a foreign one is refused before the
// upgrade.
func TestOriginPolicy_managerUnknownSessionSocket(t *testing.T) {
	p, invalid := NewOriginPolicy("https://embed.example.com")
	if len(invalid) != 0 {
		t.Fatalf("setup: invalid = %v", invalid)
	}
	factory := func(SessionID) *Handler { return NewHandler([]string{"/bin/cat"}, WithLogger(nil)) }
	m := NewSessionManager(factory, WithManagerOriginPolicy(p), WithManagerLogger(nil))
	defer shutdownManager(t, m)

	mux := http.NewServeMux()
	mux.Handle("/ws", m.WebSocketHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?session=does-not-exist"

	t.Run("allowed origin reaches the 4004 close", func(t *testing.T) {
		ws, _, err := dialWithOrigin(t, wsURL, "https://embed.example.com")
		if err != nil {
			t.Fatalf("dial from an allowed origin failed: %v", err)
		}
		defer ws.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, _, readErr := ws.Read(ctx)
		if got := websocket.CloseStatus(readErr); got != statusUnknownSession {
			t.Errorf("close status = %d, want %d (the readable unknown-session code)",
				got, statusUnknownSession)
		}
	})

	t.Run("foreign origin refused 403", func(t *testing.T) {
		ws, status, err := dialWithOrigin(t, wsURL, "https://evil.example")
		if err == nil {
			ws.Close(websocket.StatusNormalClosure, "")
			t.Fatal("dial from a foreign origin succeeded")
		}
		if status != http.StatusForbidden {
			t.Errorf("status = %d, want 403 (err: %v)", status, err)
		}
	})
}

// TestOriginPolicy_defaultIsSameOriginOnly is the regression guard for the
// posture a consumer gets by configuring nothing: a foreign origin is refused on
// both sockets even though no policy was ever built.
func TestOriginPolicy_defaultIsSameOriginOnly(t *testing.T) {
	h := NewHandler([]string{"/bin/cat"}, WithLogger(nil))
	defer h.Close()
	factory := func(SessionID) *Handler { return NewHandler([]string{"/bin/cat"}, WithLogger(nil)) }
	m := NewSessionManager(factory, WithManagerLogger(nil))
	defer shutdownManager(t, m)

	mux := http.NewServeMux()
	mux.Handle("/ws", h)
	mux.Handle("/managed", m.WebSocketHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, path := range []string{"/ws", "/managed?session=nope"} {
		t.Run(path, func(t *testing.T) {
			ws, _, err := dialWithOrigin(t,
				"ws"+strings.TrimPrefix(srv.URL, "http")+path, "https://evil.example")
			if err == nil {
				ws.Close(websocket.StatusNormalClosure, "")
				t.Fatal("a foreign origin connected with no policy configured")
			}
		})
	}
}

// TestAcceptWSIsTheOnlyUpgradePath keeps acceptWS the sole websocket.Accept
// caller, which acceptOptions' InsecureSkipVerify depends on. It reads source
// because no runtime assertion can observe a missing call site.
func TestAcceptWSIsTheOnlyUpgradePath(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}

	found := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name) // #nosec G304 -- package's own source, from ReadDir
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if n := strings.Count(string(src), "websocket.Accept("); n > 0 {
			found[name] = n
		}
	}

	want := map[string]int{"origin.go": 1}
	if len(found) != len(want) || found["origin.go"] != want["origin.go"] {
		t.Errorf("websocket.Accept call sites = %v, want %v.\n"+
			"Route every upgrade through acceptWS instead, so the origin policy "+
			"cannot be skipped or silently ignored.", found, want)
	}
}

// TestAcceptWSRefusalIsLogSafe drives hostile Origin and Host values end to end
// into the refusal log. The input is what net/http lets through (bytes from
// 0x80 up, unbounded length), never CR/LF. Here %q already escapes the runes,
// so only the length bound fails without the sanitizer; TestLogSafeHeader
// covers rune stripping directly.
func TestAcceptWSRefusalIsLogSafe(t *testing.T) {
	var buf bytes.Buffer
	h := NewHandler([]string{"/bin/cat"},
		WithLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	defer h.Close()

	mux := http.NewServeMux()
	mux.Handle("/ws", h)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	unsafeRunes := []rune{'\u009b', '\u202e', '\u2028'}
	hostile := "https://evil.example" + string(unsafeRunes) + strings.Repeat("A", 4096)

	ws, status, err := dialWithOrigin(t, wsURL, hostile)
	if err == nil {
		ws.Close(websocket.StatusNormalClosure, "")
		t.Fatal("dial from a hostile origin succeeded")
	}
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (err: %v)", status, err)
	}

	logged := buf.String()
	if logged == "" {
		t.Fatal("the refusal logged nothing, so this test proves nothing about its content")
	}
	// slog writes exactly one trailing newline per record, so a second one means
	// a record was forged.
	if n := strings.Count(logged, "\n"); n != 1 {
		t.Errorf("log holds %d newlines, want exactly 1 (a forged record got through):\n%q", n, logged)
	}
	for _, r := range unsafeRunes {
		if strings.ContainsRune(logged, r) {
			t.Errorf("log carries unsafe rune %U verbatim:\n%q", r, logged)
		}
	}
	// The cap bounds the line: 4096 'A's cannot all survive.
	if strings.Contains(logged, strings.Repeat("A", maxLoggedOriginBytes+4)) {
		t.Errorf("log line is not bounded by maxLoggedOriginBytes=%d:\n%q",
			maxLoggedOriginBytes, logged)
	}
}

// TestLogSafeHeader covers the sanitizer directly, which is where the rune-class
// half of the contract can actually be observed. Asserting it through the log
// line cannot: slog's TextHandler quotes the value, so an unsanitized C1 or bidi
// rune shows up escaped either way (see TestAcceptWSRefusalIsLogSafe).
func TestLogSafeHeader(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		in   string
		want string
	}{
		"ordinary origin is untouched": {
			in:   "https://embed.example.com:8443",
			want: "https://embed.example.com:8443",
		},
		"C1 introducer becomes a space": {
			in:   "https://a\u009bb",
			want: "https://a b",
		},
		"bidi override becomes a space": {
			in:   "https://a\u202eb",
			want: "https://a b",
		},
		"JS line terminator becomes a space": {
			in:   "https://a\u2028b",
			want: "https://a b",
		},
		"CR and LF become spaces": {
			in:   "https://a\r\nlevel=ERROR",
			want: "https://a  level=ERROR",
		},
		"empty stays empty": {in: "", want: ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := logSafeHeader(tc.in); got != tc.want {
				t.Errorf("logSafeHeader(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	t.Run("over-long input is capped with a marker", func(t *testing.T) {
		t.Parallel()
		got := logSafeHeader(strings.Repeat("A", 4096))
		// The preset places its "..." marker OUTSIDE the cap, so the bound is
		// maxLoggedOriginBytes plus the marker.
		if len(got) > maxLoggedOriginBytes+3 {
			t.Errorf("len = %d, want <= %d", len(got), maxLoggedOriginBytes+3)
		}
		if !strings.HasSuffix(got, "...") {
			t.Errorf("got %q, want a truncation marker suffix", got)
		}
	})
}

// TestOriginPolicy_zeroValueIsInactive pins the zero value of an exported type a
// consumer can construct directly. An "active" policy is what licenses
// InsecureSkipVerify on the upgrade — justified only because Allows has already
// made the stronger decision — so a policy that allows nothing beyond
// same-origin must read as inactive and leave the library's own check in place.
// The constructor collapses an empty allowlist to nil for exactly this reason;
// the length test is what makes the hand-built shape agree with it.
func TestOriginPolicy_zeroValueIsInactive(t *testing.T) {
	t.Parallel()
	if (&OriginPolicy{}).Active() {
		t.Error("&OriginPolicy{}.Active() = true; a policy with no allowed origins widens nothing")
	}
	if (&OriginPolicy{}).acceptOptions() != nil {
		t.Error("&OriginPolicy{}.acceptOptions() returned options; an inactive policy must leave the library's same-origin check as the gate")
	}
}

// sessionRequests is one request per session route a page can reach, each with
// what the route does for a page it admits.
func sessionRequests(id SessionID) map[string]struct {
	method, path, body string
	ok                 int
} {
	one := SessionsSubtreePath + string(id)
	return map[string]struct {
		method, path, body string
		ok                 int
	}{
		"list":         {http.MethodGet, SessionsPath, "", http.StatusOK},
		"create":       {http.MethodPost, SessionsPath, "", http.StatusCreated},
		"layout":       {http.MethodGet, SessionsSubtreePath + "layout", "", http.StatusOK},
		"title":        {http.MethodPut, one + "/title", `{"title":"other"}`, http.StatusNoContent},
		"pinned title": {http.MethodPut, one + "/pinned-title", `{"title":"other"}`, http.StatusNoContent},
		"close":        {http.MethodDelete, one, "", http.StatusNoContent},
	}
}

// TestSessionRoutesKeepTheOriginPolicy: another origin's page cannot start,
// close, rename or list a session. A page gets the same answer with and
// without an app's own cross-origin check in front.
func TestSessionRoutesKeepTheOriginPolicy(t *testing.T) {
	policy, invalid := NewOriginPolicy("https://embed.example.com")
	if len(invalid) > 0 {
		t.Fatalf("NewOriginPolicy dropped %v", invalid)
	}
	inFront := map[string]func(http.Handler) http.Handler{
		"engine alone": func(h http.Handler) http.Handler { return h },
		"behind an app's check": func(h http.Handler) http.Handler {
			return httpserver.CrossOrigin(h, nil, httpserver.CrossOriginConfig{
				EveryWrite: true,
				Origins:    func() []string { return []string{"https://embed.example.com", "http://term.example"} },
			})
		},
	}
	origins := map[string]struct {
		origin string
		admits bool
	}{
		"no origin":        {"", true},
		"its own page":     {"http://term.example", true},
		"an added origin":  {"https://embed.example.com", true},
		"another website":  {"https://evil.example", false},
		"a sandboxed page": {"null", false},
	}
	for front, wrap := range inFront {
		for who, o := range origins {
			if front != "engine alone" && o.origin == "" {
				continue // httpserver refuses a write that names no origin, by its own rule
			}
			for route := range sessionRequests("") {
				t.Run(front+", "+who+", "+route, func(t *testing.T) {
					m := NewSessionManager(catFactory, WithManagerOriginPolicy(policy))
					t.Cleanup(func() { shutdownManager(t, m) })
					id, err := m.Create()
					if err != nil {
						t.Fatalf("Create: %v", err)
					}
					before := m.List()
					mux := http.NewServeMux()
					m.MountAPI(mux)
					req := sessionRequests(id)[route]
					r := httptest.NewRequest(req.method, "http://term.example"+req.path, strings.NewReader(req.body))
					if o.origin != "" {
						r.Header.Set("Origin", o.origin)
					}
					rec := httptest.NewRecorder()

					wrap(mux).ServeHTTP(rec, r)

					want := req.ok
					if !o.admits {
						want = http.StatusForbidden
					}
					if rec.Code != want {
						t.Fatalf("%s %s = %d, want %d", req.method, req.path, rec.Code, want)
					}
					if o.admits {
						return
					}
					var refused struct{ Code string }
					if err := json.Unmarshal(rec.Body.Bytes(), &refused); err != nil || refused.Code != string(codeCrossOriginRefused) {
						t.Errorf("refusal body = %q (%v), want the code %s", rec.Body.String(), err, codeCrossOriginRefused)
					}
					if after := m.List(); !reflect.DeepEqual(after, before) {
						t.Errorf("a refused request changed the sessions: %+v, was %+v", after, before)
					}
				})
			}
		}
	}
}

// TestStatusStreamKeepsTheOriginPolicy: another origin's page takes none of the
// stream's few places, neither with an EventSource, which names its Origin, nor with an
// image or a frame, for which a browser sends none (Fetch, "HTTP-network-or-cache fetch")
// but says in Sec-Fetch-Site where the page stands.
func TestStatusStreamKeepsTheOriginPolicy(t *testing.T) {
	policy, _ := NewOriginPolicy("https://embed.example.com")
	m := NewSessionManager(catFactory, WithManagerOriginPolicy(policy))
	t.Cleanup(func() { shutdownManager(t, m) })
	for _, tc := range []struct {
		name, origin, site string
		streams            bool
	}{
		{"another website's EventSource", "https://evil.example", "cross-site", false},
		{"another website's image", "", "cross-site", false},
		{"a frame on a sibling host", "", "same-site", false},
		{"its own page", "", "same-origin", true},
		{"an address typed by hand", "", "none", true},
		{"a program", "", "", true},
		{"an added origin's EventSource", "https://embed.example.com", "cross-site", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Already ended, so a stream that opens returns after its first events.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://term.example"+SessionEventsPath, nil)
			for name, value := range map[string]string{"Origin": tc.origin, "Sec-Fetch-Site": tc.site} {
				if value != "" {
					r.Header.Set(name, value)
				}
			}
			rec := httptest.NewRecorder()

			m.EventsHandler().ServeHTTP(rec, r)

			streams := strings.Contains(rec.Header().Get("Content-Type"), "event-stream")
			if streams != tc.streams || (rec.Code == http.StatusForbidden) == tc.streams {
				t.Errorf("GET %s = %d (%s), want a stream: %v, else 403",
					SessionEventsPath, rec.Code, rec.Header().Get("Content-Type"), tc.streams)
			}
		})
	}
}

// TestHostCheckInFrontStopsRebinding runs docs/security-model.md's recipe: a
// page whose own name points at this server passes every origin check, so only
// the list of names in front refuses it.
func TestHostCheckInFrontStopsRebinding(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	mux := http.NewServeMux()
	m.MountAPI(mux)
	hosts, refused := httpserver.ParseHostSetting("ALLOWED_HOSTS", []string{"terminal.example.com"},
		httpserver.WithDirectHosts(true))
	if len(refused.Setting) > 0 {
		t.Fatalf("ParseHostSetting refused entries %v", refused.Setting)
	}
	app := hosts.Middleware(httpserver.WriteError)(mux)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, WSPath + "?session=0123"},
		{http.MethodPost, SessionsPath},
		{http.MethodGet, SessionsPath},
		{http.MethodGet, SessionEventsPath},
	} {
		r := httptest.NewRequest(route.method, "http://evil.example:7681"+route.path, nil)
		r.Header.Set("Origin", "http://evil.example:7681")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "host_not_allowed") {
			t.Errorf("%s %s for a rebound name = %d %s, want 403 host_not_allowed", route.method, route.path, rec.Code, rec.Body)
		}
	}
	for _, host := range []string{"terminal.example.com", "localhost:7681", "192.0.2.7:7681"} {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+SessionsPath, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s at %s = %d, want 200", SessionsPath, host, rec.Code)
		}
	}
	if got := len(m.List()); got != 0 {
		t.Errorf("the rebound page left %d session(s), want 0", got)
	}
}
