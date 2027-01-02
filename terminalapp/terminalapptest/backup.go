package terminalapptest

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// TakesABackupBack makes a backup on the command line, changes a setting, and takes the backup
// back. It is for each app: a command that names fewer parts of the store than the server calls
// every backup one of a newer version. secret is what SetUp has answered: the owner's second
// factor has to count after a restore too, in a browser that has no session.
func (h *Home) TakesABackupBack(key string, secret []byte) {
	h.t.Helper()
	most := func() int {
		var section struct {
			Value struct {
				MaxOpen int `json:"max_open"`
			} `json:"value"`
		}
		h.Call(http.StatusOK, http.MethodGet, terminalSettings, key, nil, &section)
		return section.Value.MaxOpen
	}
	h.mayOpen(key, 3)
	h.Stop()
	h.Says("store", "backup")
	restore := append([]string{"store", "restore"}, h.backups()...)
	h.Start()
	h.mayOpen(key, 4)
	h.Stop()
	if said := h.Says(restore...); !strings.Contains(said, `"max_open":3`) {
		h.t.Errorf("the restore does not say which settings count now: %s", said)
	}
	h.Start()
	if got := most(); got != 3 {
		h.t.Errorf("after the restore %d terminals may be open, want 3 as in the backup", got)
	}
	h.SignIn(secret)
	h.Stop()
	h.Says("store", "back")
	h.Start()
	if got := most(); got != 4 {
		h.t.Errorf("after the way back %d terminals may be open, want 4 as before the restore", got)
	}
	h.SignIn(secret)
}

const terminalSettings = "/settings/terminals"

// mayOpen saves how many terminals may be open.
func (h *Home) mayOpen(key string, most int) {
	h.t.Helper()
	h.Save(terminalSettings, key, Object{"max_open": most, "kept_lines": 1000})
}

// backups are the names of the files that can come back.
func (h *Home) backups() (names []string) {
	h.t.Helper()
	for line := range strings.Lines(h.Says("store", "backups")) {
		if name, _, _ := strings.Cut(line, " "); strings.HasSuffix(name, ".db") {
			names = append(names, name)
		}
	}
	return names
}

// DamageInside overwrites each page of the file name of the store that holds text, and leaves the
// rest. So the file still opens, as after a bad place on the disk.
func (h *Home) DamageInside(name, text string) {
	h.t.Helper()
	live, err := os.OpenRoot(filepath.Join(h.Dir, "sqlite-live"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = live.Close() }()
	all, err := live.ReadFile(name)
	if err != nil {
		h.t.Fatal(err)
	}
	size := int(binary.BigEndian.Uint16(all[16:]))
	if size == 1 {
		size = 1 << 16
	}
	hit := 0
	for at := size; at+size <= len(all); at += size {
		if page := all[at : at+size]; bytes.Contains(page, []byte(text)) {
			copy(page, bytes.Repeat([]byte{0xff}, size))
			hit++
		}
	}
	if hit == 0 {
		h.t.Fatalf("no page of %s but the first holds %q", name, text)
	}
	if err := live.WriteFile(name, all, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// OutlivesADamagedFile damages the file with the app's settings. The server starts all the same,
// its owner signs in, and a backup brings the file back on the command line. It is for each app:
// what an app adds to the server has to be there on such a day as well. Then it does the same with
// each place of the file that holds one of inside, which the app reads at its start.
func (h *Home) OutlivesADamagedFile(key string, secret []byte, inside ...string) {
	h.t.Helper()
	h.Stop()
	h.Says("store", "backup")
	restore := append([]string{"store", "restore"}, h.backups()...)
	files, err := filepath.Glob(filepath.Join(h.Dir, "sqlite-live", "*.db"))
	if err != nil || len(files) != 2 {
		h.t.Fatalf("the files of the store are %v: %v", files, err)
	}
	file := files[slices.IndexFunc(files, func(f string) bool { return filepath.Base(f) != "accounts.db" })]
	if err := os.WriteFile(file, bytes.Repeat([]byte("no database "), 2000), 0o600); err != nil {
		h.t.Fatal(err)
	}
	h.startsWithoutItsFile(key)
	h.SignIn(secret)
	h.Stop()
	h.Says(append(restore, "--without-today="+strings.TrimSuffix(filepath.Base(file), ".db"))...)
	for _, text := range inside {
		h.DamageInside(filepath.Base(file), text)
		h.startsWithoutItsFile(key)
		h.Stop()
		h.Says(append(restore, "--without-today="+strings.TrimSuffix(filepath.Base(file), ".db"))...)
	}
	h.Start()
	h.mayOpen(key, 3)
}

func (h *Home) startsWithoutItsFile(key string) {
	h.t.Helper()
	h.StartUntil(`"msg":"store.files.open_failed"`)
	h.WaitFor(`"msg":"httpserver.ports.opened"`)
	h.Eventually(h.Listens)
	h.Refused(http.StatusServiceUnavailable, "terminals_restoring", http.MethodPost, "/terminals", key, Object{"id": NewID()})
}
