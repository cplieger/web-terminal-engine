package terminalapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
)

// standing is how the server is, for /healthz and /readyz. It never says how a program in a
// terminal is, or a service elsewhere: those are not for whoever runs the container.
type standing struct {
	// broken is why the store does not open, nil while it has not failed.
	broken   atomic.Pointer[outage]
	open     atomic.Bool // the store and the accounts
	serving  atomic.Bool // the product ports
	draining atomic.Bool
	// away is why the key file cannot open what is sealed, nil while it can.
	away atomic.Pointer[awayKey]
	// unwritten are the codes of unwritable that hold since two looks.
	unwritten atomic.Pointer[[]string]
}

// unwritable are the troubles in which the app cannot write to a folder that somebody has mounted
// for it. That is for whoever runs the container, so /healthz says it. The app goes on, and is
// well again by itself.
var unwritable = []struct{ code, reason string }{
	{sqlitestore.CondGone, "the data folder is not in its place, so nothing can be saved"},
	{sqlitestore.CondFailing, "nothing can be saved, so look at the disk"},
	{backup.CondFolderGone, "the folder for the backups was not there for the last one"},
	{backup.CondFailed, "the last backup could not be made: the log says why"},
}

// looked keeps which of unwritable a look has found that the one before had found too.
func (s *standing) looked(last, now []string) {
	holds := func(look []string, code string) bool {
		return slices.ContainsFunc(look, func(one string) bool { return strings.HasPrefix(one, code+" ") })
	}
	var codes []string
	for _, u := range unwritable {
		if holds(last, u.code) && holds(now, u.code) {
			codes = append(codes, u.code)
		}
	}
	s.unwritten.Store(&codes)
}

// outage is one reason for a store that does not open.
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
		for _, k := range []*awayKey{&keyMissing, &keyForeign, &keyOlder, &keyUnusable} {
			all = append(all, health.Check{Signal: holds(func() bool { return s.away.Load() != k }), Reason: k.reason})
		}
		for _, u := range unwritable {
			all = append(all, health.Check{Signal: holds(func() bool {
				codes := s.unwritten.Load()
				return codes == nil || !slices.Contains(*codes, u.code)
			}), Reason: u.code + ": " + u.reason})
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
