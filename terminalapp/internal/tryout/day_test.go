package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	kit "github.com/cplieger/web-terminal-engine/terminalapp/terminalapptest"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tryout-")
	if err == nil {
		binary, err = kit.Build(dir)
	}
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// A program alone does the whole first day.
func TestAProgramDoesTheFirstDay(t *testing.T) {
	h := kit.New(t, binary)
	h.Start()
	h.Refused(401, "auth_required", "GET", "/terminals/all", "", nil)
	// A program in a terminal is on this machine too, and must not make itself the owner.
	h.Refused(401, "auth_setup_token_required", "POST", "/auth/setup/password", "", kit.Object{"username": kit.Username, "password": kit.Password})
	h.SetUp()
	all, look := h.Key("everything", "view", "screen", "tabs", "commands", "settings"), h.Key("look", "view", "screen")
	id := h.Open(all)
	if got := h.Terminals(all); !slices.Equal(got, []string{id}) {
		t.Fatalf("the list has %v, want %s", got, id)
	}
	types := h.Dial(id, all)
	types.Type("echo is-$((6*7))\n")
	types.Shows("is-42")

	h.Refused(403, "auth_right_required", "POST", "/terminals", look, kit.Object{"id": kit.NewID()})
	reads := h.Dial(id, look)
	reads.Type("echo no-$((6*7))\n")
	types.Type("echo then-$((6*7))\n")
	types.Shows("then-42")
	reads.Shows("then-42")
	h.Call(204, "POST", "/auth/logout", "", nil, nil)
	h.Refused(401, "auth_required", "GET", "/terminals/all", "", nil)

	log := h.Stop()
	if strings.Contains(log, "level=ERROR") {
		t.Errorf("the log of a good day has an error:\n%s", log)
	}
	for _, want := range []string{`by="` + kit.Username + ` (everything)" may_type=true`, `by="` + kit.Username + ` (look)" may_type=false`} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say who had the terminal open: %s\n%s", want, log)
		}
	}
	h.Start()
	if got := h.Terminals(all); len(got) != 0 {
		t.Errorf("after a restart the list has %v", got)
	}
	h.Open(all)
}

func TestAnAppSaysItsVersionWithoutAFolder(t *testing.T) {
	h := kit.New(t, binary)
	h.Env = []string{"DATA_DIR=not-absolute"}
	if out, err := h.Command("version").Output(); err != nil || string(out) != "test\n" {
		t.Errorf("version says %q, %v", out, err)
	}
}

// Whoever comes while the store does not open reads why, and the files stay as they are.
func TestAStoreThatDoesNotOpenSaysSo(t *testing.T) {
	h := kit.New(t, binary)
	h.Start()
	h.SetUp()
	if err := h.Command("health").Run(); err != nil {
		t.Errorf("the check of a good app: %v", err)
	}
	h.Stop()
	file := filepath.Join(h.Dir, "sqlite-live", "accounts.db")
	broken := bytes.Repeat([]byte("no database "), 2000)
	if err := os.WriteFile(file, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	h.StartUntil("msg=store.files.open_failed ")
	h.Eventually(h.Listens)
	if status, page := h.Get(h.Base + "/"); status != 503 || !strings.Contains(page, "Tryout cannot start") || !strings.Contains(page, "damaged") {
		t.Errorf("the page answers %d:\n%s", status, page)
	}
	h.Refused(503, "accounts_unavailable", "GET", "/terminals/all", "", nil)
	if status, why := h.Get(h.Ops + "/healthz"); status != 503 || !strings.Contains(why, "damaged") {
		t.Errorf("/healthz answers %d: %s", status, why)
	}
	if h.Command("health").Run() == nil {
		t.Error("the container's check passes")
	}
	h.Stop()
	if is, _ := os.ReadFile(file); !bytes.Equal(is, broken) {
		t.Error("the broken file was changed")
	}
}

const terminals = "/settings/terminals"

// A setting holds at once, a backup brings it back, and the key of a program still opens the
// app after that.
func TestABackupComesBack(t *testing.T) {
	h := kit.New(t, binary)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands", "settings")
	h.Save(terminals, key, kit.Object{"max_open": 1, "kept_lines": 1000})
	h.Open(key)
	h.Refused(409, "terminal_limit", "POST", "/terminals", key, kit.Object{"id": kit.NewID()})
	h.Eventually(func() bool { // the first start makes one by itself
		var state struct {
			Running  string `json:"running"`
			LastGood string `json:"last_good"`
		}
		h.Call(200, "GET", "/backups/state", key, nil, &state)
		return state.LastGood != "" && state.Running == ""
	})
	var made struct{ Attempt string }
	h.Call(202, "POST", "/backups/make", key, kit.Object{}, &made)
	var backup struct{ Run, Failed, Ended string }
	h.Eventually(func() bool {
		h.Call(200, "GET", "/backups/attempts/"+made.Attempt, key, nil, &backup)
		return backup.Ended != ""
	})
	if backup.Failed != "" {
		t.Fatalf("the backup failed: %s", backup.Failed)
	}
	h.Save(terminals, key, kit.Object{"max_open": 2, "kept_lines": 1000})
	h.Open(key)
	h.Refused(403, "person_required", "POST", "/backups/restore", key, kit.Object{"run": backup.Run})
	h.Call(202, "POST", "/backups/restore", "", kit.Object{"run": backup.Run}, nil)
	h.Ended() // Docker starts it again
	h.Start()
	var view struct {
		Value struct {
			MaxOpen int `json:"max_open"`
		}
	}
	h.Call(200, "GET", terminals, key, nil, &view)
	if view.Value.MaxOpen != 1 {
		t.Errorf("%d terminals may be open after the restore, want 1 as in the backup", view.Value.MaxOpen)
	}
}

// An app that keeps its terminals and has work to do before it opens them: the server is ready
// meanwhile, the list says why it is empty, nothing saved is lost by a stop in the middle of it,
// and then the terminals are back under their ids.
func TestTheTerminalsComeBackAfterTheWork(t *testing.T) {
	file := filepath.Join(t.TempDir(), "installed")
	h := kit.New(t, binary, "TRYOUT_WAITS_FOR="+file)
	installed := func() {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	installed()
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands")
	first := kit.NewID()
	h.Eventually(func() bool {
		status, _ := h.Try("POST", "/terminals", key, kit.Object{"id": first})
		return status == http.StatusCreated
	})
	ids := []string{first, h.Open(key)}
	h.Stop()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	for range 2 { // the second start finds what a stop in the middle of the work has left
		h.Start()
		if status, why := h.Get(h.Ops + "/readyz"); status != 200 {
			t.Errorf("/readyz answers %d during the work: %s", status, why)
		}
		var all struct {
			Restoring bool
			Terminals []json.RawMessage
		}
		h.Call(200, "GET", "/terminals/all", key, nil, &all)
		if !all.Restoring || len(all.Terminals) != 0 {
			t.Errorf("during the work the list says %+v", all)
		}
		status, answer := h.Try("POST", "/terminals", key, kit.Object{"id": kit.NewID()})
		if status != 503 || !strings.Contains(string(answer), "The tools are being installed") {
			t.Errorf("a new terminal during the work answers %d %s", status, answer)
		}
		h.Stop()
	}
	h.Start()
	installed()
	h.Eventually(func() bool { return len(h.Terminals(key)) > 0 })
	if got := h.Terminals(key); !slices.Equal(got, ids) {
		t.Errorf("the terminals %v came back, want %v", got, ids)
	}
}
