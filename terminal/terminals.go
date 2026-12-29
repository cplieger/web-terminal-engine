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

// derivedTerminalID is the id of a stored entry that has none.
func derivedTerminalID(index int, alias string) TerminalID {
	sum := sha256.Sum256(fmt.Appendf(nil, "terminal %d %s", index, alias))
	return TerminalID(aliasEncoding.EncodeToString(sum[:terminalIDLen*5/8]))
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

// Terminal is one terminal as the list shows it to somebody who may see the tabs.
// Its position is its place in the list.
type Terminal struct {
	CreatedAt time.Time `json:"created_at"`
	// Progress is a percentage, 0 to 100, absent while the program reports none.
	Progress *int       `json:"progress,omitempty"`
	ID       TerminalID `json:"id"`
	// Alias is the name in the page's address (SessionInfo.Alias). It can change and
	// pass to another terminal, so it finds a terminal and never says which one a row is.
	Alias string `json:"alias"`
	// Program names the process StatusSeq and SeenSeq count for. A restart gives the
	// terminal another one, and both begin anew.
	Program string `json:"program"`
	Title   string `json:"title"` // what to show: the name, else the program's title, the hint or the command
	Name    string `json:"name"`  // what a person called it, "" for none
	Hint    string `json:"hint"`  // a client's guess at a title, "" for none
	Status  string `json:"status"`
	// EndReason is the reason of a StatusEnded terminal, an EndReason* code.
	EndReason string `json:"end_reason,omitempty"`
	// Activity and ActivityCount are what goes on beside the status (SessionActivity).
	Activity      string `json:"activity,omitempty"`
	ActivityCount int    `json:"activity_count,omitempty"`
	StatusSeq     uint64 `json:"status_seq"` // rises with each occurrence of a status
	SeenSeq       uint64 `json:"seen_seq"`   // the highest StatusSeq somebody has seen
	// ReportsActivity is whether the program has ever reported its state.
	ReportsActivity bool `json:"reports_activity"`
}

// same reports whether both show the same.
func (t Terminal) same(o Terminal) bool {
	p, q := t.Progress, o.Progress
	t.Progress, o.Progress = nil, nil
	return t == o && (p == nil) == (q == nil) && (p == nil || *p == *q)
}

// Stand says which state of the list a change stands in. Every change raises Rev by
// one, under one lock; Run is made anew when the server starts, and Rev with it.
type Stand struct {
	Run string `json:"run"`
	Rev uint64 `json:"rev"`
}

// Terminals is the whole list at one moment, in the order every page shows.
type Terminals struct {
	Stand
	// NotReady says why no terminal can be opened yet (WithReady), "" when one can.
	NotReady  string     `json:"not_ready,omitempty"`
	Terminals []Terminal `json:"terminals"`
}

// TerminalsChange is what the step to its Rev changed.
type TerminalsChange struct {
	// NotReady is the new Terminals.NotReady, absent when that did not change.
	NotReady *string `json:"not_ready,omitempty"`
	Stand
	Changed []Terminal   `json:"changed,omitempty"` // each whole
	Gone    []TerminalID `json:"gone,omitempty"`
	// Order is the new order of all, absent when neither it nor the set changed.
	Order []TerminalID `json:"order,omitempty"`
}

// TerminalNotice is a message of the program (OSC 9), sent once and never again. Its
// text is the program's own, for those who may read the screen.
type TerminalNotice struct { //nolint:revive // beside Terminal
	ID   TerminalID `json:"id"`
	Text string     `json:"text"`
}

// TerminalSound is what the program asked to be played (DECPS), sent once.
type TerminalSound struct { //nolint:revive // beside Terminal
	ID    TerminalID      `json:"id"`
	Notes []soundNoteJSON `json:"notes"`
}

// TerminalsEvent is one step for a follower; exactly one of its parts is set.
type TerminalsEvent struct {
	// Waiting is the reason why the list is not complete yet, while saved terminals
	// come back. A List follows.
	Waiting *string
	List    *Terminals // replaces all that came before
	Change  *TerminalsChange
	Notice  *TerminalNotice
	Sound   *TerminalSound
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

// terminalList is the list as it was last given out. Guarded by the manager's mu.
type terminalList struct {
	rows      map[TerminalID]Terminal
	followers map[int]func(TerminalsEvent)
	closed    closedTerminals
	run       string
	notReady  string
	order     []TerminalID
	rev       uint64
	follower  int
	// waiting holds the list back: a pending or running restore, or a host that has
	// not been asked yet or says it still has to restore.
	waiting, hostWaiting bool
}

func newTerminalList(waiting, hostWaiting bool) terminalList {
	return terminalList{
		run: string(NewTerminalID()), rows: map[TerminalID]Terminal{},
		followers: map[int]func(TerminalsEvent){}, waiting: waiting, hostWaiting: hostWaiting,
	}
}

func (l *terminalList) complete() bool { return !l.waiting && !l.hostWaiting }

func (l *terminalList) stand() Stand { return Stand{Run: l.run, Rev: l.rev} }

func (l *terminalList) send(ev *TerminalsEvent) {
	for _, f := range l.followers {
		f(*ev)
	}
}

// Terminals returns the whole list, or ErrTerminalsRestoring until it is complete.
func (m *SessionManager) Terminals() (Terminals, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.list.complete() {
		return Terminals{}, ErrTerminalsRestoring
	}
	m.publishLocked()
	return m.list.whole(), nil
}

func (l *terminalList) whole() Terminals {
	rows := make([]Terminal, len(l.order))
	for i, id := range l.order {
		rows[i] = l.rows[id]
	}
	return Terminals{Stand: l.stand(), NotReady: l.notReady, Terminals: rows}
}

// FollowTerminals gives f the list as it stands and then every step, in order and
// without a gap, until stop is called. f runs under the manager's lock: it must
// return at once, a full queue of its own included, and must not call the manager.
func (m *SessionManager) FollowTerminals(f func(TerminalsEvent)) (stop func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.list.complete() {
		m.publishLocked()
		all := m.list.whole()
		f(TerminalsEvent{List: &all})
	} else {
		f(TerminalsEvent{Waiting: new(RestoringMessage)})
	}
	m.list.follower++
	n := m.list.follower
	m.list.followers[n] = f
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.list.followers, n)
	}
}

// publishLocked gives out what changed since the last time as one step. Every
// change of the list calls it in the same hold of m.mu, so the steps go out in the
// order of their numbers. Caller holds m.mu.
func (m *SessionManager) publishLocked() {
	l := &m.list
	if !l.complete() {
		return
	}
	step := TerminalsChange{}
	order := make([]TerminalID, 0, len(m.order))
	rows := make(map[TerminalID]Terminal, len(m.order))
	for _, id := range m.order {
		s := m.sessions[id]
		row := m.terminalLocked(s)
		rows[s.terminal] = row
		order = append(order, s.terminal)
		if old, ok := l.rows[s.terminal]; !ok || !row.same(old) {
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
		return
	}
	l.rows, l.order, l.notReady = rows, order, m.notReady
	l.rev++
	step.Stand = l.stand()
	l.send(&TerminalsEvent{Change: &step})
}

// waitLocked holds the list back or lets it go. Going back to waiting says so, and
// the end of it gives out the whole list. Caller holds m.mu.
func (m *SessionManager) waitLocked(waiting, hostWaiting bool) {
	l := &m.list
	was := l.complete()
	l.waiting, l.hostWaiting = waiting, hostWaiting
	switch now := l.complete(); {
	case was && !now:
		l.send(&TerminalsEvent{Waiting: new(RestoringMessage)})
	case now && !was:
		// Followers get the list and not the step to it.
		followers := l.followers
		l.followers = nil
		m.publishLocked()
		l.followers = followers
		all := l.whole()
		l.send(&TerminalsEvent{List: &all})
	}
}

// terminalLocked is s as the list shows it, from the record the last sweep
// committed. Caller holds m.mu.
func (m *SessionManager) terminalLocked(s *session) Terminal {
	rec := committedOf(m.trackers[s.id])
	t := Terminal{
		ID: s.terminal, Alias: s.alias, Program: s.program, CreatedAt: s.createdAt,
		Title: rowText(effectiveTitle(&titleSources{pinned: s.pinnedTitle, osc: rec.oscTitle, client: s.clientTitle, auto: s.autoTitle})),
		Name:  s.pinnedTitle, Hint: rowText(s.clientTitle),
		Status: rec.status, Activity: rec.activity, ActivityCount: rec.activityCount,
		StatusSeq: rec.statusSeq, SeenSeq: rec.seenSeq, ReportsActivity: rec.reports,
	}
	if rec.progressValue != progressAbsent {
		t.Progress = new(rec.progressValue)
	}
	if reason := s.handler.exitReason(); reason != "" { // takes no lock of the handler
		t.Status, t.EndReason = StatusEnded, reason
	}
	return t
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

// living reports whether t's process runs or is still to start.
func (t *Terminal) living() bool {
	return t.Status != StatusExited && t.Status != StatusCrashed && t.Status != StatusEnded
}

// closedTerminals remembers ids for a while after their terminal is gone, so that a
// late repeat of the call that opened one does not bring it back.
type closedTerminals struct {
	at    map[TerminalID]time.Time
	order []TerminalID // oldest first
}

const (
	closedFor = 10 * time.Minute
	maxClosed = 1000
)

func (c *closedTerminals) add(id TerminalID, now time.Time) {
	if c.at == nil {
		c.at = map[TerminalID]time.Time{}
	}
	if _, ok := c.at[id]; !ok {
		c.order = append(c.order, id)
	}
	c.at[id] = now
	for len(c.order) > maxClosed || (len(c.order) > 0 && now.Sub(c.at[c.order[0]]) > closedFor) {
		delete(c.at, c.order[0])
		c.order = slices.Delete(c.order, 0, 1)
	}
}

func (c *closedTerminals) has(id TerminalID, now time.Time) bool {
	at, ok := c.at[id]
	return ok && now.Sub(at) <= closedFor
}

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

// What a RetryError wraps.
var (
	ErrTerminalNotReady = errors.New("terminal: no terminal can be opened yet")
	ErrTerminalRate     = errors.New("terminal: terminals are opened too fast")
)

// askReady asks the host for the list: why no terminal can be opened yet, and
// whether it still has to restore. No lock is held: ready is the host's code.
func (m *SessionManager) askReady() (notReady string, restoring bool) {
	if m.ready == nil {
		return "", false
	}
	why := m.ready()
	if why == nil {
		return "", false
	}
	return cmp.Or(why.Message, notReadyMessage), why.Restoring
}

// OpenTerminal opens a terminal under id, which the caller made, and returns once it
// stands in the list. The same id again gives the same terminal, also while the
// first call is still under way. With ifNone it opens one only when none lives, and
// returns the first living one otherwise. An id closed a short while ago gives
// ErrTerminalUnknown. While the host is not ready, or when terminals are opened too
// fast, it is refused with a RetryError; at the limit with ErrSessionLimit.
func (m *SessionManager) OpenTerminal(ctx context.Context, id TerminalID, ifNone bool) (opened TerminalID, stand Stand, err error) {
	if !id.Valid() {
		return "", Stand{}, ErrTerminalID
	}
	var unready *NotReady
	if m.ready != nil {
		unready = m.ready()
	}
	for {
		var there *session
		var wait <-chan struct{}
		_, err := m.createWith(CreateSpec{}, createByRoute, nil, func() (TerminalID, error) {
			if !m.list.complete() {
				return "", ErrTerminalsRestoring
			}
			there, wait = m.openedLocked(id, ifNone)
			if there != nil || wait != nil {
				return "", errOpened
			}
			return id, m.admitLocked(id, unready)
		})
		switch {
		case err == nil:
			return id, m.stand(), nil
		case !errors.Is(err, errOpened):
			return "", Stand{}, m.openRefusal(err)
		case there != nil:
			return there.terminal, m.stand(), nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return "", Stand{}, ctx.Err()
		}
	}
}

// admitLocked says why no terminal may be opened under id, nil when one may; the
// gate every create passes comes after it. Caller holds m.mu.
func (m *SessionManager) admitLocked(id TerminalID, unready *NotReady) error {
	switch {
	case m.list.closed.has(id, time.Now()):
		return ErrTerminalUnknown
	case unready != nil:
		return &RetryError{
			Err: ErrTerminalNotReady, Message: cmp.Or(unready.Message, notReadyMessage),
			After: cmp.Or(unready.RetryAfter, notReadyRetry),
		}
	}
	return nil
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

// errOpened ends an open that found its terminal, or another call opening it.
var errOpened = errors.New("terminal: opened already")

// openedLocked returns the terminal an open under id gives without opening one, or
// the end of the call it has to wait for. Caller holds m.mu.
func (m *SessionManager) openedLocked(id TerminalID, ifNone bool) (there *session, wait <-chan struct{}) {
	if s := m.byTerminalLocked(id); s != nil {
		return s, nil
	}
	if ch, ok := m.opening[id]; ok {
		return nil, ch
	}
	if !ifNone {
		return nil, nil
	}
	for _, sid := range m.order {
		s := m.sessions[sid]
		if row := m.terminalLocked(s); row.living() {
			return s, nil
		}
	}
	for ch := range maps.Values(m.opening) {
		return nil, ch
	}
	return nil, nil
}

// restoredIDLocked is a stored entry's id, or "" for a new one when it has none or a
// terminal opened before the restore holds it. Caller holds m.mu.
func (m *SessionManager) restoredIDLocked(id TerminalID) TerminalID {
	if _, taken := m.opening[id]; taken || m.byTerminalLocked(id) != nil {
		return ""
	}
	return id
}

// sendOnceLocked gives the messages and sounds of a sweep to the followers, after the
// step with the status they belong to. Caller holds m.mu.
func (m *SessionManager) sendOnceLocked(events []statusEvent) {
	if !m.list.complete() {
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
			m.list.send(&TerminalsEvent{Sound: &TerminalSound{ID: s.terminal, Notes: ev.Sound}})
		}
	}
}

func (m *SessionManager) byTerminalLocked(id TerminalID) *session {
	for _, s := range m.sessions {
		if s.terminal == id {
			return s
		}
	}
	return nil
}

func (m *SessionManager) stand() Stand {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list.stand()
}

// CloseTerminal ends a terminal. saved reports whether the saved set is without it,
// so that a restart cannot bring it back. ErrTerminalUnknown means that it is gone
// already, and that a late open under id will not bring it back.
func (m *SessionManager) CloseTerminal(ctx context.Context, id TerminalID) (stand Stand, saved bool, err error) {
	if !id.Valid() {
		return Stand{}, false, ErrTerminalID
	}
	for {
		m.mu.Lock()
		if !m.list.complete() {
			m.mu.Unlock()
			return Stand{}, false, ErrTerminalsRestoring
		}
		s, ch := m.openedLocked(id, false)
		if s == nil && ch == nil {
			m.list.closed.add(id, time.Now())
			m.mu.Unlock()
			return Stand{}, false, ErrTerminalUnknown
		}
		m.mu.Unlock()
		if s != nil {
			if ok, gen := m.closeSession(s.id); ok {
				return m.stand(), m.saver.awaitSaved(ctx, gen), nil
			}
			continue // another call closed it in between
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return Stand{}, false, ctx.Err()
		}
	}
}

// change runs f on the terminal under the lock and gives out what it changed.
func (m *SessionManager) change(id TerminalID, f func(*session) error) (Stand, error) {
	if !id.Valid() {
		return Stand{}, ErrTerminalID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.list.complete() {
		return Stand{}, ErrTerminalsRestoring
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
