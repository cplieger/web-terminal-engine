package terminal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// terminalsPage reads the list again each time it is told of a change, as a page does.
type terminalsPage struct {
	stop  func()
	list  Terminals
	err   error
	reads int
}

// follow starts a page that takes slow for each read. Its fields may be read after stop.
func follow(m *SessionManager, slow time.Duration) *terminalsPage {
	p := &terminalsPage{}
	p.list, p.err = m.Terminals()
	p.stop = m.OnTerminals(func(list, _ bool) {
		if list {
			p.reads++
			p.list, p.err = m.Terminals()
			time.Sleep(slow)
		}
	})
	return p
}

// showsTheServers reports a page that shows another list than the server has. The sweep
// is stopped, so nothing moves in between.
func (p *terminalsPage) showsTheServers(t *testing.T, m *SessionManager) {
	t.Helper()
	p.stop()
	want, err := m.Terminals()
	if err != nil {
		t.Fatalf("Terminals: %v", err)
	}
	if p.err != nil || p.list.NotReady != want.NotReady || !slices.Equal(p.list.Terminals, want.Terminals) {
		t.Errorf("the page shows (%v)\n%+v\nthe server has\n%+v", p.err, p.list, want)
	}
}

func terminalsNow(t *testing.T, m *SessionManager) []Terminal {
	t.Helper()
	list, err := m.Terminals()
	if err != nil {
		t.Fatalf("Terminals: %v", err)
	}
	return list.Terminals
}

func terminalsManager(t *testing.T, opts ...ManagerOption) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, append([]ManagerOption{WithManagerLogger(nil), WithCreateRate(NoCreateRate, 0)}, opts...)...)
	t.Cleanup(func() { shutdownManager(t, m) })
	return m
}

// quiet ends the background sweep and waits for one under way.
func quiet(m *SessionManager) {
	m.stopSweep()
	<-m.loopsDone
}

func openTerminal(t *testing.T, m *SessionManager) TerminalID {
	t.Helper()
	id := NewTerminalID()
	got, err := m.OpenTerminal(t.Context(), id, false)
	if err != nil || got.ID != id {
		t.Fatalf("OpenTerminal(%s) = %s, %v", id, got.ID, err)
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

// Whatever happens while the sweep runs, a page that reads when it is told ends up with
// the server's list, a slow one too, and whoever was answered reads the change at once.
func TestTerminals_everyChangeIsReadAndTold(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quick, slow := follow(m, 0), follow(m, 3*time.Millisecond)
	seed := rand.Uint64()
	r := rand.New(rand.NewPCG(seed, 1))
	var ids []TerminalID
	pick := func() TerminalID { return ids[r.IntN(len(ids))] }
	row := func(id TerminalID) *Terminal {
		list := terminalsNow(t, m)
		if i := slices.IndexFunc(list, func(o Terminal) bool { return o.ID == id }); i >= 0 {
			return &list[i]
		}
		return nil
	}
	for round := range 400 {
		what := r.IntN(8)
		ok := true
		var err error
		switch {
		case len(ids) == 0 || what == 0 && len(ids) < 12:
			id := NewTerminalID()
			_, err = m.OpenTerminal(t.Context(), id, false)
			ids = append(ids, id)
			ok = row(id) != nil
		case what == 1, len(ids) >= 12:
			id := pick()
			_, err = m.CloseTerminal(t.Context(), id)
			ids = slices.DeleteFunc(ids, func(o TerminalID) bool { return o == id })
			ok = row(id) == nil
		case what == 2:
			id, name := pick(), []string{"", "a", "b"}[r.IntN(3)]
			err = m.NameTerminal(id, name)
			ok = row(id).Name == name
		case what == 3:
			id, hint := pick(), []string{"c", "d"}[r.IntN(2)]
			err = m.HintTerminal(id, hint)
			got := row(id)
			ok = got.Title == hint || got.Name != ""
		case what == 4:
			id := pick()
			err = m.MoveTerminal(id, "")
			list := terminalsNow(t, m)
			ok = list[len(list)-1].ID == id
		case what == 5:
			first := terminalsNow(t, m)[0]
			err = m.SeenTerminal(first.ID, first.Program, first.StatusSeq)
			ok = row(first.ID).SeenSeq >= first.StatusSeq
		case what == 6:
			m.diffStatuses()
		default:
			id, alias := pick(), fmt.Sprintf("name%d", r.IntN(4))
			m.mu.Lock()
			sid := m.byTerminalLocked(id).id
			m.mu.Unlock()
			ok = !m.SetSessionAlias(sid, alias) || row(id).Alias == alias
		}
		if err != nil || !ok {
			t.Fatalf("seed %d, round %d, call %d: %v, and the list has the change: %v", seed, round, what, err, ok)
		}
	}
	quiet(m)
	m.diffStatuses()
	quick.showsTheServers(t, m)
	slow.showsTheServers(t, m)
	got, want := slices.Sorted(slices.Values(terminalIDs(quick.list))), slices.Sorted(slices.Values(ids))
	if !slices.Equal(got, want) {
		t.Errorf("seed %d: the page shows %v, open are %v", seed, got, want)
	}
}

func TestTerminals_theReaderOwnsWhatItGets(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quiet(m)
	id := openTerminal(t, m)
	terminalHandler(t, m, id).handlePTYData([]byte("\x1b[7;8;1;3,~"))
	m.diffStatuses()
	for range 2 {
		list, err := m.Terminals()
		if err != nil || len(list.Terminals) != 1 || list.Terminals[0].ID != id {
			t.Fatalf("Terminals = %+v, %v, want %s", list, err, id)
		}
		said, err := m.TerminalMessages()
		if err != nil || len(said.Messages) != 1 || said.Messages[0].ID != id || said.Messages[0].Notes[0].Volume != 7 {
			t.Fatalf("TerminalMessages = %+v, %v, want the sound of %s", said, err, id)
		}
		clear(list.Terminals)
		clear(said.Messages[0].Notes)
		clear(said.Messages)
	}
}

func TestOnTerminals_whatComesMeanwhileGivesOneMoreCall(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quiet(m)
	id := openTerminal(t, m)
	m.diffStatuses()
	in, goOn := make(chan struct{}), make(chan struct{})
	calls := 0
	stop := m.OnTerminals(func(list, messages bool) {
		calls++
		if first := calls == 1; list == first || messages != first {
			t.Errorf("call %d tells of list %v, messages %v, want a message first and then the list", calls, list, messages)
		}
		if calls == 1 {
			close(in)
			<-goOn
			panic("the host's own fault")
		}
	})
	rename := func(name string) {
		if err := m.NameTerminal(id, name); err != nil {
			t.Fatal(err)
		}
	}
	terminalHandler(t, m, id).handlePTYData([]byte("\x1b[7;8;1,~"))
	m.diffStatuses()
	<-in
	for i := range 10 {
		rename(fmt.Sprint(i))
	}
	rename("9") // no change
	close(goOn)
	stop()
	if calls != 2 {
		t.Errorf("%d calls for a message and ten changes during the first call, want 2", calls)
	}
	rename("unseen")
	stop()
	if calls != 2 {
		t.Errorf("%d calls, want none after stop", calls)
	}
}

// What a program says once stands in a list too: numbered, so that a page knows what it
// has shown, and told after the state it belongs to can be read.
func TestTerminalMessages(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quiet(m)
	id := openTerminal(t, m)
	m.diffStatuses()
	if row := terminalsNow(t, m)[0]; row.Progress != -1 {
		t.Errorf("a program that reported no percentage has %d, want -1", row.Progress)
	}
	var told []int
	stop := m.OnTerminals(func(_, messages bool) {
		if messages {
			told = append(told, terminalsNow(t, m)[0].Progress)
		}
	})
	before, err := m.TerminalMessages()
	if err != nil || len(before.Messages) != 0 || before.Last != 0 || before.Run == "" {
		t.Errorf("at the start TerminalMessages = %+v, %v, want none", before, err)
	}
	terminalHandler(t, m, id).handlePTYData([]byte("\x1b]9;4;1;40\x07\x1b]9;Task finished\x07\x1b[7;8;1;3,~"))
	m.diffStatuses()
	m.diffStatuses()
	stop()
	if !slices.Equal(told, []int{40}) {
		t.Errorf("told of messages while the percentage was %v, want once and at 40", told)
	}
	said, err := m.TerminalMessages()
	if err != nil || said.Run != before.Run || said.Last != 2 || len(said.Messages) != 2 {
		t.Fatalf("TerminalMessages = %+v, %v, want two of the run %s", said, err, before.Run)
	}
	text, sound := said.Messages[0], said.Messages[1]
	if seq := terminalsNow(t, m)[0].StatusSeq; seq == 0 || text.StatusSeq != seq || sound.StatusSeq != seq {
		t.Errorf("the messages belong to states %d and %d, want the terminal's %d", text.StatusSeq, sound.StatusSeq, seq)
	}
	if text.Number != 1 || text.ID != id || text.Text != "Task finished" || text.Notes != nil {
		t.Errorf("the message is %+v", text)
	}
	if want := []vt.SoundNote{{Volume: 7, Duration: 8, Note: 1}, {Volume: 7, Duration: 8, Note: 3}}; sound.Number != 2 || sound.ID != id || sound.Text != "" || !slices.Equal(sound.Notes, want) {
		t.Errorf("the sound is %+v, want %+v", sound, want)
	}
}

func TestTerminalMessagesAreForgotten(t *testing.T) {
	t.Parallel()
	var l terminalList
	numbers := func(at time.Time) (out []uint64) {
		for _, m := range l.fresh(at) {
			out = append(out, m.Number)
		}
		return out
	}
	start := time.Now()
	l.say(&TerminalMessage{At: start})
	l.say(&TerminalMessage{At: start.Add(time.Second)})
	if got := numbers(start.Add(time.Minute)); !slices.Equal(got, []uint64{1, 2}) {
		t.Errorf("after a minute %v are kept, want both", got)
	}
	if got := numbers(start.Add(time.Minute + time.Second)); !slices.Equal(got, []uint64{2}) {
		t.Errorf("a second later %v are kept, want the second", got)
	}
	for range 2 * maxMessages {
		l.say(&TerminalMessage{At: start.Add(2 * time.Second)})
	}
	if got := numbers(start.Add(2 * time.Second)); len(got) != maxMessages || got[0] != maxMessages+3 || l.last != 2*maxMessages+2 {
		t.Errorf("%d are kept from %v on, the last is %d; want the newest %d", len(got), got[:1], l.last, maxMessages)
	}
}

// The terminals of a server that stops are not gone: a page that took them away would
// show an empty list until it is back. Serial: the hold is the package's.
func TestTerminals_aShutdownIsNoTerminalsEnd(t *testing.T) {
	m := terminalsManager(t)
	quiet(m)
	openTerminal(t, m)
	openTerminal(t, m)
	m.diffStatuses()
	p := follow(m, 0)

	var once sync.Once
	var stopped func()
	hold := func() { once.Do(func() { stopped = shutdownAcross(t, m) }) }
	testDiffPhaseHold.Store(&hold)
	t.Cleanup(func() { testDiffPhaseHold.Store(nil) })
	m.diffStatuses() // is under way when the Shutdown comes
	stopped()
	p.stop()
	if p.reads != 0 || len(p.list.Terminals) != 2 {
		t.Errorf("the page read %d times and shows %+v, want that nothing tells it", p.reads, p.list)
	}
	late := follow(m, 0)
	late.stop()
	if !errors.Is(late.err, ErrManagerClosed) || late.reads != 0 {
		t.Errorf("a page that comes later gets %v and %d calls, want %v", late.err, late.reads, ErrManagerClosed)
	}
	if _, err := m.TerminalMessages(); !errors.Is(err, ErrManagerClosed) {
		t.Errorf("TerminalMessages = %v, want %v", err, ErrManagerClosed)
	}
}

func TestOpenTerminal_oneIDIsOneTerminal(t *testing.T) {
	t.Parallel()
	for _, ifNone := range []bool{false, true} {
		t.Run(fmt.Sprintf("ifNone %v", ifNone), func(t *testing.T) {
			t.Parallel()
			m := terminalsManager(t)
			shared := NewTerminalID()
			quiet(m) // so that no sweep changes a row in between
			got := make([]Terminal, 20)
			var wg sync.WaitGroup
			for i := range got {
				wg.Go(func() {
					id := shared
					if ifNone {
						id = NewTerminalID()
					}
					var err error
					if got[i], err = m.OpenTerminal(t.Context(), id, ifNone); err != nil {
						t.Errorf("OpenTerminal: %v", err)
					}
				})
			}
			wg.Wait()
			list, err := m.Terminals()
			if err != nil || len(list.Terminals) != 1 {
				t.Fatalf("the list = %+v, %v, want one terminal", list, err)
			}
			listed := list.Terminals[0]
			for i := range got {
				if got[i] != listed {
					t.Errorf("a call got %+v, want the row of the list, %+v", got[i], listed)
				}
			}
			if !ifNone && listed.ID != shared {
				t.Errorf("the terminal is %s, want the caller's id %s", listed.ID, shared)
			}
			if listed.Alias == "" || listed.Title == "" || listed.Program == "" {
				t.Errorf("the list has %+v, want a name, a title and a program", listed)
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
	calls := map[string]func(context.Context) (Terminal, error){
		"a repeat":     func(ctx context.Context) (Terminal, error) { return m.OpenTerminal(ctx, id, false) },
		"an if-none":   func(ctx context.Context) (Terminal, error) { return m.OpenTerminal(ctx, another, true) },
		"both of them": func(ctx context.Context) (Terminal, error) { return m.OpenTerminal(ctx, id, true) },
	}
	var wg sync.WaitGroup
	gets := func(what string, call func(context.Context) (Terminal, error)) {
		if got, err := call(t.Context()); err != nil || got.ID != id {
			t.Errorf("%s = %s, %v, want %s", what, got.ID, err, id)
		}
	}
	wg.Go(func() { gets("the first", calls["a repeat"]) })
	<-middle
	for what, call := range calls {
		wg.Go(func() { gets(what, call) })
		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if got, err := call(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s in the middle = %s, %v, want that it waits", what, got.ID, err)
		}
		cancel()
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.CloseTerminal(short, id); !errors.Is(err, context.DeadlineExceeded) {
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
	if saved, err := m.CloseTerminal(t.Context(), closed); err != nil || !saved {
		t.Fatalf("CloseTerminal = saved %v, %v", saved, err)
	}
	if _, err := m.CloseTerminal(t.Context(), overtaken); !errors.Is(err, ErrTerminalUnknown) {
		t.Fatalf("closing a terminal nobody opened = %v, want %v", err, ErrTerminalUnknown)
	}
	for _, id := range []TerminalID{closed, overtaken} {
		for _, ifNone := range []bool{false, true} {
			if got, err := m.OpenTerminal(t.Context(), id, ifNone); !errors.Is(err, ErrTerminalUnknown) {
				t.Errorf("a late open under %s (ifNone %v) = %s, %v, want %v", id, ifNone, got.ID, err, ErrTerminalUnknown)
			}
		}
	}
	if _, err := m.OpenTerminal(t.Context(), "no-id", false); !errors.Is(err, ErrTerminalID) {
		t.Errorf("an open under a broken id = %v, want %v", err, ErrTerminalID)
	}
}

// The list learns of an end with the next sweep; an if-none call must not get a
// terminal that has ended by then.
func TestOpenTerminal_ifNoneLooksAtTheProgram(t *testing.T) {
	t.Parallel()
	m := NewSessionManager(func(SessionID) *Handler { return NewHandler([]string{"true"}, WithLogger(nil)) }, WithManagerLogger(nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	quiet(m)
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
	if got, err := m.OpenTerminal(t.Context(), id, true); err != nil || got.ID != id {
		t.Errorf("OpenTerminal = %s, %v, want a new one, %s", got.ID, err, id)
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
	var alone closedTerminals
	alone.add(first, 3, start)
	alone.add(first, 5, start.Add(closedFor+time.Second)) // a phone that slept closes it again
	if gen, ok := alone.get(first, start.Add(2*closedFor)); !ok || gen != 5 || len(alone.order) != 1 {
		t.Errorf("an id closed again after its time: gen %d, remembered %v, %d kept; want it anew", gen, ok, len(alone.order))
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
		if saved, err := m.CloseTerminal(t.Context(), id); err != nil || saved {
			t.Errorf("%s with a full disk = saved %v, %v, want not saved", call, saved, err)
		}
	}
	if saved, err := m.CloseTerminal(t.Context(), NewTerminalID()); err != nil || saved {
		t.Errorf("a close of one the server does not remember = saved %v, %v, want not saved: the file may hold it", saved, err)
	}
	l.fail.Store(false)
	saveAckBound = waitPatience
	if saved, err := m.CloseTerminal(t.Context(), id); !errors.Is(err, ErrTerminalUnknown) || !saved {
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
	if _, err := m.CloseTerminal(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	// Two devices move one terminal each: both moves stay.
	for _, move := range [][2]TerminalID{{d, a}, {b, ""}, {c, c}} {
		if err := m.MoveTerminal(move[0], move[1]); err != nil {
			t.Fatalf("MoveTerminal(%v): %v", move, err)
		}
	}
	if err := m.MoveTerminal(a, gone); !errors.Is(err, ErrTerminalOrder) {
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
	quiet(m)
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
		if err := m.SeenTerminal(id, step.program, step.seq); err != nil {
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
	logs := &lockedBuffer{}
	m := terminalsManager(t, WithManagerLogger(slog.New(slog.NewTextHandler(logs, nil))), WithReady(func() *NotReady {
		if broken.Load() {
			panic("the host's own fault")
		}
		return why.Load()
	}))
	quiet(m)
	shows := func(reason NotReadyReason, message string) {
		t.Helper()
		p := follow(m, 0)
		m.diffStatuses()
		p.stop()
		if p.err != nil || p.reads != 1 || p.list.NotReady != message || p.list.NotReadyReason != reason {
			t.Errorf("the page read %d times and shows %+v (%v), want once, whole and %s %q", p.reads, p.list, p.err, reason, message)
		}
	}
	refused := func(reason NotReadyReason, message string, after time.Duration) {
		t.Helper()
		shows(reason, message)
		_, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
		if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalNotReady) || refusal.Reason != reason || refusal.Message != message || refusal.After != after {
			t.Errorf("an open = %+v, want a RetryError with %s %q after %v", err, reason, message, after)
		}
	}
	why.Store(&NotReady{Message: "the tools", RetryAfter: 7 * time.Second})
	refused(NotReadyStarting, "the tools", 7*time.Second)
	for _, reason := range []NotReadyReason{NotReadyInstalling, NotReadyRetrying, NotReadySettings, NotReadyFailed} {
		why.Store(&NotReady{Reason: reason, Message: "the tools"})
		refused(reason, "the tools", notReadyRetry)
	}
	why.Store(&NotReady{Reason: "a word of the host's", Message: "the tools still"})
	refused(NotReadyStarting, "the tools still", notReadyRetry)
	broken.Store(true)
	refused(NotReadyFailed, notReadyMessage, notReadyRetry)
	m.diffStatuses()
	if n := strings.Count(logs.String(), callbackPanicked); n != 1 {
		t.Errorf("%d lines tell of the panic, want 1 for all sweeps", n)
	}
	broken.Store(false)
	why.Store(nil)
	shows("", "")
	openTerminal(t, m)
}

func TestOpenTerminal_tooFastAndTooMany(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t, WithCreateRate(1, time.Hour))
	openTerminal(t, m)
	_, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
	if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalRate) || refusal.After != time.Hour {
		t.Errorf("a second open within the hour = %v, want a RetryError after an hour", err)
	}
	m = terminalsManager(t, WithMaxSessions(1))
	openTerminal(t, m)
	if _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false); !errors.Is(err, ErrSessionLimit) {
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
	p := follow(m, 0)
	if !errors.Is(p.err, ErrTerminalsRestoring) {
		t.Errorf("before the restore a page gets %v, want %v", p.err, ErrTerminalsRestoring)
	}

	for what, call := range map[string]func() error{
		"the list": func() error { _, err := m.Terminals(); return err },
		"an open":  func() error { _, err := m.OpenTerminal(t.Context(), NewTerminalID(), true); return err },
		"a close":  func() error { _, err := m.CloseTerminal(t.Context(), kept); return err },
		"a name":   func() error { return m.NameTerminal(kept, "x") },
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
	p.stop()
	if p.err != nil || !slices.Equal(terminalIDs(p.list), want) {
		t.Errorf("after the restore the page shows %+v (%v), want %v", p.list, p.err, want)
	}
	if got := storedIDs(m.CaptureSessionSet(nil)); !slices.Equal(got, want) {
		t.Errorf("the next file holds %v, want the same ids %v", got, want)
	}
	if err := m.NameTerminal(kept, "x"); err != nil {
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
		if _, err := m.OpenTerminal(t.Context(), id, false); !errors.Is(err, ErrTerminalUnknown) {
			t.Errorf("an open under a saved id = %v, want %v", err, ErrTerminalUnknown)
		}
		if saved, err := m.CloseTerminal(t.Context(), id); !errors.Is(err, ErrTerminalUnknown) || !saved {
			t.Errorf("closing it = saved %v, %v, want saved and %v", saved, err, ErrTerminalUnknown)
		}
		left = slices.DeleteFunc(slices.Clone(left), func(o TerminalID) bool { return o == id })
		if set, _ := l.last(); !slices.Equal(storedIDs(set), left) {
			t.Errorf("the saved set holds %v, want %v", storedIDs(set), left)
		}
	}
}

// A restore that was stopped before its first entry may run again. A terminal closed in
// between stays closed.
func TestRestoreSessionSet_aTerminalClosedBetweenTwoRuns(t *testing.T) {
	t.Parallel()
	set := storedTerminals(t, `{"alias":"a"}`, `{"alias":"b"}`)
	ids := storedIDs(set)
	m := terminalsManager(t, WithPendingRestore(&set), WithSessionSetSave(func(context.Context, SessionSet) error { return nil }, nil))
	restore := func(ctx context.Context) error {
		_, err := m.RestoreSessionSet(ctx, &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) { return CreateSpec{}, true })
		return err
	}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if err := restore(over); !errors.Is(err, context.Canceled) {
		t.Fatalf("a restore whose time is over = %v", err)
	}
	if saved, err := m.CloseTerminal(t.Context(), ids[0]); !errors.Is(err, ErrTerminalUnknown) || !saved {
		t.Fatalf("CloseTerminal = saved %v, %v, want saved and %v", saved, err, ErrTerminalUnknown)
	}
	if err := restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list, err := m.Terminals(); err != nil || !slices.Equal(terminalIDs(list), ids[1:]) {
		t.Errorf("after the second run there are %v (%v), want %v", terminalIDs(list), err, ids[1:])
	}
}

// A page opened a terminal under a stored id before the host restored. The stored one,
// brought back or left for the next start, gets an id of its own.
func TestRestoreSessionSet_anIDThatIsTaken(t *testing.T) {
	t.Parallel()
	set := storedTerminals(t, `{"alias":"a"}`, `{"alias":"later"}`)
	ids := storedIDs(set)
	l := newSaveLog()
	m := terminalsManager(t, WithSessionSetSave(l.save, nil))
	for _, id := range ids {
		if got, err := m.OpenTerminal(t.Context(), id, false); err != nil || got.ID != id {
			t.Fatalf("OpenTerminal(%s) = %s, %v", id, got.ID, err)
		}
	}
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, i int, _ SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Defer: i == 1}, true
	}); err != nil {
		t.Fatal(err)
	}
	saved := l.awaitSaved(t, "holding all four", func(s SessionSet) bool { return len(s.Sessions) == 4 })
	seen := map[TerminalID]int{}
	for _, id := range storedIDs(saved) {
		seen[id]++
	}
	if len(seen) != 4 || seen[ids[0]] != 1 || seen[ids[1]] != 1 {
		t.Errorf("the saved set holds %v, want four ids and %v among them", storedIDs(saved), ids)
	}
	for _, id := range ids {
		if got, err := m.OpenTerminal(t.Context(), id, false); err != nil || got.ID != id {
			t.Errorf("a repeat of the open under %s = %s, %v", id, got.ID, err)
		}
	}
}

// A host may restore the same set again. A terminal somebody closed since then stays
// closed.
func TestRestoreSessionSet_aSecondRunAfterAClose(t *testing.T) {
	t.Parallel()
	set := storedTerminals(t, `{"alias":"a"}`)
	m := terminalsManager(t)
	for run := range 2 {
		if _, err := m.RestoreSessionSet(t.Context(), &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) { return CreateSpec{}, true }); err != nil {
			t.Fatal(err)
		}
		if n := len(terminalsNow(t, m)); n != 1-run {
			t.Fatalf("run %d leaves %d terminals, want %d", run+1, n, 1-run)
		}
		if _, err := m.CloseTerminal(t.Context(), storedIDs(set)[0]); err != nil && run == 0 {
			t.Fatal(err)
		}
	}
}

// The first call may come before the first sweep has asked the host. What an open hears
// from the host the list says too.
func TestOpenTerminal_asksTheHostItself(t *testing.T) {
	t.Parallel()
	var why atomic.Pointer[NotReady]
	why.Store(&NotReady{Restoring: true, Message: "reading the disk"})
	m := terminalsManager(t, WithReady(func() *NotReady { return why.Load() }))
	quiet(m)
	_, err := m.OpenTerminal(t.Context(), NewTerminalID(), false)
	_, listErr := m.Terminals()
	for what, err := range map[string]error{"an open": err, "the list": listErr} {
		if refusal, ok := errors.AsType[*RetryError](err); !ok || !errors.Is(err, ErrTerminalsRestoring) || refusal.Message != "reading the disk" {
			t.Errorf("%s = %v, want %v with the host's words", what, err, ErrTerminalsRestoring)
		}
	}
	why.Store(&NotReady{Message: "installing"})
	if _, err := m.OpenTerminal(t.Context(), NewTerminalID(), false); !errors.Is(err, ErrTerminalNotReady) {
		t.Errorf("an open = %v, want %v", err, ErrTerminalNotReady)
	}
	if list, err := m.Terminals(); err != nil || list.NotReady != "installing" {
		t.Errorf("Terminals = %+v, %v, want it whole and not ready", list, err)
	}
	why.Store(nil)
	openTerminal(t, m)
	if list, err := m.Terminals(); err != nil || list.NotReady != "" || len(list.Terminals) != 1 {
		t.Errorf("Terminals = %+v, %v, want one and ready", list, err)
	}
}

// While the saved terminals wait, a page hears each time that the server waits for something
// else, however the host has said that there are some.
func TestTerminals_whatTheyWaitForChanges(t *testing.T) {
	t.Parallel()
	saved := []ManagerOption{
		WithPendingRestore(&SessionSet{Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "a"}}}),
		WithSessionSetSave(func(context.Context, SessionSet) error { return nil }, nil),
	}
	for name, tc := range map[string]struct {
		restoring bool
		options   []ManagerOption
	}{
		"by its check":    {restoring: true},
		"by the set":      {options: saved},
		"in both of them": {restoring: true, options: saved},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var why atomic.Pointer[NotReady]
			var broken atomic.Bool
			m := terminalsManager(t, append(slices.Clone(tc.options), WithManagerLogger(slog.New(slog.DiscardHandler)), WithReady(func() *NotReady {
				if broken.Load() {
					panic("the host's own fault")
				}
				return why.Load()
			}))...)
			quiet(m)
			waitsFor := func(reason NotReadyReason, message string) {
				t.Helper()
				p := follow(m, 0)
				m.diffStatuses()
				p.stop()
				if refusal, ok := errors.AsType[*RetryError](p.err); !ok || p.reads == 0 || !errors.Is(p.err, ErrTerminalsRestoring) || refusal.Reason != reason || refusal.Message != message {
					t.Errorf("the page read %d times and has %+v, want at least once and %v with %s %q", p.reads, p.err, ErrTerminalsRestoring, reason, message)
				}
			}
			for _, reason := range []NotReadyReason{NotReadyInstalling, NotReadyRetrying, NotReadySettings, NotReadyFailed} {
				why.Store(&NotReady{Reason: reason, Message: "the tools", Restoring: tc.restoring})
				waitsFor(reason, "the tools")
			}
			broken.Store(true)
			waitsFor(NotReadyFailed, notReadyMessage)
		})
	}
}

// The host says "still to restore" until it has called the restore, and a sweep may have
// asked it just before. The list does not go back to waiting for that.
func TestTerminals_theHostHasYetToRestore(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t, WithReady(func() *NotReady { return &NotReady{Restoring: true} }))
	quiet(m)
	m.diffStatuses()
	if _, err := m.Terminals(); !errors.Is(err, ErrTerminalsRestoring) {
		t.Errorf("before the restore Terminals = %v, want %v", err, ErrTerminalsRestoring)
	}
	set := SessionSet{Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "a"}}}
	if _, err := m.RestoreSessionSet(t.Context(), &set, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) { return CreateSpec{}, true }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if list, err := m.Terminals(); err != nil || len(list.Terminals) != 1 {
			t.Errorf("after the restore Terminals = %+v, %v, want the one", list, err)
		}
		m.diffStatuses()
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
	if err := m.MoveTerminal(ids[1], ids[0]); err != nil {
		t.Fatal(err)
	}
	m.saver.awaitSaved(t.Context(), m.saver.gen.Load())
	set, _ = l.last()
	if got, want := storedIDs(set), []TerminalID{ids[1], ids[0], ids[2]}; !slices.Equal(got, want) {
		t.Errorf("the saved set holds %v, want %v", got, want)
	}
}

// A name hides the program's title. Whoever takes it away reads the title of now.
func TestNameTerminal_theTitleBehindItIsToday(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quiet(m)
	id := openTerminal(t, m)
	h := terminalHandler(t, m, id)
	h.handlePTYData([]byte("\x1b]2;old\x07"))
	m.diffStatuses()
	for _, step := range []struct{ name, want string }{{"", "old"}, {"mine", "mine"}} {
		if err := m.NameTerminal(id, step.name); err != nil {
			t.Fatal(err)
		}
		if got := terminalsNow(t, m)[0].Title; got != step.want {
			t.Errorf("named %q the terminal is called %q, want %q", step.name, got, step.want)
		}
	}
	m.diffStatuses()
	h.handlePTYData([]byte("\x1b]2;new\x07"))
	m.diffStatuses()
	if err := m.NameTerminal(id, ""); err != nil {
		t.Fatal(err)
	}
	if got := terminalsNow(t, m)[0].Title; got != "new" {
		t.Errorf("without its name the terminal is called %q, want %q", got, "new")
	}
}

// Two pages show the terminals and hold no socket: both have to go before the idle time
// counts, and one that ends twice does not take the other's place.
func TestPageOpen_keepsTheTerminals(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t, WithIdleReaper(time.Hour))
	openTerminal(t, m)
	idle := func() int {
		m.forceIdleSince(time.Now().Add(-2 * time.Hour))
		m.maybeReap()
		return len(terminalsNow(t, m))
	}
	first, second := m.PageOpen(), m.PageOpen()
	first()
	first()
	if n := idle(); n != 1 {
		t.Errorf("%d terminals are left while a page is open, want 1", n)
	}
	second()
	if n := idle(); n != 0 {
		t.Errorf("%d terminals are left when no page has been open for the idle time, want none", n)
	}
}

// Only what a reader of the tabs may see stands in a row, its texts are bounded, and
// an end is shown with its reason, from the sweep that saw it.
func TestTerminal_row(t *testing.T) {
	t.Parallel()
	m := terminalsManager(t)
	quiet(m)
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
	if err := m.HintTerminal(id, strings.Repeat("\u00e9", 600)); err != nil {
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
	if err := m.NameTerminal(id, "x"); err != nil {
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
