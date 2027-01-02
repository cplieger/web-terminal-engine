package terminalapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/storewire/backupapi"
	"github.com/cplieger/go/storewire/reachapi"
	"github.com/cplieger/go/storewire/settingsapi"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
	"github.com/cplieger/web-terminal-engine/v6/terminalwire"
)

// prefix is where the API stands on the product ports.
const prefix = "/api"

// Rows are calls of one app alone.
type Rows struct {
	Endpoints []httpwire.Endpoint
	Bindings  []httpwire.Binding
	Areas     []httpwire.Area
	Adapters  []httpwire.AdapterUse
}

// table is the table of every call, who admits, and what httpwire.New needs beside them.
func (a *App) table(m *terminal.SessionManager, own *Rows) (*httpwire.Table, *accesswire.Guard, []httpwire.Option, error) {
	guard, err := accesswire.New(accesswire.Config{Accounts: a.people.Service, Logger: a.log})
	if err != nil {
		return nil, nil, nil, err
	}
	rate, err := httpserver.NewKeyedRateLimiter(httpserver.KeyedRate{})
	if err != nil {
		return nil, nil, nil, err
	}
	catalog, err := httpwire.NewCatalog(accesswire.Specs(), accesswire.RouteSpecs(), reachapi.Specs(), a.c.Refusals)
	if err != nil {
		return nil, nil, nil, err
	}
	schemes := append(guard.Schemes(), accesswire.SetupScheme())
	status, _ := a.statusRows()
	t := &httpwire.Table{
		Prefix: prefix, Catalog: catalog, Schemes: schemes, Lists: scoped(access.RightView), OnePerson: true,
		Endpoints: slices.Concat(status, own.Endpoints), Areas: append([]httpwire.Area{{Name: "status", Description: "What is wrong with the app now, and which version runs."}}, own.Areas...), Adapters: slices.Clone(own.Adapters),
	}
	people, err1 := guard.Routes(accesswire.RoutesConfig{Catalog: catalog, KeyRate: rate, Prefix: prefix})
	sections, err2 := a.people.set.Adapter(a.people.Service, a.settingsSet())
	terminals, err3 := terminalwire.Adapter(terminalwire.Config{
		Manager: m, Prefix: prefix, View: scoped(access.RightView), Tabs: scoped(RightTabs), Screen: scoped(RightScreen),
		MayType: func(ctx context.Context) bool {
			types := may(ctx, access.RightCommands)
			// The line of a socket is written when it ends, and says who had it open.
			httpserver.AddLogAttrs(ctx, slog.String("by", who(ctx)), slog.Bool("may_type", types))
			return types
		},
	})
	for _, err := range []error{err1, err2, err3} {
		if err != nil {
			return nil, nil, nil, err
		}
	}
	t.Adapters = append(t.Adapters, use(people, true, waits...), use(sections, false, "signin.import.check"), use(terminals, false), use(a.calls.Adapter(), false), use(a.needs.Adapter(), false))
	options := []httpwire.Option{
		httpwire.WithKeyRate(rate), httpwire.WithLogger(a.log), httpwire.WithSealer(a.cursorSealer()),
		httpwire.WithCursorOwner(func(p httpwire.Principal) string { return cmp.Or(p.Hint(), p.Credential()) }),
	}
	if len(a.c.Schema) == 0 { // an app whose documents are being made
		return t, guard, append(options, httpwire.WithSchema([]byte(`{"openapi":"3.1.0"}`))), nil
	}
	self := httpwire.DescriptionAdapter()
	t.Adapters = append(t.Adapters, use(&self, false))
	return t, guard, append(options, httpwire.WithSchema(a.c.Schema), httpwire.WithReference(a.c.Reference), httpwire.WithAppVersion(a.c.Version)), nil
}

// newAPI answers the calls, and the names of the credentials that the ports look for.
func (a *App) newAPI(m *terminal.SessionManager, own *Rows) (*httpwire.API, httpserver.CredentialNames, error) {
	t, guard, options, err := a.table(m, own)
	if err != nil {
		return nil, httpserver.CredentialNames{}, fmt.Errorf("terminalapp: %w", err)
	}
	_, status := a.statusRows()
	api, err := httpwire.New(t, slices.Concat(status, own.Bindings), append(options, httpwire.WithGuard(guard))...)
	if err != nil {
		return nil, httpserver.CredentialNames{}, fmt.Errorf("terminalapp: %w", err)
	}
	return api, t.CredentialNames(), nil
}

// backupRow is the section of the backups. Whoever may look at the app sees when they are made
// and how many stay.
func (a *App) backupRow() settingsapi.Row {
	row := a.calls.Row()
	if section, is := row.(*settingsapi.Section[backupapi.Settings, settingsapi.NoSecrets]); is {
		section.ReadRight = access.RightView
	}
	return row
}

func (a *App) settingsSet() settingsapi.Set {
	return settingsapi.Set{
		Name: "settings", Settings: a.settings.all, File: func() (*sqlitestore.DB, error) { return a.db, a.noFile },
		Read: scoped(access.RightSettings), Save: scoped(access.RightSettings), May: may, Who: who,
		Rows: slices.Concat(a.settings.rows(), []settingsapi.Row{a.backupRow()}, a.c.Rows),
		Landed: func(ctx context.Context) error {
			if err := a.settings.follow(ctx, a.db); err != nil {
				return err
			}
			err := a.calls.Apply(ctx)
			if a.c.Landed != nil { // what is wrong with the backups keeps nothing else back
				err = errors.Join(err, a.c.Landed(ctx))
			}
			return err
		},
	}
}

// waits are the parts of the sign-in that need a login service, which no terminal has.
var waits = []string{"oidc", "sso"}

// use mounts every row of ad but those that skip names, or that have one of it among the words of
// their name.
func use(ad *httpwire.Adapter, admits bool, skip ...string) httpwire.AdapterUse {
	u := httpwire.AdapterUse{Adapter: ad, Admits: admits}
	for i := range ad.Endpoints {
		name := ad.Endpoints[i].Name
		words := strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '_' })
		if slices.ContainsFunc(skip, func(word string) bool { return word == name || slices.Contains(words, word) }) {
			u.Skip = append(u.Skip, name)
		} else {
			u.Mount = append(u.Mount, name)
		}
	}
	return u
}

// May reports whether whoever makes the call has right, for a rule of the app's own.
func May(ctx context.Context, right string) bool { return may(ctx, right) }

// may reports whether whoever makes the call has right.
func may(ctx context.Context, right string) bool {
	p, ok := accesswire.Principal(ctx)
	return ok && p.May(right)
}

// who is what the history calls whoever makes the call.
func who(ctx context.Context) string {
	p, ok := accesswire.Principal(ctx)
	switch {
	case !ok || p.User == nil:
		return ""
	case p.IsAPIKey():
		return p.User.Username + " (" + strings.TrimSpace("API key "+p.KeyLabel) + ")"
	}
	return p.User.Username
}

func everybody() []string { return []string{accesswire.SchemeSession, accesswire.SchemeKey} }

// Scoped is for the owner, and for a key with right.
func Scoped(right string) httpwire.Access { return scoped(right) }

func scoped(right string) httpwire.Access {
	return httpwire.Access{Class: httpwire.Scoped, Scope: right, Schemes: everybody()}
}

// byPerson is for a person who has signed in, and for no key.
func byPerson(right string) httpwire.Access {
	return httpwire.Access{Class: httpwire.Session, Scope: right, PersonOnly: true, Schemes: []string{accesswire.SchemeSession}}
}
