package terminalapp

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/sqlitestore"
)

// keyPart keeps the key of the sign-in beside the accounts, sealed with the key file.
var keyPart = sqlitestore.Part{
	Name:     "terminalapp_signin",
	Steps:    []sqlitestore.Step{{SQL: `create table terminalapp_signin(name text not null primary key check(name = 'key'), sealed_key text not null) strict`}},
	NoBackup: []string{"terminalapp_signin"},
	Restored: keepKey, WentBack: keepKey,
}

// keepKey takes the key of today into a file that is brought back, since the second factors of
// today stay as well.
func keepKey(ctx context.Context, today, tx *sqlitestore.Tx) error {
	if today == nil {
		return nil
	}
	key, err := sealedKeyIn(ctx, today)
	if err != nil || key == "" {
		return err
	}
	_, err = tx.ExecContext(ctx, `insert into terminalapp_signin(name, sealed_key) values('key', ?) on conflict do update set sealed_key = excluded.sealed_key`, key)
	return err
}

const (
	purposeSignIn = sealed.Purpose("sign-in-key")
	keyLen        = 32
	// keyFileWait bounds the wait for another process that holds the key file.
	keyFileWait = 10 * time.Second
)

// errKeyFile is every reason for which the key file is not used.
var errKeyFile = errors.New("the key file does not open")

var errKeyLost = errors.New("the accounts have a key that is sealed with a key file which is not there; put that file back at KEY_PATH")

// openKeyFile opens the key file. While there is none, the answer holds no key yet.
func openKeyFile(ctx context.Context, path string, log *slog.Logger) (*sealed.KeyFile, error) {
	ctx, cancel := context.WithTimeout(ctx, keyFileWait)
	defer cancel()
	kf, err := sealed.OpenKeyFile(ctx, path, sealed.WithLogger(log))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errKeyFile, err)
	}
	return kf, nil
}

// madeKey sees to it that kf holds a key. It makes one only while nothing is sealed yet: a
// file that is gone comes from a copy, and never from here.
func madeKey(ctx context.Context, kf *sealed.KeyFile, accounts *sqlitestore.DB, log *slog.Logger) error {
	if kf.Sealer().KeyIDs().Current != "" {
		return nil
	}
	kept, err := sealedKey(ctx, accounts)
	switch {
	case err != nil:
		return err
	case kept != "":
		return fmt.Errorf("%w: %w", errKeyFile, errKeyLost)
	}
	if err := kf.Create(ctx); err != nil {
		return fmt.Errorf("%w: %w", errKeyFile, err)
	}
	log.InfoContext(ctx, "store.key_file.created", "detail", "it is at KEY_PATH; whoever has it and the store can read the secrets in it, so keep a copy of it apart from the backups")
	return nil
}

func sealedKey(ctx context.Context, db *sqlitestore.DB) (key string, err error) {
	err = db.Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		key, err = sealedKeyIn(ctx, t)
		return err
	})
	return key, err
}

func sealedKeyIn(ctx context.Context, t *sqlitestore.Tx) (string, error) {
	key, _, err := sqlitestore.One(ctx, t, func(r *sql.Rows) (k string, err error) {
		err = r.Scan(&k)
		return k, err
	}, `select sealed_key from terminalapp_signin`)
	return key, err
}

// signInKeys are what the sign-in seals and counts with.
type signInKeys struct{ failures, codes []byte }

// keysOf derives them from the one key that db keeps, which the first start makes. One that
// does not open is never replaced: the second factors of the people were sealed with it.
func keysOf(ctx context.Context, db *sqlitestore.DB, sealer *sealed.Sealer) (*signInKeys, error) {
	kept, err := sealedKey(ctx, db)
	if err != nil {
		return nil, err
	}
	from := make([]byte, keyLen)
	if kept == "" {
		_, _ = rand.Read(from) // it never fails
		if kept, err = sealer.SealAtRest(purposeSignIn, from); err == nil {
			err = db.Save(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
				_, e := t.ExecContext(ctx, `insert into terminalapp_signin(name, sealed_key) values('key', ?)`, kept)
				return e
			})
		}
	} else {
		from, _, err = sealer.OpenAtRest(purposeSignIn, kept)
	}
	if err != nil {
		return nil, fmt.Errorf("the key of the sign-in: %w", err)
	}
	k := &signInKeys{}
	for info, into := range map[string]*[]byte{"failures": &k.failures, "codes": &k.codes} {
		if *into, err = hkdf.Expand(sha256.New, from, "terminalapp "+info, keyLen); err != nil {
			return nil, err
		}
	}
	return k, nil
}
