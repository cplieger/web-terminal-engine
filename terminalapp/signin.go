package terminalapp

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accessdb"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/accesswire/signin"
	"github.com/cplieger/access/account"
	"github.com/cplieger/access/ratelimit"
	"github.com/cplieger/go/httpserver/v3"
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
		{Name: access.RightSignIn},
		{Name: access.RightBackups},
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
		App: a.c.ID, Title: a.c.Title, ReadRight: access.RightSettings, Sealer: a.sealer(), Logger: a.log,
		Rules:    account.Rules{SetupTokenRequired: codeNeeded(func(ctx context.Context) bool { return a.store.Lost() || a.calls.Found(ctx) }), KeyPrefix: a.c.ID + "_", MaxSessionsPerUser: 50},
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
	if p := a.ports.Load(); p != nil {
		return access.ClientAddr(p.Visitor(r))
	}
	return access.ClientAddr{} // no port is open, so nobody asks
}

func (a *App) openPeople(ctx context.Context, set *signin.Set) (p *people, err error) {
	// close ends what follows, and not the end of ctx.
	ctx = context.WithoutCancel(ctx)
	p = &people{set: set, stop: func() {}}
	defer func() {
		if err != nil {
			err = errors.Join(err, p.close(ctx))
		}
	}()
	if p.stop, err = set.Open(ctx, a.accounts); err != nil {
		p.stop = func() {}
		return p, err
	}
	hasher, err1 := access.NewHasher(access.HasherConfig{})
	store := accessdb.New(a.accounts)
	authn, err2 := access.New(account.AuthStore(store), access.Config{
		Cookie: access.CookieConfig{Name: a.c.ID + "_session"}, TimeoutSource: set.Timeouts, ActivityThrottle: time.Minute, Logger: a.log, ClientAddr: a.clientAddr,
		// Each terminal that somebody looks at is one, and each page has one for its lists. How
		// many terminals there are is a setting; this only bounds what a stolen key can hold.
		MaxHolds: 10_000,
	})
	err = errors.Join(err1, err2)
	if err != nil {
		return p, err
	}
	limits := ratelimit.DefaultConfig()
	limits.Logger = a.log
	if p.limiter, err = ratelimit.New(ctx, limits); err != nil {
		return p, err
	}
	codes := account.TOTPConfig{Sealer: a.sealer(), Issuer: a.c.Title}
	if a.health.away.Load() != nil {
		codes = account.TOTPConfig{Away: true, Issuer: a.c.Title}
	}
	p.Service, err = account.New(ctx, account.Config{
		Store: store, Policy: account.SingleOwnerPolicy{}, Authenticator: authn, Hasher: hasher, Limiter: p.limiter,
		Rules: set.Rules, FirstOwner: set.FirstOwner(), TOTP: codes,
		Rights: rights(a.c.Rights), Logger: a.log,
		OnEvent: func(account.Event) {
			if a.store.Lost() {
				a.lookSoon() // the first owner can be there now
			}
		},
	})
	return p, err
}

// note writes into the security log who is about to do what, and with an error nothing is done.
// With a right it asks for it once more first, since the call can have waited. In the first setup
// it writes nothing: nobody has signed in, and a first line has everybody asked for the code.
func (a *App) note(ctx context.Context, right, what, detail string) error {
	p, ok := accesswire.Principal(ctx)
	if !ok {
		if st, err := a.people.State(ctx, account.Client{}); err != nil || st.SetupRequired {
			return err
		}
	}
	return accessdb.New(a.accounts).Update(ctx, func(tx account.Tx) error {
		if right != "" {
			if err := a.people.RequireRightIn(ctx, tx, p, right); err != nil {
				return err
			}
		}
		_, err := a.people.AppendLog(ctx, tx, account.AppEntry{Kind: a.c.ID + "." + what, Detail: oneLine(detail), Actor: account.As(p)})
		return err
	})
}

// oneLine is text as a line of the security log takes it: 256 bytes that can be seen.
func oneLine(text string) string {
	if strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) || !utf8.ValidString(text) {
		text = strconv.QuoteToASCII(text)
	}
	const most = 256
	if len(text) <= most {
		return text
	}
	text = text[:most-len("…")]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text + "…"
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
