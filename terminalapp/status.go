package terminalapp

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/cplieger/access"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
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
	}}, sqlitestore.ConditionCodes(), backup.ConditionCodes(), httpserver.ConditionCodes(), own)
}

// Conditions are what is wrong, the worst first.
type Conditions []health.Condition

// Count bounds the list by what no app reaches.
func (Conditions) Count() (lo, hi int) { return 0, 1000 }

// Status is how the app is.
type Status struct {
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version"`
	// TimeZone is the one of the app's nights and days.
	TimeZone string `json:"time_zone"`
	// Conditions are what is wrong now. status.codes.all says what each code means.
	Conditions Conditions `json:"conditions"`
}

type plainCall = httpwire.Call[httpwire.None, httpwire.None, httpwire.None, httpwire.None]

func (a *App) statusRows() ([]httpwire.Endpoint, []httpwire.Binding) {
	return []httpwire.Endpoint{
		{
			Name: "status.get", Method: http.MethodGet, Path: "/status", Access: scoped(access.RightView), Response: reflect.TypeFor[Status](),
			Summary: "Read what is wrong now", Description: "Answers what is wrong with the app now, each as a code with its facts and since when, and the version that runs. An empty list says that all is well.",
		}, {
			Name: "status.codes.all", Method: http.MethodGet, Path: "/status/codes/all", Access: scoped(access.RightView), Response: reflect.TypeFor[health.Codes](),
			Summary: "List what can be wrong", Description: "Answers every code that a condition in status.get can have: how bad it is, what its id names, and what its facts mean.",
		},
	}, []httpwire.Binding{
		httpwire.Bind("status.get", func(ctx context.Context, _ plainCall) (Status, error) {
			return Status{StartedAt: a.started, Version: a.c.Version, TimeZone: settingsapi.ZoneName(a.settings.zone.Load()), Conditions: a.wrong(ctx)}, nil
		}),
		httpwire.Bind("status.codes.all", func(context.Context, plainCall) (health.Codes, error) { return a.codes, nil }),
	}
}

// wrong is what is wrong now, problems before warnings. It is asked for each time and kept
// nowhere.
func (a *App) wrong(ctx context.Context) Conditions {
	all := Conditions{}
	if o := a.health.broken.Load(); o != nil {
		c := health.Condition{Code: codeStoreUnavailable, Level: health.LevelProblem, Since: a.started}
		c.Facts.SetText(factReason, health.Text(o.class))
		all = append(all, c)
	}
	if a.health.open.Load() {
		for _, db := range []*sqlitestore.DB{a.db, a.accounts} {
			s, err := db.State(ctx)
			if err != nil && ctx.Err() == nil {
				a.log.WarnContext(ctx, "store.state.unread", "detail", "the list of what is wrong has only what is known without it", "error", err)
			}
			all = append(all, s.Conditions...)
		}
		all = append(all, a.backups.State(time.Now()).Conditions...)
	}
	if p := a.ports.Load(); p != nil {
		all = append(all, p.Conditions()...)
	}
	if a.c.Conditions != nil {
		all = append(all, a.c.Conditions(ctx)...)
	}
	slices.SortStableFunc(all, func(x, y health.Condition) int {
		switch {
		case x.Level == y.Level:
			return x.Since.Compare(y.Since)
		case x.Level == health.LevelProblem:
			return -1
		}
		return 1
	})
	return all
}

// metrics is the page of /metrics.
func (a *App) metrics() (http.Handler, error) {
	r := measure.NewRegistry(a.c.ID, measure.WithLogger(a.log))
	build := measure.NewInfo("build_info", "The version that runs.", []string{"version"})
	build.Set(a.c.Version)
	condition := measure.NewGaugeDesc("condition", "1 while this is wrong, 0 while it is not.", measure.UnitNone, []string{"code", "id"})
	open := measure.NewGaugeDesc("terminals", "Terminals that are open.", measure.UnitCount, nil)
	now := measure.NewCollector(func(ctx context.Context, e *measure.Emitter) error {
		files := []string{a.c.ID, accountsFile}
		for _, s := range a.codes.Series(a.wrong(ctx), map[string][]string{"store_file": files}) {
			v := 0.0
			if s.Active {
				v = 1
			}
			e.Emit(condition, v, s.Code, s.ID)
		}
		if m := a.manager.Load(); m != nil {
			e.Emit(open, float64(len(m.List())))
		}
		return nil
	}, condition, open)
	for _, m := range []measure.Metric{build, now} {
		if err := r.Register(m); err != nil {
			return nil, err
		}
	}
	return r.Handler(), nil
}
