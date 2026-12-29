package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// terminalsPage is a page as the list's rule makes it: a whole list replaces all it
// has, then only the next number counts.
type terminalsPage struct {
	t       *testing.T
	list    Terminals
	events  []TerminalsEvent
	mu      sync.Mutex
	waiting bool
}

func followed(t *testing.T, m *SessionManager) *terminalsPage {
	t.Helper()
	p := &terminalsPage{t: t}
	t.Cleanup(m.FollowTerminals(p.take))
	return p
}

func (p *terminalsPage) take(ev TerminalsEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
	switch {
	case ev.Waiting != nil:
		p.waiting = true
	case ev.List != nil:
		p.waiting, p.list = false, *ev.List
	case ev.Change != nil:
		if p.waiting || ev.Change.Run != p.list.Run || ev.Change.Rev != p.list.Rev+1 {
			p.t.Errorf("step %+v after %+v (waiting %v), want the next number of the same run", ev.Change.Stand, p.list.Stand, p.waiting)
		}
		p.apply(ev.Change)
	}
}

func (p *terminalsPage) apply(c *TerminalsChange) {
	rows := map[TerminalID]Terminal{}
	order := make([]TerminalID, 0, len(p.list.Terminals))
	for _, row := range p.list.Terminals {
		rows[row.ID] = row
		order = append(order, row.ID)
	}
	for _, row := range c.Changed {
		rows[row.ID] = row
	}
	for _, id := range c.Gone {
		delete(rows, id)
	}
	if c.Order != nil {
		order = c.Order
	}
	next := make([]Terminal, 0, len(order))
	for _, id := range order {
		row, ok := rows[id]
		if !ok {
			p.t.Errorf("step %d orders %s, which no step has brought", c.Rev, id)
		}
		next = append(next, row)
	}
	if len(next) != len(rows) {
		p.t.Errorf("step %d leaves %d terminals without a place", c.Rev, len(rows)-len(next))
	}
	p.list.Stand, p.list.Terminals = c.Stand, next
	if c.NotReady != nil {
		p.list.NotReady = *c.NotReady
	}
}

func (p *terminalsPage) shown() Terminals {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.list
}

// sameTerminals compares two lists as a page shows them.
func sameTerminals(a, b Terminals) bool {
	return a.Stand == b.Stand && a.NotReady == b.NotReady && slices.EqualFunc(a.Terminals, b.Terminals, Terminal.same)
}

func terminalsManager(t *testing.T, opts ...ManagerOption) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithCreateRate(NoCreateRate, 0)}, opts...)...)
	t.Cleanup(func() { shutdownManager(t, m) })
	return m
}

func openTerminal(t *testing.T, m *SessionManager) TerminalID {
	t.Helper()
	id := NewTerminalID()
	got, _, err := m.OpenTerminal(t.Context(), id, false)
	if err != nil || got != id {
		t.Fatalf("OpenTerminal(%s) = %s, %v", id, got, err)
	}
	return id
}

func terminalIDs(list Terminals) []TerminalID {
	ids := make([]TerminalID, len(list.Terminals))
	for i := range list.Terminals {
		ids[i] = list.Terminals[i].ID
	}
	return ids
}

func TestTerminalID(t *testing.T) {
	t.Parallel()
	a, b := NewTerminalID(), NewTerminalID()
	if !a.Valid() || !b.Valid() || a == b {
		t.Errorf("made %q and %q, want two different valid ids", a, b)
	}
	for _, id := range []TerminalID{"", "abc", a[1:], a + "a", "ABCDEFGHIJKLMNOP", "abcdefghijklmno1", "abcdefghijklmno/", "../../../../../..", "abcdefghijklmn\u00e9"} {
		if id.Valid() {
			t.Errorf("%q is valid", id)
		}
	}
}

// Two pages do whatever comes to them while the sweep runs. Each step has the next
// number, and at every rest both show exactly the server's list.
func TestTerminals_pagesFollowEveryStep(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	pages := []*terminalsPage{followed(t, m), followed(t, m)}
	seed := rand.Uint64()
	r := rand.New(rand.NewPCG(seed, 1))
	var ids []TerminalID
	pick := func() TerminalID { return ids[r.IntN(len(ids))] }
	for round := range 400 {
		var stand Stand
		var err error
		what := r.IntN(9)
		switch {
		case len(ids) == 0 || what == 0 && len(ids) < 12:
			id := NewTerminalID()
			_, stand, err = m.OpenTerminal(t.Context(), id, false)
			ids = append(ids, id)
		case what == 1, len(ids) >= 12:
			id := pick()
			stand, _, err = m.CloseTerminal(t.Context(), id)
			ids = slices.DeleteFunc(ids, func(o TerminalID) bool { return o == id })
		case what == 2:
			stand, err = m.NameTerminal(pick(), []string{"", "a", "b"}[r.IntN(3)])
		case what == 3:
			stand, err = m.HintTerminal(pick(), []string{"", "c", "d"}[r.IntN(3)])
		case what == 4:
			before := pick()
			if r.IntN(3) == 0 {
				before = ""
			}
			stand, err = m.MoveTerminal(pick(), before)
		case what == 5:
			var list Terminals
			if list, err = m.Terminals(); err == nil {
				row := list.Terminals[r.IntN(len(list.Terminals))]
				stand, err = m.SeenTerminal(row.ID, row.Program, row.StatusSeq)
			}
		case what == 6:
			m.diffStatuses()
			continue
		case what == 7:
			m.mu.Lock()
			sid := m.byTerminalLocked(pick()).id
			m.mu.Unlock()
			m.SetSessionAlias(sid, fmt.Sprintf("name%d", r.IntN(4)))
			continue
		default:
			late := openTerminal(t, m)
			ids = append(ids, late)
			continue
		}
		if err != nil {
			t.Fatalf("seed %d, round %d, call %d: %v", seed, round, what, err)
		}
		list, err := m.Terminals()
		if err != nil {
			t.Fatal(err)
		}
		if stand.Run != list.Run || stand.Rev > list.Rev {
			t.Fatalf("seed %d, round %d: the answer stands at %+v, the list at %+v", seed, round, stand, list.Stand)
		}
	}
	// The sweep may step between the two reads, so the list is read around the pages.
	for i, p := range pages {
		for try := 0; ; try++ {
			before, _ := m.Terminals()
			shown := p.shown()
			after, _ := m.Terminals()
			if before.Stand != after.Stand && try < 100 {
				continue
			}
			if !sameTerminals(shown, after) {
				t.Errorf("seed %d: page %d shows\n%+v\nthe server has\n%+v", seed, i, shown, after)
			}
			break
		}
	}
	got, want := slices.Sorted(slices.Values(terminalIDs(pages[0].shown()))), slices.Sorted(slices.Values(ids))
	if !slices.Equal(got, want) {
		t.Errorf("seed %d: the page shows %v, open are %v", seed, got, want)
	}
}

func TestOpenTerminal_oneIDIsOneTerminal(t *testing.T) {
	t.Parallel()
	for _, ifNone := range []bool{false, true} {
		t.Run(fmt.Sprintf("ifNone %v", ifNone), func(t *testing.T) {
			t.Parallel()
			m := terminalsManager(t)
			shared := NewTerminalID()
			got := make([]TerminalID, 20)
			var wg sync.WaitGroup
			for i := range got {
				wg.Go(func() {
					id := shared
					if ifNone {
						id = NewTerminalID()
					}
					var err error
					if got[i], _, err = m.OpenTerminal(t.Context(), id, ifNone); err != nil {
						t.Errorf("OpenTerminal: %v", err)
					}
				})
			}
			wg.Wait()
			list, err := m.Terminals()
			if err != nil || len(list.Terminals) != 1 {
				t.Fatalf("the list = %+v, %v, want one terminal", list, err)
			}
			for _, id := range got {
				if id != list.Terminals[0].ID {
					t.Errorf("a call got %s, want %s", id, list.Terminals[0].ID)
				}
			}
			if !ifNone && got[0] != shared {
				t.Errorf("the terminal is %s, want the caller's id %s", got[0], shared)
			}
		})
	}
}

// Calls that come while the first one is between its first step and its insert wait
// for it: a repeat and an ifNone get its terminal, a close ends it. Serial: the hook
// is the package's.
func TestOpenTerminal_callsInItsMiddleWait(t *testing.T) {
	m := terminalsManager(t)
	middle, goOn := make(chan struct{}), make(chan struct{})
	var builds atomic.Int32
	prev := createStartedHook
	t.Cleanup(func() { createStartedHook = prev })
	createStartedHook = func() {
		if builds.Add(1) == 1 {
			close(middle)
			<-goOn
		}
	}
	id := NewTerminalID()
	var wg sync.WaitGroup
	open := func(as TerminalID, ifNone bool) {
		if got, _, err := m.OpenTerminal(t.Context(), as, ifNone); err != nil || got != id {
			t.Errorf("OpenTerminal(%s, %v) = %s, %v, want %s", as, ifNone, got, err, id)
		}
	}
	wg.Go(func() { open(id, false) })
	<-middle
	wg.Go(func() { open(id, false) })
	wg.Go(func() { open(NewTerminalID(), true) })
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := m.OpenTerminal(gone, id, false); !errors.Is(err, context.Canceled) {
		t.Errorf("a repeat whose caller has gone = %v, want %v", err, context.Canceled)
	}
	time.Sleep(50 * time.Millisecond) // for the others to come into the middle; later they find the terminal
	close(goOn)
	wg.Wait()
	if n := builds.Load(); n != 1 {
		t.Errorf("%d terminals were built for one id", n)
	}
	if list, err := m.Terminals(); err != nil || !slices.Equal(terminalIDs(list), []TerminalID{id}) {
		t.Errorf("the list holds %v (%v), want %s alone", terminalIDs(list), err, id)
	}
}

func TestOpenTerminal_aLateRepeatBringsNothingBack(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	closed, overtaken := openTerminal(t, m), NewTerminalID()
	if _, saved, err := m.CloseTerminal(t.Context(), closed); err != nil || !saved {
		t.Fatalf("CloseTerminal = saved %v, %v", saved, err)
	}
	if _, _, err := m.CloseTerminal(t.Context(), overtaken); !errors.Is(err, ErrTerminalUnknown) {
		t.Fatalf("closing a terminal nobody opened = %v, want %v", err, ErrTerminalUnknown)
	}
	for _, id := range []TerminalID{closed, overtaken} {
		if _, _, err := m.OpenTerminal(t.Context(), id, false); !errors.Is(err, ErrTerminalUnknown) {
			t.Errorf("a late open under %s = %v, want %v", id, err, ErrTerminalUnknown)
		}
	}
	if _, _, err := m.OpenTerminal(t.Context(), "no-id", false); !errors.Is(err, ErrTerminalID) {
		t.Errorf("an open under a broken id = %v, want %v", err, ErrTerminalID)
	}
}

func TestClosedTerminalsAreForgotten(t *testing.T) {
	t.Parallel()
	var c closedTerminals
	start := time.Now()
	first, second := NewTerminalID(), NewTerminalID()
	c.add(first, start)
	c.add(second, start.Add(time.Minute))
	if !c.has(first, start.Add(closedFor)) || c.has(first, start.Add(closedFor+time.Second)) {
		t.Errorf("an id is remembered for another time than %v", closedFor)
	}
	c.add(NewTerminalID(), start.Add(closedFor+2*time.Second))
	if len(c.at) != 2 || len(c.order) != 2 {
		t.Errorf("%d ids are kept, want 2: the first one is too old", len(c.at))
	}
	for range 2 * maxClosed {
		c.add(NewTerminalID(), start.Add(closedFor))
	}
	if len(c.at) != maxClosed || len(c.order) != maxClosed || c.has(second, start.Add(closedFor)) {
		t.Errorf("%d ids are kept, want the newest %d", len(c.at), maxClosed)
	}
}

func TestMoveTerminal(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	a, b, c, d := openTerminal(t, m), openTerminal(t, m), openTerminal(t, m), openTerminal(t, m)
	gone := openTerminal(t, m)
	if _, _, err := m.CloseTerminal(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	// Two devices move one terminal each: both moves stay.
	for _, move := range [][2]TerminalID{{d, a}, {b, ""}, {c, c}} {
		if _, err := m.MoveTerminal(move[0], move[1]); err != nil {
			t.Fatalf("MoveTerminal(%v): %v", move, err)
		}
	}
	if _, err := m.MoveTerminal(a, gone); !errors.Is(err, ErrTerminalOrder) {
		t.Errorf("a move in front of a closed terminal = %v, want %v", err, ErrTerminalOrder)
	}
	list, err := m.Terminals()
	if want := []TerminalID{d, a, c, b}; err != nil || !slices.Equal(terminalIDs(list), want) {
		t.Errorf("the order is %v (%v), want %v", terminalIDs(list), err, want)
	}
}

func TestSeenTerminal_countsForItsProgramAlone(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	id := openTerminal(t, m)
	m.mu.Lock()
	m.trackers[m.byTerminalLocked(id).id] = &statusTracker{lastStatus: StatusDone, statusSeq: 5, lastProgressValue: progressAbsent}
	m.mu.Unlock()
	list, err := m.Terminals()
	if err != nil {
		t.Fatal(err)
	}
	program := list.Terminals[0].Program
	for _, step := range []struct {
		program   string
		seq, want uint64
	}{{program, 3, 3}, {program, 2, 3}, {"another", 5, 3}, {program, 40, 5}} {
		if _, err := m.SeenTerminal(id, step.program, step.seq); err != nil {
			t.Fatal(err)
		}
		list, _ := m.Terminals()
		if got := list.Terminals[0].SeenSeq; got != step.want {
			t.Errorf("seen %d of %q: the mark is %d, want %d", step.seq, step.program, got, step.want)
		}
	}
}

func TestTerminals_theHostIsNotReady(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	why := &NotReady{Message: "installing", RetryAfter: 7 * time.Second}
	m := terminalsManager(t, WithReady(func() *NotReady {
		mu.Lock()
		defer mu.Unlock()
		return why
	}))
	p := followed(t, m)
	m.diffStatuses()
	if got := p.shown(); got.NotReady != "installing" || got.Run == "" {
		t.Errorf("the list = %+v, want it whole and not ready", got)
	}
	_, _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
	if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalNotReady) || refusal.Message != "installing" || refusal.After != 7*time.Second {
		t.Errorf("an open = %v, want a RetryError with the host's words", err)
	}
	mu.Lock()
	why = nil
	mu.Unlock()
	m.diffStatuses()
	if got := p.shown(); got.NotReady != "" {
		t.Errorf("the list still says %q", got.NotReady)
	}
	openTerminal(t, m)
}

func TestOpenTerminal_tooFastAndTooMany(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t, WithCreateRate(1, time.Hour))
	openTerminal(t, m)
	_, _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
	if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalRate) || refusal.After != time.Hour {
		t.Errorf("a second open within the hour = %v, want a RetryError after an hour", err)
	}
	m = terminalsManager(t, WithMaxSessions(1))
	openTerminal(t, m)
	if _, _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false); !errors.Is(err, ErrSessionLimit) {
		t.Errorf("an open past the limit = %v, want %v", err, ErrSessionLimit)
	}
}

// storedTerminals is a file with an id kept, one missing, one twice and one broken.
func storedTerminals(t *testing.T, kept TerminalID) SessionSet {
	t.Helper()
	set, err := ParseSessionSet(fmt.Appendf(nil, `{"version":1,"layout":{"left":0,"right":null,"selected":"left","handle":0.5,"open":false},"sessions":[
		{"id":%q,"alias":"a"},{"alias":"b"},{"id":%q,"alias":"c"},{"id":"../../etc","alias":"d"},{"id":7,"alias":"e"}]}`, kept, kept))
	if err != nil {
		t.Fatalf("ParseSessionSet: %v", err)
	}
	return set
}

func TestRestoreSessionSet_terminalsKeepTheirIDs(t *testing.T) {
	t.Parallel()
	kept := NewTerminalID()
	set := storedTerminals(t, kept)
	again := storedTerminals(t, kept)
	want := make([]TerminalID, len(set.Sessions))
	for i, e := range set.Sessions {
		want[i] = e.ID
		if !e.ID.Valid() || again.Sessions[i].ID != e.ID {
			t.Errorf("entry %d has the id %q and %q, want one valid id at every reading", i, e.ID, again.Sessions[i].ID)
		}
	}
	if want[0] != kept || len(slices.Compact(slices.Sorted(slices.Values(want)))) != len(want) {
		t.Errorf("the ids are %v, want different ones and %s first", want, kept)
	}
	m := terminalsManager(t, WithPendingRestore(&set), WithSessionSetSave(func(context.Context, SessionSet) error { return nil }, nil))
	p := followed(t, m)

	for what, call := range map[string]func() error{
		"the list": func() error { _, err := m.Terminals(); return err },
		"an open":  func() error { _, _, err := m.OpenTerminal(t.Context(), NewTerminalID(), true); return err },
		"a close":  func() error { _, _, err := m.CloseTerminal(t.Context(), kept); return err },
		"a name":   func() error { _, err := m.NameTerminal(kept, "x"); return err },
	} {
		if err := call(); !errors.Is(err, ErrTerminalsRestoring) {
			t.Errorf("%s before the restore = %v, want %v", what, err, ErrTerminalsRestoring)
		}
	}
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{}, true
	}); err != nil {
		t.Fatalf("RestoreSessionSet: %v", err)
	}

	if ids := terminalIDs(p.shown()); !slices.Equal(ids, want) {
		t.Errorf("the restored ids are %v, want the file's %v", ids, want)
	}
	if got := m.CaptureSessionSet(nil).Sessions; len(got) != len(want) || got[0].ID != kept || got[4].ID != want[4] {
		t.Errorf("the next file holds %+v, want the same ids", got)
	}
	if first := p.events[0]; first.Waiting == nil || len(p.events) < 2 || p.events[1].List == nil {
		t.Errorf("a page got %+v, want that it waits and then the whole list", p.events)
	}
	if _, err := m.NameTerminal(kept, "x"); err != nil {
		t.Errorf("a name after the restore: %v", err)
	}
}

// A row is small, and only what a reader of the tabs may see stands in it.
func TestTerminal_row(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	id := openTerminal(t, m)
	if _, err := m.HintTerminal(id, strings.Repeat("\u00e9", 600)); err != nil {
		t.Fatal(err)
	}
	list, err := m.Terminals()
	if err != nil {
		t.Fatal(err)
	}
	row := list.Terminals[0]
	if n := len([]rune(row.Title)); n != maxRowRunes || row.Hint != row.Title {
		t.Errorf("the title has %d characters, want %d", n, maxRowRunes)
	}
	m.mu.Lock()
	secret := string(m.byTerminalLocked(id).id)
	m.mu.Unlock()
	raw, err := json.Marshal(list)
	if err != nil || strings.Contains(string(raw), secret) {
		t.Errorf("the list %s (%v) holds the id that attaches", raw, err)
	}
}
