package terminalapp

import (
	"context"
	"slices"
	"time"

	"github.com/cplieger/go/health/v2"
)

// lookEvery is how often the app looks by itself at what is wrong. The first look comes that
// long after the start, since an app that starts is not well yet.
const lookEvery = 30 * time.Second

// watch writes each trouble into the log when it begins, changes and ends, and tells the pages
// that are open, also where nobody asks.
func (a *App) watch(ctx context.Context) {
	var last []string
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(lookEvery):
			last = a.look(ctx, last)
		}
	}
}

// look is one look. It answers what is wrong in a form that only a new trouble changes.
func (a *App) look(ctx context.Context, last []string) []string {
	all, _ := a.wrong(ctx)
	if ctx.Err() != nil {
		return last
	}
	a.said.Record(all)
	now := make([]string, len(all))
	for i := range all {
		now[i] = all[i].Code + " " + all[i].ID
	}
	slices.Sort(now)
	a.health.looked(last, now)
	if !slices.Equal(now, last) {
		a.needs.Changed()
	}
	return now
}

// meaning is the sentence of a code for whoever reads the log.
func (a *App) meaning(code string) string {
	i := slices.IndexFunc(a.codes, func(c health.Code) bool { return c.Name == code })
	if i < 0 {
		return ""
	}
	return a.codes[i].Meaning
}
