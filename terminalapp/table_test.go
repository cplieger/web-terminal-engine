package terminalapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/accesswire/accesswiretest"
	"github.com/cplieger/access/account"
	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/go/sqlitestore"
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

// Who may do what is a list that a new row has to be put into by hand.
func TestWhoMayDoWhat(t *testing.T) {
	_, table, _ := tableOf(t)
	want := map[string][]string{
		access.RightView: {
			"terminals.all", "terminals.seen", "backups.state", "backups.runs", "backups.replaced",
			"status.get", "status.codes.all", "needs.list", "needs.seen",
		},
		RightScreen: {"terminals.messages", "terminals.open"},
		RightTabs:   {"terminals.create", "terminals.close", "terminals.rename", "terminals.hint", "terminals.move"},
		access.RightSettings: {
			"settings.sections", "settings.changes", "settings.export", "settings.import", "settings.import.check", "backups.make", "backups.attempts.get",
			"settings.terminals.get", "settings.terminals.save",
			"settings.general.get", "settings.general.save",
			"settings.log.get", "settings.log.save",
			"settings.backups.get", "settings.backups.save", "backups.move", "backups.folders",
			"settings.confirm",
			"signin.sections", "signin.changes", "signin.export",
			"signin.address.get", "signin.factors.get",
			"signin.stay.get", "signin.reach.get",
			"needs.mute", "needs.unmute",
		},
		access.RightSignIn: {"signin.address.save", "signin.factors.save", "signin.stay.save", "signin.reach.save", "signin.import"},
		access.RightBackups: {
			"backups.runs.delete", "backups.restore", "backups.settings", "backups.back", "backups.withdraw",
		},
		"the code of the first setup": {"backups.setup.runs", "backups.setup.state", "backups.setup.folders", "backups.setup.move", "backups.setup.restore"},
	}
	rows := map[string]httpwire.Access{}
	for i := range table.Endpoints {
		rows[table.Endpoints[i].Name] = table.Endpoints[i].Access
	}
	for _, use := range table.Adapters {
		for i := range use.Adapter.Endpoints {
			// The sign-in's own rows say themselves who comes in, and are tested where they are made.
			if row := &use.Adapter.Endpoints[i]; !use.Admits && slices.Contains(use.Mount, row.Name) {
				rows[row.Name] = row.Access
			}
		}
	}
	for right, names := range want {
		for _, name := range names {
			row, there := rows[name]
			delete(rows, name)
			is := row.Scope
			if slices.Equal(row.Schemes, accesswire.SetupAccess().Schemes) {
				is = "the code of the first setup"
			}
			if !there || row.Class == httpwire.Public || is != right {
				t.Errorf("%s (there: %v) asks for %q, want %q", name, there, is, right)
			}
		}
	}
	for name := range rows {
		t.Errorf("nobody has said who may call %s", name)
	}
	if table.Lists.Scope != access.RightView || table.Lists.Class == httpwire.Public {
		t.Errorf("the lists ask for %+v", table.Lists)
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
	down := a.unreadable(sqlitestore.ErrDamaged)
	a.health.down.Store(&down)
	all, _ := a.wrong(t.Context())
	if len(all) == 0 || all[0].Code != sqlitestore.CondUnreadable {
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
	if got := figures(t, a); strings.Contains(got, `code="settings_unconfirmed"`) || !strings.Contains(got, `code="`+httpserver.ConditionCodes()[0].Name+`"`) {
		t.Errorf("the figures say that all is well with what nobody has ever asked:\n%s", got)
	}
}

func figures(t *testing.T, a *App) string {
	t.Helper()
	page, err := a.metrics()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	page.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	return w.Body.String()
}

// Before the store opens nobody knows how it is. Once it closes, what was wrong is wrong still,
// since the same day.
func TestWhileTheStoreIsClosed(t *testing.T) {
	fresh, err := newApp(&Config{Program: "example-terminal", ID: "example", Title: "Example"})
	if err != nil {
		t.Fatal(err)
	}
	if got := figures(t, fresh); strings.Contains(got, `code="store_damaged"`) {
		t.Errorf("an app that starts says that its store is well:\n%s", got)
	}
	a := opened(t)
	a.health.away.Store(&keyMissing)
	since := func() time.Time {
		t.Helper()
		all, _ := a.wrong(t.Context())
		i := slices.IndexFunc(all, func(c health.Condition) bool { return c.Code == "key_file_missing" })
		if i < 0 {
			t.Fatalf("wrong is %+v", all)
		}
		return all[i].Since
	}
	before := since()
	a.health.open.Store(false)
	if after := since(); !after.Equal(before) {
		t.Errorf("it stands since %v, and before since %v", after, before)
	}
	a.health.open.Store(true)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	a.asking <- struct{}{} // somebody looks, and the disk does not answer
	if all, unasked := a.wrong(gone); len(all) != 0 || len(unasked) == 0 {
		t.Errorf("whoever has gone hears %v and %v", all, unasked)
	}
	<-a.asking
}

// What cannot be asked is asked for all the time, and is worth one line an hour.
func TestALineThatWouldRepeat(t *testing.T) {
	records := capture.Default(t)
	a := opened(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, ctx := range []context.Context{gone, t.Context(), t.Context()} {
		a.unread(ctx, "Nobody can tell.", errors.New("made up"))
	}
	if got := records.CountExact("store.state.unread"); got != 1 {
		t.Errorf("%d lines, want one", got)
	}
}

// Somebody at home sets the app up without a code, unless something older lies there. A program
// in the container never does, also by the container's own address.
func TestWhoNeedsTheCode(t *testing.T) {
	needed := codeAsked(t, opened(t))
	if needed(home, app) {
		t.Error("somebody at home is asked for the code of an empty app")
	}
	for name, got := range map[string]bool{
		"by a name":                        needed(home, "terminal.example.com"),
		"from the internet":                needed("203.0.113.7", "192.0.2.5:9848"),
		"through a proxy nobody has named": needed(home, app, "X-Forwarded-For", "203.0.113.7"),
		"through one that hides who it is": needed(home, app, "X-Forwarded-Proto", "https"),
		"a program over loopback":          needed("127.0.0.1", "127.0.0.1:9848"),
		"a program over the own address":   needed(ownAddr(t), ownAddr(t)+":9848"),
	} {
		if !got {
			t.Errorf("%s: nobody asks for the code", name)
		}
	}
}

const home, app = "192.168.77.20", "192.168.77.5:9848"

// codeAsked answers whether a has whoever comes from peer to host give the code of the server.
func codeAsked(t *testing.T, a *App) func(peer, host string, header ...string) bool {
	t.Helper()
	ports, err := a.openPorts(t.Context()) // they judge who a request comes from
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ports.Close() })
	return func(peer, host string, header ...string) bool {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/", http.NoBody)
		r.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(peer), 50000).String()
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		state, err := a.people.State(t.Context(), account.Client{Host: r.Host, ClientAddr: a.clientAddr(r)})
		if err != nil {
			t.Fatal(err)
		}
		return state.SetupTokenRequired
	}
}

// ownAddr is an address of this machine that is not loopback.
func ownAddr(t *testing.T) string {
	t.Helper()
	all, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() {
			return p.Addr().String()
		}
	}
	return "127.0.0.2" // a machine without a network
}

// A store that begins beside a key is one after a loss, also at the next start.
func TestAKeyWithoutAStoreIsALoss(t *testing.T) {
	a := opened(t)
	if a.store.Lost() {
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
	if b.store.Lost() {
		t.Error("a second start counts as a loss")
	}
	shut(b)
	if err := errors.Join(os.RemoveAll(filepath.Join(dir, liveFolder)), os.RemoveAll(filepath.Join(dir, backupFolder))); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b = again()
		if !b.store.Lost() || !codeAsked(t, b)(home, app) {
			t.Error("the store is gone, and nobody says so, or asks for the code")
		}
		shut(b)
	}
}

// A backup on a share is a sign of a store that is gone too, and that of another app is none.
func TestABackupOnAShareIsALoss(t *testing.T) {
	was := backupPlace
	t.Cleanup(func() { backupPlace = was })
	for name, lost := range map[string]bool{"example-20270101T000000Z.db": true, "other-20270101T000000Z.db": false} {
		t.Run(name, func(t *testing.T) {
			backupPlace = t.TempDir()
			share := filepath.Join(backupPlace, "share")
			if err := errors.Join(os.Mkdir(share, 0o700), os.WriteFile(filepath.Join(share, name), []byte("SQLite format 3\x00"), 0o600)); err != nil {
				t.Fatal(err)
			}
			if a := opened(t); a.store.Lost() != lost {
				t.Errorf("the store counts as lost: %t, want %t", !lost, lost)
			}
		})
	}
}

// Where every row is still there, nobody is sent to a backup: it would take the newest ones away.
func TestABackupIsNoAnswerToADiskThatRefuses(t *testing.T) {
	for _, err := range []error{sqlitestore.ErrFull, filesafe.ErrNotOwned, fs.ErrPermission, sqlitestore.ErrDisk, syscall.EROFS} {
		o := outageOf(fmt.Errorf("accounts: %w", err))
		if o == &outages[len(outages)-1] || strings.Contains(o.reason, "backup") {
			t.Errorf("for %v the app says %q", err, o.reason)
		}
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
