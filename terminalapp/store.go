package terminalapp

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/cplieger/access/accessdb"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/storewire/needsapi"
)

const (
	// liveFolder and backupFolder stand under DATA_DIR. A backup of the machine leaves the
	// live one out.
	liveFolder   = "sqlite-live"
	backupFolder = "backups"
	// accountsFile is apart from the app's own, so that a damaged file of the app locks
	// nobody out, and the other way round.
	accountsFile = "accounts"
)

// storeConfig is what the store of c under dataDir is opened with, by the server and by
// `<program> store` alike. accounts and own are what the module adds to each of the two files.
func storeConfig(c *Config, env *Env, accounts, own []sqlitestore.Part) sqlitestore.Config {
	return sqlitestore.Config{
		// Another app can have its backups below the same place, so these go by their names.
		Signs: []string{env.KeyPath, filepath.Join(backupPlace, c.ID+"-*.db"), filepath.Join(backupPlace, "*", c.ID+"-*.db")},
		Dir:   filepath.Join(env.DataDir, liveFolder), Version: cmp.Or(c.Version, "unstamped"), Logger: c.Logger,
		Files: []sqlitestore.File{
			{Name: accountsFile, Parts: append([]sqlitestore.Part{accessdb.Part(), needsapi.Part()}, accounts...)},
			{Name: c.ID, Parts: slices.Concat(own, c.Parts)},
		},
	}
}

// openStore opens the store, and makes one where there is none. created says that it is empty.
// Where a backup or the key says that there was one, the first setup offers the way back, and
// asks for the code of the server.
func openStore(ctx context.Context, c *sqlitestore.Config, log *slog.Logger) (set *sqlitestore.Set, created bool, err error) {
	set, err = sqlitestore.Open(ctx, *c)
	if !errors.Is(err, sqlitestore.ErrMissing) {
		return set, false, err
	}
	set, fault := sqlitestore.Create(ctx, *c)
	if errors.Is(fault, sqlitestore.ErrLost) {
		said := []any{"detail", "There was a store here, and its files are gone. Open the app to bring a backup back, or to begin with nothing.", "folder", c.Dir}
		left, unread := sqlitestore.Left(ctx, *c)
		if said = append(said, "left", left); unread != nil {
			said = append(said, "error", unread)
		}
		log.WarnContext(ctx, "store.files.lost", said...)
		set, fault = sqlitestore.CreateAnew(ctx, *c)
	}
	switch {
	case errors.Is(fault, sqlitestore.ErrExists): // something of a store is still there
		return nil, false, err
	case fault != nil:
		return nil, false, fault
	}
	log.InfoContext(ctx, "store.files.created", "folder", c.Dir)
	return set, true, nil
}
