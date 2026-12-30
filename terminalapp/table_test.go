package terminalapp

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// opened is an app over an empty folder, whose environment is the test's own.
func opened(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	t.Setenv("KEY_PATH", "")
	t.Setenv("ADMIN_SOCKET", filepath.Join(dir, "admin.sock"))
	a, err := Open(t.Context(), &Config{Program: "example-terminal", ID: "example", Title: "Example", Ports: Ports{"127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"}, Metrics: http.NotFoundHandler()})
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

func TestTheRows(t *testing.T) {
	a := opened(t)
	m := terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler { return terminal.NewHandler([]string{"/bin/sh"}) })
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	api, _, err := a.newAPI(m, &Rows{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range api.Table().Endpoints {
		t.Logf("%-40s %-6s %-46s %v %q %v person=%v recent=%v", e.Name, e.Method, api.Table().Path(&e), e.Access.Class, e.Access.Scope, e.Access.Schemes, e.Access.PersonOnly, e.Access.RecentAuth)
	}
}
