package terminalapp

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/cplieger/access/accessadmin"
	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/health/v2"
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

// These are why the app runs without what it has sealed. /healthz says each.
var (
	keyMissing  = urgent(health.KeyFileMissing())
	keyForeign  = urgent(health.KeyFileForeign())
	keyOlder    = urgent(health.KeyFileOlder())
	keyUnusable = urgent(health.KeyFileUnusable())
)

// keyGone is for a key file that went away under the running app, which has its key still. A
// restart would lose it, so /healthz does not ask for one.
var keyGone = health.KeyFileGone()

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
	case k.Foreign || !k.Newer.IsZero():
		// Its key is taken from everything at once, or a secret saved meanwhile would open
		// with this file alone. It is gone whatever Close answers.
		away, why, err = &keyForeign, "foreign", errors.Join(err, a.key.Close())
		if !k.Foreign {
			away, why, a.laterKey = &keyOlder, "older than the key of "+k.Newer.UTC().Format(time.DateOnly), k.Newer
		}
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
		why = sealed.UnusableReason(a.keyFault)
	}
	a.health.away.Store(away)
	a.log.ErrorContext(ctx, "store.key_file.away", "detail", "The app runs without the secrets it has stored. Stop the app, put the key file back that this store was used with, and start it again. Where it is lost for good, the command new-key makes a new one. A file that lies there has to be moved away for that, before another start.",
		"code", away.Name, "reason", why, "path", a.env.KeyPath, "sealed", k.Sealed, "error", err)
	return nil
}

// newKey makes a new key file in place of one that is gone for good, by the word of a person.
// It answers how many stored values open no more. An app that has its key makes none, also when
// the file goes away while it runs: what it seals then still opens with the old one.
func (a *App) newKey(ctx context.Context) (lost int, err error) {
	a.making.Lock()
	defer a.making.Unlock()
	// Whoever asked may go away meanwhile. A key file whose name the store does not have counts
	// as that of another installation at the next start.
	ctx = context.WithoutCancel(ctx)
	switch a.health.away.Load() {
	case &keyMissing:
	case &keyOlder:
		return a.goOnWithOlderKey(ctx)
	default:
		return 0, accessadmin.ErrKeyThere
	}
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

// goOnWithOlderKey makes the key file from before the one that counts again, for whoever has lost
// the later one. What was sealed with that one opens no more. Nobody can say how much of all that
// is sealed it is, so the answer is all of it.
func (a *App) goOnWithOlderKey(ctx context.Context) (most int, err error) {
	ctx, cancel := context.WithTimeout(ctx, keyFileWait)
	defer cancel()
	file, err := sealed.OpenKeyFile(ctx, a.env.KeyPath, sealed.WithLogger(a.log))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	k, err := a.store.CheckKey(ctx, file.Sealer())
	switch {
	case err != nil:
		return 0, err
	case k.Newer.IsZero(): // another file lies there now
		return 0, accessadmin.ErrKeyThere
	}
	return k.Sealed, a.store.NewKey(ctx, file.Sealer())
}

// keyLook is what the last look at the key file under the running app has found.
type keyLook struct {
	sync.Mutex
	right fs.FileInfo // the file as it was when it held our key
	lost  bool
}

// keyIsGone says that the app alone still has the key, which a restart would lose. That ends
// only when a file with this very key lies in its place again: another file there, or a folder
// that the app may not look into, brings nothing back.
func (a *App) keyIsGone() bool {
	ours := a.sealer().KeyIDs().Current
	if a.health.away.Load() != nil || ours == "" {
		return false
	}
	look := &a.keyFile
	look.Lock()
	defer look.Unlock()
	now, err := os.Lstat(a.env.KeyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		look.lost = true
		return true
	case err != nil: // nobody can tell
		return look.lost
	case !look.lost && look.right != nil && os.SameFile(now, look.right) && now.ModTime().Equal(look.right.ModTime()):
		return false
	}
	file, err := readKeyFile(a.env.KeyPath)
	switch {
	case err == nil:
		look.lost = file.KeyIDs().Current != ours
	case !errors.Is(err, fs.ErrPermission) && !errors.Is(err, filesafe.ErrRaced):
		look.lost = true
	}
	if err == nil && !look.lost {
		look.right = now
	}
	return look.lost
}

// readKeyFile reads the key file beside whoever holds it. What is wrong with it is for the caller
// to say, who looks again and again.
func readKeyFile(path string) (*sealed.Opener, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keyFileWait)
	defer cancel()
	return sealed.OpenKeyFileReadOnly(ctx, path, sealed.WithLogger(slog.New(slog.DiscardHandler)))
}

// keyCondition is what is wrong with the key file now, if anything.
func (a *App) keyCondition() (c health.Condition, is bool) {
	away := a.health.away.Load()
	switch {
	case away != nil:
		c = health.Condition{Code: away.Name, Level: away.Level, Since: a.started}
	case a.keyIsGone():
		c = health.Condition{Code: keyGone.Name, Level: keyGone.Level}
	default:
		return c, false
	}
	c.Facts.SetText("path", health.Text(a.env.KeyPath))
	switch away {
	case &keyOlder:
		c.Facts.SetInstant("later_key_at", a.laterKey)
	case &keyUnusable:
		c.Facts.SetText("reason", health.Text(sealed.UnusableReason(a.keyFault)))
	}
	return c, true
}

// cursorSealer seals where a list goes on. Without the key file it is one for this start, since
// a list has to answer all the same.
func (a *App) cursorSealer() *sealed.Sealer {
	if a.health.away.Load() != nil {
		return sealed.NewEphemeral()
	}
	return a.sealer()
}
