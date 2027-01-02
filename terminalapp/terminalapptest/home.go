// Package terminalapptest drives a built app on terminalapp from outside, as a page, a program
// with an API key and the commands on the server do.
package terminalapptest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/access/totp"
	_ "github.com/cplieger/go/sqlitestore" // brings the driver for Spoil
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// Patience is how long a Home waits for what has to happen.
const Patience = 20 * time.Second

// Password and Username are those of the owner that SetUp makes.
const (
	Username = "owner@example.org"
	Password = "a long and good password"
)

// ticket is what a sign-in goes on with that wants a second factor.
const ticket = "ticket"

// Object is a JSON object.
type Object = map[string]any

// Home is where one app lives, over several starts of it: its data folder, its ports and its
// environment. A test that ends stops it.
type Home struct {
	t       *testing.T
	running *running
	// Dir is DATA_DIR.
	Dir string
	// Base, Plain and Ops are the addresses of the product, the plain and the operations port.
	Base, Plain, Ops string

	binary string
	// Env is added to the environment of each start, "NAME=value".
	Env   []string
	ports []string
	step  int64 // of the last code
}

type running struct {
	cmd  *exec.Cmd
	next chan string
	done chan struct{}
	http *http.Client
	// account is whose page this is, which each call of a page names.
	account string
	log     bytes.Buffer // read it once done is closed
}

// Build compiles the main package of the test's folder without its page (the build tag noui) and
// answers the program. Call it from
// TestMain, and remove its folder there.
func Build(dir string) (binary string, err error) {
	binary = filepath.Join(dir, "app")
	out, err := exec.CommandContext(context.Background(), "go", "build", "-tags", "noui", "-o", binary, ".").CombinedOutput()
	if err != nil {
		_, _ = os.Stderr.Write(out)
	}
	return binary, err
}

// New is a home for the program binary in an empty folder.
func New(t *testing.T, binary string, env ...string) *Home {
	t.Helper()
	h := &Home{t: t, Dir: t.TempDir(), Env: env, binary: binary}
	addr := func(name string) string {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		h.ports = append(h.ports, name+"="+l.Addr().String()) // the same at every start, as in a compose file
		return l.Addr().String()
	}
	h.Base, h.Ops = "https://"+addr("LISTEN_ADDR"), "http://"+addr("OPS_LISTEN_ADDR")
	h.Plain = "http://" + addr("PLAIN_LISTEN_ADDR")
	if err := os.Mkdir(filepath.Join(h.Dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	return h
}

// Spoil changes the app's own file by a statement that has to change one row, while the app
// does not run: what an update or a hand in the file can leave behind.
func (h *Home) Spoil(file, query string, args ...any) {
	h.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(h.Dir, "sqlite-live", file+".db"))
	if err != nil {
		h.t.Fatal(err)
	}
	r, err := db.ExecContext(h.t.Context(), query, args...)
	if err == nil {
		var n int64
		if n, err = r.RowsAffected(); err == nil && n != 1 {
			err = fmt.Errorf("%d rows were changed, want one", n)
		}
	}
	if err = errors.Join(err, db.Close()); err != nil {
		h.t.Fatal(err)
	}
}

// Command is the program with args in this home.
func (h *Home) Command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.WithoutCancel(h.t.Context()), h.binary, args...) //nolint:gosec // G204: what the test has built
	cmd.Env = append(append(append(os.Environ(), h.ports...), "DATA_DIR="+h.Dir, "KEY_PATH=", "ADMIN_SOCKET="+filepath.Join(h.Dir, "run", "s")), h.Env...)
	return cmd
}

// Start starts the app and waits until it serves.
func (h *Home) Start() {
	h.t.Helper()
	h.StartUntil(`"msg":"httpserver.ports.opened"`)
}

// StartUntil starts the app and waits for a line of its log that has text.
func (h *Home) StartUntil(text string) {
	h.t.Helper()
	cmd := h.Command()
	pipe, err := cmd.StderrPipe()
	if err != nil {
		h.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.running = follow(cmd, pipe)
	h.t.Cleanup(h.end)
	h.WaitFor(text)
	h.running.http = h.browser()
}

func follow(cmd *exec.Cmd, log io.Reader) *running {
	r := &running{cmd: cmd, next: make(chan string, 1024), done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for in := bufio.NewScanner(log); in.Scan(); {
			_, _ = r.log.WriteString(in.Text() + "\n")
			select {
			case r.next <- in.Text():
			default:
			}
		}
	}()
	return r
}

func (h *Home) end() {
	if h.running == nil {
		return
	}
	if log := h.Stop(); h.t.Failed() {
		h.t.Logf("the log of the app:\n%s", log)
	}
}

// WaitFor waits for a line of the log that has text, one that has not been waited for before.
func (h *Home) WaitFor(text string) {
	h.t.Helper()
	r := h.running
	for limit := time.After(Patience); ; {
		select {
		case line := <-r.next:
			if strings.Contains(line, text) {
				return
			}
		case <-r.done:
			h.t.Fatalf("the app ended before it said %q:\n%s", text, r.log.String())
		case <-limit:
			h.t.Fatalf("the app never says %q", text)
		}
	}
}

// browser trusts the app's own root and nothing else, and keeps cookies.
func (h *Home) browser() *http.Client {
	h.t.Helper()
	pem, err := os.ReadFile(filepath.Join(h.Dir, "tls-public", "bundle.pem"))
	if err != nil {
		return &http.Client{Timeout: Patience} // the app has none yet, as before its ports are open
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)
	jar, _ := cookiejar.New(nil)
	stays := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &http.Client{Timeout: Patience, Jar: jar, CheckRedirect: stays, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}}
}

// Stop asks the app to end as Docker does, and answers its log. An app that ends by itself is
// waited for in the same way.
func (h *Home) Stop() (log string) {
	h.t.Helper()
	r := h.running
	h.running = nil
	began := time.Now()
	_ = r.cmd.Process.Signal(syscall.SIGTERM) // it can have ended
	select {
	case <-r.done:
	case <-time.After(Patience):
		_ = r.cmd.Process.Kill()
		<-r.done
		h.t.Errorf("the app does not end:\n%s", r.log.String())
	}
	if err := r.cmd.Wait(); err != nil {
		h.t.Errorf("the app ends with %v:\n%s", err, r.log.String())
	}
	if took := time.Since(began); took > 8*time.Second {
		h.t.Errorf("the stop took %v, and Docker kills after 10 s", took)
	}
	return r.log.String()
}

// Ended waits until the app ends by itself to be started anew, and answers its log. Its exit code
// is not 0, or a container with `restart: on-failure` would stay down.
func (h *Home) Ended() (log string) {
	h.t.Helper()
	r := h.running
	select {
	case <-r.done:
	case <-time.After(Patience):
		h.t.Fatal("the app does not end")
	}
	h.running = nil
	_ = r.cmd.Wait() // the code says it
	if code := r.cmd.ProcessState.ExitCode(); code != 1 {
		h.t.Errorf("the app ends with %d, want 1:\n%s", code, r.log.String())
	}
	log = r.log.String()
	_, after, asked := strings.Cut(log, `"msg":"app.restart.asked"`)
	if !asked || strings.Contains(after, `"level":"ERROR"`) {
		h.t.Errorf("an end on purpose reads like a failure:\n%s", log)
	}
	return log
}

// Call makes a call below /api as the app's page does, or with key as a program, and fails the
// test where the answer's status is not want. header has pairs of a name and a value.
func (h *Home) Call(want int, method, path, key string, body, into any, header ...string) {
	h.t.Helper()
	status, answer := h.Try(method, path, key, body, header...)
	if status != want {
		h.t.Fatalf("%s %s answers %d, want %d: %s", method, path, status, want, answer)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			h.t.Fatalf("%s %s: %v in %s", method, path, err, answer)
		}
	}
}

// Refused is Call for one that has to be refused with code.
func (h *Home) Refused(want int, code, method, path, key string, body any, header ...string) {
	h.t.Helper()
	status, answer := h.Try(method, path, key, body, header...)
	var e struct {
		Code string `json:"code"`
	}
	if _ = json.Unmarshal(answer, &e); status != want || e.Code != code {
		h.t.Errorf("%s %s answers %d %s, want %d with %s", method, path, status, answer, want, code)
	}
}

// Try makes a call and answers what came.
func (h *Home) Try(method, path, key string, body any, header ...string) (status int, answer []byte) {
	h.t.Helper()
	var in io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		in = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(h.t.Context(), method, h.Base+"/api"+path, in)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	client := h.running.http
	if key == "" {
		r.Header.Set("Origin", h.Base)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if h.running.account != "" {
			r.Header.Set("Account-Expect", h.running.account)
		}
	} else {
		r.Header.Set("Authorization", "Bearer "+key)
		client = &http.Client{Timeout: Patience, Transport: client.Transport}
	}
	res, err := client.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, _ = io.ReadAll(res.Body)
	if hint := res.Header.Get("Account-Hint"); key == "" && hint != "" && hint != `""` { // which names nobody
		h.running.account = hint
	}
	return res.StatusCode, answer
}

// Get reads a whole address, such as one of the operations port.
func (h *Home) Get(url string) (status int, body string) {
	h.t.Helper()
	r, err := http.NewRequestWithContext(h.t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		h.t.Fatal(err)
	}
	res, err := h.running.http.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// Listens reports whether somebody answers at the product port.
func (h *Home) Listens() bool {
	c, err := (&net.Dialer{}).DialContext(h.t.Context(), "tcp", strings.TrimPrefix(h.Base, "https://"))
	if err != nil {
		return false
	}
	_ = c.Close()
	h.running.http = h.browser()
	return true
}

// Admin runs `<program> admin` and answers what it prints.
func (h *Home) Admin(args ...string) string {
	h.t.Helper()
	return h.Says(append([]string{"admin"}, args...)...)
}

// Says runs a command of the program and answers what it prints.
func (h *Home) Says(args ...string) string {
	h.t.Helper()
	cmd := h.Command(args...)
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.Output()
	if err != nil {
		h.t.Fatalf("%v: %v: %s", args, err, said.String())
	}
	return strings.TrimSpace(string(out))
}

// SetUp makes the owner, with an authenticator app, and leaves their page signed in. It
// answers the secret of that app.
func (h *Home) SetUp() (secret []byte) {
	h.t.Helper()
	var first struct {
		Pending struct {
			Ticket string `json:"ticket"`
		} `json:"pending"`
	}
	h.Call(http.StatusOK, http.MethodPost, "/auth/setup/password", "", Object{"token": h.Admin("setup-token"), "username": Username, "password": Password}, &first)
	var begun struct {
		Text string `json:"text"`
	}
	h.Call(http.StatusOK, http.MethodPost, "/auth/pending/totp/begin", "", Object{ticket: first.Pending.Ticket}, &begun)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(begun.Text, " ", ""))
	if err != nil {
		h.t.Fatal(err)
	}
	h.Call(http.StatusOK, http.MethodPost, "/auth/pending/totp/finish", "", Object{ticket: first.Pending.Ticket, "code": h.code(secret)}, nil)
	h.Call(http.StatusOK, http.MethodGet, "/auth/me", "", nil, nil)
	return secret
}

// code is the next one of the owner's authenticator app. The server takes each once, and one
// of half a minute before or after as well, so three at once need no wait.
func (h *Home) code(secret []byte) string {
	now := time.Now()
	step := totp.Step(now)
	if totp.Step(now.Add(5*time.Second)) == step { // else the oldest could be too old on its way
		step--
	}
	h.step = max(h.step+1, step)
	for totp.Step(time.Now())+1 < h.step {
		time.Sleep(time.Second)
	}
	return totp.Code(secret, h.step)
}

// SignIn signs the owner in on a new page, with the secret that SetUp has answered.
func (h *Home) SignIn(secret []byte) {
	h.t.Helper()
	h.Call(http.StatusOK, http.MethodPost, "/auth/login/code", "", Object{ticket: h.Ticket(), "code": h.code(secret)}, nil)
	h.Call(http.StatusOK, http.MethodGet, "/auth/me", "", nil, nil)
}

// Ticket is what the owner gets for the right password, for the second step of a sign-in.
func (h *Home) Ticket() string {
	h.t.Helper()
	var first struct {
		Pending struct {
			Ticket string `json:"ticket"`
		} `json:"pending"`
	}
	h.Call(http.StatusOK, http.MethodPost, "/auth/login/password", "", Object{"username": Username, "password": Password}, &first)
	return first.Pending.Ticket
}

// Key makes an API key with rights, as the owner's page.
func (h *Home) Key(label string, rights ...string) string {
	h.t.Helper()
	var made struct {
		Key string `json:"key"`
	}
	h.Call(http.StatusCreated, http.MethodPost, "/auth/apikeys", "", Object{"label": label, "rights": rights}, &made)
	return made.Key
}

// Open opens a terminal and answers its id.
func (h *Home) Open(key string) (id string) {
	h.t.Helper()
	id = NewID()
	h.Call(http.StatusCreated, http.MethodPost, "/terminals", key, Object{"id": id}, nil)
	return id
}

// NewID is the id of a terminal to open.
func NewID() string { return string(terminal.NewTerminalID()) }

// Terminals are the ids of the list.
func (h *Home) Terminals(key string) (ids []string) {
	h.t.Helper()
	var all struct {
		Terminals []struct {
			ID string `json:"id"`
		} `json:"terminals"`
	}
	h.Call(http.StatusOK, http.MethodGet, "/terminals/all", key, nil, &all)
	for _, one := range all.Terminals {
		ids = append(ids, one.ID)
	}
	return ids
}

// Screen is an open terminal.
type Screen struct {
	t  *testing.T
	ws *websocket.Conn
}

// Dial opens the terminal id as a page of its own.
func (h *Home) Dial(id, key string) *Screen {
	h.t.Helper()
	//nolint:bodyclose // the library closes it
	ws, _, err := websocket.Dial(h.t.Context(), h.Base+"/api/terminals/"+id+"/open", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: h.running.http.Transport}, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = ws.CloseNow() })
	ws.SetReadLimit(1 << 24)
	s := &Screen{h.t, ws}
	s.Type("\x00" + `{"type":"resume","sessionId":"` + NewID() + `","haveThrough":-1}`)
	s.Type("\x00" + `{"type":"resize","cols":80,"rows":24}`)
	return s
}

// Type sends what a person types.
func (s *Screen) Type(text string) {
	s.t.Helper()
	if err := s.ws.Write(s.t.Context(), websocket.MessageBinary, []byte(text)); err != nil {
		s.t.Fatal(err)
	}
}

// Shows waits until the terminal shows text, and answers what came until then.
func (s *Screen) Shows(text string) (seen string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), Patience)
	defer cancel()
	for !strings.Contains(seen, text) {
		_, msg, err := s.ws.Read(ctx)
		if err != nil {
			s.t.Fatalf("the terminal never shows %q: %v\n%q", text, err, seen)
		}
		seen += string(msg)
	}
	return seen
}

// Ends waits until the server ends the line of the terminal.
func (s *Screen) Ends() {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), Patience)
	defer cancel()
	for {
		if _, _, err := s.ws.Read(ctx); err != nil {
			if ctx.Err() != nil {
				s.t.Error("the line of the terminal stays open")
			}
			return
		}
	}
}

// Save saves the section at path, such as "/settings/terminals", with value.
func (h *Home) Save(path, key string, value any) {
	h.t.Helper()
	h.Call(http.StatusOK, http.MethodPut, path, key, Object{"value": value}, nil, "If-Match", h.Tag(path, key))
}

// Tag is that of the section at path, as a save sends it.
func (h *Home) Tag(path, key string) string {
	h.t.Helper()
	var view struct {
		Tag string `json:"tag"`
	}
	h.Call(http.StatusOK, http.MethodGet, path, key, nil, &view)
	return `"` + view.Tag + `"`
}

// Eventually waits until is.
func (h *Home) Eventually(is func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(Patience); !is(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatal("it never happens")
		}
	}
}
