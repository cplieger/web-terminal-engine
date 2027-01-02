package terminalwire_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
	"github.com/cplieger/web-terminal-engine/v6/terminalwire"
)

// rights is the guard of a server whose keys name what they may do: "view+tabs".
type rights struct{}

const denied errcode.Code = "denied"

func (rights) Codes(httpwire.Access) []errcode.Code { return []errcode.Code{denied} }

func (rights) Admit(r *http.Request, _ string, a httpwire.Access, _ bool) httpwire.Admission {
	key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p := httpwire.KeyPrincipal("key-"+key, key)
	if a.Scope != "" && !slices.Contains(strings.Split(key, "+"), a.Scope) {
		return httpwire.Refuse(p, &httpwire.Error{Code: denied}, "")
	}
	return httpwire.Admitted(r.Context(), p, "key")
}

func (rights) MayRead(_ context.Context, p httpwire.Principal, reads []httpwire.Access) ([]bool, error) {
	may := make([]bool, len(reads))
	for i := range reads {
		may[i] = slices.Contains(strings.Split(strings.TrimPrefix(p.Credential(), "key-"), "+"), reads[i].Scope)
	}
	return may, nil
}

func (rights) PersonOf(httpwire.Principal) string { return "" }

type noRate struct{}

func (noRate) Take(string) (time.Duration, bool) { return 0, true }

type server struct {
	t       *testing.T
	m       *terminal.SessionManager
	api     *httpwire.API
	adapter *httpwire.Adapter
}

func newServer(t *testing.T, opts ...terminal.ManagerOption) *server {
	t.Helper()
	access := func(scope string) httpwire.Access {
		return httpwire.Access{Class: httpwire.Scoped, Scope: scope, Schemes: []string{"key"}}
	}
	return newServerFor(t, access, httpwire.Access{Class: httpwire.Key, Schemes: []string{"key"}}, opts...)
}

func newServerFor(t *testing.T, access func(right string) httpwire.Access, lists httpwire.Access, opts ...terminal.ManagerOption) *server {
	t.Helper()
	m := terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler {
		return terminal.NewHandler([]string{"/bin/cat"}, terminal.WithLogger(nil))
	}, append([]terminal.ManagerOption{terminal.WithManagerLogger(nil), terminal.WithCreateRate(terminal.NoCreateRate, 0)}, opts...)...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	adapter, err := terminalwire.Adapter(terminalwire.Config{
		Manager: m, Prefix: "/api", View: access("view"), Tabs: access("tabs"), Screen: access("screen"),
		MayType: func(ctx context.Context) bool {
			return strings.Contains(httpwire.PrincipalOf(ctx).Credential(), "commands")
		},
	})
	if err != nil {
		t.Fatalf("Adapter: %v", err)
	}
	catalog, err := httpwire.NewCatalog(map[errcode.Code]httpwire.Spec{denied: {Status: http.StatusForbidden, PreLookup: true, NoEffect: true, Remediation: "Ask for the right."}})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	mount := make([]string, len(adapter.Endpoints))
	for i := range adapter.Endpoints {
		mount[i] = adapter.Endpoints[i].Name
	}
	table := &httpwire.Table{
		Prefix: "/api", Catalog: catalog,
		Adapters: []httpwire.AdapterUse{{Adapter: adapter, Mount: mount}}, Lists: lists,
	}
	with := []httpwire.Option{
		httpwire.WithSchema([]byte("{}")),
		httpwire.WithHold(func(*http.Request) (func(), *httpwire.Error) { return nil, nil }),
	}
	if lists.Class != httpwire.Public {
		table.Schemes = []httpwire.Scheme{{Name: "key", Kind: httpwire.SchemeBearer}}
		with = append(with, httpwire.WithGuard(rights{}), httpwire.WithKeyRate(noRate{}),
			httpwire.WithCursorOwner(func(p httpwire.Principal) string { return p.Credential() }))
	}
	api, err := httpwire.New(table, nil, with...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = api.Shutdown(context.Background()) })
	return &server{t: t, m: m, api: api, adapter: adapter}
}

func (s *server) request(method, path, key string, body any) *http.Request {
	s.t.Helper()
	var text string
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		text = string(b)
	}
	ctx := httpserver.WithTestAuthorityCovering(s.t.Context(), "example.test", s.api.Table().CredentialNames())
	r := httptest.NewRequestWithContext(ctx, method, "/api"+path, strings.NewReader(text))
	r.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

// call makes a call and reads its answer into into. It answers the status and, for a
// refusal, its code.
func (s *server) call(method, path, key string, body, into any) (status int, code errcode.Code) {
	s.t.Helper()
	w := httptest.NewRecorder()
	s.api.ServeHTTP(w, s.request(method, path, key, body))
	if w.Code >= 400 {
		var e struct {
			Code errcode.Code `json:"code"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
			s.t.Fatalf("%s %s answers %d %q: %v", method, path, w.Code, w.Body, err)
		}
		return w.Code, e.Code
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			s.t.Fatalf("%s %s answers %q: %v", method, path, w.Body, err)
		}
	}
	return w.Code, ""
}

func (s *server) list() terminalwire.TerminalList {
	s.t.Helper()
	var list terminalwire.TerminalList
	if status, code := s.call(http.MethodGet, "/terminals/all", "view", nil, &list); status != http.StatusOK {
		s.t.Fatalf("the list answers %d %s", status, code)
	}
	return list
}

// say lets the program of a terminal, a cat, write text.
func (s *server) say(id terminalwire.ID, text string) {
	s.t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.m.ServeTerminal(w, r, terminal.TerminalID(id))
	}))
	defer srv.Close()
	//nolint:bodyclose // the library closes it
	ws, _, err := websocket.Dial(s.t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		s.t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()
	send(s.t, ws, "\x00"+`{"type":"resize","cols":80,"rows":24}`)
	send(s.t, ws, text+"\n")
	readUntil(s.t, ws, func(msg []byte) bool { return bytes.Contains(msg, []byte("^[")) })
}

func (s *server) create() terminalwire.ID {
	s.t.Helper()
	id := terminalwire.ID(terminal.NewTerminalID())
	var got terminalwire.CreatedTerminal
	if status, code := s.call(http.MethodPost, "/terminals", "tabs", terminalwire.NewTerminal{ID: id}, &got); status != http.StatusCreated || got.ID != id {
		s.t.Fatalf("a create answers %d %s and %q, want 201 and %s", status, code, got.ID, id)
	}
	return id
}

func TestRows_whetherAPageMayKeepLines(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	for _, may := range []bool{false, true} {
		s.m.SetKeptInBrowser(may)
		if got := s.list().KeptInBrowser; got != may {
			t.Errorf("the list says that a page may keep lines: %v, want %v", got, may)
		}
	}
}

// One terminal from its open to its close, each call as a page makes it.
func TestRows_theLifeOfATerminal(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	id, other := s.create(), s.create()
	var again terminalwire.CreatedTerminal
	if status, _ := s.call(http.MethodPost, "/terminals", "tabs", terminalwire.NewTerminal{ID: id}, &again); status != http.StatusCreated || again.ID != id {
		t.Errorf("the same create again answers %d and %s, want the same terminal", status, again.ID)
	}
	if status, _ := s.call(http.MethodPost, "/terminals", "tabs", terminalwire.NewTerminal{ID: terminalwire.ID(terminal.NewTerminalID()), IfNone: true}, &again); status != http.StatusCreated || again.ID != id {
		t.Errorf("a create if none lives answers %d and %s, want %s", status, again.ID, id)
	}
	at := "/terminals/" + string(id)
	first := s.list().Terminals[0]
	if again.Alias == "" || again.Alias != first.Alias {
		t.Errorf("a create answers the name %q, want that of the list, %q", again.Alias, first.Alias)
	}
	for _, step := range []struct {
		path, key string
		body      any
	}{
		{"/rename", "tabs", terminalwire.TerminalName{Name: "build"}},
		{"/hint", "tabs", terminalwire.TerminalHint{Title: "a guess"}},
		{"/seen", "view", terminalwire.TerminalSeen{Program: first.Program, StatusSeq: 1}},
		{"/move", "tabs", terminalwire.TerminalMove{}},
	} {
		if status, code := s.call(http.MethodPost, at+step.path, step.key, step.body, nil); status != http.StatusNoContent {
			t.Errorf("%s answers %d %s, want 204", step.path, status, code)
		}
	}
	list := s.list()
	if len(list.Terminals) != 2 || list.Terminals[0].ID != other || list.Terminals[1].Name != "build" || list.Terminals[1].Title != "build" || list.Restoring || list.NotReady != "" || list.Limit != terminal.DefaultMaxSessions {
		t.Errorf("the list is %+v, want %s and then the named one", list, other)
	}
	if got := list.Terminals[1]; got.Status != terminal.StatusIdle || got.Progress != nil || got.CreatedAt.IsZero() || got.Alias == "" {
		t.Errorf("the row is %+v, want an idle one without a percentage", got)
	}
	if status, code := s.call(http.MethodPost, "/terminals/"+string(other)+"/move", "tabs", terminalwire.TerminalMove{Before: new(terminalwire.ID(terminal.NewTerminalID()))}, nil); code != terminalwire.CodeOrderStale {
		t.Errorf("a move in front of an unknown one answers %d %s, want %s", status, code, terminalwire.CodeOrderStale)
	}
	if status, code := s.call(http.MethodPost, at+"/close", "tabs", nil, nil); status != http.StatusNoContent {
		t.Errorf("the close answers %d %s, want 204", status, code)
	}
	for _, path := range []string{"/close", "/rename"} {
		if status, code := s.call(http.MethodPost, at+path, "tabs", map[string]any{"/rename": terminalwire.TerminalName{}}[path], nil); status != http.StatusNotFound || code != terminalwire.CodeUnknown {
			t.Errorf("%s of a closed terminal answers %d %s, want %s", path, status, code, terminalwire.CodeUnknown)
		}
	}
	if status, code := s.call(http.MethodPost, "/terminals/no-id/close", "tabs", nil, nil); status != http.StatusNotFound || code != "invalid_path" {
		t.Errorf("a broken id answers %d %s, want invalid_path", status, code)
	}
}

// A close that nobody was asked about ends no work, and one that somebody agreed to does.
func TestClose_asksFirst(t *testing.T) {
	t.Parallel()
	var works atomic.Bool
	s := newServer(t, terminal.WithSessionActivity(func(terminal.SessionID) terminal.SessionActivity {
		if works.Load() {
			return terminal.SessionActivity{State: terminal.ActivityWorking, Count: 1}
		}
		return terminal.SessionActivity{}
	}))
	first, second := "/terminals/"+string(s.create())+"/close", "/terminals/"+string(s.create())+"/close"
	shows := func(busy bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if all := s.list().Terminals; !slices.ContainsFunc(all, func(row terminalwire.Terminal) bool { return row.Busy != busy }) {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("the list is %+v, want busy %t", all, busy)
			}
		}
	}
	works.Store(true)
	shows(true)
	if status, code := s.call(http.MethodPost, first+"?if_idle=true", "tabs", nil, nil); status != http.StatusConflict || code != terminalwire.CodeBusy {
		t.Errorf("a close that nobody was asked about answers %d %s, want 409 %s", status, code, terminalwire.CodeBusy)
	}
	if status, code := s.call(http.MethodPost, first, "tabs", nil, nil); status != http.StatusNoContent {
		t.Errorf("a close that somebody agreed to answers %d %s, want 204", status, code)
	}
	works.Store(false)
	shows(false)
	if status, code := s.call(http.MethodPost, second+"?if_idle=true", "tabs", nil, nil); status != http.StatusNoContent {
		t.Errorf("the close of an idle one answers %d %s, want 204", status, code)
	}
}

// Who sees the terminals learns no word of what stands on their screens, and who reads
// one screen changes nothing.
func TestRows_eachAsksForItsRight(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	want := map[string]string{
		"terminals.all": "view", "terminals.seen": "view",
		"terminals.create": "tabs", "terminals.close": "tabs", "terminals.rename": "tabs", "terminals.hint": "tabs", "terminals.move": "tabs",
		"terminals.messages": "screen", "terminals.open": "screen", "terminals.open.check": "screen",
	}
	id := string(s.create())
	rows := slices.DeleteFunc(slices.Clone(s.api.Table().Endpoints), func(ep httpwire.Endpoint) bool { return strings.HasPrefix(ep.Name, "lists.") })
	if len(rows) != len(want) {
		t.Errorf("the table has %d rows, want %d", len(rows), len(want))
	}
	for i := range rows {
		row := &rows[i]
		if passive := strings.HasPrefix(row.Name, "terminals.open") || row.Name == "terminals.seen"; row.Access.Passive != passive {
			t.Errorf("%s is no sign of the person: %v, want %v", row.Name, row.Access.Passive, passive)
		}
		if row.Access.Scope != want[row.Name] {
			t.Errorf("%s asks for %q, want %q", row.Name, row.Access.Scope, want[row.Name])
		}
		for _, right := range []string{"view", "tabs", "screen"} {
			if right == want[row.Name] || row.Kind == httpwire.Socket {
				continue
			}
			if status, code := s.call(row.Method, strings.ReplaceAll(row.Path, "{id}", id), right, nil, nil); code != denied {
				t.Errorf("%s for a key with %q answers %d %s, want %s", row.Name, right, status, code, denied)
			}
		}
	}
}

func TestRows_answerWhatTheyDeclare(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	id := s.create()
	row := func(name, method, path, key string, body any) httpwiretest.Case {
		return httpwiretest.Case{Row: name, Request: s.request(method, path, key, body)}
	}
	at := "/terminals/" + string(id)
	httpwiretest.Contract(t, s.api, []httpwiretest.Case{
		row("terminals.all", http.MethodGet, "/terminals/all", "view", nil),
		row("terminals.messages", http.MethodGet, "/terminals/messages", "screen", nil),
		row("terminals.create", http.MethodPost, "/terminals", "tabs", terminalwire.NewTerminal{ID: terminalwire.ID(terminal.NewTerminalID())}),
		row("terminals.rename", http.MethodPost, at+"/rename", "tabs", terminalwire.TerminalName{Name: "a"}),
		row("terminals.hint", http.MethodPost, at+"/hint", "tabs", terminalwire.TerminalHint{Title: "b"}),
		row("terminals.move", http.MethodPost, at+"/move", "tabs", terminalwire.TerminalMove{}),
		row("terminals.seen", http.MethodPost, at+"/seen", "view", terminalwire.TerminalSeen{Program: "1"}),
		row("terminals.close", http.MethodPost, at+"/close", "tabs", nil),
		row("terminals.close", http.MethodPost, at+"/close", "tabs", nil),
	})
}

func TestRows_theHostIsNotReady(t *testing.T) {
	t.Parallel()
	var why atomic.Pointer[terminal.NotReady]
	why.Store(&terminal.NotReady{Restoring: true, Message: "reading the disk", Reason: terminal.NotReadyInstalling})
	s := newServer(t, terminal.WithReady(why.Load))
	if list := s.list(); !list.Restoring || len(list.Terminals) != 0 {
		t.Errorf("the list is %+v, want that it is restoring", list)
	}
	create := terminalwire.NewTerminal{ID: terminalwire.ID(terminal.NewTerminalID())}
	if status, code := s.call(http.MethodPost, "/terminals", "tabs", create, nil); status != http.StatusServiceUnavailable || code != terminalwire.CodeRestoring {
		t.Errorf("a create answers %d %s, want 503 %s", status, code, terminalwire.CodeRestoring)
	}
	w := httptest.NewRecorder()
	s.api.ServeHTTP(w, s.request(http.MethodPost, "/terminals", "tabs", create))
	if !strings.Contains(w.Body.String(), "reading the disk") || w.Header().Get("Retry-After") != "1" {
		t.Errorf("a create answers %s and Retry-After %q, want the host's words and 1", w.Body, w.Header().Get("Retry-After"))
	}
	if list := s.list(); !list.Restoring || list.NotReady != "reading the disk" || list.NotReadyReason != "installing" {
		t.Errorf("once the host was asked the list is %+v, want its words and its reason", list)
	}
	why.Store(&terminal.NotReady{Reason: terminal.NotReadyFailed})
	w = httptest.NewRecorder()
	s.api.ServeHTTP(w, s.request(http.MethodPost, "/terminals", "tabs", create))
	var refusal struct{ Code, Reason string }
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Code != string(terminalwire.CodeNotReady) || refusal.Reason != "failed" {
		t.Errorf("a create answers %s (%v), want %s with the reason failed", w.Body, err, terminalwire.CodeNotReady)
	}
	if list := s.list(); list.Restoring || list.NotReady == "" || list.NotReadyReason != "failed" {
		t.Errorf("the list is %+v, want the reason failed", list)
	}
}

// Whoever may open the socket reads the terminal. Only who may type changes it.
func TestRows_theSocket(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	id := s.create()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.api.ServeHTTP(w, r.WithContext(httpserver.WithTestAuthorityCovering(r.Context(), r.Host, s.api.Table().CredentialNames())))
	}))
	t.Cleanup(srv.Close)
	address := func(id terminalwire.ID) string {
		return "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/terminals/" + string(id) + "/open"
	}
	dial := func(id terminalwire.ID, key string) (*websocket.Conn, int) {
		//nolint:bodyclose // the library closes it
		ws, resp, err := websocket.Dial(t.Context(), address(id), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, "Origin": {"https://app.example"}}})
		if err != nil {
			if resp == nil {
				t.Fatalf("dial: %v", err)
			}
			return nil, resp.StatusCode
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		return ws, resp.StatusCode
	}
	// resume says hello as a page does and returns the frames up to the answer. The
	// engine reads a client's messages in their order.
	resume := func(ws *websocket.Conn) {
		t.Helper()
		send(t, ws, "\x00"+`{"type":"resume","sessionId":"page","haveThrough":-1}`)
		readUntil(t, ws, func(msg []byte) bool { return len(msg) > 0 && msg[0] == resumeAck })
	}
	reads, types := dialed(t, dial, id, "screen"), dialed(t, dial, id, "screen+commands")
	resume(types)
	resume(reads)
	send(t, reads, "forbidden\n")
	resume(reads)
	send(t, types, "allowed\n")
	shown := readUntil(t, types, func(msg []byte) bool { return bytes.Contains(msg, []byte("allowed")) })
	if bytes.Contains(shown, []byte("forbidden")) {
		t.Error("a caller who may only read has typed into the terminal")
	}
	if _, status := dial(id, "view+tabs"); status != http.StatusForbidden {
		t.Errorf("a socket without the right answers %d, want 403", status)
	}
	if _, status := dial(terminalwire.ID(terminal.NewTerminalID()), "screen"); status != http.StatusNotFound {
		t.Errorf("a socket of an unknown terminal answers %d, want 404", status)
	}
	if status, code := s.call(http.MethodGet, "/terminals/"+string(id)+"/open/check", "screen", nil, nil); status != http.StatusNoContent {
		t.Errorf("the check answers %d %s, want 204", status, code)
	}
}

// A page hears of each list it may read, once the change can be read, and of no other.
func TestRows_theListsMove(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	id := s.create()
	at := func(key string) map[string]string {
		t.Helper()
		var now struct {
			At map[string]string `json:"at"`
		}
		if status, code := s.call(http.MethodGet, "/lists/now?kind="+terminalwire.ListTerminals+"&kind="+terminalwire.ListMessages, key, nil, &now); status != http.StatusOK {
			t.Fatalf("lists.now answers %d %s", status, code)
		}
		return now.At
	}
	before := at("view+screen")
	if only := at("view"); len(before) != 2 || len(only) != 1 || only[terminalwire.ListTerminals] == "" {
		t.Errorf("a page hears of %v, one that may only see the terminals of %v", before, only)
	}
	if status, code := s.call(http.MethodPost, "/terminals/"+string(id)+"/rename", "tabs", terminalwire.TerminalName{Name: "new"}, nil); status != http.StatusNoContent {
		t.Fatalf("the rename answers %d %s", status, code)
	}
	for deadline := time.Now().Add(20 * time.Second); at("view")[terminalwire.ListTerminals] == before[terminalwire.ListTerminals]; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the list does not move")
		}
	}
}

// resumeAck is the first byte of the server's answer to a resume (docs/wire-protocol.md).
const resumeAck = 2

func dialed(t *testing.T, dial func(terminalwire.ID, string) (*websocket.Conn, int), id terminalwire.ID, key string) *websocket.Conn {
	t.Helper()
	ws, status := dial(id, key)
	if ws == nil {
		t.Fatalf("a socket for %q answers %d", key, status)
	}
	return ws
}

func send(t *testing.T, ws *websocket.Conn, text string) {
	t.Helper()
	if err := ws.Write(t.Context(), websocket.MessageBinary, []byte(text)); err != nil {
		t.Fatal(err)
	}
}

// readUntil returns all frames up to the first one that is what the test waits for.
func readUntil(t *testing.T, ws *websocket.Conn, is func(msg []byte) bool) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var all []byte
	for {
		_, msg, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("before the frame came: %v", err)
		}
		if all = append(all, msg...); is(msg) {
			return all
		}
	}
}

// A word of the host's own can hold what a program wrote, which whoever only sees the
// terminals must not read.
func TestRows_aStatusIsOneOfTheEngines(t *testing.T) {
	t.Parallel()
	for word, want := range map[string]terminalwire.TerminalStatus{"input": "input", "hunter2": terminal.StatusIdle} {
		s := newServer(t, terminal.WithStatusClassifier(func(string) (string, bool) { return word, true }))
		id := s.create()
		s.say(id, "\x1b]9;a message\x07")
		var got terminalwire.TerminalMessages
		for deadline := time.Now().Add(20 * time.Second); len(got.Messages) == 0; time.Sleep(5 * time.Millisecond) {
			if status, code := s.call(http.MethodGet, "/terminals/messages", "screen", nil, &got); status != http.StatusOK || time.Now().After(deadline) {
				t.Fatalf("no message: %d %s", status, code)
			}
		}
		if m := got.Messages[0]; m.ID != id || m.Text != "a message" || m.Number != 1 || got.Last != 1 || got.Run == "" {
			t.Errorf("the message is %+v of %+v", m, got)
		}
		if status := s.list().Terminals[0].Status; status != want {
			t.Errorf("the classifier's %q is shown as %q, want %q", word, status, want)
		}
	}
}

// A page that shows the list holds no socket when no terminal is open in it.
func TestAdapter_anOpenPageKeepsTheTerminals(t *testing.T) {
	t.Parallel()
	s := newServer(t, terminal.WithIdleReaper(30*time.Millisecond))
	end := s.adapter.PageOpen("")
	s.create()
	time.Sleep(200 * time.Millisecond) // the idle time, several times over
	if n := len(s.list().Terminals); n != 1 {
		t.Errorf("%d terminals are left while a page is open, want 1", n)
	}
	end()
	for deadline := time.Now().Add(20 * time.Second); len(s.list().Terminals) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the terminal stays when no page is open")
		}
	}
}

// A server where nobody signs in has no rights to name.
func TestRows_openToEverybody(t *testing.T) {
	t.Parallel()
	everybody := httpwire.Access{Class: httpwire.Public}
	s := newServerFor(t, func(string) httpwire.Access { return everybody }, everybody)
	id := s.create()
	if status, code := s.call(http.MethodPost, "/terminals/"+string(id)+"/seen", "", terminalwire.TerminalSeen{Program: "1"}, nil); status != http.StatusNoContent {
		t.Errorf("seen answers %d %s, want 204", status, code)
	}
	if n := len(s.list().Terminals); n != 1 {
		t.Errorf("the list has %d terminals, want 1", n)
	}
}

// The document of an API says of each call what it can answer, and an agent goes by it.
func TestRows_eachNamesItsOwnRefusals(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	of := func(name string) (own []errcode.Code) {
		rows := s.api.Table().Endpoints
		i := slices.IndexFunc(rows, func(ep httpwire.Endpoint) bool { return ep.Name == name })
		for _, code := range rows[i].Errors {
			if strings.HasPrefix(string(code), "terminal") {
				own = append(own, code)
			}
		}
		slices.Sort(own)
		return own
	}
	restoring, stopping, unknown := terminalwire.CodeRestoring, terminalwire.CodeStopping, terminalwire.CodeUnknown
	for name, want := range map[string][]errcode.Code{
		"terminals.all": {stopping}, "terminals.messages": {stopping},
		"terminals.seen": {unknown, restoring, stopping}, "terminals.open": {unknown, restoring, stopping},
		"terminals.move":  {terminalwire.CodeOrderStale, unknown, restoring, stopping},
		"terminals.close": {terminalwire.CodeBusy, terminalwire.CodeCloseUnsaved, unknown, restoring, stopping},
	} {
		if got := of(name); !slices.Equal(got, want) {
			t.Errorf("%s names %v, want %v", name, got, want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/terminals/all", "/terminals/messages"} {
		if status, code := s.call(http.MethodGet, path, "view+screen", nil, nil); status != http.StatusServiceUnavailable || code != stopping {
			t.Errorf("%s of a server that stops answers %d %s, want 503 %s", path, status, code, stopping)
		}
	}
}

// Whoever may type runs commands, so nobody gets that by a line left out.
func TestAdapter_whatItNeeds(t *testing.T) {
	t.Parallel()
	m := newServer(t).m
	yes := func(context.Context) bool { return true }
	for name, tc := range map[string]struct {
		cfg terminalwire.Config
		ok  bool
	}{
		"all of it":                    {terminalwire.Config{Manager: m, MayType: yes, Prefix: "/api"}, true},
		"a table with no prefix":       {terminalwire.Config{Manager: m, MayType: yes}, true},
		"no manager":                   {terminalwire.Config{MayType: yes}, false},
		"nobody says who may type":     {terminalwire.Config{Manager: m}, false},
		"a prefix with a slash behind": {terminalwire.Config{Manager: m, MayType: yes, Prefix: "/api/"}, false},
	} {
		if _, err := terminalwire.Adapter(tc.cfg); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want an adapter: %v", name, err, tc.ok)
		}
	}
}
