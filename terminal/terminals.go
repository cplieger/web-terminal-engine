package terminal

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// TerminalID names a terminal for its whole life. Whoever opens the terminal makes
// it (NewTerminalID); it never changes, is never given to another terminal, and is
// saved with the session set, so a terminal that a restart brings back keeps it. It
// is public: unlike a SessionID, nothing attaches with it.
type TerminalID string //nolint:revive // an ID alone would read as a SessionID

// terminalIDLen is 80 random bits in aliasEncoding.
const terminalIDLen = 16

// NewTerminalID returns a random id.
func NewTerminalID() TerminalID {
	var b [terminalIDLen * 5 / 8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return TerminalID(aliasEncoding.EncodeToString(b[:]))
}

// Valid reports whether id has NewTerminalID's form, 16 characters of [a-z2-7]. An
// id from outside is checked before it stands in an address, a log or a file.
func (id TerminalID) Valid() bool {
	if len(id) != terminalIDLen {
		return false
	}
	for i := range len(id) {
		if c := id[i]; (c < 'a' || c > 'z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// nameEntries gives each entry of a stored set a valid id of its own. The first
// entry with an id keeps it; one with none, a broken one or an earlier entry's gets
// one computed from its place and name, so the same set always gives the same ids.
func nameEntries(entries []SessionSetEntry) {
	taken := make(map[TerminalID]bool, len(entries))
	for i := range entries {
		if e := &entries[i]; !e.ID.Valid() || taken[e.ID] {
			e.ID = ""
		} else {
			taken[e.ID] = true
		}
	}
	for i := range entries {
		e := &entries[i]
		for n := 0; e.ID == ""; n++ {
			sum := sha256.Sum256(fmt.Appendf(nil, "terminal %d %d %s", i, n, e.Alias))
			if id := TerminalID(aliasEncoding.EncodeToString(sum[:terminalIDLen*5/8])); !taken[id] {
				e.ID, taken[id] = id, true
			}
		}
	}
}

// Terminal is one terminal as the list shows it to somebody who may see the tabs.
// Its position is its place in the list.
type Terminal struct {
	CreatedAt time.Time
	ID        TerminalID
	// Alias is the name in the page's address (SessionInfo.Alias). It can change and
	// pass to another terminal, so it finds a terminal and never says which one a row is.
	Alias string
	// Program names the process StatusSeq and SeenSeq count for. A restart gives the
	// terminal another one, and both begin anew.
	Program string
	Title   string // what to show: the name, else the program's title, a client's hint or the command
	Name    string // what a person called it, "" for none
	Status  string
	// EndReason is the reason of a StatusEnded terminal, an EndReason* code.
	EndReason string
	// Activity and ActivityCount are what goes on beside the status (SessionActivity).
	Activity      string
	ActivityCount int
	Progress      int    // a percentage, -1 while the program reports none
	StatusSeq     uint64 // rises with each occurrence of a status
	SeenSeq       uint64 // the highest StatusSeq somebody has seen
	// ReportsActivity is whether the program has ever reported its state.
	ReportsActivity bool
}

// Stand says which state of the list a change stands in. Every change raises Rev by
// one, under one lock; Run is made anew when the server starts, and Rev with it.
type Stand struct {
	Run string
	Rev uint64
}

// Terminals is the whole list at one moment, in the order every page shows.
type Terminals struct {
	Stand
	// NotReady says why no terminal can be opened yet (WithReady), "" when one can.
	NotReady  string
	Terminals []Terminal
}

// TerminalsChange is what the step to its Rev changed.
type TerminalsChange struct {
	Stand
	Changed []Terminal // each whole
	Gone    []TerminalID
	// Order is all of them in their new order, nil when neither it nor the set changed.
	Order []TerminalID
	// NotReady is Terminals.NotReady from now on, nil when that did not change.
	NotReady *string
}

// TerminalNotice is a message of the program (OSC 9), sent once and never again. Its
// text is the program's own, for those who may read the screen.
type TerminalNotice struct { //nolint:revive // beside Terminal
	ID   TerminalID
	Text string
}

// TerminalSound is what the program asked to be played (DECPS), sent once.
type TerminalSound struct { //nolint:revive // beside Terminal
	ID    TerminalID
	Notes []vt.SoundNote
}

// TerminalsEvent is one step of a TerminalsFeed; exactly one of its parts is set.
type TerminalsEvent struct {
	List   *Terminals // replaces all that came before
	Change *TerminalsChange
	Notice *TerminalNotice
	Sound  *TerminalSound
	// Waiting says that saved terminals come back, so the list is not complete yet. A
	// List follows.
	Waiting bool
}

// clone is ev with memory of its own.
func (ev *TerminalsEvent) clone() TerminalsEvent {
	out := TerminalsEvent{Waiting: ev.Waiting}
	if l := ev.List; l != nil {
		own := *l
		own.Terminals = slices.Clone(l.Terminals)
		out.List = &own
	}
	if c := ev.Change; c != nil {
		own := *c
		own.Changed, own.Gone, own.Order = slices.Clone(c.Changed), slices.Clone(c.Gone), slices.Clone(c.Order)
		own.NotReady = clonePtr(c.NotReady)
		out.Change = &own
	}
	if s := ev.Sound; s != nil {
		out.Sound = &TerminalSound{ID: s.ID, Notes: slices.Clone(s.Notes)}
	}
	out.Notice = clonePtr(ev.Notice)
	return out
}

// The refusals of a call for one terminal.
var (
	ErrTerminalID = errors.New("terminal: not a terminal id")
	// ErrTerminalUnknown is a terminal that does not exist, or no longer.
	ErrTerminalUnknown = errors.New("terminal: unknown terminal")
	// ErrTerminalsRestoring is every call for a terminal while saved ones come back: an
	// id that is not there yet may be a moment later.
	ErrTerminalsRestoring = errors.New("terminal: the saved terminals are coming back")
	// ErrTerminalOrder is a move in front of a terminal that is gone. Nothing moved.
	ErrTerminalOrder = errors.New("terminal: the terminal to move in front of is gone")
)

// What a RetryError wraps.
var (
	ErrTerminalNotReady = errors.New("terminal: no terminal can be opened yet")
	ErrTerminalRate     = errors.New("terminal: terminals are opened too fast")
)

// RetryError is a refusal that ends by itself.
type RetryError struct {
	Err error // ErrTerminalNotReady or ErrTerminalRate
	// Message is what to show meanwhile, "" for none.
	Message string
	After   time.Duration // when to ask again
}

func (e *RetryError) Error() string {
	if e.Message != "" {
		return e.Err.Error() + ": " + e.Message
	}
	return e.Err.Error()
}

func (e *RetryError) Unwrap() error { return e.Err }

// terminalList is the list as it was last given out. Guarded by the manager's mu.
type terminalList struct {
	rows     map[TerminalID]Terminal
	feeds    map[*TerminalsFeed]struct{}
	closed   closedTerminals
	run      string
	notReady string
	order    []TerminalID
	rev      uint64
	// waiting holds the list back: a pending or running restore, or a host that has
	// not been asked yet or says it still has to restore.
	waiting, hostWaiting bool
}

func newTerminalList(waiting, hostWaiting bool) terminalList {
	return terminalList{
		run: string(NewTerminalID()), rows: map[TerminalID]Terminal{},
		feeds: map[*TerminalsFeed]struct{}{}, waiting: waiting, hostWaiting: hostWaiting,
	}
}

func (l *terminalList) complete() bool { return !l.waiting && !l.hostWaiting }

func (l *terminalList) stand() Stand { return Stand{Run: l.run, Rev: l.rev} }

func (l *terminalList) whole() Terminals {
	rows := make([]Terminal, len(l.order))
	for i, id := range l.order {
		rows[i] = l.rows[id]
	}
	return Terminals{Stand: l.stand(), NotReady: l.notReady, Terminals: rows}
}

func (l *terminalList) send(ev *TerminalsEvent) {
	for f := range l.feeds {
		f.offer(ev)
	}
}

// listedLocked refuses a call for the list while it has none to give. Caller holds
// m.mu.
func (m *SessionManager) listedLocked() error {
	switch {
	case m.closed:
		return ErrManagerClosed
	case !m.list.complete():
		return ErrTerminalsRestoring
	}
	return nil
}

// Terminals returns the whole list, or ErrTerminalsRestoring until it is complete.
func (m *SessionManager) Terminals() (Terminals, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listedLocked(); err != nil {
		return Terminals{}, err
	}
	return m.list.whole(), nil
}

// feedEvents is how many steps a TerminalsFeed keeps for a reader that is behind.
const feedEvents = 256

// TerminalsFeed gives its reader the list and then every step, in order and without a
// gap. A reader that falls behind loses steps and gets the whole list again instead;
// messages and sounds of that time are lost to it. One goroutine reads it.
type TerminalsFeed struct { //nolint:revive // beside Terminals
	m    *SessionManager
	wake chan struct{} // one slot
	// events and behind are guarded by the manager's mu. behind asks for the whole
	// list, as at the start.
	events []TerminalsEvent
	behind bool
}

// FollowTerminals starts a feed. Stop ends it.
func (m *SessionManager) FollowTerminals() *TerminalsFeed {
	f := &TerminalsFeed{m: m, wake: make(chan struct{}, 1), behind: true}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.list.feeds[f] = struct{}{}
	return f
}

// Stop ends the feed's part in the list; a Next that waits goes on waiting for its ctx.
func (f *TerminalsFeed) Stop() {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	delete(f.m.list.feeds, f)
	f.events = nil
}

// Next waits for the next step. It returns ErrManagerClosed after Shutdown: the
// terminals are not gone then, so no step says so.
func (f *TerminalsFeed) Next(ctx context.Context) (TerminalsEvent, error) {
	for {
		if ev, ok, err := f.take(); ok || err != nil {
			return ev, err
		}
		select {
		case <-f.wake:
		case <-ctx.Done():
			return TerminalsEvent{}, ctx.Err()
		}
	}
}

func (f *TerminalsFeed) take() (ev TerminalsEvent, ok bool, err error) {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	switch l := &f.m.list; {
	case f.m.closed:
		return TerminalsEvent{}, false, ErrManagerClosed
	case f.behind && !l.complete():
		f.behind = false
		return TerminalsEvent{Waiting: true}, true, nil
	case f.behind:
		f.behind = false
		return TerminalsEvent{List: new(l.whole())}, true, nil
	case len(f.events) == 0:
		return TerminalsEvent{}, false, nil
	}
	ev = f.events[0]
	f.events = slices.Delete(f.events, 0, 1)
	return ev, true, nil
}

// offer queues ev without waiting. Caller holds the manager's mu.
func (f *TerminalsFeed) offer(ev *TerminalsEvent) {
	switch {
	case f.behind:
	case len(f.events) >= feedEvents:
		f.events, f.behind = nil, true
	default:
		f.events = append(f.events, ev.clone())
	}
	f.signal()
}

func (f *TerminalsFeed) signal() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// publishLocked gives out what changed since the last time as one step. Every
// change of the list calls it in the same hold of m.mu, so the steps go out in the
// order of their numbers. Caller holds m.mu.
func (m *SessionManager) publishLocked() {
	if m.listedLocked() != nil {
		return // after a Shutdown too: its empty set is no terminal's end
	}
	if step := m.commitLocked(); step != nil {
		m.list.send(&TerminalsEvent{Change: step})
	}
}

// commitLocked makes today's terminals the list and returns the step to it, nil when
// nothing changed. Caller holds m.mu.
func (m *SessionManager) commitLocked() *TerminalsChange {
	l := &m.list
	step := &TerminalsChange{}
	order := make([]TerminalID, 0, len(m.order))
	rows := make(map[TerminalID]Terminal, len(m.order))
	for _, id := range m.order {
		s := m.sessions[id]
		row := m.terminalLocked(s)
		rows[s.terminal] = row
		order = append(order, s.terminal)
		if old, ok := l.rows[s.terminal]; !ok || row != old {
			step.Changed = append(step.Changed, row)
		}
	}
	for _, id := range l.order {
		if _, ok := rows[id]; !ok {
			step.Gone = append(step.Gone, id)
		}
	}
	if !slices.Equal(order, l.order) {
		step.Order = order
	}
	if m.notReady != l.notReady {
		step.NotReady = new(m.notReady)
	}
	if step.Changed == nil && step.Gone == nil && step.Order == nil && step.NotReady == nil {
		return nil
	}
	l.rows, l.order, l.notReady = rows, order, m.notReady
	l.rev++
	step.Stand = l.stand()
	return step
}

// waitLocked holds the list back or lets it go. Going back to waiting says so, and
// the end of it gives out the whole list. Caller holds m.mu.
func (m *SessionManager) waitLocked(waiting, hostWaiting bool) {
	l := &m.list
	was := l.complete()
	l.waiting, l.hostWaiting = waiting, hostWaiting
	switch now := l.complete(); {
	case m.closed:
	case was && !now:
		l.send(&TerminalsEvent{Waiting: true})
	case now && !was:
		m.commitLocked()
		l.send(&TerminalsEvent{List: new(l.whole())})
	}
}

// terminalLocked is s as the list shows it, from the record the last sweep
// committed. Caller holds m.mu.
func (m *SessionManager) terminalLocked(s *session) Terminal {
	rec := committedOf(m.trackers[s.id])
	return Terminal{
		ID: s.terminal, Alias: s.alias, Program: s.program, CreatedAt: s.createdAt,
		Title: rowText(effectiveTitle(&titleSources{pinned: s.pinnedTitle, osc: rec.oscTitle, client: s.clientTitle, auto: s.autoTitle})),
		Name:  s.pinnedTitle, Status: rec.status, EndReason: rec.endReason,
		Activity: rec.activity, ActivityCount: rec.activityCount, Progress: rec.progressValue,
		StatusSeq: rec.statusSeq, SeenSeq: rec.seenSeq, ReportsActivity: rec.reports,
	}
}

// maxRowRunes bounds each text of a row, so the whole list stays small enough for one
// frame. A name is never longer.
const maxRowRunes = maxPinnedTitleRunes

func rowText(s string) string {
	n := 0
	for i := range s {
		if n == maxRowRunes {
			return s[:i]
		}
		n++
	}
	return s
}

// sendOnceLocked gives the messages and sounds of a sweep to the feeds, after the
// step with the status they belong to. Caller holds m.mu.
func (m *SessionManager) sendOnceLocked(events []statusEvent) {
	if m.listedLocked() != nil {
		return
	}
	for i := range events {
		ev := &events[i]
		s := m.sessions[ev.ID]
		if s == nil {
			continue
		}
		if ev.Notification != "" {
			m.list.send(&TerminalsEvent{Notice: &TerminalNotice{ID: s.terminal, Text: ev.Notification}})
		}
		if len(ev.Sound) > 0 {
			notes := make([]vt.SoundNote, len(ev.Sound))
			for k, n := range ev.Sound {
				notes[k] = vt.SoundNote{Volume: n.Volume, Duration: n.Duration, Note: n.Note}
			}
			m.list.send(&TerminalsEvent{Sound: &TerminalSound{ID: s.terminal, Notes: notes}})
		}
	}
}

// askReady asks the host why no terminal can be opened yet, nil when one can. No lock
// is held: ready is the host's code. One that panics counts as not ready.
func (m *SessionManager) askReady() *NotReady {
	if m.ready == nil {
		return nil
	}
	why := &NotReady{}
	callback("ready", func() { why = m.ready() }, func(attrs ...any) { m.logger.Error(callbackPanicked, attrs...) })
	if why == nil {
		return nil
	}
	own := *why
	own.Message = rowText(cmp.Or(why.Message, notReadyMessage))
	return &own
}

// readyLocked takes the answer of askReady into the list. Caller holds m.mu.
func (m *SessionManager) readyLocked(why *NotReady) {
	m.notReady = ""
	if why != nil {
		m.notReady = why.Message
	}
	m.waitLocked(m.list.waiting, why != nil && why.Restoring)
}

// closedTerminals remembers ids for a while after their terminal is gone, so that a
// late repeat of the call that opened one does not bring it back.
type closedTerminals struct {
	at    map[TerminalID]closedTerminal
	order []TerminalID // oldest first
}

type closedTerminal struct {
	when time.Time
	gen  uint64 // the save without it, 0 when there was none to remove
}

const (
	closedFor = 10 * time.Minute
	maxClosed = 1000
)

// add remembers id from now; an id that is remembered already keeps its time, and the
// newest save without it counts.
func (c *closedTerminals) add(id TerminalID, gen uint64, now time.Time) {
	if c.at == nil {
		c.at = map[TerminalID]closedTerminal{}
	}
	t, ok := c.at[id]
	if !ok {
		t.when = now
		c.order = append(c.order, id)
	}
	t.gen = max(t.gen, gen)
	c.at[id] = t
	for len(c.order) > maxClosed || now.Sub(c.at[c.order[0]].when) > closedFor {
		delete(c.at, c.order[0])
		c.order = slices.Delete(c.order, 0, 1)
	}
}

func (c *closedTerminals) get(id TerminalID, now time.Time) (gen uint64, ok bool) {
	t, ok := c.at[id]
	return t.gen, ok && now.Sub(t.when) <= closedFor
}

// OpenTerminal opens a terminal under id, which the caller made, and returns once it
// stands in the list. The same id again gives the same terminal, also while the
// first call is still under way. With ifNone it opens one only when none lives, and
// returns the first living one otherwise. An id closed a short while ago gives
// ErrTerminalUnknown. While the host is not ready, or when terminals are opened too
// fast, it is refused with a RetryError; at the limit with ErrSessionLimit.
func (m *SessionManager) OpenTerminal(ctx context.Context, id TerminalID, ifNone bool) (TerminalID, Stand, error) {
	if !id.Valid() {
		return "", Stand{}, ErrTerminalID
	}
	unready := m.askReady()
	for ctx.Err() == nil {
		opened, stand, wait, err := m.tryOpen(id, ifNone, unready)
		if err != nil || wait == nil {
			return opened, stand, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	return "", Stand{}, ctx.Err()
}

// tryOpen is one try: it opens the terminal or finds it, or gives the end of the open
// it has to wait for.
func (m *SessionManager) tryOpen(id TerminalID, ifNone bool, unready *NotReady) (opened TerminalID, stand Stand, wait <-chan struct{}, err error) {
	_, err = m.createWith(CreateSpec{}, createByRoute,
		func(SessionID, *Handler) { opened, stand = id, m.list.stand() },
		func() (TerminalID, error) {
			if refused := m.admitLocked(id); refused != nil {
				return "", refused
			}
			var there *session
			if there, wait = m.openedLocked(id, ifNone); there != nil {
				opened, stand = there.terminal, m.list.stand()
			}
			if there != nil || wait != nil {
				return "", errOpened
			}
			return id, notReadyError(unready)
		})
	if err != nil && !errors.Is(err, errOpened) {
		return "", Stand{}, nil, m.openRefusal(err)
	}
	return opened, stand, wait, nil
}

// errOpened ends an open that found its terminal, or another call opening it.
var errOpened = errors.New("terminal: opened already")

// admitLocked says why id cannot be opened now: it was closed a short while ago, or
// names a stored terminal the restore left for the next start. Caller holds m.mu.
func (m *SessionManager) admitLocked(id TerminalID) error {
	if err := m.listedLocked(); err != nil {
		return err
	}
	if _, closed := m.list.closed.get(id, time.Now()); closed || m.restore.kept(id) >= 0 {
		return ErrTerminalUnknown
	}
	return nil
}

func notReadyError(why *NotReady) error {
	if why == nil {
		return nil
	}
	return &RetryError{Err: ErrTerminalNotReady, Message: why.Message, After: cmp.Or(why.RetryAfter, notReadyRetry)}
}

// openRefusal is the gate's refusal in the words of a call for a terminal.
func (m *SessionManager) openRefusal(err error) error {
	switch {
	case errors.Is(err, errCreateRate):
		return &RetryError{Err: ErrTerminalRate, After: m.createEvery}
	case errors.Is(err, errRestoring):
		return ErrTerminalsRestoring
	}
	return err
}

// openedLocked returns the terminal an open under id gives without opening one, or
// the end of the call it has to wait for. Caller holds m.mu.
func (m *SessionManager) openedLocked(id TerminalID, ifNone bool) (there *session, wait <-chan struct{}) {
	if s := m.byTerminalLocked(id); s != nil {
		return s, nil
	}
	if b, ok := m.opening[id]; ok {
		return nil, b.opened
	}
	if !ifNone {
		return nil, nil
	}
	for _, sid := range m.order {
		// Asked of the process itself: the list learns of an end with the next sweep.
		if s := m.sessions[sid]; !s.handler.Exited() && s.handler.exitReason() == "" {
			return s, nil
		}
	}
	for b := range maps.Values(m.opening) {
		return nil, b.opened
	}
	return nil, nil
}

// restoredIDLocked is a stored entry's id, or "" for a new one when a terminal opened
// before the restore holds it. Caller holds m.mu.
func (m *SessionManager) restoredIDLocked(id TerminalID) TerminalID {
	if _, taken := m.opening[id]; taken || m.byTerminalLocked(id) != nil {
		return ""
	}
	return id
}

func (m *SessionManager) byTerminalLocked(id TerminalID) *session {
	for _, s := range m.sessions {
		if s.terminal == id {
			return s
		}
	}
	return nil
}

// CloseTerminal ends a terminal. saved reports whether the saved set is without it,
// so that a restart cannot bring it back; a repeat says it again. ErrTerminalUnknown
// means that it is gone, from the saved set too, and that a late open under id will
// not bring it back.
func (m *SessionManager) CloseTerminal(ctx context.Context, id TerminalID) (stand Stand, saved bool, err error) {
	if !id.Valid() {
		return Stand{}, false, ErrTerminalID
	}
	for ctx.Err() == nil {
		stand, gen, wait, err := m.closeTerminal(id)
		switch {
		case err != nil && !errors.Is(err, ErrTerminalUnknown):
			return Stand{}, false, err
		case wait == nil:
			saved := m.saver.awaitSaved(ctx, gen)
			if !saved {
				err = nil // not gone for good
			}
			return stand, saved, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	return Stand{}, false, ctx.Err()
}

// closeTerminal is one try: it ends the terminal, or says that it is gone, or gives
// the end of the open it has to wait for. gen is the save without the terminal.
func (m *SessionManager) closeTerminal(id TerminalID) (stand Stand, gen uint64, wait <-chan struct{}, err error) {
	m.mu.Lock()
	if err = m.listedLocked(); err != nil {
		m.mu.Unlock()
		return Stand{}, 0, nil, err
	}
	s, wait := m.openedLocked(id, false)
	if s == nil {
		if wait == nil {
			if m.restore.forget(id) {
				gen = m.saver.changed()
			}
			now := time.Now()
			m.list.closed.add(id, gen, now)
			gen, _ = m.list.closed.get(id, now)
			stand, err = m.list.stand(), ErrTerminalUnknown
		}
		m.mu.Unlock()
		return stand, gen, wait, err
	}
	ending, gen := m.removeLocked(s)
	stand = m.list.stand()
	m.mu.Unlock()
	m.endRemoved(s, ending)
	return stand, gen, nil, nil
}

// change runs f on the terminal under the lock and gives out what it changed.
func (m *SessionManager) change(id TerminalID, f func(*session) error) (Stand, error) {
	if !id.Valid() {
		return Stand{}, ErrTerminalID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listedLocked(); err != nil {
		return Stand{}, err
	}
	s := m.byTerminalLocked(id)
	if s == nil {
		return Stand{}, ErrTerminalUnknown
	}
	if err := f(s); err != nil {
		return Stand{}, err
	}
	m.publishLocked()
	return m.list.stand(), nil
}

// NameTerminal sets the name a person gave the terminal, which goes before every
// other title; "" gives the automatic title back.
func (m *SessionManager) NameTerminal(id TerminalID, name string) (Stand, error) {
	return m.change(id, func(s *session) error {
		s.pinnedTitle = sanitizeTitle(name, maxPinnedTitleRunes)
		m.saver.changed()
		return nil
	})
}

// HintTerminal sets a client's guess at a title, shown while there is neither a name
// nor a title of the program.
func (m *SessionManager) HintTerminal(id TerminalID, hint string) (Stand, error) {
	return m.change(id, func(s *session) error {
		s.clientTitle = sanitizeTitle(hint, maxClientTitleRunes)
		return nil
	})
}

// SeenTerminal says that somebody has seen the terminal up to seq of program
// (Terminal.StatusSeq). The mark only rises, never past the newest occurrence; for
// another program than today's it changes nothing.
func (m *SessionManager) SeenTerminal(id TerminalID, program string, seq uint64) (Stand, error) {
	return m.change(id, func(s *session) error {
		if tr := m.trackers[s.id]; tr != nil && program == s.program {
			tr.seenSeq = max(tr.seenSeq, min(seq, tr.statusSeq))
		}
		return nil
	})
}

// MoveTerminal puts the terminal in front of another one, or last when before is "".
// It is one move and not the whole order, so two moves on two devices both count.
func (m *SessionManager) MoveTerminal(id, before TerminalID) (Stand, error) {
	return m.change(id, func(s *session) error {
		if before == id {
			return nil
		}
		rest := slices.DeleteFunc(slices.Clone(m.order), func(o SessionID) bool { return o == s.id })
		at := len(rest)
		if before != "" {
			next := m.byTerminalLocked(before)
			if next == nil {
				return ErrTerminalOrder
			}
			at = slices.Index(rest, next.id)
		}
		m.order = slices.Insert(rest, at, s.id)
		m.orderGen++
		m.saver.changed()
		return nil
	})
}

// programName is a handler's epoch as Terminal.Program carries it.
func programName(h *Handler) string { return strconv.FormatUint(h.bootEpoch, 10) }
