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
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	running *running
}

type running struct {
	cmd  *exec.Cmd
	log  *lines
	base string // https://127.0.0.1:port
	http *http.Client
	// account is whose page this is, which each call of a page names.
	account string
}

// lines is the log, whole, and by the line for who waits.
type lines struct {
	all  bytes.Buffer
	next chan string
	done chan struct{}
}

func newHome(t *testing.T) *home {
	h := &home{t: t, dir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(h.dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *home) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.WithoutCancel(h.t.Context()), binary, args...)
	cmd.Env = append(os.Environ(), "DATA_DIR="+h.dir, "KEY_PATH=", "ADMIN_SOCKET="+filepath.Join(h.dir, "run", "s"))
	return cmd
}

var ready = regexp.MustCompile(`msg=app\.service\.ready .*https=(\S+) `)

func (h *home) start() {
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
		case line := <-l.next:
			if at := ready.FindStringSubmatch(line); at != nil {
				h.running.base = "https://" + at[1]
				h.running.http = h.client()
				return
			}
		case <-l.done:
			h.t.Fatalf("the app ended before it served:\n%s", l.all.String())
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
	r, err := http.NewRequestWithContext(h.t.Context(), method, h.running.base+"/api"+path, in)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	client := h.running.http
	if key == "" {
		r.Header.Set("Origin", h.running.base)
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
	ws, _, err := websocket.Dial(h.t.Context(), h.running.base+"/api/terminals/"+id+"/open", &websocket.DialOptions{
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
