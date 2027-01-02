package terminal

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// TerminalID names a terminal for its whole life. Whoever opens the terminal makes
// it (NewTerminalID); it never changes, is never given to another terminal, and is
// saved with the session set, so a terminal that a restart brings back keeps it. Unlike
// a SessionID it is no secret, and pages, logs and addresses show it: whoever may call
// ServeTerminal with it is connected, so a check of the caller goes before that call.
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
	// Running and Busy are SessionInfo's.
	Running string
	Busy    bool
	// ReportsActivity is whether the program has ever reported its state.
	ReportsActivity bool
}

// Terminals is the whole list at one moment, in the order every page shows.
type Terminals struct {
	// NotReady says why no terminal can be opened yet (WithReady), "" when one can.
	NotReady string
	// NotReadyReason is "" when one can be opened too.
	NotReadyReason NotReadyReason
	Terminals      []Terminal
	// Limit is how many terminals the manager keeps at once (WithMaxSessions), one whose
	// program has ended among them until it is closed. 0 is no limit.
	Limit int
	// KeptInBrowser is SetKeptInBrowser's.
	KeptInBrowser bool
}

// TerminalMessage is what a program said once: a message (OSC 9) or a sound (DECPS).
// It is for those who may read the screen, since the text is the program's own.
type TerminalMessage struct { //nolint:revive // beside Terminal
	At     time.Time
	ID     TerminalID
	Text   string         // "" for a sound
	Notes  []vt.SoundNote // nil for a message
	Number uint64         // one more than that of the message before
	// StatusSeq is the terminal's StatusSeq at that moment: once somebody has seen that,
	// they know what the message was about.
	StatusSeq uint64
}

// TerminalMessages is what the programs said in the last minute, oldest first, and at
// most the newest 100. Of messages one program sends within a quarter of a second it
// has the last. A page that knows the number of the last one it showed finds what is new
// to it.
type TerminalMessages struct { //nolint:revive // beside Terminals
	// Run is made anew when the server starts, and the numbers begin anew with it.
	Run      string
	Messages []TerminalMessage
	Last     uint64 // the newest number of the run, also when its message is no longer kept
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
	// ErrTerminalBusy is CloseIdleTerminal's: something runs in the terminal, so it goes on.
	ErrTerminalBusy = errors.New("terminal: something runs in this terminal")
)

// What a RetryError wraps.
var (
	ErrTerminalNotReady = errors.New("terminal: no terminal can be opened yet")
	ErrTerminalRate     = errors.New("terminal: terminals are opened too fast")
)

// RetryError is a refusal that ends by itself, but for NotReadySettings and NotReadyFailed.
type RetryError struct {
	Err    error          // ErrTerminalNotReady, ErrTerminalsRestoring or ErrTerminalRate
	Reason NotReadyReason // what the host said (WithReady), "" when it was not the host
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

// unready is what the list says of a NotReady.
type unready struct {
	message string
	reason  NotReadyReason
}

// terminalList is what the pages can read of the terminals. Guarded by the manager's
// mu.
type terminalList struct {
	watchers map[*terminalsWatcher]struct{}
	closed   closedTerminals
	run      string
	notReady unready
	rows     []Terminal
	messages []TerminalMessage
	last     uint64
	// waiting holds the list back: a pending or running restore, or a host that has
	// not been asked yet or says it still has to restore. What it says counts until
	// the restore began: a sweep may have asked just before.
	waiting, hostWaiting, restoreBegan bool
	keptNowhere                        bool // SetKeptInBrowser(false)
}

func newTerminalList(waiting, hostWaiting bool) terminalList {
	return terminalList{
		run: string(NewTerminalID()), watchers: map[*terminalsWatcher]struct{}{},
		waiting: waiting, hostWaiting: hostWaiting,
	}
}

func (l *terminalList) complete() bool { return !l.waiting && !l.hostWaiting }

// listedLocked refuses a call for the list while it has none to give. Caller holds
// m.mu.
func (m *SessionManager) listedLocked() error {
	switch {
	case m.closed:
		return ErrManagerClosed
	case !m.list.complete() && !m.list.restoreBegan && m.notReady.message != "":
		return &RetryError{Err: ErrTerminalsRestoring, Reason: m.notReady.reason, Message: m.notReady.message, After: restoringRetry}
	case !m.list.complete():
		return &RetryError{Err: ErrTerminalsRestoring, Message: RestoringMessage, After: restoringRetry}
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
	return Terminals{
		NotReady: m.list.notReady.message, NotReadyReason: m.list.notReady.reason,
		Terminals: slices.Clone(m.list.rows), Limit: m.maxSessions, KeptInBrowser: !m.list.keptNowhere,
	}, nil
}

// SetKeptInBrowser says whether a page may keep the last lines of each terminal in the
// browser, for a quick start. It may until told otherwise. The page has to obey it, as the
// whole page of web-terminal-ui does: it deletes what it has kept once it reads the list.
func (m *SessionManager) SetKeptInBrowser(may bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.list.keptNowhere == may {
		m.list.keptNowhere = !may
		m.movedLocked(true, false)
	}
}

// terminalsWatcher is one OnTerminals. Its fields are guarded by the manager's mu,
// and wake closes when it leaves the manager's set.
type terminalsWatcher struct {
	wake           chan struct{} // one slot
	list, messages bool
}

// OnTerminals calls f after the list changed (Terminals), the messages
// (TerminalMessages), or both, once everybody can read it. Call it before the first
// read, so that no change falls in between. What changes while f runs gives one more
// call. f runs on a goroutine of its own, so it holds up nobody, and a panic in it is
// logged and ends nothing.
//
// stop ends it: what changed until then is told, and stop returns when the last call
// of f has. f does not call it. Shutdown ends it in the same way and waits for none;
// what it takes down is no change, since the terminals are not gone for good.
func (m *SessionManager) OnTerminals(f func(list, messages bool)) (stop func()) {
	w := &terminalsWatcher{wake: make(chan struct{}, 1)}
	m.mu.Lock()
	m.list.watchers[w] = struct{}{}
	if m.closed {
		m.unwatchLocked(w)
	}
	m.mu.Unlock()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for range w.wake {
			m.mu.Lock()
			list, messages := w.list, w.messages
			w.list, w.messages = false, false
			m.mu.Unlock()
			if !list && !messages {
				continue // told with the call before
			}
			callback("on_terminals", func() { f(list, messages) }, func(attrs ...any) { m.logger.Error(callbackPanicked, attrs...) })
		}
	}()
	return func() {
		m.mu.Lock()
		m.unwatchLocked(w)
		m.mu.Unlock()
		<-ended
	}
}

func (m *SessionManager) unwatchLocked(w *terminalsWatcher) {
	if _, ok := m.list.watchers[w]; ok {
		delete(m.list.watchers, w)
		close(w.wake)
	}
}

// movedLocked tells the watchers. Caller holds m.mu.
func (m *SessionManager) movedLocked(list, messages bool) {
	for w := range m.list.watchers {
		w.list, w.messages = w.list || list, w.messages || messages
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// publishLocked makes the terminals of now the list. Every change of one calls it in
// the same hold of m.mu, so whoever was answered reads the change. Caller holds m.mu.
func (m *SessionManager) publishLocked() {
	if m.listedLocked() != nil {
		return
	}
	rows := make([]Terminal, len(m.order))
	for i, id := range m.order {
		rows[i] = m.terminalLocked(m.sessions[id])
	}
	if m.notReady == m.list.notReady && slices.Equal(rows, m.list.rows) {
		return
	}
	m.list.rows, m.list.notReady = rows, m.notReady
	m.movedLocked(true, false)
}

// waitLocked holds the list back or lets it go. Caller holds m.mu.
func (m *SessionManager) waitLocked(waiting, hostWaiting bool) {
	was := m.list.complete()
	m.list.waiting, m.list.hostWaiting = waiting, hostWaiting
	if m.list.complete() != was {
		m.idleSince = time.Now() // from here on a page can show what a restore brought back
		m.publishLocked()
		m.movedLocked(true, false)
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
		Busy: rec.cut.busy, Running: rowText(rec.cut.running),
	}
}

// maxRowRunes bounds each text of a row. A name is never longer.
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

const (
	messagesFor = time.Minute
	maxMessages = 100
)

// sayLocked keeps what the programs said in a sweep, after the list has the state it
// belongs to. Caller holds m.mu.
func (m *SessionManager) sayLocked(events []statusEvent, now time.Time) {
	before := m.list.last
	for i := range events {
		ev := &events[i]
		s := m.sessions[ev.ID]
		if s == nil {
			continue
		}
		if ev.Notification != "" {
			m.list.say(&TerminalMessage{At: now, ID: s.terminal, StatusSeq: ev.StatusSeq, Text: ev.Notification})
		}
		if len(ev.Sound) > 0 {
			notes := make([]vt.SoundNote, len(ev.Sound))
			for k, n := range ev.Sound {
				notes[k] = vt.SoundNote{Volume: n.Volume, Duration: n.Duration, Note: n.Note}
			}
			m.list.say(&TerminalMessage{At: now, ID: s.terminal, StatusSeq: ev.StatusSeq, Notes: notes})
		}
	}
	if m.list.last != before {
		m.movedLocked(false, true)
	}
}

func (l *terminalList) say(msg *TerminalMessage) {
	l.last++
	msg.Number = l.last
	l.messages = append(l.fresh(msg.At), *msg)
	if over := len(l.messages) - maxMessages; over > 0 {
		l.messages = slices.Delete(l.messages, 0, over)
	}
}

// fresh returns the messages that are not too old at now.
func (l *terminalList) fresh(now time.Time) []TerminalMessage {
	i := slices.IndexFunc(l.messages, func(m TerminalMessage) bool { return now.Sub(m.At) <= messagesFor })
	if i < 0 {
		return nil
	}
	return l.messages[i:]
}

// TerminalMessages returns what the programs said in the last minute.
func (m *SessionManager) TerminalMessages() (TerminalMessages, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return TerminalMessages{}, ErrManagerClosed
	}
	kept := slices.Clone(m.list.fresh(time.Now()))
	for i := range kept {
		kept[i].Notes = slices.Clone(kept[i].Notes)
	}
	return TerminalMessages{Run: m.list.run, Messages: kept, Last: m.list.last}, nil
}

// askReady asks the host why no terminal can be opened yet, nil when one can. No lock
// is held: ready is the host's code. One that panics counts as not ready, and one line
// has to do for it, since every sweep asks again.
func (m *SessionManager) askReady() *NotReady {
	if m.ready == nil {
		return nil
	}
	var why *NotReady
	callback("ready", func() { why = m.ready() }, func(attrs ...any) {
		m.mu.Lock()
		waiting := m.list.hostWaiting // as it said last
		m.mu.Unlock()
		why = &NotReady{Reason: NotReadyFailed, Message: notReadyMessage, Restoring: waiting}
		if !m.readyPanicked.Swap(true) {
			m.logger.Error(callbackPanicked, attrs...)
		}
	})
	if why == nil {
		return nil
	}
	own := *why
	if own.Message == "" && own.Restoring {
		own.Message = RestoringMessage
	}
	own.Message = rowText(cmp.Or(own.Message, notReadyMessage))
	switch own.Reason {
	case NotReadyInstalling, NotReadyRetrying, NotReadySettings, NotReadyFailed:
	default:
		own.Reason = NotReadyStarting
	}
	return &own
}

// readyLocked takes the answer of askReady into the list. Caller holds m.mu.
func (m *SessionManager) readyLocked(why *NotReady) {
	before, wasComplete := m.notReady, m.list.complete()
	m.notReady = unready{}
	if why != nil {
		m.notReady = unready{message: why.Message, reason: why.Reason}
	}
	m.waitLocked(m.list.waiting, why != nil && why.Restoring && !m.list.restoreBegan)
	if !wasComplete && !m.list.complete() && !m.list.restoreBegan && m.notReady != before {
		m.movedLocked(true, false) // a page reads again what the list waits for
	}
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
	for len(c.order) > 0 && now.Sub(c.at[c.order[0]].when) > closedFor {
		c.dropOldest()
	}
	t, ok := c.at[id]
	if !ok {
		t.when = now
		c.order = append(c.order, id)
	}
	t.gen = max(t.gen, gen)
	c.at[id] = t
	if len(c.order) > maxClosed {
		c.dropOldest()
	}
}

func (c *closedTerminals) dropOldest() {
	delete(c.at, c.order[0])
	c.order = slices.Delete(c.order, 0, 1)
}

func (c *closedTerminals) get(id TerminalID, now time.Time) (gen uint64, ok bool) {
	t, ok := c.at[id]
	return t.gen, ok && now.Sub(t.when) <= closedFor
}

// OpenTerminal opens a terminal under id, which the caller made, and returns it as the
// list has it, once it stands there. The same id again gives the same terminal, also while the
// first call is still under way or its program has ended. With ifNone and an id that
// names none, it opens one only when none lives, and returns the first living one
// otherwise. An id closed a short while ago gives ErrTerminalUnknown. While the host is
// not ready, or when terminals are opened too fast, it is refused with a RetryError; at
// the limit with ErrSessionLimit.
func (m *SessionManager) OpenTerminal(ctx context.Context, id TerminalID, ifNone bool) (Terminal, error) {
	if !id.Valid() {
		return Terminal{}, ErrTerminalID
	}
	for ctx.Err() == nil {
		opened, wait, err := m.tryOpen(id, ifNone, m.askReady())
		if err != nil || wait == nil {
			return opened, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	return Terminal{}, ctx.Err()
}

// tryOpen is one try: it opens the terminal or finds it, or gives the end of the open
// it has to wait for.
func (m *SessionManager) tryOpen(id TerminalID, ifNone bool, unready *NotReady) (opened Terminal, wait <-chan struct{}, err error) {
	_, err = m.createWith(CreateSpec{}, createByRoute, func(sid SessionID, _ *Handler) {
		opened = m.terminalLocked(m.sessions[sid])
	}, func() (TerminalID, error) {
		m.readyLocked(unready) // the list and this answer say the same
		m.publishLocked()
		if refused := m.admitLocked(id); refused != nil {
			return "", refused
		}
		var there *session
		if there, wait = m.openedLocked(id, ifNone); there != nil {
			opened = m.terminalLocked(there)
		}
		if there != nil || wait != nil {
			return "", errOpened
		}
		return id, notReadyError(unready)
	})
	if err != nil && !errors.Is(err, errOpened) {
		return Terminal{}, nil, m.openRefusal(err)
	}
	return opened, wait, nil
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
	return &RetryError{Err: ErrTerminalNotReady, Reason: why.Reason, Message: why.Message, After: cmp.Or(why.RetryAfter, notReadyRetry)}
}

// openRefusal is the gate's refusal in the words of a call for a terminal.
func (m *SessionManager) openRefusal(err error) error {
	switch {
	case errors.Is(err, errCreateRate):
		return &RetryError{Err: ErrTerminalRate, After: m.createEvery}
	case errors.Is(err, errRestoring):
		return &RetryError{Err: ErrTerminalsRestoring, Message: RestoringMessage, After: restoringRetry}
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

// takenLocked reports whether a terminal has id or is being opened under it. Caller
// holds m.mu.
func (m *SessionManager) takenLocked(id TerminalID) bool {
	return m.opening[id] != nil || m.byTerminalLocked(id) != nil
}

func (m *SessionManager) byTerminalLocked(id TerminalID) *session {
	for _, s := range m.sessions {
		if s.terminal == id {
			return s
		}
	}
	return nil
}

// CloseIdleTerminal is CloseTerminal for somebody who was not asked first: with
// ErrTerminalBusy the terminal goes on, because closing it now would cut something off
// (SessionInfo.Busy). It looks again itself, so it also sees what began since the last sweep.
func (m *SessionManager) CloseIdleTerminal(ctx context.Context, id TerminalID) (saved bool, err error) {
	if m.busyNow(id) {
		return false, ErrTerminalBusy
	}
	return m.CloseTerminal(ctx, id)
}

func (m *SessionManager) busyNow(id TerminalID) bool {
	m.mu.Lock()
	var h *Handler
	reporter, busy := 0, false
	for _, s := range m.sessions {
		if s.terminal == id {
			h = s.handler
			if tr := m.trackers[s.id]; tr != nil {
				reporter, busy = tr.reporter, tr.lastCut.busy
			}
			break
		}
	}
	m.mu.Unlock()
	if h == nil || busy {
		return busy
	}
	if exited, _ := h.exitOutcome(); exited {
		return false
	}
	front := h.probeAutoTitle(true).front
	return front != 0 && front != reporter
}

// CloseTerminal ends a terminal. saved reports whether the saved set is without it,
// so that a restart cannot bring it back; a repeat says it again. ErrTerminalUnknown
// means that it is gone, from the saved set too, and that a late open under id will
// not bring it back.
func (m *SessionManager) CloseTerminal(ctx context.Context, id TerminalID) (saved bool, err error) {
	if !id.Valid() {
		return false, ErrTerminalID
	}
	for ctx.Err() == nil {
		end, gen, wait, err := m.closeTerminal(id)
		if end != nil {
			end()
		}
		switch {
		case err != nil && !errors.Is(err, ErrTerminalUnknown):
			return false, err
		case wait == nil:
			saved := m.saver.awaitSaved(ctx, gen)
			if !saved {
				err = nil // not gone for good
			}
			return saved, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	return false, ctx.Err()
}

// closeTerminal is one try: it takes the terminal out, whose processes the caller then
// ends with end, or says that it is gone, or gives the end of the open it has to wait
// for. gen is the save without the terminal.
func (m *SessionManager) closeTerminal(id TerminalID) (end func(), gen uint64, wait <-chan struct{}, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listedLocked(); err != nil {
		return nil, 0, nil, err
	}
	s, wait := m.openedLocked(id, false)
	switch {
	case s != nil:
		ending, removed := m.removeLocked(s)
		return func() { m.endRemoved(s, ending) }, removed, nil, nil
	case wait != nil:
		return nil, 0, wait, nil
	}
	now := time.Now()
	gen, known := m.list.closed.get(id, now)
	switch {
	case m.restore.forget(id):
		gen = m.saver.changed()
	case !known:
		gen = m.saver.newest() // an older one may hold the terminal
	}
	m.list.closed.add(id, gen, now)
	return nil, gen, nil, ErrTerminalUnknown
}

// CheckTerminal says why no connection to the terminal can be opened, nil when one can.
func (m *SessionManager) CheckTerminal(id TerminalID) error {
	if !id.Valid() {
		return ErrTerminalID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listedLocked(); err != nil {
		return err
	}
	if m.byTerminalLocked(id) == nil {
		return ErrTerminalUnknown
	}
	return nil
}

// ServeTerminal attaches the WebSocket that r asks for to the terminal and returns when
// it is over. It is what WebSocketHandler does for a session id, for a caller that has
// asked CheckTerminal. It checks no origin, so mount it behind a gate that does: a page
// of another website could otherwise type into the terminal.
func (m *SessionManager) ServeTerminal(w http.ResponseWriter, r *http.Request, id TerminalID) {
	r = r.WithContext(context.WithValue(r.Context(), originCheckedKey{}, true))
	m.serveSession(w, r, func() *session { return m.byTerminalLocked(id) })
}

// change runs f on the terminal under the lock and gives the list what it changed.
func (m *SessionManager) change(id TerminalID, f func(*session) error) error {
	if !id.Valid() {
		return ErrTerminalID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listedLocked(); err != nil {
		return err
	}
	s := m.byTerminalLocked(id)
	if s == nil {
		return ErrTerminalUnknown
	}
	if err := f(s); err != nil {
		return err
	}
	m.publishLocked()
	return nil
}

// NameTerminal sets the name a person gave the terminal, which goes before every
// other title; "" gives the automatic title back.
func (m *SessionManager) NameTerminal(id TerminalID, name string) error {
	return m.change(id, func(s *session) error {
		s.pinnedTitle = sanitizeTitle(name, maxPinnedTitleRunes)
		m.saver.changed()
		return nil
	})
}

// HintTerminal sets a client's guess at a title, shown while there is neither a name
// nor a title of the program.
func (m *SessionManager) HintTerminal(id TerminalID, hint string) error {
	return m.change(id, func(s *session) error {
		s.clientTitle = sanitizeTitle(hint, maxClientTitleRunes)
		return nil
	})
}

// SeenTerminal says that somebody has seen the terminal up to seq of program
// (Terminal.StatusSeq). The mark only rises, never past the newest occurrence; for
// another program than today's it changes nothing.
func (m *SessionManager) SeenTerminal(id TerminalID, program string, seq uint64) error {
	return m.change(id, func(s *session) error {
		if tr := m.trackers[s.id]; tr != nil && program == s.program {
			tr.seenSeq = max(tr.seenSeq, min(seq, tr.statusSeq))
		}
		return nil
	})
}

// MoveTerminal puts the terminal in front of another one, or last when before is "".
// It is one move and not the whole order, so two moves on two devices both count.
func (m *SessionManager) MoveTerminal(id, before TerminalID) error {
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
