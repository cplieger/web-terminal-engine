package terminalapp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accessadmin"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/account"
	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// Serving is what an app runs with.
type Serving struct {
	// Manager has the terminals. Run shuts it down.
	Manager *terminal.SessionManager
	// Drain is called as the stop begins, before the terminals end. It returns when nothing of
	// the app opens a terminal any more.
	Drain func(ctx context.Context)
	// Parts run as long as the app does, such as the work before the first terminal opens.
	Parts []lifecycle.Part
	// Rows are calls of the app alone.
	Rows Rows
}

// errStoreStopped ends an app that does not know whether its last save is on the disk.
var errStoreStopped = errors.New("nobody knows whether the last save is on the disk; a new start finds out")

// Run opens the product ports and serves until ctx ends, or until somebody asks for a restart
// to bring a backup back, which is a stop as well. It closes the app.
func (a *App) Run(ctx context.Context, s *Serving) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	a.manager.Store(s.Manager)
	ports, serve, err := a.site(ctx, s)
	if err != nil {
		return errors.Join(err, a.endTerminals(ctx, s), a.Close(ctx))
	}
	admin, err := ownersock.Listen(ownersock.Config{Path: a.env.AdminSocket, Logger: a.log})
	if err != nil {
		a.log.WarnContext(ctx, "app.admin_socket.not_open", "detail", "The commands of `"+a.c.Program+" admin` do not work, and everything else does. ADMIN_SOCKET can name a place on another disk.", "path", a.env.AdminSocket, "error", err)
	}
	a.restart.Store(&stop)
	if a.noFile == nil {
		limits := func(t Terminals) { s.Manager.SetMaxSessions(int(t.MaxOpen)) }
		a.settings.changed.Store(&limits)
		limits(*a.settings.now.Load()) // a save can have come since the manager was made
	}
	parts := append([]lifecycle.Part{
		{Name: "ports", Run: serve},
		{Name: "admin_socket", Run: func(ctx context.Context) error {
			if admin == nil {
				<-ctx.Done()
				return nil
			}
			return httpserver.Run(ctx, a.adminServer(), admin)
		}},
		{Name: "terminals", Run: func(ctx context.Context) error {
			<-ctx.Done()
			return a.endTerminals(ctx, s)
		}},
		{Name: "store", Run: a.watchStore},
		{Name: "backups", Run: a.nights},
		{Name: "names", Run: a.followNames},
		{Name: "operations_port", Last: true, Run: func(ctx context.Context) error {
			select {
			case err := <-a.opsDone:
				a.opsDone <- err
				return err
			case <-ctx.Done():
				return nil
			}
		}},
	}, s.Parts...)
	addrs := ports.Addrs()
	a.health.serving.Store(true)
	a.log.InfoContext(ctx, "app.service.ready", "version", a.c.Version, "https", addrs.HTTPS, "http", addrs.Plain, "ops", a.ops, "admin_socket", a.env.AdminSocket)
	accessadmin.LogSetup(ctx, a.log, a.people.Service, "docker exec "+a.c.Program+" "+a.c.Program, firstAddress(addrs.HTTPS))
	closing := a.close
	a.close = nil
	return lifecycle.Run(ctx, lifecycle.Config{
		Logger: a.log, Parts: parts, Close: closing,
		Drain: func() { a.health.draining.Store(true) },
	})
}

// firstAddress is where somebody opens an app that nobody has set up: it does not know yet by
// which name.
func firstAddress(https string) string {
	_, port, err := net.SplitHostPort(https)
	if err != nil {
		return "https://<address of this server>"
	}
	return "https://<address of this server>:" + port
}

// site opens the product ports and answers what serves on them.
func (a *App) site(ctx context.Context, s *Serving) (*httpserver.Ports, func(context.Context) error, error) {
	api, names, err := a.newAPI(s.Manager, &s.Rows)
	if err != nil {
		return nil, nil, err
	}
	var handler http.Handler = api
	policy := ""
	if a.c.Page != nil {
		var page http.Handler
		page, err = httpserver.SPA(httpserver.SPAConfig{Assets: a.c.Page, CSPAdd: a.c.PageCSP, Errors: api.Responder(), Logger: a.log, APIPrefix: prefix})
		if err != nil {
			return nil, nil, err
		}
		if policy, err = httpserver.SPAPolicy(a.c.PageCSP); err != nil {
			return nil, nil, err
		}
		handler = split(api, page)
	}
	ports, err := a.openPorts(ctx)
	if err != nil {
		return nil, nil, err
	}
	site := &httpserver.Site{
		Handler: handler, PagePolicy: policy, CredentialNames: func() httpserver.CredentialNames { return names },
		Errors: httpwire.ListenerResponder(api.Table().Catalog, api),
		Log:    []httpserver.LogOption{httpserver.WithClientIPFunc(func(r *http.Request) string { return a.clientAddr(r).IP().String() })},
		Drain: func(ctx context.Context) {
			if err := api.Shutdown(ctx); err != nil && ctx.Err() == nil {
				a.log.WarnContext(ctx, "api.lines.not_ended", "error", err)
			}
		},
	}
	return ports, func(ctx context.Context) error { return ports.Run(ctx, site) }, nil
}

// terminalsWait bounds the end of the terminals: their programs are asked to end, and then
// ended. Docker waits ten seconds for the app as a whole.
const terminalsWait = 5 * time.Second

func (a *App) endTerminals(ctx context.Context, s *Serving) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalsWait)
	defer cancel()
	if s.Drain != nil {
		s.Drain(ctx)
	}
	return s.Manager.Shutdown(ctx)
}

// split gives api what lies at prefix or under /.well-known/, and page the rest.
func split(api, page http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(prefix+"/", api)
	mux.Handle("/.well-known/", api)
	mux.Handle("/", page)
	return mux
}

func (a *App) adminServer() *http.Server {
	s := httpserver.New(accessadmin.Handler(accessadmin.Config{
		Program: a.c.Program, Logger: a.log, Accounts: func() *account.Service { return a.people.Service },
		SetAddress: func(ctx context.Context, address string) (account.RulesImpact, error) {
			return a.people.set.SetAddress(ctx, a.people.Service, address)
		},
		NewKey: a.newKey, AddProxy: a.reach.AddProxy, ResetReach: a.reach.Reset,
	}))
	s.ConnContext = ownersock.ConnContext
	return s
}

func (a *App) watchStore(ctx context.Context) error {
	var own <-chan struct{}
	if a.db != nil {
		own = a.db.Stopped()
	}
	select {
	case <-own:
		return errStoreStopped
	case <-a.accounts.Stopped():
		return errStoreStopped
	case <-ctx.Done():
		return nil
	}
}

// followNames puts the app's names in force where a save could not wait for it: the first
// setup, and the command on the server.
func (a *App) followNames(ctx context.Context) error {
	for {
		select {
		case <-a.renamed:
			if err := a.reach.Apply(ctx); err != nil && ctx.Err() == nil {
				a.log.WarnContext(ctx, "app.names.not_applied", "detail", "The certificate does not have the app's new name yet. The next change of the address, or a restart, tries again.", "error", err)
			}
		case <-ctx.Done():
			return nil
		}
	}
}

// TerminalOptions are the module's for each terminal the app opens, by the settings of now.
// The app adds its own.
func (a *App) TerminalOptions() []terminal.Option {
	return []terminal.Option{
		terminal.WithLogger(a.log), terminal.WithScrollbackCapacity(int(a.settings.now.Load().KeptLines)),
		// A cause without a refusal is a change after which the sign-in may still hold, such as
		// a new key: the page then connects again by itself, as after a lost connection.
		terminal.WithAccessEnded(func(cause error) bool {
			_, refused := access.ErrorFor(cause)
			return refused
		}),
		terminal.WithUse(func(r *http.Request, use terminal.Use) {
			reason := ""
			switch {
			case use.Typed:
				reason = "terminal_typed"
			case use.Working:
				reason = "terminal_working"
			case use.Visible:
				reason = "terminal_visible"
			default:
				return
			}
			if p, ok := accesswire.Principal(r.Context()); ok {
				_ = a.people.Authenticator().KeepAlive(r.Context(), p, reason) // a session that has ended ends the socket by itself
			}
		}),
	}
}

// ManagerOptions are the module's for the app's terminal.SessionManager.
func (a *App) ManagerOptions() []terminal.ManagerOption {
	return []terminal.ManagerOption{terminal.WithManagerLogger(a.log), terminal.WithMaxSessions(int(a.settings.now.Load().MaxOpen))}
}
