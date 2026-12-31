package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// keptPart holds the terminals over a restart, in the app's own file.
var keptPart = sqlitestore.Part{
	Name:  "tryout_terminals",
	Steps: []sqlitestore.Step{{SQL: `create table tryout_terminals(name text not null primary key check(name = 'all'), terminals text not null) strict`}},
}

// keeper is an app that keeps its terminals, and has work to do before the first of them
// opens: it waits for a file, as another app waits for what it installs.
type keeper struct {
	app     *terminalapp.App
	kept    *terminal.SessionSet
	m       *terminal.SessionManager
	settled chan struct{} // closes once this app opens no terminal by itself any more
	file    string
	ready   atomic.Bool
}

func newKeeper(ctx context.Context, a *terminalapp.App, file string) (*keeper, error) {
	k := &keeper{app: a, file: file, settled: make(chan struct{})}
	return k, a.DB().Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		text, found, err := sqlitestore.One(ctx, t, func(r *sql.Rows) (s string, err error) {
			err = r.Scan(&s)
			return s, err
		}, `select terminals from tryout_terminals`)
		if err != nil || !found {
			return err
		}
		set, err := terminal.ParseSessionSet([]byte(text))
		k.kept = &set
		return err
	})
}

func (k *keeper) save(ctx context.Context, set *terminal.SessionSet) error {
	text, err := json.Marshal(set)
	if err != nil {
		return err
	}
	return k.app.DB().Save(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		_, err := t.ExecContext(ctx, `insert into tryout_terminals(name, terminals) values('all', ?) on conflict(name) do update set terminals = excluded.terminals`, string(text))
		return err
	})
}

func (k *keeper) options() []terminal.ManagerOption {
	o := []terminal.ManagerOption{
		terminal.WithSessionSetSave(func(ctx context.Context, set terminal.SessionSet) error { return k.save(ctx, &set) }, nil),
		terminal.WithReady(func() *terminal.NotReady {
			if k.ready.Load() {
				return nil
			}
			return &terminal.NotReady{Message: "The tools are being installed", Restoring: k.kept != nil}
		}),
	}
	if k.kept != nil {
		o = append(o, terminal.WithPendingRestore(k.kept))
	}
	return o
}

func (k *keeper) part() lifecycle.Part {
	return lifecycle.Part{Name: "restore", Run: func(ctx context.Context) error {
		err := k.restore(ctx)
		close(k.settled)
		if err != nil && ctx.Err() == nil {
			return err
		}
		<-ctx.Done()
		return nil
	}}
}

func (k *keeper) restore(ctx context.Context) error {
	for {
		if _, err := os.Stat(k.file); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	if k.kept != nil {
		if _, err := k.m.RestoreSessionSet(ctx, k.kept, func(context.Context, int, terminal.SessionSetEntry) (terminal.CreateSpec, bool) {
			return terminal.CreateSpec{Build: func(terminal.SessionID) *terminal.Handler { return k.shell() }}, true
		}); err != nil {
			return err
		}
	}
	k.ready.Store(true)
	return nil
}

func (k *keeper) shell() *terminal.Handler {
	return terminal.NewHandler([]string{"/bin/sh"}, k.app.TerminalOptions()...)
}

func (k *keeper) drain(ctx context.Context) {
	select {
	case <-k.settled:
	case <-ctx.Done():
	}
}
