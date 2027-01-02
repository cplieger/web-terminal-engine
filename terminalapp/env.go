package terminalapp

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cplieger/go/core/envx"
	"github.com/cplieger/go/httpserver/v3"
)

// Ports are the addresses an app listens on while nothing sets them, such as ":29210".
type Ports struct{ Product, Plain, Ops string }

// Env is what the server needs before anybody can reach it. Everything else is a setting.
type Env struct {
	// DataDir holds the store, its backups, the certificates and the key.
	DataDir string
	// KeyPath is the key file that seals the secrets in the store.
	KeyPath string
	// Addr is the HTTPS port, and PlainAddr the plain one beside it, which leads there.
	Addr, PlainAddr string
	// OpsAddr answers /healthz, /readyz and /metrics.
	OpsAddr string
	// AdminSocket takes the commands of `<program> admin`.
	AdminSocket string
	adminWrong  bool // what ADMIN_SOCKET says does not count
}

const (
	varData    = "DATA_DIR"
	varKey     = "KEY_PATH"
	varProduct = "LISTEN_ADDR"
	varPlain   = "PLAIN_LISTEN_ADDR"
	varOps     = "OPS_LISTEN_ADDR"
	varAdmin   = "ADMIN_SOCKET"
)

func opsAddr(p Ports) string { return httpserver.ListenAddr(envx.String(envx.K(varOps)), p.Ops) }

func dataDir() string { return cmp.Or(envx.String(envx.K(varData)), "/data") }

// adminSocket is where the app and its commands on the server meet, and whether ADMIN_SOCKET
// names a place that does not count: a relative one depends on the folder each was started in.
// The app needs the socket for nothing else, so the default takes its place.
func adminSocket() (path string, wrong bool) {
	if path = envx.String(envx.K(varAdmin)); filepath.IsAbs(path) {
		return path, false
	}
	return filepath.Join(dataDir(), "admin", "admin.sock"), path != ""
}

// setOf answers those of names that the environment has, by their names alone.
func setOf(names []string) (set []string) {
	for _, name := range names {
		if _, ok := os.LookupEnv(name); ok {
			set = append(set, name)
		}
	}
	return set
}

// LoadEnv reads the environment.
func LoadEnv(p Ports) (*Env, error) {
	e := &Env{
		DataDir:   dataDir(),
		Addr:      httpserver.ListenAddr(envx.String(envx.K(varProduct)), p.Product),
		PlainAddr: httpserver.ListenAddr(envx.String(envx.K(varPlain)), p.Plain),
		OpsAddr:   opsAddr(p),
	}
	e.AdminSocket, e.adminWrong = adminSocket()
	// sealed makes this directory for the owner alone, whatever the mode of the volume.
	e.KeyPath = cmp.Or(envx.String(envx.K(varKey)), filepath.Join(e.DataDir, "keys", "key"))
	var errs []error
	for _, path := range []struct{ name, value string }{{varData, e.DataDir}, {varKey, e.KeyPath}} {
		if !filepath.IsAbs(path.value) {
			errs = append(errs, fmt.Errorf("%s: want an absolute path", path.name))
		}
	}
	errs = append(errs, httpserver.CheckListenAddrs(
		httpserver.ListenSetting{Name: varProduct, Addr: e.Addr},
		httpserver.ListenSetting{Name: varPlain, Addr: e.PlainAddr},
		httpserver.ListenSetting{Name: varOps, Addr: e.OpsAddr},
	))
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("terminalapp: %w", err)
	}
	return e, nil
}

// BuildVersion is the version of the image, from its variable BUILD_VERSION, or "dev" where there
// is none. It takes the variable away: a terminal must not inherit it, since a program that
// somebody builds there can read the same one. Call it once, when the program starts.
func BuildVersion() string {
	v := cmp.Or(os.Getenv(buildVersion), "dev")
	_ = os.Unsetenv(buildVersion)
	return v
}

const buildVersion = "BUILD_VERSION"
