package terminalapptest

import (
	"net/http"
	"strings"
)

// TakesABackupBack makes a backup on the command line, changes a setting, and takes the backup
// back. It is for each app: a command that names fewer parts of the store than the server calls
// every backup one of a newer version. secret is what SetUp has answered: the owner's second
// factor has to count after a restore too, in a browser that has no session.
func (h *Home) TakesABackupBack(key string, secret []byte) {
	h.t.Helper()
	const path = "/settings/terminals"
	most := func() int {
		var section struct {
			Value struct {
				MaxOpen int `json:"max_open"`
			} `json:"value"`
		}
		h.Call(http.StatusOK, http.MethodGet, path, key, nil, &section)
		return section.Value.MaxOpen
	}
	h.Save(path, key, Object{"max_open": 3, "kept_lines": 1000})
	h.Stop()
	h.Says("store", "backup")
	restore := []string{"store", "restore"}
	for line := range strings.Lines(h.Says("store", "backups")) {
		if name, _, _ := strings.Cut(line, " "); strings.HasSuffix(name, ".db") {
			restore = append(restore, name)
		}
	}
	h.Start()
	h.Save(path, key, Object{"max_open": 4, "kept_lines": 1000})
	h.Stop()
	h.Says(restore...)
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
