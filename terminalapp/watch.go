package terminalapp

import (
	"context"
	"slices"
	"time"

	"github.com/cplieger/access/account"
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
		case <-a.lookNow:
		}
		last = a.look(ctx, last)
	}
}

// lookSoon asks for a look before its time.
func (a *App) lookSoon() {
	select {
	case a.lookNow <- struct{}{}:
	default: // one is coming
	}
}

// goOn ends the wait for a choice after the store was lost, once somebody has set the app up
// and has not brought a backup back: backups are made again from then on.
func (a *App) goOn(ctx context.Context) error {
	if !a.health.open.Load() || !a.store.Lost() {
		return nil
	}
	s, err := a.people.State(ctx, account.Client{})
	if err != nil || s.SetupRequired {
		return err
	}
	return a.store.StartFresh(ctx)
}

// look is one look. It answers what is wrong in a form that only a new trouble changes.
func (a *App) look(ctx context.Context, last []string) []string {
	if err := a.goOn(ctx); err != nil {
		a.unread(ctx, "No backup is made until the app knows that somebody has set it up.", err)
	}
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
