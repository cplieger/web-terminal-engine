package terminalapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// Describe answers the derived table of an app with its own rows, for the program that writes
// the documents and the client of its API (package wirespec). It opens the app over an empty
// folder, listens nowhere and leaves nothing behind.
func Describe(ctx context.Context, c *Config, own func(*App) *Rows) (t *httpwire.Table, err error) {
	dir, err := os.MkdirTemp("", c.Program+"-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	a := &App{c: *c, env: &Env{DataDir: dir, KeyPath: filepath.Join(dir, "keys", "key")}, renamed: make(chan struct{}, 1)}
	a.c.Schema = []byte("{}") // a table with the rows that give the documents out
	err = a.c.check()
	if err != nil {
		return nil, err
	}
	a.log = a.c.Logger
	defer func() { err = errors.Join(err, a.Close(ctx)) }()
	err = a.openData(ctx)
	if err != nil {
		return nil, err
	}
	m := terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler { return nil }, a.ManagerOptions()...)
	defer func() { err = errors.Join(err, m.Shutdown(ctx)) }()
	rows := &Rows{}
	if own != nil {
		rows = own(a)
	}
	table, guard, _, err := a.table(m, rows)
	if err != nil {
		return nil, err
	}
	return httpwire.Derive(table, guard.Codes)
}
