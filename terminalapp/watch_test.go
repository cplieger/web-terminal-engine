package terminalapp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/health/v2/healthtest"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
)

// The log has a trouble once when it begins and once when it is over.
func TestTheLogSaysWhatBeginsAndEnds(t *testing.T) {
	records := capture.Default(t)
	a := opened(t)
	a.codes = Codes(health.Codes{{Name: "example_tired", Level: health.LevelWarning, Meaning: "It is late."}})
	var err error
	if a.said, err = health.NewConditionLog(a.codes, health.ConditionLogOptions{Logger: slog.Default(), Detail: a.meaning}); err != nil {
		t.Fatal(err)
	}
	tired := true
	a.c.Conditions = func(context.Context) []health.Condition {
		if !tired {
			return nil
		}
		return []health.Condition{{Code: "example_tired", Level: health.LevelWarning}}
	}
	last := a.look(t.Context(), nil)
	last = a.look(t.Context(), last)
	if got := records.CountExact("condition.state.began"); got != 1 || !records.HasAttr("condition.state.began", "detail", "It is late.") {
		t.Errorf("the log has %q, want one beginning with its sentence", records.Messages())
	}
	tired = false
	if last = a.look(t.Context(), last); slices.Contains(last, "example_tired ") {
		t.Errorf("%q is still wrong", last)
	}
	if got := records.CountExact("condition.state.ended"); got != 1 {
		t.Errorf("the log has %q, want one end", records.Messages())
	}
}

// A folder that cannot be written to is for whoever runs the container, once it is no blink, and
// until it is over.
func TestAFolderThatCannotBeWrittenTurnsTheHealthRed(t *testing.T) {
	a := opened(t)
	gone := false
	a.c.Conditions = func(context.Context) []health.Condition {
		if !gone {
			return nil
		}
		return []health.Condition{{Code: sqlitestore.CondGone, ID: "example", Level: health.LevelProblem}}
	}
	answers := func(handler http.Handler) (int, string) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))
		return w.Code, w.Body.String()
	}
	var last []string
	for _, look := range []struct {
		gone bool
		want int
	}{{false, 200}, {true, 200}, {true, 503}, {true, 503}, {false, 200}} {
		gone = look.gone
		last = a.look(t.Context(), last)
		code, body := answers(a.health.handler(false))
		if code != look.want || look.want == 503 && !strings.Contains(body, "store_gone") {
			t.Errorf("with the folder gone %v the health is %d %s, want %d", look.gone, code, body, look.want)
		}
	}
}

func TestEachTroubleHasASentence(t *testing.T) {
	a := opened(t)
	healthtest.CheckDetail(t, a.codes, a.meaning)
}

// After an update a stored value can be one that this version does not take. The app goes on
// with what it began with, and says so.
func TestASettingThatNoLongerCounts(t *testing.T) {
	a := opened(t)
	err := a.db.Save(t.Context(), func(ctx context.Context, tx *sqlitestore.Tx) error {
		if _, err := a.settings.terminals.Change(ctx, tx, "", func(v *Terminals) error { v.MaxOpen = 7; return nil }); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `update settings_sections set body = replace(body, '"max_open":7', '"max_open":-7') where name = 'terminals'`)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); n != 1 {
			return errors.Join(errors.New("nothing was spoiled"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.settings.follow(t.Context(), a.db); err != nil {
		t.Fatal(err)
	}
	if got := a.settings.now.Load().MaxOpen; got != 50 {
		t.Errorf("%d terminals may be open, want the 50 of the start", got)
	}
	all, unasked := a.wrong(t.Context())
	if !slices.ContainsFunc(all, func(c health.Condition) bool { return c.Code == settings.CondInvalid && c.ID == "terminals" }) {
		t.Errorf("wrong is %+v, and nobody can tell of %q", all, unasked)
	}
}
