package terminalapp

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/needsapi"
	"github.com/cplieger/go/storewire/settingsapi"
)

const (
	codeStoreUnavailable = "store_unavailable"
	factReason           = "reason"
)

// Codes are what can be wrong with every terminal, and own after them. An app's page has a
// sentence for each.
func Codes(own health.Codes) health.Codes {
	var why []string
	for i := range outages {
		if class := string(outages[i].class); !slices.Contains(why, class) {
			why = append(why, class)
		}
	}
	return slices.Concat(health.Codes{{
		Name: codeStoreUnavailable, Level: health.LevelProblem, Urgent: true,
		Facts:   []health.FactSpec{{Name: factReason, Kind: health.FactText, Values: why, Meaning: "Why it does not open."}},
		Meaning: "The app's store or its key file does not open, so nobody can sign in. The log says what to do.",
	}}, storeCodes(), httpserver.ConditionCodes(), own)
}

// storeCodes are those that nobody can judge while the store does not answer.
func storeCodes() health.Codes {
	return slices.Concat(settingsapi.ConditionCodes(), settings.ConditionCodes(), factorCodes(), health.Codes{keyMissing.condition, keyForeign.condition, keyUnusable.condition}, sqlitestore.ConditionCodes(), backup.ConditionCodes())
}

// factorCodes are those of the sign-in that a terminal can have: it knows no login service and
// sends no mail.
func factorCodes() health.Codes {
	return slices.DeleteFunc(accesswire.ConditionCodes(), func(c health.Code) bool { return !strings.HasPrefix(c.Name, "second_factor_") })
}

// ConditionCode is the type for all that can be wrong with an app without codes of its own.
type ConditionCode string

// Values lists what can be wrong with every terminal.
func (ConditionCode) Values() []string { return Codes(nil).Names() }

// Open says that the list grows.
func (ConditionCode) Open() bool { return true }

// Bytes bounds a code.
func (ConditionCode) Bytes() (lo, hi int) { return 1, 64 }

// Status is how the app is. What is wrong now comes the worst first, and status.codes.all says
// what each code means.
type Status[C needsapi.Codes] struct {
	httpwire.Conditions[C]
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version"`
	// TimeZone is the one of the app's nights and days.
	TimeZone string `json:"time_zone"`
	// Unknown are the codes of which nobody can tell now, such as those of a disk that does not
	// answer. None of them counts as over.
	Unknown []C `json:"unknown"`
}

// StatusForm is what status.get and needs.list answer. StatusAs makes it.
type StatusForm interface {
	lists() []string
	row(*App) (reflect.Type, httpwire.Binding)
	needs(*App) (needs, error)
}

// StatusAs is the answer with the codes of C, whose Values are the names of Codes with the
// app's own.
func StatusAs[C needsapi.Codes]() StatusForm { return statusAs[C]{} }

type statusAs[C needsapi.Codes] struct{}

func (statusAs[C]) lists() []string { return C("").Values() }

// needs is what waits for a person: whatever is wrong, until somebody mutes it.
type needs interface {
	Adapter() *httpwire.Adapter
	// Conditions are what is wrong, each since it was first seen, also before a restart.
	Conditions(context.Context) ([]health.Condition, []string, error)
	Changed(persons ...string)
}

func (statusAs[C]) needs(a *App) (needs, error) {
	return needsapi.New[C](needsapi.Config{
		// The file of the accounts, since nobody can ask while it does not open.
		Open: func() *sqlitestore.Set { return a.store }, File: accountsFile, Changes: "needs",
		Conditions: func(ctx context.Context) ([]health.Condition, []string, error) {
			all, unasked := a.wrong(ctx)
			return all, unasked, nil
		},
		Caller: func(ctx context.Context) (person, name string) { return access.RightOwner, who(ctx) },
		Read:   scoped(access.RightView), Mute: scoped(access.RightSettings), See: byPerson(access.RightView),
	})
}

func (statusAs[C]) row(a *App) (reflect.Type, httpwire.Binding) {
	return reflect.TypeFor[Status[C]](), httpwire.Bind("status.get", func(ctx context.Context, _ plainCall) (Status[C], error) {
		all, unasked, err := a.needs.Conditions(ctx)
		if err != nil {
			const detail = "Nobody can tell since when a trouble stands, so each is said to stand since this start."
			a.seldom.Log(ctx, a.log, slog.LevelWarn, detail, "needs.first_seen.unread", "detail", detail, "error", err)
		}
		if len(all) == 0 && len(unasked) > 0 { // an empty list says that all is well
			return Status[C]{}, &httpwire.Error{Code: httpwire.CodeStoreUnavailable}
		}
		unknown := make([]C, len(unasked))
		for i, code := range unasked {
			unknown[i] = C(code)
		}
		return Status[C]{
			Conditions: httpwire.ConditionsOf[C](ctx, all), Unknown: unknown,
			StartedAt: a.started, Version: a.c.Version, TimeZone: settingsapi.ZoneName(a.settings.zone.Load()),
		}, nil
	})
}

type plainCall = httpwire.Call[httpwire.None, httpwire.None, httpwire.None, httpwire.None]

func (a *App) statusRows() ([]httpwire.Endpoint, []httpwire.Binding) {
	status, get := a.c.Status.row(a)
	return []httpwire.Endpoint{
		{
			Name: "status.get", Method: http.MethodGet, Path: "/status", Access: scoped(access.RightView), Response: status,
			Codes:   []errcode.Code{httpwire.CodeStoreUnavailable},
			Summary: "Read what is wrong now", Description: "Answers what is wrong with the app now, each as a code with its facts and since when, and the version that runs. When both lists are empty, all is well.",
		}, {
			Name: "status.codes.all", Method: http.MethodGet, Path: "/status/codes/all", Access: scoped(access.RightView), Response: reflect.TypeFor[health.Codes](),
			Summary: "List what can be wrong", Description: "Answers every code that a condition in status.get can have: how bad it is, what its id names, and what its facts mean.",
		},
	}, []httpwire.Binding{
		get,
		httpwire.Bind("status.codes.all", func(context.Context, plainCall) (health.Codes, error) { return a.codes, nil }),
	}
}

// wrong is what is wrong now, problems before warnings, and the codes of which nobody can
// tell. What was wrong and cannot be judged now counts as wrong still.
func (a *App) wrong(ctx context.Context) (all []health.Condition, unasked []string) {
	select {
	case a.asking <- struct{}{}:
		defer func() { <-a.asking }()
	case <-ctx.Done(): // a disk that does not answer can hold the one before for long
		return nil, a.codes.Names()
	}
	if o := a.health.broken.Load(); o != nil {
		c := health.Condition{Code: codeStoreUnavailable, Level: health.LevelProblem, Since: a.started}
		c.Facts.SetText(factReason, health.Text(o.class))
		all = append(all, c)
	}
	if a.health.open.Load() {
		of, not := a.wrongInStore(ctx)
		all, unasked = append(all, of...), append(unasked, not...)
	} else {
		unasked = storeCodes().Names()
	}
	if p := a.ports.Load(); p != nil {
		all = append(all, p.Conditions()...)
	}
	if a.c.Conditions != nil {
		all = append(all, a.c.Conditions(ctx)...)
	}
	all = a.known.Fill(all, unasked...)
	a.begun.date(all)
	slices.SortStableFunc(all, func(x, y health.Condition) int {
		isProblem := func(c *health.Condition) int {
			if c.Level == health.LevelProblem {
				return 0
			}
			return 1
		}
		return cmp.Or(isProblem(&x)-isProblem(&y), x.Since.Compare(y.Since))
	})
	return all, unasked
}

// wrongInStore is what is wrong with the files, the backups and the settings.
func (a *App) wrongInStore(ctx context.Context) (all []health.Condition, unasked []string) {
	for _, db := range []*sqlitestore.DB{a.db, a.accounts} {
		if db == nil {
			continue // a file that does not open is said apart
		}
		s, err := db.State(ctx)
		if err != nil && ctx.Err() == nil {
			a.unread(ctx, "The list of what is wrong has only what is known without it.", err)
		}
		all, unasked = append(all, s.Conditions...), append(unasked, s.Unasked...)
	}
	all = append(all, a.backups.State(time.Now()).Conditions...)
	if away := a.health.away.Load(); away != nil {
		c := health.Condition{Code: away.condition.Name, Level: away.condition.Level, Since: a.started}
		c.Facts.SetText("path", health.Text(a.env.KeyPath))
		if away == &keyUnusable {
			c.Facts.SetText("reason", health.Text(sealed.UnusableReason(a.keyFault)))
		}
		all = append(all, c)
	}
	signIn, err := a.signInConditions(ctx)
	all = append(all, signIn...)
	if err != nil {
		unasked = append(unasked, factorCodes().Names()...)
		a.unread(ctx, "Nobody can say whether somebody has come in without a second factor.", err)
	}
	invalid, err := a.people.set.Conditions(ctx)
	all = append(all, invalid...)
	if err != nil {
		unasked = append(unasked, settings.CondInvalid)
		a.unread(ctx, "Nobody can say whether the settings of the sign-in count.", err)
	}
	if a.db == nil {
		return all, append(unasked, settingsapi.CondUnconfirmed, settings.CondInvalid)
	}
	err = a.db.Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		waits, err1 := settingsapi.Conditions(ctx, t)
		invalid, err2 := a.settings.all.Conditions(ctx, t)
		all = append(append(all, waits...), invalid...)
		return errors.Join(err1, err2)
	})
	if err != nil {
		unasked = append(unasked, settingsapi.CondUnconfirmed, settings.CondInvalid)
		a.unread(ctx, "Nobody can say whether somebody has to look at the settings.", err)
	}
	return all, unasked
}

// signInConditions are what the sign-in says of itself. Where that cannot be read, nobody can
// sign in.
func (a *App) signInConditions(ctx context.Context) ([]health.Condition, error) {
	all, err := accesswire.Conditions(ctx, a.people.Service)
	if err != nil && ctx.Err() == nil {
		a.shut.Store(new(time.Now()))
	}
	return all, err
}

// unread says why something cannot be asked, once an hour, since it is asked for all the time.
func (a *App) unread(ctx context.Context, detail string, err error) {
	if ctx.Err() != nil { // whoever asked has gone, which says nothing of the store
		return
	}
	a.seldom.Log(ctx, a.log, slog.LevelWarn, detail, "store.state.unread", "detail", detail, "error", err)
}

// begun remembers since when a condition stands that does not say it itself, by its code and
// its id.
type begun map[[2]string]time.Time

func (b *begun) date(all []health.Condition) {
	now, still := time.Now().UTC().Truncate(time.Second), begun{}
	for i := range all {
		if !all[i].Since.IsZero() {
			continue
		}
		key := [2]string{all[i].Code, all[i].ID}
		since, ok := (*b)[key]
		if !ok {
			since = now
		}
		still[key], all[i].Since = since, since
	}
	*b = still
}

// emit gives e what is wrong, by d.
func (a *App) emit(ctx context.Context, e *measure.Emitter, d *measure.Desc) {
	all, unasked := a.wrong(ctx)
	files := []string{accountsFile}
	if !a.health.open.Load() || a.noFile == nil { // one that does not open is said apart
		files = append(files, a.c.ID)
	}
	for _, s := range a.codes.Series(all, map[string][]string{"store_file": files}) {
		if !s.Active && slices.Contains(unasked, s.Code) {
			e.EmitLast(d, s.Code, s.ID) // nobody can tell, and 0 would say that all is well
			continue
		}
		v := 0.0
		if s.Active {
			v = 1
		}
		e.Emit(d, v, s.Code, s.ID)
	}
}

// openStore is nil while the store does not answer.
func (a *App) openStore() *sqlitestore.Set {
	if !a.health.open.Load() {
		return nil
	}
	return a.store
}

// metrics is the page of /metrics.
func (a *App) metrics() (http.Handler, error) {
	r := measure.NewRegistry(a.c.ID, measure.WithLogger(a.log))
	build := measure.NewInfo("build_info", "The version that runs.", []string{"version"})
	build.Set(a.c.Version)
	condition := measure.NewGaugeDesc("condition", "1 while this is wrong, 0 while it is not.", measure.UnitNone, []string{"code", "id"})
	open := measure.NewGaugeDesc("terminals", "Terminals that are open.", measure.UnitCount, nil)
	now := measure.NewCollector(func(ctx context.Context, e *measure.Emitter) error {
		a.emit(ctx, e, condition)
		if m := a.manager.Load(); m != nil {
			e.Emit(open, float64(len(m.List())))
		}
		return nil
	}, condition, open)
	for _, m := range []measure.Metric{build, now, sqlitestore.Metrics(a.openStore)} {
		if err := r.Register(m); err != nil {
			return nil, err
		}
	}
	a.figures = r
	return r.Handler(), nil
}
