package terminalapp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accessdb"
	"github.com/cplieger/access/accesswire/signin"
	"github.com/cplieger/access/account"
	"github.com/cplieger/access/ratelimit"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/settingsapi"
)

// What a key may do with terminals, beside what means the same in every app.
const (
	RightScreen = "screen"
	RightTabs   = "tabs"
)

// rights are what the owner and a key may do, in the order a form shows them.
func rights(own []account.Right) []account.Right {
	return append([]account.Right{
		{Name: access.RightView},
		{Name: RightScreen, Label: "Read terminals", Allows: "See what stands in a terminal, with its history, which can hold secrets."},
		{Name: RightTabs, Label: "Open and close tabs", Allows: "Open a terminal, close one with its program, and name and move them."},
		{Name: access.RightCommands, Allows: "Type into a terminal, which runs commands as the user the app runs as."},
		{Name: access.RightSettings},
		{Name: access.RightAPIKeys},
	}, own...)
}

// people are who may use the app: its one owner, their sessions and their keys.
type people struct {
	*account.Service
	set     *signin.Set
	limiter *ratelimit.Limiter
	stop    func() // ends that set follows its file
}

// signInSet are the settings of the sign-in and of the way in, for the accounts' file.
func signInSet(a *App) (*signin.Set, error) {
	return signin.New(signin.Config{
		App: a.c.ID, Title: a.c.Title, ReadRight: access.RightSettings, Sealer: a.key.Sealer(), Logger: a.log,
		Rules:    account.Rules{SetupTokenRequired: codeNeeded(func(ctx context.Context) bool { return a.calls.Found(ctx) }), KeyPrefix: a.c.ID + "_", MaxSessionsPerUser: 50},
		Sections: []settings.Definition{a.reach.Definition()}, Rows: []settingsapi.Row{a.reach.Row()}, Landed: a.reach.Apply,
		// The first owner's save has no Landed, so the names of it follow in the background.
		Named: func(signin.Address) {
			select {
			case a.renamed <- struct{}{}:
			default:
			}
		},
	})
}

// clientAddr is who makes r, by the proxies the owner trusts.
func (a *App) clientAddr(r *http.Request) access.ClientAddr {
	var trusted []netip.Prefix
	if p := a.ports.Load(); p != nil {
		trusted = p.TrustedProxies().Live()
	}
	from := httpserver.ResolveClient(r, trusted...)
	c := access.ClientAddr{Peer: from.Peer, Secure: r.TLS != nil}
	switch {
	case from.Forwarded:
		c.Forwarded, c.Secure = from.IP, from.ForwardedHTTPS
	case from.PeerTrusted && from.ForwardingSeen:
		c.Secure = from.ForwardedHTTPS
	case from.PeerTrusted: // a neighbour of the proxy, calling for itself
	case !from.UntrustedForwarding && !from.ForwardingSeen:
		c.Direct = true
	}
	return c
}

func openPeople(ctx context.Context, c *Config, db *sqlitestore.DB, set *signin.Set, sealer *sealed.Sealer, from func(*http.Request) access.ClientAddr) (p *people, err error) {
	// close ends what follows, and not the end of ctx.
	ctx = context.WithoutCancel(ctx)
	p = &people{set: set, stop: func() {}}
	defer func() {
		if err != nil {
			err = errors.Join(err, p.close(ctx))
		}
	}()
	keys, err := keysOf(ctx, db, sealer)
	if err != nil {
		return p, err
	}
	if p.stop, err = set.Open(ctx, db); err != nil {
		p.stop = func() {}
		return p, err
	}
	codes, err1 := access.NewSealer(keys.codes)
	hasher, err2 := access.NewHasher(access.HasherConfig{})
	store := accessdb.New(db)
	authn, err3 := access.New(account.AuthStore(store), access.Config{
		Cookie: access.CookieConfig{Name: c.ID + "_session"}, TimeoutSource: set.Timeouts, ActivityThrottle: time.Minute, Logger: c.Logger, ClientAddr: from,
		// Each terminal that somebody looks at is one, and each page has one for its lists.
		MaxHolds: 200,
	})
	err = errors.Join(err1, err2, err3)
	if err != nil {
		return p, err
	}
	limits := ratelimit.DefaultConfig()
	limits.Logger = c.Logger
	if p.limiter, err = ratelimit.New(ctx, limits); err != nil {
		return p, err
	}
	p.Service, err = account.New(ctx, account.Config{
		Store: store, Policy: account.SingleOwnerPolicy{}, Authenticator: authn, Hasher: hasher, Limiter: p.limiter,
		Rules: set.Rules, FirstOwner: set.FirstOwner(), TOTP: account.TOTPConfig{Sealer: codes, Issuer: c.Title},
		Rights: rights(c.Rights), FailureKey: keys.failures, Logger: c.Logger,
	})
	return p, err
}

func (p *people) close(ctx context.Context) error {
	var errs []error
	if p.Service != nil {
		errs = append(errs, p.Shutdown(ctx))
	}
	if p.limiter != nil {
		errs = append(errs, p.limiter.Shutdown(ctx))
	}
	p.stop()
	return errors.Join(errs...)
}

// codeNeeded says whether whoever sets the app up from c gives the code that a command on
// the server prints: everybody but a person at home, and they too where something older lies
// there. A program in a terminal reaches the server over loopback or an address of the
// container, and is not the person: neither counts as home.
func codeNeeded(older func(context.Context) bool) func(context.Context, account.Client) bool {
	return func(ctx context.Context, c account.Client) bool {
		forwarder := httpserver.NewForwarderCheck()
		home := account.Locality{Copy: older, Forwarder: func(a netip.Addr) bool { return a.IsLoopback() || forwarder.IsForwarder(a) }}
		return home.TokenRequired(ctx, c)
	}
}

// audit writes down who was refused.
func audit(log *slog.Logger) func(*http.Request, access.AuditEvent) {
	return func(r *http.Request, e access.AuditEvent) {
		if !e.Success {
			log.WarnContext(r.Context(), "signin.request.refused", "event", e.Kind, "reason", e.Reason, "client", e.IP, "user_id", e.UserID, "key_id", e.KeyID)
		}
	}
}
