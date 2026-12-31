package terminalapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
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
	// away is why the key file cannot open what is sealed, nil while it can.
	away atomic.Pointer[awayKey]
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
	{sqlitestore.ErrDamaged, varData, "the store cannot open: its file is damaged, so a backup has to take its place", httpserver.OutageDamaged},
	{sqlitestore.ErrNewer, varData, "the store cannot open: its file was written by a newer version of the app", httpserver.OutageNewer},
	{sqlitestore.ErrNetworkFolder, varData, "the store cannot open: its folder is on a network share, so it has to move to a local disk", httpserver.OutageUnreadable},
	{sqlitestore.ErrMissing, varData, "the store cannot open: one of its files is missing", httpserver.OutageUnreadable},
	{sqlitestore.ErrCopied, varData, "the store cannot open: its file was copied while the app ran, so a backup has to take its place", httpserver.OutageDamaged},
	{sqlitestore.ErrLogMissing, varData, "the store cannot open: the file beside it that holds its newest saves is missing or empty", httpserver.OutageDamaged},
	{sqlitestore.ErrNoRoom, varData, "the store cannot open: the disk has too little room for its update", httpserver.OutageUnwritable},
	{errKeyFile, varKey, "the key file does not open: the log says why", httpserver.OutageKey},
	{nil, varData, "the store cannot open: the log says why", httpserver.OutageUnreadable},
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
	if !ready { // the page and the API answer all the same
		for _, k := range []*awayKey{&keyMissing, &keyForeign} {
			all = append(all, health.Check{Signal: holds(func() bool { return s.away.Load() != k }), Reason: k.reason})
		}
	}
	if ready {
		all = append(all, health.Check{Signal: holds(func() bool { return s.broken.Load() != nil || !s.open.Load() || s.serving.Load() }), Reason: "the app is starting: its ports are not open"})
	}
	return all
}

func (s *standing) handler(ready bool) http.Handler { return health.CheckHandler(s.checks(ready)...) }

// healthz is /healthz with what the app adds to it.
func (a *App) healthz(w http.ResponseWriter, r *http.Request) {
	checks, more := a.c.Health()
	answer := &answered{header: http.Header{}, code: http.StatusOK}
	health.CheckHandler(append(a.health.checks(false), checks...)...).ServeHTTP(answer, r)
	maps.Copy(w.Header(), answer.header)
	members := map[string]json.RawMessage{}
	if err := json.Unmarshal(answer.body.Bytes(), &members); err == nil {
		for name, value := range more {
			// The server's own members say what the status of the answer says.
			if _, own := members[name]; own {
				continue
			}
			if text, fault := json.Marshal(value); fault == nil {
				members[name] = text
			}
		}
		answer.body.Reset()
		err = json.NewEncoder(&answer.body).Encode(members)
		if err != nil {
			a.log.WarnContext(r.Context(), "app.health.not_written", "error", err)
		}
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(answer.code)
	_, _ = w.Write(answer.body.Bytes())
}

// answered holds the answer of a handler, for one that adds to it.
type answered struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func (a *answered) Header() http.Header         { return a.header }
func (a *answered) WriteHeader(code int)        { a.code = code }
func (a *answered) Write(p []byte) (int, error) { return a.body.Write(p) }
