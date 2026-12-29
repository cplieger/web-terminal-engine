package terminal

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// terminalsPage is a page as the list's rule makes it: a whole list replaces all it
// has, then only the next number counts.
type terminalsPage struct {
	t       *testing.T
	feed    *TerminalsFeed
	list    Terminals
	events  []TerminalsEvent
	waiting bool
}

func follow(t *testing.T, m *SessionManager) *terminalsPage {
	t.Helper()
	p := &terminalsPage{t: t, feed: m.FollowTerminals()}
	t.Cleanup(p.feed.Stop)
	return p
}

// read takes what is there and returns what ended it: a canceled context, or the
// feed's end.
func (p *terminalsPage) read() error {
	over, cancel := context.WithCancel(context.Background())
	cancel()
	return p.readUntil(over)
}

// readUntil takes steps until ctx is over, those that are there then included.
func (p *terminalsPage) readUntil(ctx context.Context) error {
	for {
		ev, err := p.feed.Next(ctx)
		if err != nil {
			return err
		}
		p.take(ev)
	}
}

func (p *terminalsPage) take(ev TerminalsEvent) {
	p.events = append(p.events, ev)
	switch {
	case ev.Waiting:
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

// showsTheServers reports a page that has read all and shows another list than the
// server has. The sweep is stopped, so nothing moves in between.
func (p *terminalsPage) showsTheServers(m *SessionManager) {
	p.t.Helper()
	want, err := m.Terminals()
	if err != nil {
		p.t.Fatalf("Terminals: %v", err)
	}
	if got := p.list; got.Stand != want.Stand || got.NotReady != want.NotReady || !slices.Equal(got.Terminals, want.Terminals) {
		p.t.Errorf("the page shows\n%+v\nthe server has\n%+v", got, want)
	}
}

func terminalsManager(t *testing.T, opts ...ManagerOption) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithManagerLogger(nil), WithCreateRate(NoCreateRate, 0)}, opts...)...)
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

func terminalHandler(t *testing.T, m *SessionManager, id TerminalID) *Handler {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.byTerminalLocked(id)
	if s == nil {
		t.Fatalf("no terminal %s", id)
	}
	return s.handler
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

// Three pages do whatever comes to them while the sweep runs: one waits for each
// step, one reads now and then, one reads at the start and at the end. Each step has
// the next number, and at rest all show exactly the server's list.
func TestTerminalsFeed_pagesFollowEveryStep(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	waits, sometimes, late := follow(t, m), follow(t, m), follow(t, m)
	over, end := context.WithCancel(context.Background())
	defer end()
	waited := make(chan error, 1)
	go func() { waited <- waits.readUntil(over) }()
	_ = late.read()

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
			_ = sometimes.read()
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
	m.stopSweep()
	m.diffStatuses() // waits for a sweep that was under way
	end()
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Errorf("the feed ended with %v", err)
	}
	for name, p := range map[string]*terminalsPage{"waits": waits, "sometimes": sometimes, "late": late} {
		if err := p.read(); !errors.Is(err, context.Canceled) {
			t.Errorf("seed %d: the page that %s: %v", seed, name, err)
		}
		p.showsTheServers(m)
	}
	got, want := slices.Sorted(slices.Values(terminalIDs(waits.list))), slices.Sorted(slices.Values(ids))
	if !slices.Equal(got, want) {
		t.Errorf("seed %d: the page shows %v, open are %v", seed, got, want)
	}
}

func TestTerminalsFeed_aReaderFarBehindGetsTheWholeList(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	m.stopSweep()
	id := openTerminal(t, m)
	p := follow(t, m)
	_ = p.read()
	rename := func(times int) {
		p.events = nil
		for i := range times {
			if _, err := m.NameTerminal(id, fmt.Sprint(times, " ", i)); err != nil {
				t.Fatal(err)
			}
		}
		_ = p.read()
		p.showsTheServers(m)
	}
	rename(feedEvents)
	if len(p.events) != feedEvents || p.events[0].Change == nil {
		t.Errorf("%d steps came, want each of the %d", len(p.events), feedEvents)
	}
	rename(feedEvents + 1)
	if len(p.events) != 1 || p.events[0].List == nil {
		t.Errorf("%d steps came, want one with the whole list", len(p.events))
	}
	rename(1)
	if len(p.events) != 1 || p.events[0].Change == nil {
		t.Errorf("after the whole list came %+v, want one change", p.events)
	}
	p.feed.Stop()
	p.events = nil
	if _, err := m.NameTerminal(id, "unseen"); err != nil {
		t.Fatal(err)
	}
	if err := p.read(); len(p.events) != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("after Stop came %+v, %v", p.events, err)
	}
}

func TestTerminalsFeed_eachReaderOwnsWhatItGets(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	m.stopSweep()
	spoiler, p := follow(t, m), follow(t, m)
	_ = spoiler.read()
	a, b, c := openTerminal(t, m), openTerminal(t, m), openTerminal(t, m)
	if _, err := m.MoveTerminal(c, a); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.CloseTerminal(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	_ = p.feed // reads only now, after the other reader has written into all it got
	_ = spoiler.read()
	for _, ev := range spoiler.events {
		if ev.List != nil {
			clear(ev.List.Terminals)
		}
		if ev.Change != nil {
			clear(ev.Change.Changed)
			clear(ev.Change.Gone)
			clear(ev.Change.Order)
		}
	}
	_ = p.read()
	p.showsTheServers(m)
	if want := []TerminalID{c, a}; !slices.Equal(terminalIDs(p.list), want) {
		t.Errorf("the page shows %v, want %v", terminalIDs(p.list), want)
	}
}

// A message comes after the step with the state it belongs to, and once.
func TestTerminalsFeed_messagesFollowTheirStep(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	m.stopSweep()
	id := openTerminal(t, m)
	m.diffStatuses()
	p := follow(t, m)
	_ = p.read()
	if row := p.list.Terminals[0]; row.Progress != -1 {
		t.Errorf("a program that reported no percentage has %d, want -1", row.Progress)
	}
	p.events = nil
	terminalHandler(t, m, id).handlePTYData([]byte("\x1b]9;4;1;40\x07\x1b]9;Task finished\x07\x1b[7;8;1;3,~"))
	m.diffStatuses()
	m.diffStatuses()
	_ = p.read()
	if len(p.events) != 3 || p.events[0].Change == nil || p.events[1].Notice == nil || p.events[2].Sound == nil {
		t.Fatalf("came %+v, want a change, a message and a sound", p.events)
	}
	if row := p.list.Terminals[0]; row.Progress != 40 {
		t.Errorf("the percentage is %d, want 40", row.Progress)
	}
	if got, want := *p.events[1].Notice, (TerminalNotice{ID: id, Text: "Task finished"}); got != want {
		t.Errorf("the message is %+v, want %+v", got, want)
	}
	if got, want := *p.events[2].Sound, []vt.SoundNote{{Volume: 7, Duration: 8, Note: 1}, {Volume: 7, Duration: 8, Note: 3}}; got.ID != id || !slices.Equal(got.Notes, want) {
		t.Errorf("the sound is %+v, want %+v of %s", got, want, id)
	}
}

// The terminals of a server that stops are not gone: a page that took them away would
// show an empty list until it is back. Serial: the hold is the package's.
func TestTerminalsFeed_aShutdownIsNoTerminalsEnd(t *testing.T) {
	m := terminalsManager(t)
	m.stopSweep()
	openTerminal(t, m)
	openTerminal(t, m)
	m.diffStatuses()
	p, waiting := follow(t, m), follow(t, m)
	_, _ = p.read(), waiting.read()
	p.events, waiting.events = nil, nil
	ended := make(chan error, 1)
	go func() { ended <- waiting.readUntil(context.Background()) }()

	var once sync.Once
	var stopped func()
	hold := func() { once.Do(func() { stopped = shutdownAcross(t, m) }) }
	testDiffPhaseHold.Store(&hold)
	t.Cleanup(func() { testDiffPhaseHold.Store(nil) })
	m.diffStatuses() // is under way when the Shutdown comes
	stopped()

	select {
	case err := <-ended:
		if !errors.Is(err, ErrManagerClosed) || len(waiting.events) != 0 {
			t.Errorf("a page that waited got %+v, %v, want only %v", waiting.events, err, ErrManagerClosed)
		}
	case <-time.After(waitPatience):
		t.Error("a page that waited still waits")
	}
	if err := p.read(); !errors.Is(err, ErrManagerClosed) || len(p.events) != 0 {
		t.Errorf("a page got %+v, %v, want only %v", p.events, err, ErrManagerClosed)
	}
	if _, err := m.Terminals(); !errors.Is(err, ErrManagerClosed) {
		t.Errorf("Terminals = %v, want %v", err, ErrManagerClosed)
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
// for it, and then get its terminal. Serial: the hook is the package's.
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
	id, another := NewTerminalID(), NewTerminalID()
	calls := map[string]func(context.Context) (TerminalID, error){
		"a repeat": func(ctx context.Context) (TerminalID, error) {
			got, _, err := m.OpenTerminal(ctx, id, false)
			return got, err
		},
		"an if-none": func(ctx context.Context) (TerminalID, error) {
			got, _, err := m.OpenTerminal(ctx, another, true)
			return got, err
		},
		"both of them": func(ctx context.Context) (TerminalID, error) {
			got, _, err := m.OpenTerminal(ctx, id, true)
			return got, err
		},
	}
	var wg sync.WaitGroup
	gets := func(what string, call func(context.Context) (TerminalID, error)) {
		if got, err := call(t.Context()); err != nil || got != id {
			t.Errorf("%s = %s, %v, want %s", what, got, err, id)
		}
	}
	wg.Go(func() { gets("the first", calls["a repeat"]) })
	<-middle
	for what, call := range calls {
		wg.Go(func() { gets(what, call) })
		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if got, err := call(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s in the middle = %s, %v, want that it waits", what, got, err)
		}
		cancel()
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := m.CloseTerminal(short, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a close in the middle = %v, want that it waits", err)
	}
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
	openTerminal(t, m) // lives on: an if-none call must not take it for the closed one
	if _, saved, err := m.CloseTerminal(t.Context(), closed); err != nil || !saved {
		t.Fatalf("CloseTerminal = saved %v, %v", saved, err)
	}
	if _, _, err := m.CloseTerminal(t.Context(), overtaken); !errors.Is(err, ErrTerminalUnknown) {
		t.Fatalf("closing a terminal nobody opened = %v, want %v", err, ErrTerminalUnknown)
	}
	for _, id := range []TerminalID{closed, overtaken} {
		for _, ifNone := range []bool{false, true} {
			if got, _, err := m.OpenTerminal(t.Context(), id, ifNone); !errors.Is(err, ErrTerminalUnknown) {
				t.Errorf("a late open under %s (ifNone %v) = %s, %v, want %v", id, ifNone, got, err, ErrTerminalUnknown)
			}
		}
	}
	if _, _, err := m.OpenTerminal(t.Context(), "no-id", false); !errors.Is(err, ErrTerminalID) {
		t.Errorf("an open under a broken id = %v, want %v", err, ErrTerminalID)
	}
}

// The list learns of an end with the next sweep; an if-none call must not get a
// terminal that has ended by then.
func TestOpenTerminal_ifNoneLooksAtTheProgram(t *testing.T) {
	t.Parallel()
	m := NewSessionManager(func(SessionID) *Handler { return NewHandler([]string{"true"}, WithLogger(nil)) }, WithManagerLogger(nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	m.stopSweep()
	h := terminalHandler(t, m, openTerminal(t, m))
	if err := h.StartEager(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(waitPatience); !h.Exited(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the program does not end")
		}
	}
	id := NewTerminalID()
	if got, _, err := m.OpenTerminal(t.Context(), id, true); err != nil || got != id {
		t.Errorf("OpenTerminal = %s, %v, want a new one, %s", got, err, id)
	}
}

func TestClosedTerminalsAreForgotten(t *testing.T) {
	t.Parallel()
	var c closedTerminals
	has := func(id TerminalID, at time.Time) bool { _, ok := c.get(id, at); return ok }
	start := time.Now()
	first, second := NewTerminalID(), NewTerminalID()
	c.add(first, 3, start)
	c.add(second, 0, start.Add(time.Minute))
	c.add(first, 0, start.Add(2*time.Minute)) // a repeat of the close
	if gen, _ := c.get(first, start); gen != 3 {
		t.Errorf("a repeat made the save %d, want 3", gen)
	}
	if !has(first, start.Add(closedFor)) || has(first, start.Add(closedFor+time.Second)) {
		t.Errorf("an id is remembered for another time than %v from its close", closedFor)
	}
	c.add(NewTerminalID(), 0, start.Add(closedFor+2*time.Second))
	if len(c.at) != 2 || len(c.order) != 2 {
		t.Errorf("%d ids are kept, want 2: the first one is too old", len(c.at))
	}
	for range 2 * maxClosed {
		c.add(NewTerminalID(), 0, start.Add(closedFor))
	}
	if len(c.at) != maxClosed || len(c.order) != maxClosed || has(second, start.Add(closedFor)) {
		t.Errorf("%d ids are kept, want the newest %d", len(c.at), maxClosed)
	}
}

// A page closes a terminal while the disk is full: it learns that a restart could
// bring it back, also when it asks again, and that it is gone once it is. Serial: the
// waits are the package's.
func TestCloseTerminal_saysWhetherItIsSaved(t *testing.T) {
	old := saveAckBound
	saveAckBound = 100 * time.Millisecond
	t.Cleanup(func() { saveAckBound = old })
	setSaveRetry(t, 20*time.Millisecond)
	l := newSaveLog()
	m := terminalsManager(t, WithSessionSetSave(l.save, nil))
	id := openTerminal(t, m)
	l.awaitSaved(t, "holding the terminal", func(s SessionSet) bool { return len(s.Sessions) == 1 })
	l.fail.Store(true)
	for _, call := range []string{"the close", "its repeat"} {
		if _, saved, err := m.CloseTerminal(t.Context(), id); err != nil || saved {
			t.Errorf("%s with a full disk = saved %v, %v, want not saved", call, saved, err)
		}
	}
	l.fail.Store(false)
	saveAckBound = waitPatience
	if _, saved, err := m.CloseTerminal(t.Context(), id); !errors.Is(err, ErrTerminalUnknown) || !saved {
		t.Errorf("the repeat after it = saved %v, %v, want saved and %v", saved, err, ErrTerminalUnknown)
	}
	if set, _ := l.last(); len(set.Sessions) != 0 {
		t.Errorf("the saved set still holds %+v", set.Sessions)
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
	m.stopSweep()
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
	var why atomic.Pointer[NotReady]
	var broken atomic.Bool
	m := terminalsManager(t, WithReady(func() *NotReady {
		if broken.Load() {
			panic("the host's own fault")
		}
		return why.Load()
	}))
	m.stopSweep()
	p := follow(t, m)
	refused := func(message string, after time.Duration) {
		t.Helper()
		m.diffStatuses()
		_ = p.read()
		if p.waiting || p.list.NotReady != message {
			t.Errorf("the page shows %+v (waiting %v), want it whole and %q", p.list, p.waiting, message)
		}
		_, _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
		if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalNotReady) || refusal.Message != message || refusal.After != after {
			t.Errorf("an open = %v, want a RetryError with %q after %v", err, message, after)
		}
	}
	why.Store(&NotReady{Message: "installing", RetryAfter: 7 * time.Second})
	refused("installing", 7*time.Second)
	broken.Store(true)
	refused(notReadyMessage, notReadyRetry)
	broken.Store(false)
	why.Store(nil)
	m.diffStatuses()
	_ = p.read()
	if p.list.NotReady != "" {
		t.Errorf("the page still says %q", p.list.NotReady)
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

// storedTerminals reads a file with these entries, each a JSON object.
func storedTerminals(t *testing.T, entries ...string) SessionSet {
	t.Helper()
	set, err := ParseSessionSet(fmt.Appendf(nil, `{"version":1,"layout":{"left":0,"right":null,"selected":"left","handle":0.5,"open":false},"sessions":[%s]}`,
		strings.Join(entries, ",")))
	if err != nil {
		t.Fatalf("ParseSessionSet: %v", err)
	}
	return set
}

func storedIDs(set SessionSet) []TerminalID {
	ids := make([]TerminalID, len(set.Sessions))
	for i := range set.Sessions {
		ids[i] = set.Sessions[i].ID
	}
	return ids
}

func TestParseSessionSet_everyEntryHasItsOwnID(t *testing.T) {
	t.Parallel()
	kept := NewTerminalID()
	entry := func(id, alias string) string { return fmt.Sprintf(`{"id":%q,"alias":%q}`, id, alias) }
	computed := storedIDs(storedTerminals(t, `{"alias":"a"}`))[0]
	for name, tc := range map[string]struct {
		entries []string
		want    map[int]TerminalID
	}{
		"missing, broken and twice":  {[]string{entry(string(kept), "a"), `{"alias":"b"}`, entry(string(kept), "c"), entry("../../etc", "d"), `{"id":7,"alias":"e"}`}, map[int]TerminalID{0: kept}},
		"one that would be computed": {[]string{`{"alias":"a"}`, entry(string(computed), "b")}, map[int]TerminalID{1: computed}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ids := storedIDs(storedTerminals(t, tc.entries...))
			if again := storedIDs(storedTerminals(t, tc.entries...)); !slices.Equal(ids, again) {
				t.Errorf("the file gives %v and then %v", ids, again)
			}
			seen := map[TerminalID]bool{}
			for i, id := range ids {
				if !id.Valid() || seen[id] {
					t.Errorf("entry %d has the id %q, want a valid one of its own", i, id)
				}
				seen[id] = true
				if want, ok := tc.want[i]; ok && id != want {
					t.Errorf("entry %d has the id %s, want its own %s", i, id, want)
				}
			}
		})
	}
}

func TestRestoreSessionSet_terminalsKeepTheirIDs(t *testing.T) {
	t.Parallel()
	kept := NewTerminalID()
	set := storedTerminals(t, fmt.Sprintf(`{"id":%q,"alias":"a"}`, kept), `{"alias":"b"}`)
	want := storedIDs(set)
	m := terminalsManager(t, WithPendingRestore(&set), WithSessionSetSave(func(context.Context, SessionSet) error { return nil }, nil))
	p := follow(t, m)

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
	_ = p.read()
	if len(p.events) != 1 || !p.events[0].Waiting {
		t.Errorf("before the restore a page got %+v, want that it waits", p.events)
	}
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{}, true
	}); err != nil {
		t.Fatalf("RestoreSessionSet: %v", err)
	}
	_ = p.read()
	if len(p.events) < 2 || p.events[1].List == nil || !slices.Equal(terminalIDs(*p.events[1].List), want) {
		t.Errorf("after the restore a page got %+v, want the whole list with %v", p.events, want)
	}
	if got := storedIDs(m.CaptureSessionSet(nil)); !slices.Equal(got, want) {
		t.Errorf("the next file holds %v, want the same ids %v", got, want)
	}
	if _, err := m.NameTerminal(kept, "x"); err != nil {
		t.Errorf("a name after the restore: %v", err)
	}
}

// A set a consumer made itself has no ids, or bad ones.
func TestRestoreSessionSet_aSetWithoutIDs(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	set := SessionSet{Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "a"}, {Alias: "b", ID: "../b"}}}
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{}, true
	}); err != nil {
		t.Fatal(err)
	}
	list, err := m.Terminals()
	if err != nil || len(list.Terminals) != 2 {
		t.Fatalf("Terminals = %+v, %v, want two", list, err)
	}
	if a, b := list.Terminals[0].ID, list.Terminals[1].ID; !a.Valid() || !b.Valid() || a == b {
		t.Errorf("the ids are %q and %q, want two valid ones", a, b)
	}
}

// A terminal the restore could not bring back stays saved for the next start. Its id
// opens no other one meanwhile, and closing it takes it out of the saved set.
func TestRestoreSessionSet_theOnesLeftForTheNextStart(t *testing.T) {
	t.Parallel()
	set := storedTerminals(t, `{"alias":"a"}`, `{"alias":"later"}`, `{"alias":"fails"}`)
	ids := storedIDs(set)
	l := newSaveLog()
	m := terminalsManager(t, WithPendingRestore(&set), WithSessionSetSave(l.save, nil))
	res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, i int, _ SessionSetEntry) (CreateSpec, bool) {
		return []CreateSpec{{}, {Defer: true}, {Build: func(SessionID) *Handler { return NewHandler([]string{"/no/such/program"}, WithLogger(nil)) }}}[i], true
	})
	if err != nil || res.Deferred != 1 || res.Failed != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v, want one deferred and one failed", res, err)
	}
	l.awaitSaved(t, "holding all three", func(s SessionSet) bool { return slices.Equal(storedIDs(s), ids) })
	left := ids
	for _, id := range ids[1:] {
		if _, _, err := m.OpenTerminal(t.Context(), id, false); !errors.Is(err, ErrTerminalUnknown) {
			t.Errorf("an open under a saved id = %v, want %v", err, ErrTerminalUnknown)
		}
		if _, saved, err := m.CloseTerminal(t.Context(), id); !errors.Is(err, ErrTerminalUnknown) || !saved {
			t.Errorf("closing it = saved %v, %v, want saved and %v", saved, err, ErrTerminalUnknown)
		}
		left = slices.DeleteFunc(slices.Clone(left), func(o TerminalID) bool { return o == id })
		if set, _ := l.last(); !slices.Equal(storedIDs(set), left) {
			t.Errorf("the saved set holds %v, want %v", storedIDs(set), left)
		}
	}
}

// While a saved terminal waits for the next start, the saved set keeps its place and
// still takes the order a person gives the others.
func TestMoveTerminal_isSavedBesideAWaitingOne(t *testing.T) {
	t.Parallel()
	set := storedTerminals(t, `{"alias":"a"}`, `{"alias":"b"}`, `{"alias":"later"}`)
	ids := storedIDs(set)
	l := newSaveLog()
	m := terminalsManager(t, WithPendingRestore(&set), WithSessionSetSave(l.save, nil))
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, i int, _ SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Defer: i == 2}, true
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MoveTerminal(ids[1], ids[0]); err != nil {
		t.Fatal(err)
	}
	m.saver.awaitSaved(t.Context(), m.saver.gen.Load())
	set, _ = l.last()
	if got, want := storedIDs(set), []TerminalID{ids[1], ids[0], ids[2]}; !slices.Equal(got, want) {
		t.Errorf("the saved set holds %v, want %v", got, want)
	}
}

// Only what a reader of the tabs may see stands in a row, its texts are bounded, and
// an end is shown with its reason, from the sweep that saw it.
func TestTerminal_row(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	m.stopSweep()
	id := openTerminal(t, m)
	m.diffStatuses()
	row := func() Terminal {
		t.Helper()
		list, err := m.Terminals()
		if err != nil || len(list.Terminals) != 1 {
			t.Fatalf("Terminals = %+v, %v", list, err)
		}
		return list.Terminals[0]
	}
	if _, err := m.HintTerminal(id, strings.Repeat("\u00e9", 600)); err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(row().Title)); n != maxRowRunes {
		t.Errorf("the title has %d characters, want %d", n, maxRowRunes)
	}
	m.mu.Lock()
	secret := string(m.byTerminalLocked(id).id)
	m.mu.Unlock()
	if shown := fmt.Sprintf("%+v", row()); strings.Contains(shown, secret) {
		t.Errorf("the row %s holds the id that attaches", shown)
	}

	terminalHandler(t, m, id).endReason.Store(new(EndReasonStartFailed))
	if _, err := m.NameTerminal(id, "x"); err != nil {
		t.Fatal(err)
	}
	if r := row(); r.Status != StatusIdle || r.EndReason != "" {
		t.Errorf("before the sweep the row says %q for %q, want neither", r.Status, r.EndReason)
	}
	m.diffStatuses()
	if r := row(); r.Status != StatusEnded || r.EndReason != EndReasonStartFailed {
		t.Errorf("after it the row says %q for %q, want %q for %q", r.Status, r.EndReason, StatusEnded, EndReasonStartFailed)
	}
}
