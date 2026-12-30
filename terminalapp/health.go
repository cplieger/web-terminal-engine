package terminalapp

import (
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/sqlitestore"
)

// standing is how the server is, for /healthz and /readyz. It never says how a program in a
// terminal is, or a service elsewhere: no restart repairs those.
type standing struct {
	// broken is why the store does not open, nil while it has not failed.
	broken   atomic.Pointer[outage]
	open     atomic.Bool // the store and the accounts
	serving  atomic.Bool // the product ports
	draining atomic.Bool
}

// outage is one reason for a store or a key that does not open.
type outage struct {
	err     error
	setting string // that names the file
	reason  string
	class   httpserver.OutageClass
}

// outages has the last for every other error.
var outages = []outage{
	{sqlitestore.ErrDamaged, "DATA_DIR", "the store cannot open: its file is damaged, so a backup has to take its place", httpserver.OutageDamaged},
	{sqlitestore.ErrNewer, "DATA_DIR", "the store cannot open: its file was written by a newer version of the app", httpserver.OutageNewer},
	{sqlitestore.ErrNetworkFolder, "DATA_DIR", "the store cannot open: its folder is on a network share, so it has to move to a local disk", httpserver.OutageUnreadable},
	{sqlitestore.ErrMissing, "DATA_DIR", "the store cannot open: one of its files is missing", httpserver.OutageUnreadable},
	{sqlitestore.ErrCopied, "DATA_DIR", "the store cannot open: its file was copied while the app ran, so a backup has to take its place", httpserver.OutageDamaged},
	{sqlitestore.ErrLogMissing, "DATA_DIR", "the store cannot open: the file beside it that holds its newest saves is missing or empty", httpserver.OutageDamaged},
	{sqlitestore.ErrNoRoom, "DATA_DIR", "the store cannot open: the disk has too little room for its update", httpserver.OutageUnwritable},
	{errKeyFile, "KEY_PATH", "the key file does not open: put the one back that this store was used with", httpserver.OutageKey},
	{nil, "DATA_DIR", "the store cannot open: the log says why", httpserver.OutageUnreadable},
}

func outageOf(err error) *outage {
	for i := range outages {
		if outages[i].err != nil && errors.Is(err, outages[i].err) {
			return &outages[i]
		}
	}
	return &outages[len(outages)-1]
}

func holds(ok func() bool) health.Signal { return health.SignalFunc(ok) }

// checks are those of /healthz, and with ready those of /readyz as well.
func (s *standing) checks(ready bool) []health.Check {
	all := []health.Check{
		{Signal: holds(func() bool { return s.broken.Load() != nil || s.open.Load() }), Reason: "the app is starting: its store has not opened"},
		{Signal: holds(func() bool { return !s.draining.Load() }), Reason: "the app is shutting down"},
	}
	for i := range outages {
		all = append(all, health.Check{Signal: holds(func() bool { return s.broken.Load() != &outages[i] }), Reason: outages[i].reason})
	}
	if ready {
		all = append(all, health.Check{Signal: holds(func() bool { return s.broken.Load() != nil || !s.open.Load() || s.serving.Load() }), Reason: "the app is starting: its ports are not open"})
	}
	return all
}

func (s *standing) handler(ready bool) http.Handler { return health.CheckHandler(s.checks(ready)...) }
