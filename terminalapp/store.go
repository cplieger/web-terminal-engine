package terminalapp

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/cplieger/access/accessdb"
	"github.com/cplieger/go/sqlitestore"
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
// `<program> store` alike.
func storeConfig(c *Config, dataDir string, signIn sqlitestore.Part, own ...sqlitestore.Part) sqlitestore.Config {
	return sqlitestore.Config{
		Dir: filepath.Join(dataDir, liveFolder), Version: cmp.Or(c.Version, "unstamped"), Logger: c.Logger,
		Files: []sqlitestore.File{
			{Name: accountsFile, Parts: []sqlitestore.Part{accessdb.Part(), signIn, keyPart}},
			{Name: c.ID, Parts: append(own[:len(own):len(own)], c.Parts...)},
		},
	}
}

// openStore opens the store, and makes a new one only where nothing of one is left and no
// backup lies: otherwise a missing file is a loss, and a person decides.
func openStore(ctx context.Context, c *sqlitestore.Config, backups string, log *slog.Logger) (*sqlitestore.Set, error) {
	set, err := sqlitestore.Open(ctx, *c)
	if !errors.Is(err, sqlitestore.ErrMissing) {
		return set, err
	}
	switch kept, fault := os.ReadDir(backups); {
	case fault != nil && !errors.Is(fault, fs.ErrNotExist):
		return nil, fault
	case slices.ContainsFunc(kept, func(e fs.DirEntry) bool { return !e.IsDir() }): // a folder such as lost+found says nothing
		return nil, err
	}
	set, fault := sqlitestore.Create(ctx, *c)
	switch {
	case errors.Is(fault, sqlitestore.ErrExists): // something of a store is still there
		return nil, err
	case fault == nil:
		log.InfoContext(ctx, "store.files.created", "folder", c.Dir)
	}
	return set, fault
}
