package terminalapp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire/accesswiretest"
	"github.com/cplieger/access/account"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// opened is an app over an empty folder, with the environment of the test.
func opened(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	t.Setenv("KEY_PATH", "")
	t.Setenv("ADMIN_SOCKET", filepath.Join(dir, "admin.sock"))
	a, err := Open(t.Context(), &Config{
		Program: "example-terminal", ID: "example", Title: "Example",
		Ports: Ports{Product: "127.0.0.1:0", Plain: "127.0.0.1:0", Ops: "127.0.0.1:0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return a
}

func tableOf(t *testing.T) (*App, *httpwire.Table, []httpwire.Option) {
	t.Helper()
	a := opened(t)
	m := terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler { return terminal.NewHandler([]string{"/bin/sh"}) })
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	table, _, options, err := a.table(m, &Rows{})
	if err != nil {
		t.Fatal(err)
	}
	return a, table, options
}

// Each call lets in whom its row names and nobody else.
func TestTheAccessMatrix(t *testing.T) {
	_, table, options := tableOf(t)
	all := rights(nil)
	httpwiretest.AccessMatrix(t, table, accesswiretest.Guard(t, all), accesswiretest.Credentials(t, all), accesswiretest.Expect, options...)
}

// What only the owner may do, and what is open to everybody, is a list that a new row has to
// be put into by hand.
func TestWhoMayDoWhat(t *testing.T) {
	_, table, _ := tableOf(t)
	owner := map[string]bool{
		"signin.address.save": true, "signin.factors.save": true, "signin.stay.save": true, "signin.reach.save": true, "signin.import": true,
		"backups.runs.delete": true, "backups.restore": true, "backups.settings": true, "backups.back": true, "backups.withdraw": true, "backups.move": true, "backups.folders": true,
		"settings.backups.save": true, "settings.confirm": true, // which stands for a save of each
	}
	want := map[string]string{
		"terminals.all": access.RightView, "terminals.seen": access.RightView, "terminals.messages": RightScreen, "terminals.open": RightScreen,
		"terminals.create": RightTabs, "terminals.close": RightTabs, "terminals.rename": RightTabs, "terminals.hint": RightTabs, "terminals.move": RightTabs,
		"settings.terminals.save": access.RightSettings, "settings.log.save": access.RightSettings, "settings.general.save": access.RightSettings,
		"settings.terminals.get": access.RightSettings, "settings.sections": access.RightSettings, "settings.import": access.RightSettings, "backups.make": access.RightSettings, "backups.state": access.RightView,
	}
	seen := map[string]bool{}
	for _, use := range table.Adapters {
		for i := range use.Adapter.Endpoints {
			row := &use.Adapter.Endpoints[i]
			if use.Admits || !slices.Contains(use.Mount, row.Name) {
				continue
			}
			seen[row.Name] = true
			if row.Access.Class == httpwire.Public {
				t.Errorf("%s asks nobody who they are", row.Name)
			}
			if is := row.Access.Scope == access.RightOwner; is != owner[row.Name] {
				t.Errorf("%s is for the owner alone: %v", row.Name, is)
			}
			if right, ok := want[row.Name]; ok && row.Access.Scope != right {
				t.Errorf("%s asks for %q, want %q", row.Name, row.Access.Scope, right)
			}
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("there is no row %s", name)
		}
	}
}

// Whatever the app says is wrong has the form that its list of codes promises.
func TestWhatIsWrongIsInTheList(t *testing.T) {
	a := opened(t)
	standing := true
	a.codes = Codes(health.Codes{{Name: "example_tired", Level: health.LevelWarning, Meaning: "It is late."}})
	a.c.Conditions = func(context.Context) []health.Condition {
		if !standing {
			return nil
		}
		return []health.Condition{{Code: "example_tired", Level: health.LevelWarning}}
	}
	a.health.broken.Store(&outages[0])
	all, _ := a.wrong(t.Context())
	if len(all) == 0 || all[0].Code != codeStoreUnavailable {
		t.Fatalf("wrong is %+v", all)
	}
	for i := range all {
		if err := a.codes.Check(all[i]); err != nil {
			t.Error(err)
		}
	}
	key := [2]string{"example_tired", ""}
	before := time.Now().Add(-time.Hour)
	a.begun[key] = before
	if a.wrong(t.Context()); !a.begun[key].Equal(before) {
		t.Error("a condition that goes on begins anew each time")
	}
	standing = false
	if a.wrong(t.Context()); len(a.begun) != 0 {
		t.Error("a condition that is over would keep its old beginning")
	}
}

// A state that nobody can read is no all-clear.
func TestNobodyKnowsIsNotWell(t *testing.T) {
	a := opened(t)
	if err := a.store.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if all, unasked := a.wrong(t.Context()); !slices.Contains(unasked, "settings_unconfirmed") {
		t.Errorf("over a closed store %v is wrong and %v unknown", all, unasked)
	}
}

// Somebody at home sets the app up without a code, unless something older lies there. A program
// in the container never does.
func TestWhoNeedsTheCode(t *testing.T) {
	older := false
	needed := codeNeeded(func(context.Context) bool { return older })
	client := func(peer, host string) account.Client {
		return account.Client{Host: host, ClientAddr: access.ClientAddr{Peer: netip.MustParseAddr(peer), Direct: true, Secure: true}}
	}
	for name, tc := range map[string]struct {
		c    account.Client
		want bool
	}{
		"at home, by the address":  {client("192.168.1.20", "192.168.1.5:9848"), false},
		"at home, by a name":       {client("192.168.1.20", "terminal.example.com"), true},
		"from the internet":        {client("203.0.113.7", "192.0.2.5:9848"), true},
		"a program in the machine": {client("127.0.0.1", "127.0.0.1:9848"), true},
	} {
		if got := needed(t.Context(), tc.c); got != tc.want {
			t.Errorf("%s: the code is needed: %v, want %v", name, got, tc.want)
		}
	}
	older = true
	if !needed(t.Context(), client("192.168.1.20", "192.168.1.5:9848")) {
		t.Error("nobody asks for the code while something older lies there")
	}
}

// A store that begins beside a key is one after a loss, also at the next start.
func TestAKeyWithoutAStoreIsALoss(t *testing.T) {
	a := opened(t)
	if a.lost.Load() {
		t.Error("a first start counts as a loss")
	}
	dir := a.env.DataDir
	again := func() *App {
		t.Helper()
		b, err := Open(t.Context(), &a.c)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	shut := func(b *App) {
		t.Helper()
		if err := b.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	shut(a)
	b := again()
	if b.lost.Load() {
		t.Error("a second start counts as a loss")
	}
	shut(b)
	if err := errors.Join(os.RemoveAll(filepath.Join(dir, liveFolder)), os.RemoveAll(filepath.Join(dir, backupFolder))); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b = again()
		if !b.lost.Load() {
			t.Error("the store is gone, and nobody says so")
		}
		shut(b)
	}
}

// What an app adds to /healthz takes nothing of the server's own word away.
func TestAnAppCannotSayThatItIsWell(t *testing.T) {
	a := opened(t)
	a.c.Health = func() ([]health.Check, map[string]any) { return nil, map[string]any{"status": "ok", "more": 1} }
	a.health.broken.Store(&outages[0])
	w := httptest.NewRecorder()
	a.healthz(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))
	if body := w.Body.String(); w.Code != http.StatusServiceUnavailable || !strings.Contains(body, `"status":"unhealthy"`) || !strings.Contains(body, `"more":1`) {
		t.Errorf("/healthz answers %d %s", w.Code, body)
	}
}
