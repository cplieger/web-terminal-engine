package terminalapp

import (
	"cmp"
	"context"
	"path/filepath"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/accesswire/signin"
	"github.com/cplieger/access/account"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/backupapi"
)

// backupPlace is where somebody mounts other folders for the backups, such as a share. Only a
// test changes it.
var backupPlace = "/backups"

// backupConfig is what the backups are made with and brought back by, by the server and by
// `<program> store`.
func backupConfig(c *Config, dataDir string, store *sqlitestore.Config, all *settings.Settings, signIn *signin.Set) backup.Config {
	return backup.Config{
		Store: *store, App: c.ID, Program: c.Program, Dir: filepath.Join(dataDir, backupFolder), Logger: c.Logger,
		// The command shows these after a restore.
		Settings: map[string]*settings.Settings{c.ID: all, accountsFile: signIn.Settings()},
	}
}

// nobodySignsIn says that nobody can sign in now, or that nobody can tell. Then no backup goes:
// nobody could say that more of them have to stay.
func (a *App) nobodySignsIn() bool {
	if a.health.away.Load() != nil || a.people == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	if st, err := a.people.State(ctx, account.Client{}); err != nil || st.SetupRequired {
		return true
	}
	_, err := a.signInConditions(ctx)
	return err != nil
}

func (a *App) openBackups(store *sqlitestore.Config, signIn *signin.Set) error {
	conf := backupConfig(&a.c, a.env.DataDir, store, a.settings.all, signIn)
	conf.Open = func() *sqlitestore.Set { return a.store }
	conf.KeyID = func() string { return a.sealer().KeyIDs().Current }
	conf.Changed = func() { a.calls.Changed() }
	conf.KeepAll = a.nobodySignsIn
	conf.KeyGone = a.keyIsGone
	var err error
	if a.backups, err = backup.New(conf); err != nil {
		return err
	}
	if a.figures != nil {
		if fault := a.figures.Register(a.backups.Metrics()); fault != nil {
			return fault
		}
	}
	a.calls, err = backupapi.New(backupapi.Config{
		Backups: a.backups, Store: conf.Store, Open: conf.Open, Dir: conf.Dir, Place: backupPlace,
		Section: a.settings.backups, SettingsFile: a.c.ID, Changes: "backups", Who: who, Logger: a.log, Zone: a.settings.zone.Load,
		Read: scoped(access.RightView), Make: scoped(access.RightSettings), Settings: scoped(access.RightSettings), Restore: accesswire.BackupsAccess(), Setup: accesswire.SetupAccess(),
		Restart: func() {
			if stop := a.restart.Load(); stop != nil {
				a.log.Info("app.restart.asked", "detail", "Somebody has asked to bring something back, which the next start tries.")
				(*stop)()
			}
		},
		RestartNote: func(context.Context) (string, error) {
			return "Every open terminal ends, with the program in it.", nil
		},
		Before: func(ctx context.Context, act backupapi.Act) error {
			subject, right := string(cmp.Or(act.Run, act.State, backupapi.Name(act.Folder))), access.RightBackups
			if act.Does == backupapi.DeedMove {
				right = "" // whoever may set the backups up may choose their folder
			}
			a.log.InfoContext(ctx, "backup.change.asked", "does", string(act.Does), "subject", subject, "by", who(ctx))
			return a.note(ctx, right, "backup_"+string(act.Does), subject)
		},
	})
	return err
}

// setupSoon is how often an app that nobody has set up looks whether somebody has.
const setupSoon = 2 * time.Second

// nights makes the nightly backups once somebody has set the app up, or has brought a backup
// back. Before that nothing in it is worth one, and one under way would keep the first setup
// from bringing an older one back.
func (a *App) nights(ctx context.Context) error {
	if a.noFile != nil { // a good backup is what brings it back, and none is to be pushed out
		<-ctx.Done()
		return ctx.Err()
	}
	for {
		// Where nobody can tell, there can be one: Nights also writes down that all have to stay.
		if st, err := a.people.State(ctx, account.Client{}); err != nil || !st.SetupRequired || st.Restored {
			a.backups.Nights(ctx, a.calls.Night)
			return ctx.Err()
		}
		select {
		case <-time.After(setupSoon):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// carryOut brings back what somebody has asked for, before the store opens. Where that cannot
// be, the app goes on with the store it finds, and the answer to who asked says why.
func (a *App) carryOut(ctx context.Context) {
	switch err := a.backups.CarryOut(ctx); {
	case err == nil:
	case ctx.Err() != nil:
		a.log.InfoContext(ctx, "backup.restore.stopped", "detail", "A stop has ended what somebody asked to bring back.", "error", err)
	default:
		a.log.ErrorContext(ctx, "backup.restore.failed", "detail", "What somebody asked to bring back was not brought back.", "error", err)
	}
}

// openedBackups takes what is set for the backups, and what became of a restore that a power
// cut has ended.
func (a *App) openedBackups(ctx context.Context) {
	if _, _, err := a.backups.Last(ctx); err != nil {
		a.log.WarnContext(ctx, "backup.restore.unknown", "detail", "Nobody can say whether what somebody asked to bring back was brought back.", "error", err)
	}
	if err := a.calls.Apply(ctx); err != nil {
		a.log.ErrorContext(ctx, "backup.settings.read_failed", "detail", "The settings of the backups cannot be read, so the usual number is kept.", "error", err)
	}
}
