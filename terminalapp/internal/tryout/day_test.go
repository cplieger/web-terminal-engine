package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/access/totp"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

const patience = 20 * time.Second

// binary is the built app, which every test of this package drives from outside.
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tryout-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "tryout")
	out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// home is where one app lives, over several starts of it.
type home struct {
	t       *testing.T
	dir     string
	ports   []string // the environment of its three ports
	waits   string   // the file that an app with work before its first terminal waits for
	base    string   // https://127.0.0.1:port
	ops     string   // http://127.0.0.1:port
	running *running
}

type running struct {
	cmd  *exec.Cmd
	log  *lines
	http *http.Client
	// account is whose page this is, which each call of a page names.
	account string
	tag     string // for the save of a setting
}

// lines is the log, whole, and by the line for who waits.
type lines struct {
	all  bytes.Buffer
	next chan string
	done chan struct{}
}

func newHome(t *testing.T) *home {
	t.Helper()
	h := &home{t: t, dir: t.TempDir()}
	for _, name := range []string{"LISTEN_ADDR", "PLAIN_LISTEN_ADDR", "OPS_LISTEN_ADDR"} {
		l, err := net.Listen("tcp", "127.0.0.1:0") // the same port at every start, as in a compose file
		if err != nil {
			t.Fatal(err)
		}
		h.ports = append(h.ports, name+"="+l.Addr().String())
		switch name {
		case "LISTEN_ADDR":
			h.base = "https://" + l.Addr().String()
		case "OPS_LISTEN_ADDR":
			h.ops = "http://" + l.Addr().String()
		}
		_ = l.Close()
	}
	if err := os.Mkdir(filepath.Join(h.dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *home) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.WithoutCancel(h.t.Context()), binary, args...)
	cmd.Env = append(append(os.Environ(), h.ports...), "DATA_DIR="+h.dir, "KEY_PATH=", "ADMIN_SOCKET="+filepath.Join(h.dir, "run", "s"), "TRYOUT_WAITS_FOR="+h.waits)
	return cmd
}

// start starts the app and waits until it serves.
func (h *home) start() { h.t.Helper(); h.startUntil("msg=app.service.ready ") }

// startUntil starts it and waits for a line of its log.
func (h *home) startUntil(line string) {
	h.t.Helper()
	cmd := h.command()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = patience
	pipe, err := cmd.StderrPipe()
	if err != nil {
		h.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	l := &lines{next: make(chan string, 1024), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		for in := bufio.NewScanner(pipe); in.Scan(); {
			l.all.WriteString(in.Text() + "\n")
			select {
			case l.next <- in.Text():
			default:
			}
		}
	}()
	h.running = &running{cmd: cmd, log: l}
	h.t.Cleanup(func() {
		if h.running != nil {
			if log := h.stop(); h.t.Failed() {
				h.t.Logf("the log of the app:\n%s", log)
			}
		}
	})
	for limit := time.After(patience); ; {
		select {
		case said := <-l.next:
			if strings.Contains(said, line) {
				h.running.http = h.client()
				return
			}
		case <-l.done:
			h.t.Fatalf("the app ended before it said that:\n%s", l.all.String())
		case <-limit:
			h.t.Fatal("the app does not serve")
		}
	}
}

// client trusts the app's own root and nothing else, and keeps cookies as a browser does.
func (h *home) client() *http.Client {
	h.t.Helper()
	pem, err := os.ReadFile(filepath.Join(h.dir, "tls-public", "bundle.pem"))
	if err != nil {
		h.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: patience, Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}}
}

// stop asks the app to end as Docker does, and answers its log.
func (h *home) stop() string {
	h.t.Helper()
	r := h.running
	h.running = nil
	began := time.Now()
	_ = r.cmd.Process.Signal(syscall.SIGTERM)
	<-r.log.done
	if err := r.cmd.Wait(); err != nil {
		h.t.Errorf("the app ends with %v:\n%s", err, r.log.all.String())
	}
	if took := time.Since(began); took > 8*time.Second {
		h.t.Errorf("the stop took %v, and Docker kills after 10 s", took)
	}
	return r.log.all.String()
}

// call makes a call as a page of the app does, or with key as a program. want is the status.
func (h *home) call(want int, method, path, key string, body, into any) {
	h.t.Helper()
	status, answer := h.try(method, path, key, body)
	if status != want {
		h.t.Fatalf("%s %s answers %d, want %d: %s", method, path, status, want, answer)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			h.t.Fatalf("%s %s: %v in %s", method, path, err, answer)
		}
	}
}

func (h *home) try(method, path, key string, body any) (status int, answer []byte) {
	h.t.Helper()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		in = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(h.t.Context(), method, h.base+"/api"+path, in)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if h.running.tag != "" {
		r.Header.Set("If-Match", `"`+h.running.tag+`"`)
	}
	client := h.running.http
	if key == "" {
		r.Header.Set("Origin", h.base)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if h.running.account != "" {
			r.Header.Set("Account-Expect", h.running.account)
		}
	} else {
		r.Header.Set("Authorization", "Bearer "+key)
		client = &http.Client{Timeout: patience, Transport: client.Transport}
	}
	res, err := client.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	answer, _ = io.ReadAll(res.Body)
	if hint := res.Header.Get("Account-Hint"); key == "" && hint != "" {
		h.running.account = hint
	}
	return res.StatusCode, answer
}

func (h *home) refused(want int, code, method, path, key string, body any) {
	h.t.Helper()
	status, answer := h.try(method, path, key, body)
	var e struct{ Code, Reason string }
	if _ = json.Unmarshal(answer, &e); status != want || e.Code != code {
		h.t.Errorf("%s %s answers %d %s, want %d with %s", method, path, status, answer, want, code)
	}
}

// admin runs a command on the server and answers what it prints.
func (h *home) admin(args ...string) string {
	h.t.Helper()
	cmd := h.command(append([]string{"admin"}, args...)...)
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.Output()
	if err != nil {
		h.t.Fatalf("admin %v: %v: %s", args, err, said.String())
	}
	return strings.TrimSpace(string(out))
}

type object = map[string]any

const password = "a long and good password"

// setUp makes the owner, with an authenticator app, and leaves their page signed in.
func (h *home) setUp() (secret []byte) {
	h.t.Helper()
	var pending struct{ Pending struct{ Ticket, Next string } }
	h.call(200, "POST", "/auth/setup/password", "", object{"token": h.admin("setup-token"), "username": "owner@example.org", "password": password}, &pending)
	var begun struct{ Text string }
	h.call(200, "POST", "/auth/pending/totp/begin", "", object{"ticket": pending.Pending.Ticket}, &begun)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(begun.Text, " ", ""))
	if err != nil {
		h.t.Fatal(err)
	}
	h.call(200, "POST", "/auth/pending/totp/finish", "", object{"ticket": pending.Pending.Ticket, "code": totp.Code(secret, totp.Step(time.Now()))}, nil)
	h.call(200, "GET", "/auth/me", "", nil, nil)
	return secret
}

func (h *home) key(label string, rights ...string) string {
	h.t.Helper()
	var made struct{ Key string }
	h.call(201, "POST", "/auth/apikeys", "", object{"label": label, "rights": rights}, &made)
	return made.Key
}

// open opens a terminal and answers its id.
func (h *home) open(key string) string {
	h.t.Helper()
	id := string(terminal.NewTerminalID())
	h.call(201, "POST", "/terminals", key, object{"id": id}, nil)
	return id
}

func (h *home) dial(id, key string) *websocket.Conn {
	h.t.Helper()
	//nolint:bodyclose // the library closes it
	ws, _, err := websocket.Dial(h.t.Context(), h.base+"/api/terminals/"+id+"/open", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: h.running.http.Transport}, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = ws.CloseNow() })
	ws.SetReadLimit(1 << 24)
	h.say(ws, "\x00"+`{"type":"resume","sessionId":"`+string(terminal.NewTerminalID())+`","haveThrough":-1}`)
	h.say(ws, "\x00"+`{"type":"resize","cols":80,"rows":24}`)
	return ws
}

func (h *home) say(ws *websocket.Conn, text string) {
	h.t.Helper()
	if err := ws.Write(h.t.Context(), websocket.MessageBinary, []byte(text)); err != nil {
		h.t.Fatal(err)
	}
}

// shows waits until the terminal shows text.
func (h *home) shows(ws *websocket.Conn, text string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), patience)
	defer cancel()
	var seen []byte
	for !bytes.Contains(seen, []byte(text)) {
		_, msg, err := ws.Read(ctx)
		if err != nil {
			h.t.Fatalf("the terminal never shows %q: %v\n%q", text, err, seen)
		}
		seen = append(seen, msg...)
	}
}

func (h *home) terminals(key string) (ids []string) {
	h.t.Helper()
	var all struct{ Terminals []struct{ ID string } }
	h.call(200, "GET", "/terminals/all", key, nil, &all)
	for _, one := range all.Terminals {
		ids = append(ids, one.ID)
	}
	return ids
}

// A program alone does the whole first day.
func TestAProgramDoesTheFirstDay(t *testing.T) {
	h := newHome(t)
	h.start()
	h.refused(401, "auth_required", "GET", "/terminals/all", "", nil)
	// A program in a terminal is on this machine too, and must not make itself the owner.
	h.refused(401, "auth_setup_token_required", "POST", "/auth/setup/password", "", object{"username": "owner@example.org", "password": password})
	h.setUp()
	all := h.key("everything", "view", "screen", "tabs", "commands", "settings")
	look := h.key("look", "view", "screen")
	id := h.open(all)
	if got := h.terminals(all); !slices.Equal(got, []string{id}) {
		t.Fatalf("the list has %v, want %s", got, id)
	}
	ws := h.dial(id, all)
	h.say(ws, "echo is-$((6*7))\n")
	h.shows(ws, "is-42")

	h.refused(403, "auth_right_required", "POST", "/terminals", look, object{"id": string(terminal.NewTerminalID())})
	only := h.dial(id, look)
	h.say(only, "echo no-$((6*7))\n")
	h.say(ws, "echo then-$((6*7))\n")
	h.shows(ws, "then-42")
	h.shows(only, "then-42")
	h.call(204, "POST", "/auth/logout", "", nil, nil)
	h.refused(401, "auth_required", "GET", "/terminals/all", "", nil)

	log := h.stop()
	if strings.Contains(log, "level=ERROR") || strings.Contains(log, "no-42") {
		t.Errorf("the log of a good day has an error:\n%s", log)
	}
	h.start()
	if got := h.terminals(all); len(got) != 0 {
		t.Errorf("after a restart the list has %v", got)
	}
	h.open(all)
}

// health is what the container's check says.
func (h *home) health() error {
	h.t.Helper()
	return h.command("health").Run()
}

func (h *home) get(url string) (status int, body string) {
	h.t.Helper()
	r, err := http.NewRequestWithContext(h.t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		h.t.Fatal(err)
	}
	res, err := h.running.http.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// Whoever comes while the store does not open reads why, and the files stay as they are.
func TestAStoreThatDoesNotOpenSaysSo(t *testing.T) {
	h := newHome(t)
	h.start()
	h.setUp()
	if err := h.health(); err != nil {
		t.Errorf("the check of a good app: %v", err)
	}
	h.stop()
	file := filepath.Join(h.dir, "sqlite-live", "accounts.db")
	broken := bytes.Repeat([]byte("no database "), 2000)
	if err := os.WriteFile(file, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	h.startUntil("msg=store.files.open_failed ")
	h.eventually(func() bool {
		c, err := net.Dial("tcp", strings.TrimPrefix(h.base, "https://"))
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	if status, page := h.get(h.base + "/"); status != 503 || !strings.Contains(page, "Tryout cannot start") || !strings.Contains(page, "damaged") {
		t.Errorf("the page answers %d:\n%s", status, page)
	}
	h.refused(503, "accounts_unavailable", "GET", "/terminals/all", "", nil)
	if status, why := h.get(h.ops + "/healthz"); status != 503 || !strings.Contains(why, "damaged") {
		t.Errorf("/healthz answers %d: %s", status, why)
	}
	if h.health() == nil {
		t.Error("the container's check passes")
	}
	h.stop()
	if is, _ := os.ReadFile(file); !bytes.Equal(is, broken) {
		t.Error("the broken file was changed")
	}
}

// setting reads or saves the section terminals.
func (h *home) mostOpen(key string) (n int, tag string) {
	h.t.Helper()
	var view struct {
		Tag   string
		Value struct {
			MaxOpen int `json:"max_open"`
		}
	}
	h.call(200, "GET", "/settings/terminals", key, nil, &view)
	return view.Value.MaxOpen, view.Tag
}

func (h *home) setMostOpen(key string, n int) {
	h.t.Helper()
	_, h.running.tag = h.mostOpen(key)
	h.call(200, "PUT", "/settings/terminals", key, object{"value": object{"max_open": n, "kept_lines": 1000}}, nil)
	h.running.tag = ""
}

// A setting holds at once, a backup brings it back, and the key of a program still opens the
// app after that.
func TestABackupComesBack(t *testing.T) {
	h := newHome(t)
	h.start()
	h.setUp()
	key := h.key("everything", "view", "screen", "tabs", "commands", "settings")
	h.setMostOpen(key, 1)
	h.open(key)
	h.refused(409, "terminal_limit", "POST", "/terminals", key, object{"id": string(terminal.NewTerminalID())})
	var made struct{ Attempt string }
	h.call(202, "POST", "/backups/make", key, object{}, &made)
	for deadline := time.Now().Add(patience); ; time.Sleep(20 * time.Millisecond) {
		var a struct{ Run, Failed, Ended string }
		h.call(200, "GET", "/backups/attempts/"+made.Attempt, key, nil, &a)
		if a.Ended != "" && a.Failed == "" {
			made.Attempt = a.Run
			break
		}
		if a.Failed != "" || time.Now().After(deadline) {
			t.Fatalf("the backup: %+v", a)
		}
	}
	h.setMostOpen(key, 2)
	h.open(key)
	h.refused(403, "person_required", "POST", "/backups/restore", key, object{"run": made.Attempt})
	h.call(202, "POST", "/backups/restore", "", object{"run": made.Attempt}, nil)
	r := h.running
	select { // it ends by itself, and Docker starts it again
	case <-r.log.done:
	case <-time.After(patience):
		t.Fatal("the app does not end to bring the backup back")
	}
	h.stop()
	h.start()
	if n, _ := h.mostOpen(key); n != 1 {
		t.Errorf("%d terminals may be open after the restore, want 1 as in the backup", n)
	}
}

// An app that keeps its terminals and has work to do before it opens them: the server is ready
// meanwhile, the list says why it is empty, nothing saved is lost by a stop in the middle of it,
// and then the terminals are back under their ids.
func TestTheTerminalsComeBackAfterTheWork(t *testing.T) {
	h := newHome(t)
	h.waits = filepath.Join(h.dir, "installed")
	installed := func() {
		if err := os.WriteFile(h.waits, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	installed()
	h.start()
	h.setUp()
	key := h.key("everything", "view", "screen", "tabs", "commands")
	h.eventually(func() bool {
		status, _ := h.try("POST", "/terminals", key, object{"id": "aaaaaaaaaaaaaaaa"})
		return status == 201
	})
	ids := []string{"aaaaaaaaaaaaaaaa", h.open(key)}
	h.stop()

	for range 2 { // the second start finds what a stop in the middle of the work has left
		if err := os.Remove(h.waits); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		h.start()
		if status, why := h.get(h.ops + "/readyz"); status != 200 {
			t.Errorf("/readyz answers %d during the work: %s", status, why)
		}
		var all struct {
			Restoring bool
			Terminals []object
		}
		h.call(200, "GET", "/terminals/all", key, nil, &all)
		if !all.Restoring || len(all.Terminals) != 0 {
			t.Errorf("during the work the list says %+v", all)
		}
		status, answer := h.try("POST", "/terminals", key, object{"id": "bbbbbbbbbbbbbbbb"})
		if status != 503 || !strings.Contains(string(answer), "The tools are being installed") {
			t.Errorf("a new terminal during the work answers %d %s", status, answer)
		}
		h.stop()
	}
	h.start()
	installed()
	h.eventually(func() bool { return len(h.terminals(key)) > 0 })
	if got := h.terminals(key); !slices.Equal(got, ids) {
		t.Errorf("the terminals %v came back, want %v", got, ids)
	}
}

func (h *home) eventually(is func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(patience); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatal("it never happens")
		}
	}
}
