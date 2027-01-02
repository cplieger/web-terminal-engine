package terminalapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/accesswire/signin"
	"github.com/cplieger/go/core/memlimit"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/storecmd"
	"github.com/cplieger/go/storewire/backupapi"
	"github.com/cplieger/go/storewire/reachapi"
	"github.com/cplieger/go/storewire/settingsapi"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// ErrStopped says that somebody stopped the app before it served, which is no failure.
var ErrStopped = errors.New("terminalapp: stopped before it was open")

// App is an open app. Its owner makes a terminal.SessionManager, and calls Run or Close.
type App struct {
	c       Config
	env     *Env
	log     *slog.Logger
	started time.Time
	codes   health.Codes // what can be wrong
	needs   needs        // what of it waits for a person
	said    *health.ConditionLog
	known   health.LastKnown  // what of it nobody can judge now
	seldom  *slogx.Limited    // for lines that would come with each look
	figures *measure.Registry // the page of /metrics, nil before it is open
	begun   begun

	health  standing
	ops     string // where the operations port listens
	opsDone chan error

	key      *sealed.KeyFile // nil where keyFault says why
	keyFault error
	keyFile  keyLook
	laterKey time.Time // the one that the store needs, where the key file is from before
	store    *sqlitestore.Set
	db       *sqlitestore.DB // the app's own file, nil where noFile says why
	noFile   error
	accounts *sqlitestore.DB
	settings *appSettings
	reach    *reachapi.Section
	people   *people
	backups  *backup.Backups
	calls    *backupapi.Calls
	ports    atomic.Pointer[httpserver.Ports]
	manager  atomic.Pointer[terminal.SessionManager] // nil before Run

	// renamed gets a value when the app's names have changed, and restart begins to end it.
	renamed chan struct{}
	// lookNow gets a value when something is wrong that no start repairs.
	lookNow chan struct{}
	restart atomic.Pointer[func()]
	// close has what Open has opened, the last one last.
	close []func(context.Context) error

	// asking has room for one, who looks at what is wrong: begun follows the order of the looks.
	asking chan struct{}
	making sync.Mutex // one new key at a time
	// unnoted says that a new key was made whose name the store does not have yet.
	unnoted bool
}

// ownShare is the part of the container's memory that is for the server, with the lines that it
// keeps of each terminal. The rest is for the programs in them.
const ownShare = 0.5

// Open reads the environment and opens everything but the product ports. The operations port
// answers from here on. A store that does not open is no error: until ctx ends, the app then
// tells whoever comes what is wrong, and the files stay as they are.
func Open(ctx context.Context, c *Config) (a *App, err error) {
	if a, err = newApp(c); err != nil {
		return nil, err
	}
	if a.env, err = LoadEnv(c.Ports); err != nil {
		return nil, at("environment", err)
	}
	memlimit.Set(memlimit.Config{Share: ownShare, Beside: 2 * sqlitestore.MemoryPerFile, Logger: a.log})
	a.sayVariables(ctx)
	defer func() {
		if err != nil {
			err = errors.Join(err, a.Close(ctx))
			a = nil
		}
	}()
	err = a.openOps(ctx)
	if err != nil {
		return a, at("operations_port", err)
	}
	switch err = a.openData(ctx); {
	case err == nil && a.noFile != nil:
		a.opened()
		if err = a.withoutFile(ctx); err == nil {
			err = ErrStopped
		}
		a.close = nil // Run has done it
		return a, err
	case err == nil:
	case ctx.Err() != nil: // a stop says nothing about the files
		return a, ErrStopped
	case errors.Is(err, sealed.ErrKeyFileInUse), errors.Is(err, sqlitestore.ErrLocked): // the key opens first, so a second copy ends by that
		return a, at("data", fmt.Errorf("another copy of %s runs on this folder (DATA_DIR, %s): stop it first: %w", c.Program, a.env.DataDir, err))
	case errors.Is(err, sqlitestore.ErrNotMounted):
		return a, at("data", &notMountedError{err, c.Program, a.env.DataDir})
	case errors.Is(err, sqlitestore.ErrConfig):
		return a, at("data", err)
	default:
		if err = a.outage(ctx, err); err == nil {
			err = ErrStopped
		}
		return a, at("data", err)
	}
	a.opened()
	return a, nil
}

// sayVariables names those in the compose file that do not count, never what they say.
func (a *App) sayVariables(ctx context.Context) {
	if a.env.adminWrong {
		a.log.WarnContext(ctx, "settings.value.refused", "detail", "It has to be an absolute path, so the default counts.", "name", varAdmin, "counts", a.env.AdminSocket)
	}
	if set := setOf(a.c.Gone); len(set) > 0 {
		a.log.InfoContext(ctx, "app.env.not_read", "detail", "A setting in the app has taken the place of each of these variables. Take them out of the compose file.", "names", set)
	}
}

// newApp is an app that has opened nothing.
func newApp(c *Config) (*App, error) {
	a := &App{c: *c, asking: make(chan struct{}, 1), seldom: slogx.NewLimited(time.Hour, 16), started: time.Now().UTC().Truncate(time.Second), codes: Codes(c.Codes), renamed: make(chan struct{}, 1), lookNow: make(chan struct{}, 1), opsDone: make(chan error, 1)}
	if err := errors.Join(a.c.check(), a.codes.Validate()); err != nil {
		return nil, err
	}
	if !slices.Equal(a.c.Status.lists(), a.codes.Names()) {
		return nil, errors.New("terminalapp: the type of Config.Status lists other codes than Codes(Config.Codes)")
	}
	var err error
	if a.needs, err = a.c.Status.needs(a); err != nil {
		return nil, err
	}
	a.log = a.c.Logger
	if a.said, err = health.NewConditionLog(a.codes, health.ConditionLogOptions{Logger: a.log, Detail: a.meaning}); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *App) openOps(ctx context.Context) error {
	metrics, err := a.metrics()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	healthz := health.CheckHandler(a.checks()...)
	if a.c.Health != nil {
		healthz = http.HandlerFunc(a.healthz)
	}
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Metrics: metrics, Healthz: healthz, Readyz: health.CheckHandler(a.health.checks(true)...), Logger: a.log,
		Setting: varOps, Addr: a.env.OpsAddr, HostPolicy: func() *httpserver.HostPolicy {
			if p := a.ports.Load(); p != nil {
				return p.OpsHosts()
			}
			return nil
		},
	})
	if err != nil {
		stop()
		return err
	}
	a.ops = ops.Addr().String()
	go func() { a.opsDone <- httpserver.RunWithOps(ctx, ops) }()
	go a.watch(ctx)
	a.closes(func(ctx context.Context) error {
		stop()
		select {
		case err := <-a.opsDone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return nil
}

// opened says that the store answers, until the app begins to close it. Whoever looks at that
// moment is waited for.
func (a *App) opened() {
	a.health.open.Store(true)
	if a.health.away.Load() != nil || a.store.Lost() {
		a.lookSoon()
	}
	a.closes(func(ctx context.Context) error {
		a.health.open.Store(false)
		select {
		case a.asking <- struct{}{}:
			<-a.asking
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func (a *App) closes(f func(context.Context) error) { a.close = append(a.close, f) }

// openData opens the key, the store and the accounts, and brings a backup back before that
// where somebody has asked for one.
func (a *App) openData(ctx context.Context) error {
	err := a.openKeyFile(ctx)
	if err != nil {
		return err
	}
	var signIn *signin.Set
	a.reach, err = reachapi.New(&reachapi.Config{
		Logger: a.log, Save: accesswire.SignInAccess(), File: func() (*sqlitestore.DB, error) { return a.accounts, nil },
		Names: func(ctx context.Context) (public, aliases []string, err error) {
			err = a.accounts.Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
				public, aliases, err = namesOf(signIn.Address(ctx, t))
				return err
			})
			return public, aliases, err
		},
	})
	if err != nil {
		return err
	}
	if signIn, err = signInSet(a); err != nil {
		return err
	}
	if a.settings, err = newSettings(&a.c, a.sealer()); err != nil {
		return err
	}
	conf := storeConfig(&a.c, a.env, []sqlitestore.Part{signIn.Part()}, []sqlitestore.Part{a.settings.all.Part(), settingsapi.Part()})
	err = a.openBackups(&conf, signIn)
	if err != nil {
		return err
	}
	a.carryOut(ctx)
	var created bool
	if a.store, created, err = openStore(ctx, &conf, a.log); err != nil {
		return err
	}
	a.closes(a.store.Close)
	if a.accounts, err = a.store.DB(accountsFile); err != nil {
		return err
	}
	// The other file can be damaged alone. Who the people are is known then.
	if a.db, a.noFile = a.store.DB(a.c.ID); a.noFile == nil {
		err := a.beginSettings(ctx, created)
		switch {
		case errors.Is(err, sqlitestore.ErrDamaged): // it has opened, and what is in it cannot be read
			a.health.down.Store(&[]health.Condition{sqlitestore.Unreadable(a.c.ID, a.started, err)})
			a.db, a.noFile = nil, err
		case err != nil:
			return err
		}
	}
	if err := a.openAccounts(ctx, signIn); err != nil {
		return err
	}
	if a.noFile == nil {
		a.openedBackups(ctx)
	}
	return nil
}

// notMountedError names the line that the compose file lacks: nobody has an app yet that could
// tell them more.
type notMountedError struct {
	error
	program, dir string
}

func (e *notMountedError) Error() string {
	return fmt.Sprintf("the data folder is not mounted: what %s saves would be gone with the container. Add this line below \"volumes\" in the compose file: - \"./data:%s\". To try it without keeping anything, mount a tmpfs there", e.program, e.dir)
}

func (e *notMountedError) Unwrap() error { return e.error }

// namesOf are the app's names as its ports want them.
func namesOf(at signin.Address, err error) (public, aliases []string, _ error) {
	if at.Address != "" {
		public = []string{string(at.Address)}
	}
	for _, name := range at.Aliases {
		aliases = append(aliases, string(name))
	}
	return public, aliases, err
}

// beginSettings puts the settings in force, asks for a look at them where they are younger than
// the data, and reads what the app needs besides them.
func (a *App) beginSettings(ctx context.Context, created bool) error {
	set, hasData := a.settingsSet(), !created || a.c.HasData != nil && a.c.HasData()
	err := a.db.Save(ctx, func(ctx context.Context, tx *sqlitestore.Tx) error { return set.Begin(ctx, tx, hasData) })
	if err != nil {
		return err
	}
	if err = a.settings.follow(ctx, a.db); err == nil && a.c.Read != nil {
		err = a.c.Read(ctx, a.db)
	}
	return err
}

func (a *App) openAccounts(ctx context.Context, signIn *signin.Set) error {
	err := a.fitKey(ctx)
	if err != nil {
		return err
	}
	p, err := a.openPeople(ctx, signIn)
	if err != nil {
		return err
	}
	a.people = p
	a.closes(p.close)
	return nil
}

// withoutFile serves an app whose own file does not open, while the accounts do: the sign-in
// and the backups, one of which brings the file back. No terminal opens before that.
func (a *App) withoutFile(ctx context.Context) error {
	o := outageOf(a.noFile)
	a.log.ErrorContext(ctx, "store.files.open_failed", "detail", "Nothing but the sign-in and the backups works until a backup has been brought back, on the page or by the command. The files stay as they are.",
		"file", a.c.ID, "error", a.noFile, "help", storecmd.Explain(a.c.Program, a.noFile))
	a.health.broken.Store(o)
	return a.Run(ctx, &Serving{Manager: terminal.NewSessionManager(
		func(terminal.SessionID) *terminal.Handler { return nil },
		terminal.WithManagerLogger(a.log),
		terminal.WithReady(func() *terminal.NotReady {
			return &terminal.NotReady{Reason: terminal.NotReadyFailed, Message: o.reason, Restoring: true}
		}),
	)})
}

// Close ends an app that is not to run. Run does it by itself.
func (a *App) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWait)
	defer cancel()
	var errs []error
	for _, end := range slices.Backward(a.close) {
		errs = append(errs, end(ctx))
	}
	a.close = nil
	return errors.Join(errs...)
}

// closeWait is how long an app that is not to run may take to end. Docker waits ten seconds.
const closeWait = 5 * time.Second

// DB is the file of the store that has the app's Parts.
func (a *App) DB() *sqlitestore.DB { return a.db }

// Draining reports whether the app is stopping, so that its terminals end by its own doing.
func (a *App) Draining() bool { return a.health.draining.Load() }

// Confirmed reports whether the app may do effect by its settings. It may not while they are
// younger than its data and nobody has looked at them, such as after a restore. It costs
// nothing to ask, and is for what the app begins or waits with. A job that deletes asks
// settingsapi.Confirmed in the save that deletes, since a restore can come in between.
func (a *App) Confirmed(effect settingsapi.Effect) bool {
	open := a.settings.open.Load()
	return open != nil && !slices.Contains(*open, effect)
}

// Env is what the environment said.
func (a *App) Env() *Env { return a.env }

// openPorts opens the product ports with what the settings say.
func (a *App) openPorts(ctx context.Context) (*httpserver.Ports, error) {
	c := a.portsConfig()
	p, err := a.reach.OpenPorts(ctx, &c)
	if err == nil {
		a.ports.Store(p)
	}
	return p, err
}

// portsConfig has no operations port: that one is open already, and stays open longest.
func (a *App) portsConfig() httpserver.PortsConfig {
	return httpserver.PortsConfig{Name: a.c.Program, DataDir: a.env.DataDir, Logger: a.log, Addrs: httpserver.PortAddrs{HTTPS: a.env.Addr, Plain: a.env.PlainAddr}}
}

// outage serves the page that says why the app does not start, until ctx ends.
func (a *App) outage(ctx context.Context, why error) error {
	o := outageOf(why)
	a.log.ErrorContext(ctx, "store.files.open_failed", "detail", "Nobody can sign in until this is repaired and the app has started again. The files stay as they are.",
		"data_dir", a.env.DataDir, "error", why, "help", storecmd.Explain(a.c.Program, why))
	down := a.unreadable(why)
	a.health.down.Store(&down)
	a.health.broken.Store(o)
	var noted sync.WaitGroup
	defer noted.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if a.calls != nil {
		// No night runs here. Next writes down that nobody can sign in, so that every backup
		// stays for a day after the repair too.
		noted.Go(func() {
			hour, zone := a.calls.Night()
			a.backups.Next(ctx, time.Now().In(zone), hour)
		})
	}
	page, err := httpserver.OutagePage(httpserver.OutageConfig{
		Assets: a.c.Page, Style: a.c.PageStyle, Title: a.c.Title + " cannot start", App: a.c.Title, APIPrefix: prefix, Restart: true,
		Files: []httpserver.OutageFile{{Setting: o.setting, Class: o.class}},
	})
	if err != nil {
		return err
	}
	policy, err := httpserver.SPAPolicy(a.c.PageCSP)
	if err != nil {
		return err
	}
	catalog, err := httpwire.NewCatalog(accesswire.Specs())
	if err != nil {
		return err
	}
	calls := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalog.WriteError(w, r, &httpwire.Error{Code: access.CodeAccountsUnavailable})
	})
	c := a.portsConfig()
	ports, err := httpserver.OpenPorts(ctx, &c)
	if err != nil {
		// The operations port and the log still say what is wrong.
		a.log.ErrorContext(ctx, "store.outage.page_failed", "detail", "No page says what is wrong, but /healthz does.", "error", err)
		<-ctx.Done()
		a.health.draining.Store(true)
		return nil
	}
	a.ports.Store(ports)
	return ports.Run(ctx, &httpserver.Site{
		Handler: split(calls, page), PagePolicy: policy, Errors: httpwire.ListenerResponder(catalog), CredentialNames: func() httpserver.CredentialNames { return httpserver.CredentialNames{} },
		Drain: func(context.Context) { a.health.draining.Store(true) },
	})
}
