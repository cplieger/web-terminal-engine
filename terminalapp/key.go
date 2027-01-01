package terminalapp

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io/fs"
	"time"

	"github.com/cplieger/access/accessadmin"
	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sqlitestore"
)

// keyFileWait bounds the wait for another process that holds the key file.
const keyFileWait = 10 * time.Second

// openKeyFile opens the key file. While there is none, the answer holds no key yet. A file that
// cannot be used stops nobody: it is a reason to run without what was sealed.
func (a *App) openKeyFile(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, keyFileWait)
	defer cancel()
	var err error
	a.key, err = sealed.OpenKeyFile(wait, a.env.KeyPath, sealed.WithLogger(a.log))
	switch {
	case err == nil:
		a.closes(func(context.Context) error { return a.key.Close() })
	case ctx.Err() != nil, errors.Is(err, sealed.ErrKeyFileInUse):
		return err
	}
	a.keyFault = err
	return nil
}

// sealer is that of the key file. Where no key can be used it holds none, and seals nothing.
func (a *App) sealer() *sealed.Sealer { return cmp.Or(a.key.Sealer(), &sealed.Sealer{}) }

// unusable says in one word why a key file cannot be used, as sealed.UnusableReason of core's
// next version does.
func unusable(err error) string {
	switch {
	case errors.Is(err, sealed.ErrKeyFileFormat):
		return "damaged"
	case errors.Is(err, filesafe.ErrNotOwned):
		return "wrong_owner"
	case errors.Is(err, fs.ErrPermission):
		return "no_access"
	}
	return "other"
}

// awayKey is why the app runs without what it has sealed.
type awayKey struct {
	condition health.Code
	reason    string // for /healthz
}

var (
	keyMissing  = awayKey{urgent(health.KeyFileMissing()), "key_file_missing: the key file is gone, so put the one back that this store was used with"}
	keyForeign  = awayKey{urgent(health.KeyFileForeign()), "key_file_foreign: the key file is that of another installation, so put the one back that this store was used with"}
	keyUnusable = awayKey{urgent(health.KeyFileUnusable()), "key_file_unusable: the key file is there, and the app cannot read a key out of it: the log says why"}
)

func urgent(c health.Code) health.Code {
	c.Urgent = true
	return c
}

// fitKey sees to it that the key file holds the key of the store. It makes one only while
// nothing is sealed: a file that is gone comes from a copy or by the word of a person
// (newKey), and never from here. Until then the app runs without what it has sealed.
func (a *App) fitKey(ctx context.Context) error {
	has := a.sealer().KeyIDs().Current != ""
	k, err := a.store.CheckKey(ctx, a.sealer())
	away, why := &keyMissing, "missing"
	switch {
	case a.keyFault != nil:
		away, err = &keyUnusable, a.keyFault
	case k.Foreign:
		// Its key is taken from everything at once, or a secret saved meanwhile would open
		// with this file alone. It is gone whatever Close answers.
		away, why, err = &keyForeign, "foreign", errors.Join(err, a.key.Close())
	case has:
		if err != nil {
			a.log.WarnContext(ctx, "store.key_file.unchecked", "detail", "Nobody can tell whether the key file is the one that this store was used with.", "error", err)
		}
		return nil
	case err != nil || k.Sealed > 0: // a file that does not open can hold something sealed
	default:
		if err = a.key.Create(ctx); err == nil {
			a.log.InfoContext(ctx, "store.key_file.created", "detail", "The key file was made at KEY_PATH. Whoever has it and the store can read the secrets in the store, so keep a copy of it apart from the backups.")
			return a.store.NewKey(ctx, a.sealer()) // or the file of another installation passes for it at the next start
		}
		away, a.keyFault = &keyUnusable, err
	}
	if away == &keyUnusable {
		why = unusable(a.keyFault)
	}
	a.health.away.Store(away)
	a.log.ErrorContext(ctx, "store.key_file.away", "detail", "The app runs without the secrets it has stored. Stop the app, put the key file back that this store was used with, and start it again. Where it is lost for good, the command new-key makes a new one. A file that lies there has to be moved away for that, before another start.",
		"code", away.condition.Name, "reason", why, "path", a.env.KeyPath, "sealed", k.Sealed, "error", err)
	return nil
}

// newKey makes a new key file in place of one that is gone for good, by the word of a person.
// It answers how many stored values open no more. An app that has its key makes none, also when
// the file goes away while it runs: what it seals then still opens with the old one.
func (a *App) newKey(ctx context.Context) (lost int, err error) {
	if a.health.away.Load() != &keyMissing {
		return 0, accessadmin.ErrKeyThere
	}
	a.making.Lock()
	defer a.making.Unlock()
	// Whoever asked may go away meanwhile. A key file whose name the store does not have counts
	// as that of another installation at the next start.
	ctx = context.WithoutCancel(ctx)
	k, err := a.store.CheckKey(ctx, a.sealer())
	if err != nil {
		return 0, err
	}
	switch err = a.key.Create(ctx); {
	case errors.Is(err, sealed.ErrKeyExists) && a.unnoted: // the last try ended half way
	case errors.Is(err, sealed.ErrKeyExists):
		return 0, accessadmin.ErrKeyThere
	case err != nil:
		return 0, err
	}
	err = a.store.NewKey(ctx, a.sealer())
	a.unnoted = err != nil
	return k.Sealed, err
}

// cursorSealer seals where a list goes on. Without the key file it is one for this start, since
// a list has to answer all the same.
func (a *App) cursorSealer() *sealed.Sealer {
	if a.health.away.Load() != nil {
		return sealed.NewEphemeral()
	}
	return a.sealer()
}

// failureKey names the failed sign-ins in the store. Without a key file it is one for this
// start, so they count from zero.
func failureKey(s *sealed.Sealer) (key []byte, err error) {
	_, key, err = s.MAC("terminalapp failed sign-ins", nil)
	if errors.Is(err, sealed.ErrNoKey) {
		key = make([]byte, 32)
		_, err = rand.Read(key)
	}
	return key, err
}

// startPart keeps whether the store began beside the key file of one that was gone.
var startPart = sqlitestore.Part{
	Name:     "terminalapp_start",
	Steps:    []sqlitestore.Step{{SQL: `create table terminalapp_start(name text not null primary key check(name = 'start'), after_loss integer not null) strict`}},
	NoBackup: []string{"terminalapp_start"},
}

// beganAfterLoss reports that, and keeps it at the first start. hadKey says that the key file
// was there at this one.
func beganAfterLoss(ctx context.Context, db *sqlitestore.DB, hadKey bool) (lost bool, err error) {
	err = db.Save(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		if _, e := t.ExecContext(ctx, `insert into terminalapp_start(name, after_loss) values('start', ?) on conflict do nothing`, hadKey); e != nil {
			return e
		}
		var e error
		lost, _, e = sqlitestore.One(ctx, t, func(r *sql.Rows) (is bool, err error) {
			err = r.Scan(&is)
			return is, err
		}, `select after_loss from terminalapp_start`)
		return e
	})
	return lost, err
}
