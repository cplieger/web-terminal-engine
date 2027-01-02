package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

type app struct{ *kit.Home }

func home(t *testing.T, env ...string) app {
	t.Helper()
	return app{kit.New(t, binary, env...)}
}

// wrong are the codes of what the status says is wrong.
func (h app) wrong(key string) (codes []string) {
	var status struct{ Conditions []struct{ Code string } }
	h.Call(200, "GET", "/status", key, nil, &status)
	for _, c := range status.Conditions {
		codes = append(codes, c.Code)
	}
	for _, one := range h.waiting(key) {
		if !slices.Contains(codes, one.Code) {
			panic("what waits for a person has " + one.Code + ", and the status has not")
		}
	}
	return codes
}

type waits struct {
	Code, ID, Mark, Level string
	MutedBy               string `json:"muted_by"`
}

// waiting is what waits for a person.
func (h app) waiting(key string) []waits {
	var list struct{ Items []waits }
	h.Call(200, "GET", "/needs", key, nil, &list)
	return list.Items
}

// alarms fails unless /metrics has the code as wrong now.
func (h app) alarms(code, id string) {
	h.Eventually(func() bool {
		_, page := h.Get(h.Ops + "/metrics")
		return strings.Contains(page, `tryout_condition{code="`+code+`",id="`+id+`"} 1`)
	})
}

// backup makes one and answers its name.
func (h app) backup(key string) (run string) {
	h.Eventually(func() bool { // the app makes its first one by itself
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
		panic("the backup failed: " + backup.Failed)
	}
	return backup.Run
}

// asks is what somebody has to agree to before the backup run is brought back, by the list at
// path.
func (h app) asks(path, run string, header ...string) []string {
	type kept struct {
		Run  string
		Asks []string
	}
	var all struct{ Runs []kept }
	h.Call(200, "GET", path, "", nil, &all, header...)
	at := slices.IndexFunc(all.Runs, func(one kept) bool { return one.Run == run })
	if at < 0 {
		panic("no backup " + run + " in " + path)
	}
	return all.Runs[at].Asks
}

// A program alone does the whole first day.
func TestAProgramDoesTheFirstDay(t *testing.T) {
	h := home(t)
	h.StartUntil(`"command":"docker exec tryout tryout admin setup-token"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.Refused(401, "auth_required", "GET", "/terminals/all", "", nil)
	if status, _ := h.Get(h.Plain + "/"); status != http.StatusPermanentRedirect && status != http.StatusTemporaryRedirect {
		t.Errorf("the plain port answers %d, want the way to HTTPS", status)
	}
	// A program in a terminal is on this machine too, and must not make itself the owner.
	h.Refused(403, "auth_setup_token_required", "POST", "/auth/setup/password", "", kit.Object{"username": kit.Username, "password": kit.Password})
	h.SetUp()
	all, look := h.Key("everything", "view", "screen", "tabs", "commands", "settings"), h.Key("look", "view", "screen")
	id := h.Open(all)
	if got := h.Terminals(all); !slices.Equal(got, []string{id}) {
		t.Fatalf("the list has %v, want %s", got, id)
	}
	types := h.Dial(id, all)
	types.Type("echo is-$((6*7))\n")
	types.Shows("is-42")

	var status struct {
		StartedAt  time.Time `json:"started_at"`
		Version    string
		TimeZone   *string `json:"time_zone"`
		Conditions []struct{ Code string }
	}
	h.Call(200, "GET", "/status", look, nil, &status)
	if status.Version != "test" || status.StartedAt.IsZero() || status.TimeZone == nil || status.Conditions == nil {
		t.Errorf("the status of a good app is %+v", status)
	}
	var codes []struct{ Name, Level, Meaning string }
	h.Call(200, "GET", "/status/codes/all", look, nil, &codes)
	if !slices.ContainsFunc(codes, func(c struct{ Name, Level, Meaning string }) bool {
		return c.Name == "store_unreadable" && c.Meaning != ""
	}) {
		t.Errorf("what can be wrong is %+v", codes)
	}
	h.Eventually(func() bool {
		_, page := h.Get(h.Ops + "/metrics")
		return strings.Contains(page, "\ntryout_terminals 1\n")
	})
	if _, page := h.Get(h.Ops + "/metrics"); !strings.Contains(page, `tryout_condition{code="store_unreadable",id="accounts"} 0`) || !strings.Contains(page, `tryout_build_info{version="test"} 1`) || !strings.Contains(page, `tryout_condition{code="store_damaged",id="accounts"} 0`) {
		t.Errorf("/metrics has:\n%s", page)
	}
	// What the alerts on errors and restarts read.
	if _, page := h.Get(h.Ops + "/metrics"); !strings.Contains(page, `tryout_errors_logged_total{event="other"} 0`) || !strings.Contains(page, "\nprocess_start_time_seconds ") {
		t.Errorf("/metrics has:\n%s", page)
	}

	h.Refused(403, "auth_right_required", "POST", "/terminals", look, kit.Object{"id": kit.NewID()})
	reads := h.Dial(id, look)
	reads.Type("echo no-$((6*7))\n")
	types.Type("echo then-$((6*7))\n")
	types.Shows("then-42")
	if seen := reads.Shows("then-42"); strings.Contains(seen, "no-42") {
		t.Errorf("a key that may only look has typed: %q", seen)
	}
	h.Call(204, "POST", "/auth/logout", "", nil, nil)
	h.Refused(401, "auth_required", "GET", "/terminals/all", "", nil)

	log := h.Stop()
	if strings.Contains(log, `"level":"ERROR"`) {
		t.Errorf("the log of a good day has an error:\n%s", log)
	}
	for _, want := range []string{`"by":"` + kit.Username + ` (API key everything)","may_type":true`, `"by":"` + kit.Username + ` (API key look)","may_type":false`} {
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
	h := home(t)
	h.Env = []string{"DATA_DIR=not-absolute"}
	if out, err := h.Command("version").Output(); err != nil || string(out) != "test\n" {
		t.Errorf("version says %q, %v", out, err)
	}
}

// Whoever comes while the accounts do not open reads why, nobody is let in as a first owner,
// and the files stay as they are.
func TestAStoreThatDoesNotOpenSaysSo(t *testing.T) {
	const accounts = "sqlite-live/accounts.db"
	for name, tc := range map[string]struct {
		file string
		now  func(t *testing.T) []byte // what lies there now, nil for nothing
		says string
	}{
		"damaged accounts": {accounts, func(*testing.T) []byte { return bytes.Repeat([]byte("no database "), 2000) }, "is damaged"},
		"no accounts":      {accounts, func(*testing.T) []byte { return nil }, "is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			h := home(t)
			h.Start()
			h.SetUp()
			if err := h.Command("health").Run(); err != nil {
				t.Errorf("the check of a good app: %v", err)
			}
			h.Stop()
			file := filepath.Join(h.Dir, filepath.FromSlash(tc.file))
			was, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			before := tc.now(t)
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if before != nil {
				if err := os.WriteFile(file, before, was.Mode()); err != nil {
					t.Fatal(err)
				}
			}
			h.StartUntil(`"msg":"store.files.open_failed"`)
			h.Eventually(h.Listens)
			if status, page := h.Get(h.Base + "/"); status != 503 || !strings.Contains(page, "Tryout cannot start") {
				t.Errorf("the page answers %d:\n%s", status, page)
			}
			h.Refused(503, "accounts_unavailable", "GET", "/terminals/all", "", nil)
			h.Refused(503, "accounts_unavailable", "POST", "/auth/setup/password", "", kit.Object{"username": kit.Username, "password": kit.Password})
			if status, why := h.Get(h.Ops + "/healthz"); status != 503 || !strings.Contains(why, tc.says) {
				t.Errorf("/healthz answers %d: %s", status, why)
			}
			if h.Command("health").Run() == nil {
				t.Error("the container's check passes")
			}
			if _, page := h.Get(h.Ops + "/metrics"); !strings.Contains(page, `tryout_condition{code="store_unreadable",id="accounts"} 1`) {
				t.Errorf("/metrics does not say it:\n%s", page)
			}
			h.Stop()
			if after, err := os.ReadFile(file); !bytes.Equal(after, before) || (err == nil) != (before != nil) {
				t.Errorf("%s was changed or made anew: %v", tc.file, err)
			}
		})
	}
}

// Accounts that open and cannot be read are those of a day without a sign-in: the app stays there
// and says so, and every backup stays.
func TestAccountsThatAreDamagedInside(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	h.Stop()
	h.DamageInside("accounts.db", kit.Username)
	h.StartUntil(`"msg":"store.files.open_failed"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.Eventually(func() bool {
		_, err := os.Stat(filepath.Join(h.Dir, "sqlite-live", "keep-all.json"))
		return err == nil
	})
	if status, why := h.Get(h.Ops + "/healthz"); status != 503 || !strings.Contains(why, "is damaged") {
		t.Errorf("/healthz answers %d: %s", status, why)
	}
	h.alarms("store_unreadable", "accounts")
	h.Stop()
}

// Where only the app's own file is damaged, its owner signs in as ever and brings a backup back,
// whether the file does not open or has one bad place.
func TestADamagedFileLeavesTheSignIn(t *testing.T) {
	t.Run("as a whole", func(t *testing.T) {
		damagedFile(t, func(h app) {
			if err := os.WriteFile(filepath.Join(h.Dir, "sqlite-live", "tryout.db"), bytes.Repeat([]byte("no database "), 2000), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("in one place", func(t *testing.T) {
		damagedFile(t, func(h app) { h.DamageInside("tryout.db", `"max_open":7`) })
	})
}

func damagedFile(t *testing.T, damage func(app)) {
	t.Helper()
	h := home(t)
	h.Start()
	secret := h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands", "settings")
	h.Save(terminals, key, kit.Object{"max_open": 7, "kept_lines": 1000})
	run := h.backup(key)
	h.Stop()
	damage(h)
	h.StartUntil(`"msg":"store.files.open_failed"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.Eventually(h.Listens)
	if status, why := h.Get(h.Ops + "/healthz"); status != 503 || !strings.Contains(why, "is damaged") {
		t.Errorf("/healthz answers %d: %s", status, why)
	}
	if got := h.wrong(key); !slices.Contains(got, "store_unreadable") {
		t.Errorf("the status says %v", got)
	}
	h.alarms("store_unreadable", "tryout")
	if _, page := h.Get(h.Ops + "/metrics"); strings.Contains(page, `code="store_damaged",id="tryout"} 0`) || strings.Contains(page, `code="settings_invalid"`) {
		t.Errorf("the figures call well what does not open:\n%s", page)
	}
	// Somebody who knows it puts it away for everybody, and the alarm goes on.
	all := h.waiting(key)
	at := slices.IndexFunc(all, func(one waits) bool { return one.Code == "store_unreadable" })
	if at < 0 || all[at].Level != "broken" {
		t.Fatalf("what waits is %+v", all)
	}
	h.Call(200, "POST", "/needs/mute", key, kit.Object{"needs": []kit.Object{{"code": all[at].Code, "id": all[at].ID, "mark": all[at].Mark}}}, nil)
	if slices.ContainsFunc(h.waiting(key), func(one waits) bool { return one.Code == "store_unreadable" }) {
		t.Error("what was muted still waits")
	}
	h.alarms("store_unreadable", "tryout")
	h.Refused(503, "terminals_restoring", "POST", "/terminals", key, kit.Object{"id": kit.NewID()})
	h.Refused(503, "store_damaged", "GET", terminals, key, nil)
	h.SignIn(secret)
	h.Call(202, "POST", "/backups/restore", "", kit.Object{"run": run, "agreed": append(h.asks("/backups/runs", run), "today_unreadable:tryout")}, nil)
	h.Ended()
	h.Start()
	var view struct {
		Value struct {
			MaxOpen int `json:"max_open"`
		}
	}
	h.Call(200, "GET", terminals, key, nil, &view)
	if view.Value.MaxOpen != 7 {
		t.Errorf("%d terminals may be open, want 7 as in the backup", view.Value.MaxOpen)
	}
	h.Open(key)
}

// The disk with the data goes away under a running app: it says so to a program, a person and an
// alarm, and the terminals go on.
func TestTheFolderGoesAway(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands", "settings")
	shell := h.Dial(h.Open(key), key)
	away := h.Dir + "-away"
	if err := os.Rename(h.Dir, away); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(away, h.Dir) })
	for _, who := range []string{key, ""} {
		if got := h.wrong(who); !slices.Contains(got, "store_gone") {
			t.Errorf("the status says %v", got)
		}
	}
	h.alarms("store_gone", "tryout")
	h.alarms("store_gone", "accounts")
	shell.Type("echo on-$((6*7))\n")
	shell.Shows("on-42")
}

// Without the key file nothing that was sealed opens, and all else goes on: a key, the terminals
// and the page. With the file back everything is as before. Where it is lost for good, a person
// on the server says so.
func TestTheKeyFileIsGone(t *testing.T) {
	h := home(t)
	h.Start()
	secret := h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands", "settings")
	h.Stop()
	file := filepath.Join(h.Dir, "keys", "key")
	kept, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	other := home(t)
	other.Start()
	other.Stop()
	foreign, err := os.ReadFile(filepath.Join(other.Dir, "keys", "key"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(content []byte) {
		t.Helper()
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if content == nil {
			return
		}
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for code, content := range map[string][]byte{"key_file_missing": nil, "key_file_foreign": foreign, "key_file_unusable": {}} {
		put(content)
		h.StartUntil(`"msg":"store.key_file.away"`)
		h.WaitFor(`"msg":"httpserver.ports.opened"`)
		if _, page := h.Get(h.Ops + "/metrics"); !strings.Contains(page, `tryout_errors_logged_total{event="store.key_file.away"} 1`) {
			t.Errorf("/metrics counts no line at ERROR:\n%s", page)
		}
		if got := h.wrong(key); !slices.Contains(got, code) {
			t.Errorf("the status says %v, want %s", got, code)
		}
		h.alarms(code, "")
		h.Eventually(func() bool {
			status, why := h.Get(h.Ops + "/healthz")
			return status == 503 && strings.Contains(why, code)
		})
		if status, why := h.Get(h.Ops + "/readyz"); status != 200 {
			t.Errorf("/readyz answers %d: %s", status, why)
		}
		h.Dial(h.Open(key), key).Type("exit\n")
		h.Refused(503, "auth_second_factor_unavailable", "POST", "/auth/login/code", "", kit.Object{"ticket": h.Ticket(), "code": "123456"})
		if content != nil {
			if out, err := h.Command("admin", "new-key").CombinedOutput(); err == nil {
				t.Errorf("a new key took the place of a foreign one:\n%s", out)
			}
		}
		h.Stop()
		if now, err := os.ReadFile(file); !bytes.Equal(now, content) || (err == nil) != (content != nil) {
			t.Errorf("the app has written a key file: %v", err)
		}
	}
	put(kept)
	h.Start()
	if got := h.wrong(key); len(got) != 0 {
		t.Errorf("with the file back the status says %v", got)
	}
	h.SignIn(secret)
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err == nil {
		t.Errorf("a new key took the place of one that is there:\n%s", out)
	}
	restorer := h.Key("restorer", "view", "settings", "backups")
	run := h.backup(restorer)
	put(nil) // under the running app, which has the key still
	if got := h.wrong(key); !slices.Equal(got, []string{"key_file_gone"}) {
		t.Errorf("with the key file taken away the status says %v", got)
	}
	if status, why := h.Get(h.Ops + "/healthz"); status != 200 {
		t.Errorf("/healthz answers %d, and a restart would lose the key: %s", status, why)
	}
	h.Refused(409, "backup_key_file_gone", "POST", "/backups/restore", restorer, kit.Object{"run": run})
	names, _ := h.newestBackup()
	if out, err := h.Command("store", "restore", names[0]).CombinedOutput(); err == nil || !strings.Contains(string(out), "a stop would lose it") {
		t.Errorf("the command sends somebody to the stop that loses the key: %v\n%s", err, out)
	}
	// Whatever lies there now, only the key itself ends it.
	for what, content := range map[string][]byte{"the file of another installation": foreign, "an empty file": {}} {
		put(content)
		if got := h.wrong(key); !slices.Equal(got, []string{"key_file_gone"}) {
			t.Errorf("with %s in its place the status says %v", what, got)
		}
	}
	put(kept)
	if got := h.wrong(key); len(got) != 0 {
		t.Errorf("with the key back the status says %v", got)
	}
	put(foreign) // without a moment in which there is none
	if got := h.wrong(key); !slices.Equal(got, []string{"key_file_gone"}) {
		t.Errorf("with another key in its place the status says %v", got)
	}
	put(nil)
	h.Call(200, "GET", "/backups/runs", restorer, nil, nil) // it goes on
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err == nil {
		t.Errorf("a new key took the place of the one that the app runs with:\n%s", out)
	}
	h.Stop()
	h.StartUntil(`"msg":"store.key_file.away"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err != nil || !strings.Contains(string(out), "no longer open: 1") {
		t.Fatalf("the new key: %v\n%s", err, out)
	}
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err == nil {
		t.Errorf("a second new key was made:\n%s", out)
	}
	h.Stop()
	h.Start()
	if got := h.wrong(key); len(got) != 0 {
		t.Errorf("with the new key the status says %v", got)
	}

	// Somebody finds the lost file and puts it in the place of the new one.
	h.Stop()
	put(kept)
	h.StartUntil(`"reason":"older than the key of `)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	if got := h.wrong(key); !slices.Contains(got, "key_file_older") {
		t.Errorf("with the key file from before the status says %v", got)
	}
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err != nil || !strings.Contains(string(out), "no longer open: 1") { // the newer one is lost
		t.Fatalf("going on with the key from before: %v\n%s", err, out)
	}
	h.Stop()
	h.Start()
	if got := h.wrong(key); len(got) != 0 {
		t.Errorf("going on with the key from before the status says %v", got)
	}
	h.SignIn(secret)
}

// Before an app has an owner nothing in it is worth a backup, and one under way would be in the
// way of whoever brings an older one back in the setup. The first comes right after it.
func TestNoBackupBeforeTheSetup(t *testing.T) {
	h := home(t)
	h.Start()
	time.Sleep(3 * time.Second) // longer than it takes to look for an owner again
	if all, _ := filepath.Glob(filepath.Join(h.Dir, "backups", "*")); len(all) > 0 {
		t.Errorf("before the setup there is %v", all)
	}
	h.SetUp()
	h.Eventually(func() bool { all, _ := filepath.Glob(filepath.Join(h.Dir, "backups", "*.db")); return len(all) > 0 })
}

// While whoever has an authenticator app cannot sign in, no backup goes: nobody could say that
// more of them have to stay.
func TestNoBackupGoesWhileNobodyCanSignIn(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "settings")
	h.backup(key)
	h.Stop()
	h.olderBackups(12)
	h.onlyOlderBackups()
	before := len(h.files("backups"))
	file := filepath.Join(h.Dir, "keys", "key")
	if err := os.Rename(file, file+".away"); err != nil {
		t.Fatal(err)
	}
	h.StartUntil(`"msg":"store.key_file.away"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.backup(key)
	if got := len(h.files("backups")); got <= before {
		t.Errorf("there are %d files of backups, want the %d from before and the new ones", got, before)
	}
	h.Stop()
	h.onlyOlderBackups()
	if err := os.Rename(file+".away", file); err != nil {
		t.Fatal(err)
	}
	h.Start()
	h.backup(key)
	if got := len(h.files("backups")); got < before {
		t.Errorf("right after the key file is back there are %d files of backups, want the %d from before for a day", got, before)
	}
	h.Stop()
	h.onlyOlderBackups()
	note := filepath.Join(h.Dir, "sqlite-live", "keep-all.json")
	if err := os.WriteFile(note, []byte(`{"over":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.Start()
	h.Eventually(func() bool { _, err := os.Stat(note); return errors.Is(err, fs.ErrNotExist) })
	h.backup(key)
	if got := len(h.files("backups")); got >= before {
		t.Errorf("a day after the key file came back there are %d files of backups, and were %d: the old ones stay for ever", got, before)
	}
}

// The accounts can also fail to open at the start. Then the app makes no backup, and the old
// ones stay for a day after the repair all the same.
func TestNoBackupGoesAfterAStartWithoutAccounts(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "settings")
	h.backup(key)
	h.Stop()
	h.olderBackups(12)
	h.onlyOlderBackups()
	before := len(h.files("backups"))
	file := filepath.Join(h.Dir, "sqlite-live", "accounts.db")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, bytes.Repeat([]byte("no database "), 2000), 0o600); err != nil {
		t.Fatal(err)
	}
	h.StartUntil(`"msg":"store.files.open_failed"`)
	h.Eventually(func() bool {
		_, err := os.Stat(filepath.Join(h.Dir, "sqlite-live", "keep-all.json"))
		return err == nil
	})
	h.Stop()
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	h.Start()
	h.backup(key)
	if got := len(h.files("backups")); got < before {
		t.Errorf("right after the accounts are back there are %d files of backups, want the %d from before for a day", got, before)
	}
}

// While a file of the store does not open, nobody can tell what is sealed in it, so no new key
// takes the place of one that is missing.
func TestNoNewKeyBesideADamagedFile(t *testing.T) {
	h := home(t)
	h.Start()
	h.Stop()
	file := filepath.Join(h.Dir, "keys", "key")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.Dir, "sqlite-live", "tryout.db"), bytes.Repeat([]byte("no database "), 2000), 0o600); err != nil {
		t.Fatal(err)
	}
	h.StartUntil(`"msg":"store.key_file.away"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	if out, err := h.Command("admin", "new-key").CombinedOutput(); err == nil {
		t.Errorf("a new key was made:\n%s", out)
	}
	h.Stop()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("there is a key file now: %v", err)
	}
}

// A key file of another installation is found out beside a damaged file too.
func TestAForeignKeyBesideADamagedFile(t *testing.T) {
	h, other := home(t), home(t)
	h.Start()
	h.SetUp()
	key := h.Key("look", "view")
	h.Stop()
	other.Start()
	other.Stop()
	foreign, err := os.ReadFile(filepath.Join(other.Dir, "keys", "key"))
	if err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string][]byte{"keys/key": foreign, "sqlite-live/tryout.db": bytes.Repeat([]byte("no database "), 2000)} {
		if err := os.WriteFile(filepath.Join(h.Dir, filepath.FromSlash(file)), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.StartUntil(`"msg":"store.key_file.away"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	if got := h.wrong(key); !slices.Contains(got, "key_file_foreign") || !slices.Contains(got, "store_unreadable") {
		t.Errorf("the status says %v", got)
	}
}

// A second copy on the same folder ends and says why, and the first goes on.
func TestASecondCopyEnds(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	second := h.Command()
	second.Env = append(second.Env, "LISTEN_ADDR=127.0.0.1:0", "PLAIN_LISTEN_ADDR=127.0.0.1:0", "OPS_LISTEN_ADDR=127.0.0.1:0")
	said, err := second.CombinedOutput()
	if err == nil || !strings.Contains(string(said), "another copy of tryout runs on this folder") {
		t.Errorf("a second copy ends with %v and says:\n%s", err, said)
	}
	h.Call(200, "GET", "/terminals/all", "", nil, nil)
}

// A place for the commands that is none stops no app: they meet it at the usual one.
func TestASocketThatIsNoPath(t *testing.T) {
	h := home(t, "ADMIN_SOCKET=run/made-up")
	h.StartUntil(`"msg":"settings.value.refused"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	if out, err := h.Command("admin", "setup-token").CombinedOutput(); err != nil {
		t.Errorf("the command does not reach the app: %v\n%s", err, out)
	}
	if strings.Contains(h.Stop(), "run/made-up") {
		t.Error("the log repeats what was written there")
	}
}

// The form of the log follows the setting, from the next line on.
func TestTheLogAsText(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("settings", "view", "settings")
	h.Save("/settings/log", key, kit.Object{"level": "info", "format": "text"})
	h.Key("another", "view")
	log := h.Stop()
	if !strings.Contains(log, `"msg":"httpserver.ports.opened"`) || !strings.Contains(log, "level=INFO msg=") {
		t.Errorf("the log does not change its form:\n%s", log)
	}
}

// A start that fails half way leaves nothing behind that the next one stumbles over.
func TestAPortThatIsTaken(t *testing.T) {
	h := home(t)
	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", strings.TrimPrefix(h.Base, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if said, err := h.Command().CombinedOutput(); err == nil || !strings.Contains(string(said), "LISTEN_ADDR") || strings.Count(string(said), `"msg":"app.start.failed","stage":"ports"`) != 1 {
		t.Errorf("a start on a taken port ends with %v and says:\n%s", err, said)
	}
	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("it took %v to end", took)
	}
	if err := taken.Close(); err != nil {
		t.Fatal(err)
	}
	h.Start()
	h.SetUp()
}

// A key that is deleted takes its open terminals along, and a program that does not listen
// holds no stop up.
func TestWhatEndsATerminal(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands")
	id := h.Open(key)
	line := h.Dial(id, key)
	line.Type("trap '' TERM HUP INT; echo is-$((6*7))\n")
	line.Shows("is-42")
	var keys []struct{ ID json.RawMessage }
	h.Call(200, "GET", "/auth/apikeys", "", nil, &keys)
	h.Call(204, "DELETE", "/auth/apikeys/"+strings.Trim(string(keys[0].ID), `"`), "", nil, nil)
	line.Ends()
	h.Refused(401, "auth_key_invalid", "GET", "/terminals/all", key, nil)
	if got := h.Terminals(""); !slices.Equal(got, []string{id}) {
		t.Errorf("the list has %v, and %s goes on without that key", got, id)
	}
	h.Stop() // which looks at the time it takes
}

const terminals = "/settings/terminals"

// A setting holds at once, a backup brings it back, and the key of a program still opens the
// app after that.
func TestABackupComesBack(t *testing.T) {
	h := home(t)
	h.Start()
	secret := h.SetUp()
	key := h.Key("everything", "view", "screen", "tabs", "commands", "settings")
	h.Save(terminals, key, kit.Object{"max_open": 1, "kept_lines": 1000})
	h.Open(key)
	h.Refused(409, "terminal_limit", "POST", "/terminals", key, kit.Object{"id": kit.NewID()})
	run := h.backup(key)
	h.Save(terminals, key, kit.Object{"max_open": 2, "kept_lines": 1000})
	h.Open(key)
	h.Refused(403, "auth_right_required", "POST", "/backups/restore", key, kit.Object{"run": run})
	h.Call(202, "POST", "/backups/restore", "", kit.Object{"run": run}, nil)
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

	// The settings of the backup can keep less than those of today, so nothing old is deleted
	// before somebody has looked at them.
	if got := h.wrong(key); !slices.Equal(got, []string{"settings_unconfirmed"}) {
		t.Errorf("after a restore the status says %v", got)
	}
	h.SignIn(secret)
	var sections struct {
		Tag       string
		Confirmed bool
		Waits     []string
	}
	h.Call(200, "GET", "/settings/sections", "", nil, &sections)
	if sections.Confirmed || !slices.Equal(sections.Waits, []string{"deletes"}) {
		t.Errorf("after a restore the settings say %+v", sections)
	}
	tag := `"` + sections.Tag + `"`
	h.Refused(403, "right_missing", "POST", "/settings/confirm", key, nil, "If-Match", tag) // it can delete backups
	h.Call(204, "POST", "/settings/confirm", "", nil, nil, "If-Match", tag)
	if got := h.wrong(key); len(got) != 0 {
		t.Errorf("after the yes the status says %v", got)
	}

	// Back to how it was before the restore: the yes of then was for the data of then.
	h.Stop()
	h.Says("store", "back")
	h.Start()
	h.Call(200, "GET", terminals, key, nil, &view)
	if got := h.wrong(key); view.Value.MaxOpen != 2 || !slices.Equal(got, []string{"settings_unconfirmed"}) {
		t.Errorf("after the way back %d terminals may be open, want 2, and the status says %v", view.Value.MaxOpen, got)
	}
}

// Where nobody gets in through the page, a command on the server names the address and the proxy
// that the app is behind, and another one takes the way in back to its beginning.
func TestTheWayInFromTheServer(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "settings")
	proxies := func() []string {
		var view struct {
			Value struct {
				Trusted []string `json:"trusted_proxies"`
			}
		}
		h.Call(200, "GET", "/signin/reach", key, nil, &view)
		return view.Value.Trusted
	}
	h.Admin("set-address", "https://tryout.example.org", "--proxy", "172.20.0.5")
	if got := proxies(); !slices.Equal(got, []string{"172.20.0.5"}) {
		t.Errorf("the app trusts %v", got)
	}
	h.Admin("reset-reach")
	if got := proxies(); len(got) != 0 {
		t.Errorf("after the reset the app trusts %v", got)
	}
}

// Whoever comes through the proxy counts by their own address: a stranger's wrong passwords hold
// nobody else up.
func TestAProxyIsNoVisitor(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	h.Admin("set-address", "https://tryout.example.org", "--proxy", "127.0.0.1")
	h.Stop()
	h.Start() // with a browser that has never signed in
	try := func(from, name, password string) int {
		status, _ := h.Try("POST", "/auth/login/password", "", kit.Object{"username": name, "password": password}, "X-Forwarded-For", from, "X-Forwarded-Proto", "https")
		return status
	}
	tries := 1
	for ; tries < 50 && try("203.0.113.7", "somebody", "a wrong password") != 429; tries++ {
	}
	if tries == 50 {
		t.Fatal("nobody stops a stranger who tries passwords")
	}
	if got := try("203.0.113.8", kit.Username, kit.Password); got != 200 {
		t.Errorf("after %d wrong passwords of a stranger the owner gets %d at another address", tries, got)
	}
	if log := h.Stop(); !strings.Contains(log, `"client_ip":"203.0.113.7"`) || strings.Contains(log, `"client_ip":"127.0.0.1"`) {
		t.Errorf("the log does not say who came through the proxy:\n%s", log)
	}
}

// A key for the settings sets the backups up. To keep fewer of them takes a tick of its own, or a
// stolen one could have spoilt data push out every good one.
func TestAKeySetsTheBackupsUp(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "settings")
	const section = "/settings/backups"
	h.Save(section, key, kit.Object{"hour": 4, "nightly": 14, "by_hand": 7, "by_key": 3})
	h.Call(200, "GET", "/backups/folders", key, nil, nil)
	if status, answer := h.Try("POST", "/backups/move", key, kit.Object{"folder": "not-mounted"}); status == 401 || status == 403 {
		t.Errorf("a key that may save the settings chooses no folder: %d %s", status, answer)
	}
	fewer := kit.Object{"value": kit.Object{"hour": 4, "nightly": 2, "by_hand": 7, "by_key": 3}}
	h.Refused(403, "right_missing", "PUT", section, key, fewer, "If-Match", h.Tag(section, key))
	look := h.Key("look", "view")
	h.Refused(403, "auth_right_required", "PUT", section, look, fewer, "If-Match", h.Tag(section, key))
	// A script whose key has this one tick alone reads the section, whose tag each save sends.
	script := h.Key("a script", "settings")
	h.Save("/settings/backups", script, kit.Object{"hour": 5, "nightly": 14, "by_hand": 7, "by_key": 3})
	// Whoever may only look sees in their state when they are made and how many stay.
	looks := h.Key("looks", "view")
	h.Refused(403, "auth_right_required", "GET", "/settings/backups", looks, nil)
	var state struct{ Settings struct{ Hour, Nightly int } }
	h.Call(200, "GET", "/backups/state", looks, nil, &state)
	if state.Settings.Hour != 5 || state.Settings.Nightly != 14 {
		t.Errorf("the state of the backups says %+v, want hour 5 and 14 that stay", state.Settings)
	}
}

// Who gives an agent a key with every tick is asked for nothing any more: it sets up all there
// is, and brings a backup back. A key that may only look changes nothing.
func TestAKeyWithEveryTickNeedsNobody(t *testing.T) {
	h := home(t)
	h.Start()
	secret := h.SetUp()
	key, look := h.Key("everything", "view", "screen", "tabs", "commands", "settings", "api_keys", "sign_in", "backups"), h.Key("look", "view")
	value := func(section string) kit.Object {
		var view struct{ Value kit.Object }
		h.Call(200, "GET", section, key, nil, &view)
		return view.Value
	}
	save := func(section, field string, to any) {
		now := value(section)
		now[field] = to
		h.Refused(403, "auth_right_required", "PUT", section, look, kit.Object{"value": now}, "If-Match", h.Tag(section, key))
		h.Save(section, key, now)
		if got := value(section)[field]; !reflect.DeepEqual(got, to) {
			t.Errorf("%s has %v for %s, want %v", section, got, field, to)
		}
	}
	save(terminals, "max_open", 7.0)
	save("/settings/general", "time_zone", "Europe/Paris")
	save("/settings/backups", "nightly", 2.0) // fewer than before
	save("/signin/reach", "trusted_proxies", []any{"192.0.2.7/32"})
	save("/signin/address", "address", "https://terminal.example.org")
	run := h.backup(key)
	save(terminals, "max_open", 8.0)
	h.Refused(403, "auth_right_required", "POST", "/backups/restore", look, kit.Object{"run": run})
	h.Call(202, "POST", "/backups/restore", key, kit.Object{"run": run}, nil)
	h.Ended()
	h.Start()
	h.SignIn(secret)
	h.noted(t, run, "tryout.backup_restore", "everything")
	if got := value(terminals)["max_open"]; got != 7.0 {
		t.Errorf("%v terminals may be open after the restore, want 7 as in the backup", got)
	}
	tag := h.Tag("/settings/sections", key)
	h.Refused(403, "auth_right_required", "POST", "/settings/confirm", look, nil, "If-Match", tag)
	h.Call(204, "POST", "/settings/confirm", key, nil, nil, "If-Match", tag)
	if wrong := h.wrong(key); len(wrong) != 0 {
		t.Errorf("after the yes of the key this is wrong: %v", wrong)
	}
	h.Refused(403, "auth_right_required", "DELETE", "/backups/runs/"+run, look, nil)
	h.Call(204, "DELETE", "/backups/runs/"+run, key, nil, nil)
	h.noted(t, run, "tryout.backup_delete", "everything")
}

// noted fails the test when the security log has no line of this kind about subject by the key
// with this label.
func (h app) noted(t *testing.T, subject, kind, label string) {
	t.Helper()
	var page struct {
		Entries []struct {
			Detail string
			Actor  struct{ Label, Username string }
		}
	}
	h.Call(200, "GET", "/auth/security-log?limit=100&kind="+kind, "", nil, &page)
	if e := page.Entries; len(e) != 1 || e[0].Detail != subject || e[0].Actor.Label != label || e[0].Actor.Username != kit.Username {
		t.Errorf("the security log has %+v for %s, want one line about %s by %s", e, kind, subject, label)
	}
}

// A server that has lost its store shows its backups to whoever has the code of the server,
// and to nobody else, and one of them brings everything back.
func TestALostStoreComesBackInTheFirstSetup(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	key := h.Key("everything", "view", "settings")
	h.Save(terminals, key, kit.Object{"max_open": 7, "kept_lines": 1000})
	run := h.backup(key)
	h.Stop()
	h.olderBackups(12)
	if err := os.RemoveAll(filepath.Join(h.Dir, "sqlite-live")); err != nil {
		t.Fatal(err)
	}
	h.StartUntil(`"msg":"store.files.lost"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.Refused(401, "auth_key_invalid", "GET", "/backups/runs", key, nil)
	h.Refused(403, "auth_setup_refused", "GET", "/backups/setup/runs", "", nil)
	code := []string{"X-Auth-Setup-Token", h.Admin("setup-token")}
	h.Call(202, "POST", "/backups/setup/restore", "", kit.Object{"run": run, "agreed": h.asks("/backups/setup/runs", run, code...)}, nil, code...)
	h.Ended()
	h.Start() // it brings the backup back
	h.Stop()

	// Whoever does not go on with the setup has backups each night all the same, and keeps the old.
	isNew := h.onlyBackupsBeforeToday()
	old := h.files("backups")
	h.Start()
	h.Refused(401, "auth_key_invalid", "GET", "/status", key, nil) // a backup lets nobody in
	h.Eventually(isNew)
	for _, name := range old {
		if !slices.Contains(h.files("backups"), name) {
			t.Errorf("%s is gone before anybody has set the app up", name)
		}
	}
	h.SetUp()
	var view struct {
		Value struct {
			MaxOpen int `json:"max_open"`
		}
	}
	h.Call(200, "GET", terminals, "", nil, &view)
	if view.Value.MaxOpen != 7 {
		t.Errorf("%d terminals may be open, want 7 as in the backup", view.Value.MaxOpen)
	}
	// Somebody kept far more backups than a new app does, and has not seen its settings yet.
	before := h.files("backups")
	h.backup(h.Key("everything", "view", "settings"))
	now := h.files("backups")
	if gone := slices.DeleteFunc(before, func(f string) bool { return slices.Contains(now, f) }); len(before) < 24 || len(gone) > 0 {
		t.Errorf("of %d files of backups these are gone before anybody has confirmed the settings: %v", len(before), gone)
	}
}

// Only the accounts are lost and both files come back. The store is the same one then, so a night
// that counts its backups could remove the good ones, while nobody can sign in to stop it.
func TestNoBackupGoesAfterTheAccountsCameBack(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	h.backup(h.Key("everything", "view", "settings"))
	h.Stop()
	h.olderBackups(12)
	isNew := h.onlyBackupsBeforeToday()
	live, err := filepath.Glob(filepath.Join(h.Dir, "sqlite-live", "accounts.db*"))
	if err != nil || len(live) == 0 {
		t.Fatalf("the accounts lie in %v, %v", live, err)
	}
	for _, file := range live {
		if err := os.RemoveAll(file); err != nil {
			t.Fatal(err)
		}
	}
	names, _ := h.newestBackup()
	h.Says(append([]string{"store", "restore"}, names...)...)
	old := h.files("backups")
	h.Start()
	h.Eventually(isNew)
	h.Stop() // it waits for the night
	// So they also stay for a day after somebody has set the app up.
	if _, err := os.Stat(filepath.Join(h.Dir, "sqlite-live", "keep-all.json")); err != nil {
		t.Error("nothing says that all backups have to stay: ", err)
	}
	now := h.files("backups")
	if gone := slices.DeleteFunc(old, func(f string) bool { return slices.Contains(now, f) }); len(gone) > 0 {
		t.Errorf("these are gone before anybody has set the app up: %v", gone)
	}
}

// Until somebody has chosen after a loss, each start says so and no empty backup lies on top of
// the good ones. Whoever sets the app up anew has chosen.
func TestALostStoreBeginsAgain(t *testing.T) {
	h := home(t)
	h.Start()
	h.SetUp()
	h.backup(h.Key("everything", "view", "settings"))
	h.Stop()
	good := h.files("backups")
	if err := os.RemoveAll(filepath.Join(h.Dir, "sqlite-live")); err != nil {
		t.Fatal(err)
	}
	isLost := func() bool {
		status, said := h.Get(h.Ops + "/healthz")
		return status == http.StatusServiceUnavailable && strings.Contains(said, "store_lost")
	}
	for range 2 {
		h.Start()
		h.Eventually(isLost)
		h.alarms("store_lost", "tryout")
		h.Stop()
		if now := h.files("backups"); !slices.Equal(now, good) {
			t.Errorf("the backups are %v before anybody has chosen, want %v", now, good)
		}
	}
	h.Start()
	h.SetUp()
	h.Eventually(func() bool { return !isLost() })
	key := h.Key("everything", "view", "settings")
	h.backup(key)
	if wrong := h.wrong(key); slices.Contains(wrong, "store_lost") {
		t.Errorf("after the first setup this is wrong: %v", wrong)
	}
	h.Stop()
	h.Start()
	if isLost() {
		t.Error("the choice is forgotten at the next start")
	}
}

// newestBackup are the files of the backup that was made last, and when.
func (h app) newestBackup() (names []string, at time.Time) {
	for _, name := range h.files("backups") {
		if !strings.HasSuffix(name, ".db") { // one that is being written
			continue
		}
		made, err := time.Parse(stampForm, name[strings.LastIndex(name, "-")+1:])
		switch {
		case err != nil:
			panic(err)
		case made.After(at):
			names, at = nil, made
		}
		if made.Equal(at) {
			names = append(names, name)
		}
	}
	return names, at
}

const stampForm = "20060102T150405Z.db"

// onlyOlderBackups removes the newest: a key makes one in five minutes, so the next start has to
// find only older ones.
func (h app) onlyOlderBackups() {
	names, _ := h.newestBackup()
	for _, name := range names {
		if err := os.Remove(filepath.Join(h.Dir, "backups", name)); err != nil {
			panic(err)
		}
	}
}

// onlyBackupsBeforeToday removes those of today, the app's own first one too, and returns
// whether there is a new one since.
func (h app) onlyBackupsBeforeToday() (isNew func() bool) {
	yesterday := time.Now().Add(-23 * time.Hour)
	isNew = func() bool { _, at := h.newestBackup(); return at.After(yesterday) }
	for isNew() {
		h.onlyOlderBackups()
	}
	return isNew
}

// olderBackups puts n backups like the newest beside it, a day apart.
func (h app) olderBackups(n int) {
	names, at := h.newestBackup()
	for _, name := range names {
		for day := range n {
			older := strings.Replace(name, at.Format(stampForm), at.AddDate(0, 0, -1-day).Format(stampForm), 1)
			if err := os.Link(filepath.Join(h.Dir, "backups", name), filepath.Join(h.Dir, "backups", older)); err != nil {
				panic(err)
			}
		}
	}
}

// files are the names in a folder of the data.
func (h app) files(folder string) (names []string) {
	all, err := os.ReadDir(filepath.Join(h.Dir, folder))
	if err != nil {
		panic(err)
	}
	for _, one := range all {
		names = append(names, one.Name())
	}
	return names
}

// An app that keeps its terminals and has work to do before it opens them: the server is ready
// meanwhile, the list says why it is empty, nothing saved is lost by a stop in the middle of it,
// and then the terminals are back under their ids.
func TestTheTerminalsComeBackAfterTheWork(t *testing.T) {
	file := filepath.Join(t.TempDir(), "installed")
	h := home(t, "TRYOUT_WAITS_FOR="+file)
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
