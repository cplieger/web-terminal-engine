package terminal

// SessionManager runs independent PTY sessions, each a *Handler, behind one set
// of HTTP handlers. Plain PTYs, not tmux: a TUI under tmux collides on the
// prefix key and mouse passthrough, and the server already outlives every
// client socket.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/core/ratelimit"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpserver/v3"
)

// SessionID identifies one session: the value Create mints (128-bit
// crypto-random hex), the key /ws?session=<id> routes by, and the resume id.
// The type prevents transposing it with another string; it is not validation.
// An id from a request is attacker-chosen until a manager lookup finds it:
// bound it with LogID before logging, and never join it into a path. On the
// wire it is a plain JSON string.
type SessionID string

// SessionInfo is the public description of one session, returned by List and
// carried on the status stream. Its three title fields are not interchangeable:
//   - Title is the resolved display title (effectiveTitle), what a consumer renders.
//   - PinnedTitle is the user's name, set and cleared only by a human action.
//   - ClientTitle is an automatic title a client computed and asked the server to
//     remember (for example a session's first submitted line); not user-authored.
type SessionInfo struct {
	CreatedAt time.Time `json:"createdAt"`
	// ProgramResume is the session's OSC 7577 record (Handler.ProgramResume),
	// a copy; nil when it holds none. Never on the wire: a record is a
	// command line, and may carry secrets.
	ProgramResume *ProgramResume `json:"-"`
	// Terminal is the session's public id for its whole life, a restart included.
	Terminal TerminalID `json:"-"`
	ID       SessionID  `json:"id"`    // see SessionID
	Title    string     `json:"title"` // resolved display title (effectiveTitle)
	// Alias is the session's short public name, safe to show in a URL: 1 to 64
	// characters of [A-Za-z0-9_-], unique among live sessions, and NOT a
	// capability (nothing attaches with it; only ID does). The manager mints a
	// random 8-character one at create; a host may replace it with
	// SetSessionAlias.
	Alias string `json:"alias"`
	// ClientTitle is the raw stored client-derived title, exposed alongside
	// Title so a consumer can read the pushed label directly (bypassing the
	// precedence baked into Title) — used by an input-title UI that treats a
	// program's OSC window title as unreliable.
	ClientTitle string `json:"clientTitle"`
	// PinnedTitle is the user's explicit name (PUT or DELETE
	// /api/sessions/{id}/pinned-title), which outranks every source in Title;
	// exposed raw so a UI can tell that a pin exists.
	PinnedTitle string `json:"pinnedTitle"`
	Status      string `json:"status"` // a Status* value, or any status WithStatusClassifier returned
	// EndReason is the 4001 close reason of a StatusEnded session, an
	// EndReason* code, empty for every other status.
	EndReason string `json:"endReason,omitempty"`
	// Activity is the session's SECONDARY activity state ("" when none), carried
	// beside Status and never merged into it. See SessionActivity.
	Activity string `json:"activity"`
	// Order is the session's 0-based, dense, unique position in the display
	// order every viewer shares. Sort by this field: a consumer merging the REST
	// list with the status stream sees neither sequence intact.
	Order int `json:"order"`
	// ActivityCount is how many sources produced Activity: >= 1 whenever Activity
	// is non-empty, 0 when it is empty or the host does not count.
	ActivityCount int `json:"activityCount"`
	// StatusSeq numbers the occurrence of the session's status. A sweep raises it
	// by one when it emits a changed status, a status a classified notification
	// latched since the last sweep, or an input, done or failed status after an
	// OSC 7501 report since then created a record, changed one's state or kind, or
	// cleared one, and so changed which record the status came from, or its state
	// or kind, at that report. A report keeping a record's state and kind raises
	// it only by changing the status. It never falls for one id; 0, absent on the
	// wire, means nothing numbered yet.
	StatusSeq uint64 `json:"statusSeq,omitempty"`
	// SeenSeq is the highest StatusSeq any reader acknowledged through
	// PUT /api/sessions/{id}/seen. It never falls for one id and never exceeds
	// StatusSeq; a status that calls for attention is unread while
	// StatusSeq > SeenSeq.
	SeenSeq uint64 `json:"seenSeq,omitempty"`
	// Running names the program in front of the session's own, such as "make" in
	// a shell, while Busy is true because of it. It is untrusted text, and ""
	// where its name cannot be read.
	Running string `json:"running,omitempty"`
	// Busy is whether closing the session now would cut something off: its
	// program says that it works, something goes on beside it, or another program
	// runs in front that does not say by itself that it waits. A page asks before
	// it closes such a session. A job in the background is not seen.
	Busy            bool `json:"busy"`
	ReportsActivity bool `json:"reportsActivity"`
}

// Session status values. The manager derives them from process liveness and
// the program's own report: OSC 7501 program status once the program sends
// one, until a RIS; OSC 9;4 progress otherwise. Each value's comment names its
// built-in protocol mapping; a consumer's classifier may latch any status
// string, one of these or not, from an OSC 9 notification
// (WithStatusClassifier). Raw output activity is deliberately NOT an input;
// computeStatus (events.go) states why.
const (
	StatusWorking = "working" // OSC 7501 working, or OSC 9;4 progress active (state 1 or 3)
	StatusIdle    = "idle"    // at rest: OSC 7501 idle or no record, or no progress state and no latch (also the new-session default)
	StatusInput   = "input"   // blocked awaiting user action: OSC 7501 blocked, or latched from a notification
	StatusDone    = "done"    // a turn completed: OSC 7501 done, or latched from a notification
	StatusExited  = "exited"  // the process has exited
	// StatusCrashed is a non-zero exit or an unrequested terminating signal;
	// an exit the server caused is StatusExited. crashedExit owns the boundary.
	StatusCrashed = "crashed"
	// StatusEnded is a session that ended before its process started: the
	// start failed, or the input queued before it passed its cap. EndReason
	// says which. It stays listed until a DELETE, the idle reaper or Shutdown
	// removes it, so every client learns the end from the list alone.
	StatusEnded = "ended"
	// StatusFailed is OSC 7501 error, or OSC 9;4 progress state 2: the program
	// reported an error state (with a percentage, or indeterminate when pr is
	// omitted). It PERSISTS until the program changes it — it is a state, not
	// an event, so no timeout and no output activity clears it.
	StatusFailed = "failed"
	// StatusWarning is OSC 9;4 state 4: paused in ConEmu and iTerm2, the
	// yellow warning bar in Windows Terminal.
	// Persists like StatusFailed; after an OSC 7501 report, only RIS re-enables it.
	StatusWarning = "warning"
)

// The EndReason of a StatusEnded session, and the 4001 close reason its
// sockets get. Each is a code, never text to show: a client words the end in
// its own language. web/error-codes.json lists them for the npm package.
const (
	// EndReasonStartFailed is a process that failed to start.
	EndReasonStartFailed = "start_failed"
	// EndReasonInputOverflow is input queued before the process started that
	// passed 64 KiB, one client message.
	EndReasonInputOverflow = "input_overflow"
)

// Secondary activity states: a host-reported background activity that OUTLIVES
// the turn, orthogonal to Status. Generic on purpose — the engine has no concept
// of what produces one.
const (
	ActivityWorking = "working" // a background task is running
	ActivityWaiting = "waiting" // stopped and resumable; nobody is being asked
	ActivityInput   = "input"   // a background task is blocked on the user
)

// SessionActivity is a session's secondary activity: the folded state ("" for
// none) and how many sources produced it (0 when the host does not count).
// Count is >= 1 whenever State is non-empty.
type SessionActivity struct {
	State string
	Count int
}

// ManagerOption configures a SessionManager.
type ManagerOption func(*managerConfig)

type managerConfig struct {
	logger       *slog.Logger
	originPolicy *OriginPolicy
	errs         ErrorResponder
	classifier   func(string) (string, bool)
	activity     func(SessionID) SessionActivity
	save         func(context.Context, SessionSet) error
	saveResume   func(SessionInfo) string
	pending      *SessionSet
	ready        func() *NotReady
	idleWindow   time.Duration
	createEvery  time.Duration
	createBurst  int
	maxSessions  int
}

// MaxSessionsEnvVar names the environment variable an operator sets to change
// how many sessions the server keeps open. The engine reads no environment: a
// server parses it and passes the value to WithMaxSessions.
const MaxSessionsEnvVar = "MAX_SESSIONS"

// DefaultMaxSessions is the session limit of a manager without WithMaxSessions:
// far more tabs than one person keeps, and few enough that a page or a script
// gone wrong does not fill the host with shells.
const DefaultMaxSessions = 50

// WithMaxSessions sets how many sessions the manager keeps at once; 0 or less
// means no limit. A session counts from the start of its create until it is
// closed and its processes are gone, so neither many creates at once nor a quick
// close and create passes the limit. One whose program has ended counts until it
// is closed, as its tab and its history stay. Past the limit Create and CreateWith
// return ErrSessionLimit and the create route answers 409 session_limit.
// RestoreSessionSet restores every entry all the same: the limit stops new
// sessions, it takes none away. SetMaxSessions changes it later.
func WithMaxSessions(n int) ManagerOption {
	return func(c *managerConfig) { c.maxSessions = max(n, 0) }
}

// WithIdleReaper enables the ownership-keyed idle reaper: when no client (WS,
// status stream or PageOpen) has been connected to the manager for d, all sessions are
// reaped (the operator's browser closed without deleting them). Zero (the
// default) disables reaping. This is keyed on client presence, not on a
// per-session socket, so a backgrounded tab with no live socket is not reaped
// while any client of the same browser is still connected. While a restore is pending or
// runs, nothing is reaped, and the time counts from its end. SetIdleReaper changes d later.
func WithIdleReaper(d time.Duration) ManagerOption {
	return func(c *managerConfig) { c.idleWindow = d }
}

// WithManagerLogger sets the logger. A nil logger discards output.
func WithManagerLogger(l *slog.Logger) ManagerOption {
	return func(c *managerConfig) { c.logger = l }
}

// WithManagerOriginPolicy widens the browser origins allowed to reach the
// manager's WebSocket, REST and status-stream routes beyond same-origin. It
// sends no CORS header, so a page of an added origin reads a REST answer only
// when the consumer's own middleware sends one. Pass the same policy the
// per-session handlers get via WithOriginPolicy: the manager owns the
// unknown-session upgrade (the one that answers close code 4004), so a policy
// set on only one of the two leaves a widened origin working for a live session
// and failing for a reaped one. A nil policy (the default) means same-origin
// only.
func WithManagerOriginPolicy(p *OriginPolicy) ManagerOption {
	return func(c *managerConfig) { c.originPolicy = p }
}

// WithStatusClassifier maps an OSC 9 notification message to a session status
// (ok=false ignores it), typically input or done, though any status it returns
// latches as given. Without one, status comes from the program's OSC 7501 or
// OSC 9;4 reports and process liveness only. A classified status latches
// until the program supersedes it: while it has sent no OSC 7501 report since
// the last RIS, an OSC 9;4 state 1, 2 or 3; otherwise an OSC 7501 report that
// changes its status (vt.ProgramStatus.Seq rises), never one that repeats it.
// A newer classified notification replaces it. fn runs on the status sweep with
// no lock of the engine held, so it may call the manager; while it runs, no
// session's status moves. A panic in fn is logged and ignores the notification.
func WithStatusClassifier(fn func(notification string) (status string, ok bool)) ManagerOption {
	return func(c *managerConfig) { c.classifier = fn }
}

// WithSessionActivity supplies a per-session SECONDARY activity state, carried
// to clients beside Status and never merged into it. The engine PULLS: fn is
// called once per session on each status sweep, and List and a new SSE
// subscriber's initial sync carry the value the last sweep read. fn must be
// SAFE FOR CONCURRENT USE with the host's own writers, must not block and must
// not perform I/O. Return the zero SessionActivity for a session with none;
// unset (the default) leaves every session's activity empty.
func WithSessionActivity(fn func(id SessionID) SessionActivity) ManagerOption {
	return func(c *managerConfig) { c.activity = fn }
}

// Field order is pointer-scan optimal (govet fieldalignment): the struct ends
// with string fields, whose trailing length word is a scalar, so the GC's
// pointer-scan range stops before the tail. Ending with the *Handler pointer
// instead would extend that range by a word.
type session struct {
	createdAt   time.Time
	handler     *Handler
	id          SessionID
	terminal    TerminalID
	program     string // Terminal.Program
	alias       string // public URL name; see SessionInfo.Alias
	clientTitle string // client-derived automatic title, below the OSC title
	pinnedTitle string // the user's explicit name; outranks every automatic source
	// autoTitle is written only by confirmAutoTitle, and set to the command
	// basename at Create so a List before the first sweep still answers.
	autoTitle string
}

// titleSources is the four inputs effectiveTitle resolves. A struct rather than
// four positional strings: they are all the same type, three of them are
// title-shaped, and a swapped pair at a call site would silently invert the
// precedence while every unit test of effectiveTitle itself still passed.
type titleSources struct {
	pinned string // the user's explicit name
	osc    string // the program's OSC 0/2 window title
	client string // a client-derived automatic title we were asked to remember
	auto   string // the server's own inference (foreground process / cwd / command)
}

// effectiveTitle combines a session's title sources in precedence order:
// explicit beats inferred. The user's pinned name wins outright; then the live
// OSC window title; then a client-derived title; then the server's own
// inference. The last two compete for real: a host can push a client title
// for a program that may set no OSC title at all. Pure, so no caller nests the
// sweep's handler lock (the OSC title) inside m.mu (the stored titles).
func effectiveTitle(src *titleSources) string {
	if src.pinned != "" {
		return src.pinned
	}
	if src.osc != "" {
		return src.osc
	}
	if src.client != "" {
		return src.client
	}
	return src.auto
}

// SessionManager maps session ids to PTY-backed handlers and serves the
// terminal WebSocket, the REST session API, and (see events.go) the status
// stream. Safe for concurrent use.
type SessionManager struct {
	factory      func(id SessionID) *Handler
	logger       *slog.Logger
	originPolicy *OriginPolicy
	errs         ErrorResponder
	sessions     map[SessionID]*session
	trackers     map[SessionID]*statusTracker
	subs         map[*subQueue]struct{}
	classifier   func(string) (string, bool)
	// activityPanicked is set once activity's first panic is logged.
	activityPanicked atomic.Bool
	readyPanicked    atomic.Bool // the same for ready
	// activity is the consumer's source (nil when unset). Set once in
	// NewSessionManager and never mutated, which is what makes the lock-free read
	// in diffStatuses phase 2 safe.
	activity     func(SessionID) SessionActivity
	reaperCancel context.CancelFunc
	sweepCancel  context.CancelFunc
	// saver is nil without WithSessionSetSave.
	saver *sessionSaver
	// shutdown is the first Shutdown's run, which every later call shares.
	// Guarded by mu.
	shutdown *shutdownRun
	// restore is the running or early-stopped RestoreSessionSet's progress,
	// nil otherwise. Guarded by mu.
	restore *restoreProgress
	// ending holds the teardown of every session that is not in the set and may
	// still run: one closed or reaped, or a create that has not inserted yet.
	// Finished ones go at the next trackLocked. Guarded by mu.
	ending []*teardown
	// loopsDone closes once reapLoop and sweepLoop have both returned, so
	// Shutdown can wait for the manager's OWN goroutines and not only for its
	// sessions'. Derived from m.wg by an observer started in NewSessionManager
	// after sweepLoop is counted.
	loopsDone chan struct{}
	idleSince time.Time
	// order holds exactly the keys of sessions; every site that changes the
	// set (Create, Close, the reaper, Shutdown) must update it.
	order  []SessionID
	layout PaneLayout
	// opening holds each create that has not inserted yet, by its terminal's id.
	opening map[TerminalID]*building
	list    terminalList
	// notReady is what ready said at the last sweep, its zero for ready.
	notReady      unready
	wg            sync.WaitGroup
	mu            sync.Mutex
	subsMu        sync.Mutex
	ready         func() *NotReady  // WithReady
	creates       *ratelimit.Bucket // WithCreateRate; nil is no limit
	createEvery   time.Duration
	idleMoved     chan struct{} // one slot: SetIdleReaper wakes reapLoop
	idleWindow    time.Duration // guarded by mu; 0 is no reaper
	maxSessions   int           // guarded by mu; 0 is no limit
	activeClients int
	// orderGen and layoutGen count successful CLIENT writes (SetSessionOrder,
	// SetPaneLayout) and nothing else: RestoreSessionSet compares them to tell
	// an arrangement a client chose during the restore, which wins, from its own.
	orderGen  uint64
	layoutGen uint64
	// closed is set by Shutdown in the block that empties the set; createWith
	// refuses after it so no process starts into a manager nothing tears down.
	closed bool
	// restoring is true while RestoreSessionSet runs; create and the layout read
	// answer 503 meanwhile.
	restoring bool
}

// NewSessionManager returns a manager that builds each session's handler with
// factory (called with the new session id, so the factory can scope the
// handler's logger and working directory). Construction through
// NewSessionManager is mandatory: the zero SessionManager has nil maps and
// panics on first use. Options configure the idle reaper,
// the status classifier, and the logger; concurrent SSE subscribers are bounded
// internally to a fixed cap (maxSubscribers).
func NewSessionManager(factory func(id SessionID) *Handler, opts ...ManagerOption) *SessionManager {
	cfg := managerConfig{
		logger: slog.Default(), maxSessions: DefaultMaxSessions,
		createBurst: defaultCreateBurst, createEvery: defaultCreateEvery,
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	if cfg.logger == nil {
		cfg.logger = slog.New(slog.DiscardHandler)
	}
	if cfg.errs == nil {
		cfg.errs = writeError
	}
	m := &SessionManager{
		factory:      factory,
		logger:       cfg.logger,
		originPolicy: cfg.originPolicy,
		errs:         cfg.errs,
		sessions:     make(map[SessionID]*session),
		trackers:     make(map[SessionID]*statusTracker),
		subs:         make(map[*subQueue]struct{}),
		classifier:   cfg.classifier,
		activity:     cfg.activity,
		idleSince:    time.Now(),
		layout:       defaultPaneLayout(),
		idleWindow:   max(cfg.idleWindow, 0),
		idleMoved:    make(chan struct{}, 1),
		maxSessions:  cfg.maxSessions,
		ready:        cfg.ready,
		createEvery:  cfg.createEvery,
		saver:        newSessionSaver(&cfg),
		opening:      make(map[TerminalID]*building),
		list:         newTerminalList(cfg.save != nil && cfg.pending != nil && len(cfg.pending.Sessions) > 0, cfg.ready != nil),
	}
	if cfg.createBurst > 0 {
		m.creates = ratelimit.NewBucket(cfg.createEvery, cfg.createBurst)
	}
	if m.saver != nil {
		if cfg.pending != nil {
			m.restore = newRestoreProgress(cfg.pending, ownsSet(cfg.pending.UID), m.orderGen, m.layoutGen, m.takenLocked)
		}
		go m.saver.run(m.saveCapture)
	}
	if m.idleWindow > 0 {
		m.startReaper()
	}
	// The status sweep computes per-session status and pushes changes to
	// subscribers. It runs regardless of subscribers (cheap, a near-no-op when
	// there are none) so status is current the instant a client subscribes.
	sctx, scancel := context.WithCancel(context.Background())
	m.sweepCancel = scancel
	m.wg.Go(func() { m.sweepLoop(sctx) })
	// sweepLoop is counted before this observer starts, which is what makes the Wait below
	// safe, also for a reapLoop that startReaper adds later: sweepLoop runs until Shutdown.
	m.loopsDone = make(chan struct{})
	go func(done chan struct{}) {
		m.wg.Wait()
		close(done)
	}(m.loopsDone)
	return m
}

// Create starts a new session (eagerly spawning its process at a default size)
// and returns its id. It returns ErrSessionLimit at the limit and ErrManagerClosed
// after Shutdown.
func (m *SessionManager) Create() (SessionID, error) {
	info, err := m.createWith(CreateSpec{}, createByHost, nil, nil)
	return info.ID, err
}

// ErrManagerClosed is returned by Create and CreateWith once Shutdown has run.
var ErrManagerClosed = errors.New("terminal: session manager is shut down")

// ErrSessionLimit is returned by Create and CreateWith while the manager holds as
// many sessions as WithMaxSessions allows.
var ErrSessionLimit = errors.New("terminal: session limit reached")

// CreateSpec is CreateWith's per-session input. The zero value creates exactly
// what Create does.
type CreateSpec struct {
	// Build replaces the manager's factory for this one session; nil uses the
	// factory. Called with the manager lock held: it must not call back into
	// the manager.
	Build func(id SessionID) *Handler
	// Alias is applied when it is valid and no live session holds it; otherwise
	// a fresh alias is minted. The returned SessionInfo.Alias says which.
	Alias string
	// PinnedTitle is sanitized like SetSessionPinnedTitle; "" pins nothing.
	PinnedTitle string
	// Defer is a RestorePlan answer: create nothing now and keep the stored
	// entry, record included, in every save until Shutdown, so the next start
	// restores it again. CreateWith refuses it.
	Defer bool
}

// errDeferOutsideRestore is CreateWith's answer to a spec with Defer set.
var errDeferOutsideRestore = errors.New("terminal: CreateSpec.Defer is a restore plan answer")

// CreateWith creates one session from spec. The alias and pinned title are in
// place before the session is first listed or streamed. At the limit it returns
// ErrSessionLimit and after Shutdown ErrManagerClosed; either starts nothing.
func (m *SessionManager) CreateWith(spec CreateSpec) (SessionInfo, error) {
	if spec.Defer {
		return SessionInfo{}, errDeferOutsideRestore
	}
	return m.createWith(spec, createByHost, nil, nil)
}

// createStartedHook runs between the start and the insert; a test seam for a
// Shutdown that lands while a create forks. A no-op in production.
var createStartedHook = func() {}

// admitTerminal says under m.mu whether a create may go on, and under which id; ""
// has one made.
type admitTerminal func() (TerminalID, error)

// building is a create between its first step and its insert.
type building struct {
	handler  *Handler
	ending   *teardown
	opened   chan struct{} // closed once it is inserted or has failed
	id       SessionID
	terminal TerminalID
}

// buildHandler asks admit, runs build, or the manager's factory when nil, for a new id
// under m.mu, or refuses as gateLocked does. The terminal's id is taken from here on,
// so a second open under it waits (m.opening). The caller ends the building's ending,
// or takes it out of m.ending as it inserts the session: a Shutdown waits for a create it
// did not see, and the limit counts it. The unlock is deferred so a factory that panics
// does not leave the manager locked for every later call.
func (m *SessionManager) buildHandler(build func(SessionID) *Handler, from createSource, admit admitTerminal) (*building, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ending = slices.DeleteFunc(m.ending, (*teardown).finished)
	b := &building{opened: make(chan struct{})}
	if admit != nil {
		var err error
		if b.terminal, err = admit(); err != nil {
			return nil, err
		}
	}
	if err := m.gateLocked(from); err != nil {
		return nil, err
	}
	if build == nil {
		build = m.factory
	}
	b.id = newSessionID()
	h := build(b.id)
	// The manager owns the WebSocket route, so its refusal writer answers a
	// session handler's origin refusal too. Set before the handler serves.
	h.cfg.errs = m.errs
	if m.saver != nil {
		h.setChanged = m.saver.changed
		h.resume.attachSaver(m.saver.changed, m.saver.saved.Load)
	}
	if b.terminal == "" {
		b.terminal = NewTerminalID()
	}
	b.handler, b.ending = h, m.trackLocked(1)[0]
	m.opening[b.terminal] = b
	return b, nil
}

// openedBuildingLocked ends b for those who wait for it. Caller holds m.mu.
func (m *SessionManager) openedBuildingLocked(b *building) {
	if m.opening[b.terminal] == b {
		delete(m.opening, b.terminal)
		close(b.opened)
	}
}

// createWith returns the inserted session's creation time, initial position and
// resolved title, so the create response can place and label the new tab. A Go
// create starts at once at 80x24; the route's starts on its first client's first
// resize or at the Handler.deferStart fallback. onInsert runs under m.mu as the
// session is inserted.
func (m *SessionManager) createWith(spec CreateSpec, from createSource, onInsert func(SessionID, *Handler), admit admitTerminal) (SessionInfo, error) {
	b, err := m.buildHandler(spec.Build, from, admit)
	if err != nil {
		return SessionInfo{}, err
	}
	defer func() {
		m.mu.Lock()
		m.openedBuildingLocked(b)
		m.mu.Unlock()
	}()
	id, h, ending := b.id, b.handler, b.ending
	inserted := false
	defer func() {
		if !inserted {
			ending.end(h)
		}
	}()

	// Start outside the lock: spawning a process should not block other
	// manager operations. A duplicate id is astronomically unlikely (128-bit
	// random) so we do not re-check under the lock after start.
	if from != createByRoute {
		if err := h.StartEager(); err != nil {
			return SessionInfo{}, err
		}
	}
	createStartedHook()

	now := time.Now()
	m.mu.Lock()
	// Shutdown may have run while the process forked. It did not close this
	// handler, so the deferred end does, and it waits for that.
	if m.closed {
		m.mu.Unlock()
		return SessionInfo{}, ErrManagerClosed
	}
	// Nor does a restore that began meanwhile take in a stranger's session.
	if from == createByRoute && m.restoring {
		m.mu.Unlock()
		return SessionInfo{}, errRestoring
	}
	inserted = true
	m.ending = slices.DeleteFunc(m.ending, func(t *teardown) bool { return t == ending })
	// Refresh the idle clock so the reaper cannot reap a session created while the
	// manager is idle (activeClients == 0) before its first client attaches.
	m.idleSince = time.Now() // now can be old: the lock can take its time
	alias := spec.Alias
	if !validSessionAlias(alias) || m.aliasHeldLocked(alias) {
		alias = m.mintAliasLocked()
	}
	pinned := sanitizeTitle(spec.PinnedTitle, maxPinnedTitleRunes)
	// autoTitle starts at the command basename (the ladder's last rung): the
	// sweep refines it to a foreground-process or cwd name, but a List served
	// before the first sweep must still name the session. The alias and pin are
	// written in this same block so no reader sees the session without them.
	stored := &session{
		id: id, terminal: b.terminal, program: programName(h), alias: alias, pinnedTitle: pinned,
		handler: h, createdAt: now, autoTitle: h.commandBase(),
	}
	m.sessions[id] = stored
	// Read under m.mu: the sweep's confirmAutoTitle may write autoTitle as soon
	// as the lock is released.
	title := effectiveTitle(&titleSources{pinned: pinned, auto: stored.autoTitle})
	// Newest session last, which is where a new tab belongs. A client that has
	// arranged its tabs keeps that arrangement; only the new id moves.
	m.order = append(m.order, id)
	order := len(m.order) - 1
	if m.layout.Left == nil && m.layout.Right == nil {
		m.layout.Left = &id
		m.layout.Selected = PaneLeft
	}
	n := len(m.sessions)
	m.publishLocked()
	if onInsert != nil {
		onInsert(id, h)
	}
	m.mu.Unlock()
	m.saver.changed()
	if from == createByRoute {
		h.deferStart()
	}

	m.logger.Info("session: created", "session", LogID(id), "sessions", n)
	// A new session reports idle until its process produces output; the status
	// stream corrects that within a tick if the process died instantly.
	return SessionInfo{
		ID: id, Terminal: b.terminal, Alias: alias, PinnedTitle: pinned,
		Title:  title,
		Status: StatusIdle, CreatedAt: now, Order: order,
		ProgramResume: h.programResumeInfo(),
	}, nil
}

// logIDPrefixBytes is how much of a session token may reach a log: 8 bytes of
// hex is 32 bits, enough to correlate lines within one process lifetime and far
// short of the 128-bit token an attacker would need to attach.
const logIDPrefixBytes = 8

// LogID returns a short, correlation-safe prefix of a session id for logs: at
// most the first 8 bytes, cut on a rune boundary, plus an ellipsis when cut. A
// client-supplied id is arbitrary bytes (see SessionID), so the prefix goes
// through textsafe.SanitizeSingleLine and is always one valid UTF-8 line; a
// minted hex id passes unchanged. The full id is a capability token (CWE-532 if
// logged whole): every consumer that logs a session id passes it through here
// rather than re-deriving the cut, and should pin the logged value in a test.
func LogID(id SessionID) string {
	if len(id) <= logIDPrefixBytes {
		return textsafe.SanitizeSingleLine(string(id))
	}
	cut := logIDPrefixBytes
	for cut > 0 && !utf8.RuneStart(id[cut]) {
		cut--
	}
	return textsafe.SanitizeSingleLine(string(id[:cut])) + "\u2026"
}

// sessionOrder is one session's sort key for an enumeration: its position in the
// shared display order, plus the two keys that settle a stray (see
// compareSessionOrder).
type sessionOrder struct {
	createdAt time.Time
	id        SessionID
	rank      int
}

// compareSessionOrder is the one order the session set is served in: the shared
// display order first, then oldest createdAt, then id.
//
// List and snapshot both use it, so they always agree. The createdAt and id
// keys order a session missing from m.order (an invariant violation) last and
// stably, and make the order total.
func compareSessionOrder(a, b sessionOrder) int {
	if a.rank != b.rank {
		return cmp.Compare(a.rank, b.rank)
	}
	if c := a.createdAt.Compare(b.createdAt); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

// rankLocked maps each ordered session id to its display position. Caller holds
// m.mu.
func (m *SessionManager) rankLocked() map[SessionID]int {
	rank := make(map[SessionID]int, len(m.order))
	for i, id := range m.order {
		rank[id] = i
	}
	return rank
}

// rankOf reads a session's display position out of a rankLocked map, giving one
// the order does not name a position past the end rather than the zero value,
// which is position 0 and belongs to a real session.
func rankOf(rank map[SessionID]int, id SessionID, ordered int) int {
	if i, ok := rank[id]; ok {
		return i
	}
	return ordered
}

// dropFromOrderLocked removes id from the display order, closing the gap so
// positions stay dense. Caller holds m.mu; a no-op for an id not present.
func (m *SessionManager) dropFromOrderLocked(id SessionID) {
	if i := slices.Index(m.order, id); i >= 0 {
		m.order = slices.Delete(m.order, i, i+1)
	}
}

// SetSessionOrder replaces the display order every viewer shares; the next
// status sweep pushes the new positions to every client. ids must name the
// live set exactly (same length, all live, no duplicates), or it returns false
// and changes nothing, so a caller with a stale view is refused. The last
// writer wins. Derive ids from a fully applied status tick: a mid-tick view
// can hold two sessions at one position and still pass the check.
func (m *SessionManager) SetSessionOrder(ids []SessionID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(ids) != len(m.sessions) {
		return false
	}
	seen := make(map[SessionID]struct{}, len(ids))
	for _, id := range ids {
		if _, live := m.sessions[id]; !live {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	// Cloned: the caller's slice is a decoded request body, and keeping it would
	// let a later write through that same slice reorder the manager's state.
	m.order = slices.Clone(ids)
	m.orderGen++
	m.saver.changed()
	m.publishLocked()
	return true
}

// PaneSide names one of the two display panes a viewer can show.
type PaneSide string

// PaneLeft and PaneRight are the only PaneSide values a layout accepts.
const (
	PaneLeft  PaneSide = "left"
	PaneRight PaneSide = "right"
)

func (s PaneSide) valid() bool { return s == PaneLeft || s == PaneRight }

func (s PaneSide) other() PaneSide {
	if s == PaneLeft {
		return PaneRight
	}
	return PaneLeft
}

// PaneLayout is the split-view arrangement every viewer of this manager shares.
type PaneLayout struct {
	// Left and Right are the sessions shown in each pane; nil is an empty pane.
	Left  *SessionID `json:"left"`
	Right *SessionID `json:"right"`
	// Selected is the pane that receives typing; its session is the active tab.
	Selected PaneSide `json:"selected"`
	// Handle is the left pane's share of the pane row, 0 to 1. 0.5 when Open is false.
	Handle float64 `json:"handle"`
	// Open is whether the split is shown. When false, Left is the one shown session.
	Open bool `json:"open"`
}

func defaultPaneLayout() PaneLayout {
	return PaneLayout{Handle: 0.5, Selected: PaneLeft}
}

func (l *PaneLayout) shown(side PaneSide) *SessionID {
	if side == PaneRight {
		return l.Right
	}
	return l.Left
}

func (l *PaneLayout) invalidShape() string {
	switch {
	case !l.Selected.valid():
		return "selected must be left or right"
	case math.IsNaN(l.Handle) || l.Handle < 0 || l.Handle > 1:
		return "handle must be between 0 and 1"
	case !l.Open && (l.Right != nil || l.Selected != PaneLeft):
		return "a closed split has no right pane and selects the left"
	case l.Left != nil && l.Right != nil && *l.Left == *l.Right:
		return "left and right name the same session"
	case l.shown(l.Selected) == nil && l.shown(l.Selected.other()) != nil:
		return "selected rests on an empty pane while the other pane shows a session"
	}
	return ""
}

// LayoutVerdict is SetPaneLayout's answer.
type LayoutVerdict int

// LayoutOK means the record was stored; LayoutInvalid, that it breaks a
// consistency rule; LayoutStale, that a side names a session that is not live.
const (
	LayoutOK LayoutVerdict = iota
	LayoutInvalid
	LayoutStale
)

// clonePaneLayout copies l with fresh allocations for its sides, which are
// pointers a body or a reader could write through, as SetSessionOrder's slice.
func clonePaneLayout(l PaneLayout) PaneLayout {
	l.Left, l.Right = clonePtr(l.Left), clonePtr(l.Right)
	return l
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

// SetPaneLayout replaces the pane layout every viewer shares, storing a copy
// with Handle forced to 0.5 when Open is false; a refusal names the first rule
// that failed. LayoutStale is separate from LayoutInvalid because its cure
// differs: as for the order's 409, the caller re-lists and sends again.
func (m *SessionManager) SetPaneLayout(l PaneLayout) (verdict LayoutVerdict, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if shape := l.invalidShape(); shape != "" {
		return LayoutInvalid, shape
	}
	if len(m.sessions) > 0 && l.shown(l.Selected) == nil {
		return LayoutInvalid, "selected rests on an empty pane while a session is live"
	}
	for _, id := range []*SessionID{l.Left, l.Right} {
		if id == nil {
			continue
		}
		if _, live := m.sessions[*id]; !live {
			return LayoutStale, "layout names a session that is not live"
		}
	}
	if !l.Open {
		l.Handle = 0.5
	}
	m.layout = clonePaneLayout(l)
	m.layoutGen++
	m.saver.changed()
	return LayoutOK, ""
}

// PaneLayout returns a copy of the pane layout every viewer shares. The record
// is read at load and never pushed on the status stream: statusEvent is one
// event per session, and a layout is not a session.
func (m *SessionManager) PaneLayout() PaneLayout {
	m.mu.Lock()
	defer m.mu.Unlock()
	return clonePaneLayout(m.layout)
}

// dropFromLayoutLocked empties the panes showing id, moves Selected to a shown
// pane and refills an emptied record from the order (normalizeSetLayout's
// rules): an interim record, valid until the client's next write replaces it.
// Caller holds m.mu.
func (m *SessionManager) dropFromLayoutLocked(id SessionID) {
	l := &m.layout
	if l.Left != nil && *l.Left == id {
		l.Left = nil
	}
	if l.Right != nil && *l.Right == id {
		l.Right = nil
	}
	m.layout = normalizePaneLayout(m.layout, m.order)
}

// sessionActivity reads the WithSessionActivity source for id, or the zero value
// when none is installed. Call it only where m.mu is NOT held: the source is
// consumer code, and holding the manager lock across it would let one slow
// callback stall every manager path.
func (m *SessionManager) sessionActivity(id SessionID) (act SessionActivity) {
	if m.activity == nil {
		return act
	}
	callback("session_activity", func() { act = m.activity(id) }, func(attrs ...any) {
		// Every sweep asks again for every session, so one line has to do.
		if !m.activityPanicked.Swap(true) {
			m.logger.Error(callbackPanicked, attrs...)
		}
	})
	return act
}

// List returns all sessions in compareSessionOrder: the shared display order,
// then oldest first, then id.
//
// One m.mu hold over the record the last sweep emitted (see committedOf), with
// no handler getter, so a wedged handler cannot stall it.
func (m *SessionManager) List() []SessionInfo {
	return m.listSnapshot(nil, nil)
}

// listSnapshot is List; a non-nil layout receives the pane layout read under
// the same m.mu hold as the session set, so the two describe one state. A
// non-nil cleanExit receives one entry per returned session, in the returned
// order: whether its process has exited cleanly, read live after m.mu is
// released.
func (m *SessionManager) listSnapshot(layout *PaneLayout, cleanExit *[]bool) []SessionInfo {
	m.mu.Lock()
	items := m.listItemsLocked(layout)
	m.mu.Unlock()
	return finishList(items, cleanExit)
}

// listItem is one session of a list snapshot, with the handler its live
// fields are read from after m.mu is released.
type listItem struct {
	handler   *Handler
	info      SessionInfo
	rank      int
	cleanExit bool
}

// listItemsLocked reads every session's manager-held fields, and the layout
// when layout is not nil. Caller holds m.mu.
func (m *SessionManager) listItemsLocked(layout *PaneLayout) []listItem {
	rank := m.rankLocked()
	ordered := len(m.order)
	items := make([]listItem, 0, len(m.sessions))
	for _, s := range m.sessions {
		rec := committedOf(m.trackers[s.id])
		items = append(items, listItem{
			info: SessionInfo{
				ID: s.id, Terminal: s.terminal, Alias: s.alias, ClientTitle: s.clientTitle, PinnedTitle: s.pinnedTitle,
				CreatedAt: s.createdAt, Status: rec.status,
				Title: effectiveTitle(&titleSources{
					pinned: s.pinnedTitle, osc: rec.oscTitle,
					client: s.clientTitle, auto: s.autoTitle,
				}),
				ReportsActivity: rec.reports, Activity: rec.activity, ActivityCount: rec.activityCount,
				Busy: rec.cut.busy, Running: rec.cut.running,
				StatusSeq: rec.statusSeq, SeenSeq: rec.seenSeq,
			},
			// Held beside the info rather than in info.Order: the published field is
			// the DENSE index assigned below, and one field carrying two meanings
			// across a sort is how a future edit publishes raw ranks by accident.
			// snapshot keeps the same split.
			rank:    rankOf(rank, s.id, ordered),
			handler: s.handler,
		})
	}
	if layout != nil {
		*layout = clonePaneLayout(m.layout)
	}
	return items
}

// finishList reads each item's handler fields without m.mu, sorts items into
// the returned order and returns their infos; cleanExit is as listSnapshot's.
func finishList(items []listItem, cleanExit *[]bool) []SessionInfo {
	// Read after the unlock, as every handler getter is: an end before the start
	// shows at once, without waiting for a sweep to commit it.
	for i := range items {
		if cleanExit != nil {
			items[i].cleanExit = items[i].handler.exitedCleanly()
		}
		if reason := items[i].handler.exitReason(); reason != "" {
			items[i].info.Status, items[i].info.EndReason = StatusEnded, reason
		}
		items[i].info.ProgramResume = items[i].handler.programResumeInfo()
	}
	slices.SortFunc(items, func(a, b listItem) int {
		return compareSessionOrder(
			sessionOrder{createdAt: a.info.CreatedAt, id: a.info.ID, rank: a.rank},
			sessionOrder{createdAt: b.info.CreatedAt, id: b.info.ID, rank: b.rank},
		)
	})
	// Order is published as the index in this sequence, never the rank, so it
	// stays dense and unique even if m.order desyncs.
	out := make([]SessionInfo, 0, len(items))
	if cleanExit != nil {
		*cleanExit = make([]bool, 0, len(items))
	}
	for i := range items {
		items[i].info.Order = i
		out = append(out, items[i].info)
		if cleanExit != nil {
			*cleanExit = append(*cleanExit, items[i].cleanExit)
		}
	}
	return out
}

// Close terminates a session and removes it. Returns false if the id is unknown.
func (m *SessionManager) Close(id SessionID) bool {
	ok, _ := m.closeSession(id)
	return ok
}

// closeRemovedHook runs between a close's removal and its handler's close; a
// test seam for a Shutdown that lands there. A no-op in production.
var closeRemovedHook = func() {}

// closeSession is Close that also returns the change's save gen.
func (m *SessionManager) closeSession(id SessionID) (closed bool, gen uint64) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return false, 0
	}
	ending, gen := m.removeLocked(s)
	m.mu.Unlock()
	m.endRemoved(s, ending)
	return true, gen
}

// removeLocked takes s out of the set and the list; the caller hands the ending to
// endRemoved once it has released m.mu.
func (m *SessionManager) removeLocked(s *session) (ending *teardown, gen uint64) {
	delete(m.sessions, s.id)
	ending = m.trackLocked(1)[0]
	m.dropFromOrderLocked(s.id)
	m.dropFromLayoutLocked(s.id)
	// Under m.mu, so a Shutdown that follows the removal saves this gen.
	gen = m.saver.removedSession(s.handler.resume)
	m.list.closed.add(s.terminal, gen, time.Now())
	m.publishLocked()
	return ending, gen
}

func (m *SessionManager) endRemoved(s *session, ending *teardown) {
	closeRemovedHook()
	ending.end(s.handler)
	m.logger.Info("session: closed", "session", LogID(s.id))
}

// SetSessionTitle sets a per-session client-derived automatic title, shown as
// the session's reported title whenever its program emits no OSC window title
// and the user has pinned no name. Returns false if the id is unknown. No
// explicit broadcast is needed: the 250ms status sweep (diffStatuses) detects
// the changed effective title and pushes it to subscribers within a tick.
func (m *SessionManager) SetSessionTitle(id SessionID, title string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.clientTitle = sanitizeTitle(title, maxClientTitleRunes)
	m.publishLocked()
	return true
}

// SetSessionAlias replaces a session's public name (see SessionInfo.Alias). It
// returns false, changing nothing, for an unknown id, an alias outside
// [A-Za-z0-9_-]{1,64}, or one another live session holds; setting a session's
// current alias again succeeds. Pushed to subscribers by the next sweep.
func (m *SessionManager) SetSessionAlias(id SessionID, alias string) bool {
	if !validSessionAlias(alias) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	if s.alias != alias && m.aliasHeldLocked(alias) {
		return false
	}
	s.alias = alias
	m.saver.changed()
	m.publishLocked()
	return true
}

// ResetSessionAlias gives a session a freshly minted alias, the way a host
// drops a name that no longer describes what the session holds. It returns
// false for an unknown id. Pushed to subscribers by the next sweep.
func (m *SessionManager) ResetSessionAlias(id SessionID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.alias = m.mintAliasLocked()
	m.saver.changed()
	m.publishLocked()
	return true
}

// maxSessionAliasLen bounds an alias; 64 leaves room for a UUID plus a short
// prefix.
const maxSessionAliasLen = 64

func validSessionAlias(s string) bool {
	if s == "" || len(s) > maxSessionAliasLen {
		return false
	}
	for i := range len(s) {
		if !isAliasByte(s[i]) {
			return false
		}
	}
	return true
}

func isAliasByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-'
}

func (m *SessionManager) aliasHeldLocked(alias string) bool {
	for _, s := range m.sessions {
		if s.alias == alias {
			return true
		}
	}
	return false
}

// aliasEncoding is unpadded lowercase base32 (a-z, 2-7): 5 random bytes are
// exactly 8 characters, and the alphabet has no look-alike pair.
var aliasEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// mintAliasLocked returns a random alias no live session holds. Random rather
// than a counter: a counter would hand an old URL's name to a different tab in
// a set that was not restored.
func (m *SessionManager) mintAliasLocked() string {
	for {
		var b [5]byte
		// crypto/rand.Read fills the buffer or terminates the process.
		// See https://pkg.go.dev/crypto/rand#Read.
		_, _ = rand.Read(b[:])
		if alias := aliasEncoding.EncodeToString(b[:]); !m.aliasHeldLocked(alias) {
			return alias
		}
	}
}

// SetSessionPinnedTitle sets the user's explicit name for a session, which
// outranks every automatic title source. Returns false if the id is unknown.
// Pass an empty title to clear the pin (ClearSessionPinnedTitle is the named
// spelling the DELETE route uses). Pushed to subscribers by the next sweep.
func (m *SessionManager) SetSessionPinnedTitle(id SessionID, title string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.pinnedTitle = sanitizeTitle(title, maxPinnedTitleRunes)
	m.saver.changed()
	m.publishLocked()
	return true
}

// ClearSessionPinnedTitle removes a session's user-set name, so its label falls
// back to the automatic sources again. Returns false if the id is unknown;
// clearing an unpinned session is a successful no-op (the operation is
// idempotent).
func (m *SessionManager) ClearSessionPinnedTitle(id SessionID) bool {
	return m.SetSessionPinnedTitle(id, "")
}

// StatusLatch reports the notification status latched for a session ("" when
// none) and the notification sequence that set it (0 when none). ok is false
// for an unknown session or one no sweep has tracked yet.
func (m *SessionManager) StatusLatch(id SessionID) (status string, seq uint64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := m.trackers[id]
	if tr == nil {
		return "", 0, false
	}
	if tr.latched == "" {
		return "", 0, true
	}
	return tr.latched, tr.latchSeq, true
}

// WithdrawStatusLatch clears a session's latched status when it still equals
// want AND was set by notification sequence seq. It refuses (false) an unknown
// session, an empty or different latch, a want that is not StatusInput or
// StatusDone, and a latch a newer notification has re-set since seq. It never
// touches the program's own reports: the next sweep recomputes the status from
// OSC 7501 or OSC 9;4 alone (idle, or whatever the program reports) and emits
// it on the status stream.
func (m *SessionManager) WithdrawStatusLatch(id SessionID, want string, seq uint64) bool {
	if want != StatusInput && want != StatusDone {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := m.trackers[id]
	if tr == nil || tr.latched != want || tr.latchSeq != seq {
		return false
	}
	tr.latched = ""
	return true
}

// ErrTeardownUnfinished is wrapped by Shutdown's error when a session's
// teardown or the manager's loops did not finish within the budget.
var ErrTeardownUnfinished = errors.New("terminal: session teardown unfinished")

// Shutdown ends every session and waits for their teardown, and for that of the
// sessions closed or reaped before it and of a create under way, bounded by ctx;
// its error wraps ctx.Err() and ErrTeardownUnfinished, naming the unfinished
// teardowns. With WithSessionSetSave it first saves the set as it stood at
// the call and wraps ErrSaveUnfinished when that save failed or outlasted ctx;
// no save starts after a nil return. Later creates return ErrManagerClosed.
// Every call shares the first call's teardown and save, each waiting within
// its own ctx. docs/sessions.md and docs/session-restore.md give the rules.
func (m *SessionManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if run := m.shutdown; run != nil {
		m.mu.Unlock()
		var saveErr error
		if m.saver != nil {
			saveErr = run.awaitSave(ctx)
		}
		return errors.Join(saveErr, awaitTeardown(ctx, run.teardowns, run.loopsDone))
	}
	var items []listItem
	var layout PaneLayout
	var pending *restoreSnapshot
	if m.saver != nil {
		items = m.listItemsLocked(&layout)
		pending = m.pendingRestoreLocked()
	}
	victims, loopsDone := m.closeLocked()
	endings := m.trackLocked(len(victims))
	run := &shutdownRun{saved: make(chan struct{}), loopsDone: loopsDone, teardowns: m.ending}
	m.ending = nil
	m.shutdown = run
	m.mu.Unlock()
	var list []SessionInfo
	var cleanExit []bool
	if m.saver != nil {
		list = finishList(items, &cleanExit)
	}
	for i, s := range victims {
		endings[i].end(s.handler)
	}
	if m.saver != nil {
		undrained := m.awaitReads(ctx, victims)
		run.saveErr = m.saver.finishWith(ctx, func() *saveJob {
			return m.saveJobOf(list, cleanExit, items, layout, pending, undrained)
		})
	}
	close(run.saved)
	return errors.Join(run.saveErr, awaitTeardown(ctx, run.teardowns, loopsDone))
}

// shutdownRun is the teardown and last save every Shutdown call shares.
type shutdownRun struct {
	// saved closes once saveErr is final.
	saved     chan struct{}
	loopsDone chan struct{}
	saveErr   error
	// teardowns are those of the sessions in the set and of m.ending.
	teardowns []*teardown
}

// teardown is one session's end, for a Shutdown to wait on. It holds signals and
// not the session, so a closed manager kept for a later Shutdown frees every
// session's screen.
type teardown struct {
	// closed closes once the handler is closed and done is final.
	closed chan struct{}
	// done is the handler's teardownDone.
	done chan struct{}
}

// trackLocked returns n new entries of m.ending, for sessions about to end or to
// start, and drops the finished ones. Caller holds m.mu.
func (m *SessionManager) trackLocked(n int) []*teardown {
	added := make([]*teardown, n)
	for i := range added {
		added[i] = &teardown{closed: make(chan struct{})}
	}
	m.ending = append(slices.DeleteFunc(m.ending, (*teardown).finished), added...)
	return added
}

// end closes h, whose session t stands for.
func (t *teardown) end(h *Handler) {
	h.Close()
	t.done = h.teardownDone()
	close(t.closed)
}

// finished reports whether the session's teardown is over.
func (t *teardown) finished() bool {
	select {
	case <-t.closed:
	default:
		return false
	}
	if t.done == nil {
		return true
	}
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// wait returns once the session's teardown is over, or ctx's error first.
func (t *teardown) wait(ctx context.Context) error {
	if err := waitClosed(ctx, t.closed); err != nil || t.done == nil {
		return err
	}
	return waitClosed(ctx, t.done)
}

// awaitSave returns the shared save's error, or ErrSaveUnfinished when ctx
// ends first.
func (r *shutdownRun) awaitSave(ctx context.Context) error {
	select {
	case <-r.saved:
		return r.saveErr
	default:
	}
	select {
	case <-r.saved:
		return r.saveErr
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrSaveUnfinished, ctx.Err())
	}
}

// shutdownDrainBound caps Shutdown's wait for the readers of its sessions, so
// a reader that never returns leaves the rest of the budget to the last save.
const shutdownDrainBound = time.Second

// awaitReads waits, within shutdownDrainBound, for every victim's reader to
// apply the reads begun before its close, and for an exit its close found
// unlatched to latch; it returns the handlers that did not.
func (m *SessionManager) awaitReads(ctx context.Context, victims []*session) map[*Handler]bool {
	ctx, cancel := context.WithTimeout(ctx, shutdownDrainBound)
	defer cancel()
	var undrained map[*Handler]bool
	var busy []SessionID
	for _, s := range victims {
		if s.handler.waitRead(ctx) != nil || s.handler.awaitUnseenExit(ctx) != nil {
			if undrained == nil {
				undrained = make(map[*Handler]bool)
			}
			undrained[s.handler] = true
			busy = append(busy, s.id)
		}
	}
	if len(busy) > 0 {
		// Off Shutdown's goroutine: a stalled log sink must hold neither the
		// last save nor Shutdown's deadline.
		go func() {
			for _, id := range busy {
				m.logger.Warn("terminal: session reader still busy at shutdown; its record is not saved", "session", LogID(id))
			}
		}()
	}
	return undrained
}

// closeLocked stops the manager's loops, empties the session set and marks
// the manager closed, returning the removed sessions and the loops' done
// channel. Caller holds m.mu.
func (m *SessionManager) closeLocked() (victims []*session, loopsDone chan struct{}) {
	if m.reaperCancel != nil {
		m.reaperCancel()
		m.reaperCancel = nil
	}
	if m.sweepCancel != nil {
		m.sweepCancel()
		m.sweepCancel = nil
	}
	victims = make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		victims = append(victims, s)
	}
	m.sessions = make(map[SessionID]*session)
	m.order = nil
	m.layout = defaultPaneLayout()
	m.closed = true
	for w := range m.list.watchers {
		m.unwatchLocked(w)
	}
	return victims, m.loopsDone
}

// awaitTeardown waits for every session's teardown, then the manager's loops,
// bounded by ctx.
func awaitTeardown(ctx context.Context, teardowns []*teardown, loopsDone chan struct{}) error {
	outstanding := 0
	for _, t := range teardowns {
		if t.wait(ctx) != nil {
			outstanding++
		}
	}
	if outstanding > 0 {
		return fmt.Errorf("%w: %d of %d sessions: %w",
			ErrTeardownUnfinished, outstanding, len(teardowns), ctx.Err())
	}
	if loopsDone != nil {
		if err := waitClosed(ctx, loopsDone); err != nil {
			return fmt.Errorf("%w: manager loops: %w", ErrTeardownUnfinished, err)
		}
	}
	return nil
}

// WebSocketHandler serves the terminal stream at WSPath (/ws?session=<id>).
// An unknown or missing id is reported AFTER the upgrade via the definitive
// close code 4004 (statusUnknownSession); a plain GET that passes the origin
// policy gets Accept's 426 for either lookup result, so a plain probe cannot
// test session existence. While a client is attached the manager counts it as
// present, which suppresses the idle reaper. Mounted for you by
// MountSessionRoutes / MountAPI; exported so consumer tests can stub it.
func (m *SessionManager) WebSocketHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := SessionID(r.URL.Query().Get("session")) // URL boundary: convert the raw query value once
		m.serveSession(w, r, func() *session { return m.sessions[id] })
	})
}

// serveSession attaches the socket r asks for to the session find gives under m.mu,
// for the socket's lifetime.
func (m *SessionManager) serveSession(w http.ResponseWriter, r *http.Request, find func() *session) {
	m.mu.Lock()
	s := find()
	if s != nil {
		m.activeClients++ // mark present atomically with the lookup
	}
	m.mu.Unlock()
	if s == nil {
		// statusUnknownSession owns why this accepts and then closes. A
		// non-WebSocket GET gets Accept's 426 on both paths, so a probe cannot
		// tell whether a session exists.
		ws, err := acceptWS(w, r, m.originPolicy, m.errs)
		if err != nil {
			return // acceptWS or Accept already wrote the response (403/426)
		}
		_ = ws.Close(statusUnknownSession, "")
		return
	}
	defer m.clientDisconnected()
	s.handler.ServeHTTP(w, r) // blocks for the WS lifetime
}

// RESTHandler serves the session REST API: create, list, close, the shared
// order and layout, the client and pinned titles, and PUT
// /api/sessions/{id}/seen (raise the session's seen floor). Its patterns are
// absolute, so it works only on the SessionsPath and SessionsSubtreePath
// mounts, which MountSessionRoutes and MountAPI perform and whose docs own the
// route set. A request from a page the origin policy does not allow
// (WithManagerOriginPolicy) gets 403. Every response, those the inner mux
// synthesizes included, states Cache-Control: no-store (see noStore). Exported
// so consumer tests can stub it.
func (m *SessionManager) RESTHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sessions", m.handleCreate)
	mux.HandleFunc("GET /api/sessions", m.handleList)
	mux.HandleFunc("PUT /api/sessions/order", m.handleSetOrder)
	mux.HandleFunc("GET /api/sessions/layout", m.handleGetLayout)
	mux.HandleFunc("PUT /api/sessions/layout", m.handleSetLayout)
	mux.HandleFunc("DELETE /api/sessions/{id}", m.handleDelete)
	mux.HandleFunc("PUT /api/sessions/{id}/title", m.handleSetTitle)
	mux.HandleFunc("PUT /api/sessions/{id}/pinned-title", m.handleSetPinnedTitle)
	mux.HandleFunc("DELETE /api/sessions/{id}/pinned-title", m.handleClearPinnedTitle)
	mux.HandleFunc("PUT /api/sessions/{id}/seen", m.handleSetSeen)
	return noStore(m.originPolicy.guard(m.muxRefusals(mux), m.errs))
}

func (m *SessionManager) handleCreate(w http.ResponseWriter, r *http.Request) {
	if m.refuseUnready(w, r, false) {
		return
	}
	info, err := m.createWith(CreateSpec{}, createByRoute, nil, nil)
	if err != nil {
		m.refuseCreate(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

// muxRefusals answers mux's own 404 and 405 through the manager's writer, the
// 405 with the Allow header mux computes.
func (m *SessionManager) muxRefusals(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		probe := &muxAnswer{header: http.Header{}}
		h.ServeHTTP(probe, r)
		// ServeMux clears r.Pattern on a miss; an access log reads it to tell a
		// routed request from one that matched nothing.
		r.Pattern = ""
		switch probe.status {
		case http.StatusMethodNotAllowed:
			w.Header().Set("Allow", probe.header.Get("Allow"))
			m.errs(w, r, http.StatusMethodNotAllowed, codeMethodNotAllowed, "method not allowed")
		case http.StatusNotFound:
			m.errs(w, r, http.StatusNotFound, codeNotFound, "not found")
		default:
			// A path-cleaning redirect also has no pattern.
			mux.ServeHTTP(w, r)
		}
	})
}

// muxAnswer records the status and headers of ServeMux's own refusal and
// drops its plain-text body.
type muxAnswer struct {
	header http.Header
	status int
}

func (a *muxAnswer) Header() http.Header       { return a.header }
func (*muxAnswer) Write(b []byte) (int, error) { return len(b), nil }
func (a *muxAnswer) WriteHeader(status int)    { a.status = status }

func (m *SessionManager) handleList(w http.ResponseWriter, _ *http.Request) {
	all := m.List()
	if n := m.limit(); n > 0 {
		w.Header().Set("Session-Limit", strconv.Itoa(n))
	}
	writeJSON(w, http.StatusOK, all)
}

// handleSetOrder serves PUT /api/sessions/order: 204 on success, 400 on an
// unreadable body, and 409 when the list does not name the live set, since the
// caller's view is behind and it should re-list and retry.
func (m *SessionManager) handleSetOrder(w http.ResponseWriter, r *http.Request) {
	raw, ok := m.decodeOrderBody(w, r)
	if !ok {
		return
	}
	ids := make([]SessionID, len(raw))
	for i, id := range raw {
		ids[i] = SessionID(id)
	}
	if m.SetSessionOrder(ids) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusConflict, codeSessionOrderStale, "order must name every live session exactly once")
}

func (m *SessionManager) handleGetLayout(w http.ResponseWriter, r *http.Request) {
	if m.refuseUnready(w, r, true) {
		return
	}
	// In one step, or a restore that begins in between hands out half a set's layout.
	m.mu.Lock()
	restoring, layout := m.restoring, clonePaneLayout(m.layout)
	m.mu.Unlock()
	if restoring {
		m.refuseRestoring(w, r, 0)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (m *SessionManager) handleSetLayout(w http.ResponseWriter, r *http.Request) {
	l, ok := m.decodeLayoutBody(w, r)
	if !ok {
		return
	}
	verdict, reason := m.SetPaneLayout(l)
	switch verdict {
	case LayoutOK:
		w.WriteHeader(http.StatusNoContent)
	case LayoutStale:
		m.errs(w, r, http.StatusConflict, codeSessionLayoutStale, reason)
	default:
		m.errs(w, r, http.StatusBadRequest, codeSessionLayoutInvalid, reason)
	}
}

func (m *SessionManager) handleDelete(w http.ResponseWriter, r *http.Request) {
	if ok, gen := m.closeSession(SessionID(r.PathValue("id"))); ok {
		if !m.saver.awaitSaved(r.Context(), gen) {
			m.errs(w, r, http.StatusServiceUnavailable, codeSessionCloseUnsaved, "session closed; persistence could not be confirmed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusNotFound, codeSessionUnknown, "unknown session")
}

// handleSetTitle sets a session's client-derived automatic title from a JSON body
// {"title": "..."}. The body is capped at 4 KiB; a body that cannot be decoded
// is 400, an unknown session id is 404, success is 204. The title goes through
// sanitizeTitle at maxClientTitleRunes before storage, since it is shown as a
// tab label.
func (m *SessionManager) handleSetTitle(w http.ResponseWriter, r *http.Request) {
	title, ok := m.decodeTitleBody(w, r)
	if !ok {
		return
	}
	if m.SetSessionTitle(SessionID(r.PathValue("id")), title) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusNotFound, codeSessionUnknown, "unknown session")
}

// handleSetPinnedTitle sets a session's user-pinned name from a JSON body
// {"title": "..."}. Same envelope as handleSetTitle (4 KiB cap, 400 on an
// undecodable body, 404 on an unknown id, 204 on success) with one difference:
// a title that sanitizes to empty is a 400, not a silent clear. Clearing is a
// destructive operation with its own verb (DELETE on this path), so it cannot be
// reached by an accidentally-empty body.
func (m *SessionManager) handleSetPinnedTitle(w http.ResponseWriter, r *http.Request) {
	title, ok := m.decodeTitleBody(w, r)
	if !ok {
		return
	}
	clean := sanitizeTitle(title, maxPinnedTitleRunes)
	if strings.TrimSpace(clean) == "" {
		m.errs(w, r, http.StatusBadRequest, codeSessionTitleEmpty, "empty title (use DELETE to clear)")
		return
	}
	if m.SetSessionPinnedTitle(SessionID(r.PathValue("id")), clean) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusNotFound, codeSessionUnknown, "unknown session")
}

// handleClearPinnedTitle removes a session's user-pinned name so its label falls
// back to the automatic sources. 204 on success (idempotent — clearing an
// unpinned session succeeds), 404 on an unknown id.
func (m *SessionManager) handleClearPinnedTitle(w http.ResponseWriter, r *http.Request) {
	if m.ClearSessionPinnedTitle(SessionID(r.PathValue("id"))) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusNotFound, codeSessionUnknown, "unknown session")
}

// handleSetSeen serves PUT /api/sessions/{id}/seen {"seq": N}: 204 once
// markSessionSeen applied it (an older or future N is clamped, not refused, so
// the floor reaches N only for an N the session has numbered), 404 on an
// unknown id, 400 on a body decodeSeenBody refuses.
func (m *SessionManager) handleSetSeen(w http.ResponseWriter, r *http.Request) {
	seq, ok := m.decodeSeenBody(w, r)
	if !ok {
		return
	}
	if m.markSessionSeen(SessionID(r.PathValue("id")), seq) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.errs(w, r, http.StatusNotFound, codeSessionUnknown, "unknown session")
}

// markSessionSeen raises id's seen floor to seq, capped at the latest
// occurrence so a forged or future number cannot cover one that has not
// happened, and never lowered, so a lagging reader cannot hide a newer cue. It
// returns false for an unknown session; a session no sweep has tracked yet
// has nothing to cover and returns true unchanged.
func (m *SessionManager) markSessionSeen(id SessionID, seq uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[id]; !ok {
		return false
	}
	if tr := m.trackers[id]; tr != nil {
		tr.seenSeq = max(tr.seenSeq, min(seq, tr.statusSeq))
		m.publishLocked()
	}
	return true
}

// maxSeenBodyBytes bounds the seen body, which carries one integer.
const maxSeenBodyBytes = 256

// decodeSessionBody decodes one session-route body into v with
// httpserver.DecodeJSONInto, answering 400 session_body_invalid itself when it
// cannot. The message names the refusal's class in fixed text, never a byte of
// the body.
func (m *SessionManager) decodeSessionBody(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) bool {
	err := httpserver.DecodeJSONInto(w, r, v, maxBytes)
	if err == nil {
		return true
	}
	m.errs(w, r, http.StatusBadRequest, codeSessionBodyInvalid, bodyRefusal(err))
	return false
}

// bodyRefusal is the fixed message for a DecodeJSONInto error.
func bodyRefusal(err error) string {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return "body too large"
	}
	if errors.Is(err, io.EOF) {
		return "empty body"
	}
	refusal, ok := errors.AsType[*httpserver.DecodeRefusalError](err)
	if !ok {
		return "invalid body"
	}
	switch refusal.Reason() {
	case httpserver.DecodeTrailingData:
		return "unexpected data after the body"
	case httpserver.DecodeUnknownMember:
		return "body has an unknown member"
	case httpserver.DecodeRepeatedMember:
		return "body repeats a member"
	case httpserver.DecodeInvalidText:
		return "body holds invalid UTF-8 or a lone surrogate"
	default:
		return "invalid body"
	}
}

// decodeSeenBody reads the seq out of a PUT /api/sessions/{id}/seen body. seq
// must be present and an unsigned integer: a sign, a fraction, an exponent or a
// string does not decode into uint64.
func (m *SessionManager) decodeSeenBody(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	var body struct {
		Seq *uint64 `json:"seq"`
	}
	if !m.decodeSessionBody(w, r, &body, maxSeenBodyBytes) {
		return 0, false
	}
	if body.Seq == nil {
		m.errs(w, r, http.StatusBadRequest, codeSessionBodyInvalid, "body must carry a seq")
		return 0, false
	}
	return *body.Seq, true
}

// maxTitleBodyBytes bounds the title body; each title route applies its own
// rune bound after decoding.
const maxTitleBodyBytes = 4096

// decodeTitleBody reads the {"title": "..."} body both title routes share. The
// returned string is raw: each caller applies its own sanitize bound.
func (m *SessionManager) decodeTitleBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Title string `json:"title"`
	}
	if !m.decodeSessionBody(w, r, &body, maxTitleBodyBytes) {
		return "", false
	}
	return body.Title, true
}

// maxOrderBodyBytes bounds the order request body. It carries one session id per
// live session (a 32-char hex id plus JSON punctuation, so ~36 bytes each), and
// SetSessionOrder refuses any list that is not exactly the live set, so this cap
// only has to stop a flood from being DECODED before that check can refuse it.
// 64 KiB leaves room for far more sessions than a machine will fork.
const maxOrderBodyBytes = 64 * 1024

// decodeOrderBody reads the id list out of a PUT /api/sessions/order body. A
// missing or null "order" is malformed, not an empty reorder, which would
// otherwise match an empty live set.
func (m *SessionManager) decodeOrderBody(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var body struct {
		Order *[]string `json:"order"`
	}
	if !m.decodeSessionBody(w, r, &body, maxOrderBodyBytes) {
		return nil, false
	}
	if body.Order == nil {
		m.errs(w, r, http.StatusBadRequest, codeSessionBodyInvalid, "body must carry an order array")
		return nil, false
	}
	return *body.Order, true
}

const maxLayoutBodyBytes = 1024

func (m *SessionManager) decodeLayoutBody(w http.ResponseWriter, r *http.Request) (PaneLayout, bool) {
	var body struct {
		Left     *string  `json:"left"`
		Right    *string  `json:"right"`
		Selected *string  `json:"selected"`
		Handle   *float64 `json:"handle"`
		Open     *bool    `json:"open"`
	}
	if !m.decodeSessionBody(w, r, &body, maxLayoutBodyBytes) {
		return PaneLayout{}, false
	}
	if body.Open == nil || body.Handle == nil || body.Selected == nil {
		m.errs(w, r, http.StatusBadRequest, codeSessionBodyInvalid, "body must carry open, handle and selected")
		return PaneLayout{}, false
	}
	return PaneLayout{
		Left:     (*SessionID)(body.Left),
		Right:    (*SessionID)(body.Right),
		Selected: PaneSide(*body.Selected),
		Handle:   *body.Handle,
		Open:     *body.Open,
	}, true
}

// Title-length bounds, per source. A client-derived title can contain a full
// submitted line; a pinned title uses the smaller limit, which bounds a manually
// entered name carried in every log line and SSE frame. Both count RUNES, not
// grapheme clusters (UAX #29): a defensive bound, not a display promise.
const (
	maxClientTitleRunes = 512
	maxPinnedTitleRunes = 128
)

// sanitizeTitle bounds and cleans a client-supplied title for use as a tab
// label: it drops every rune textsafe.IsUnsafeSingleLine refuses, so a title
// cannot inject a line break, a control sequence or bidi reordering into the
// UI or logs (CWE-117), and keeps at most maxRunes of the rest. Invalid UTF-8
// becomes U+FFFD.
func sanitizeTitle(s string, maxRunes int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		if textsafe.IsUnsafeSingleLine(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// clientConnected records that a client (WS or status stream) is present, so
// the idle reaper does not fire while the operator is here.
func (m *SessionManager) clientConnected() {
	m.mu.Lock()
	m.activeClients++
	m.mu.Unlock()
}

// PageOpen counts a page that shows the terminals as a client until end is called, so
// that the idle reaper (WithIdleReaper) takes none from it. The WebSocket and the
// status stream count themselves.
func (m *SessionManager) PageOpen() (end func()) {
	m.clientConnected()
	return sync.OnceFunc(m.clientDisconnected)
}

// clientDisconnected records a client leaving; when the last one leaves, the
// idle window starts counting from now.
func (m *SessionManager) clientDisconnected() {
	m.mu.Lock()
	m.activeClients--
	if m.activeClients <= 0 {
		m.activeClients = 0
		m.idleSince = time.Now()
	}
	m.mu.Unlock()
}

// SetMaxSessions changes WithMaxSessions while the manager runs, such as from a settings
// page; 0 or less means no limit. It ends no session: with n of them or more, a new one is
// refused until enough are closed. OnTerminals tells of the change; the Session-Limit header
// is the limit at that read.
func (m *SessionManager) SetMaxSessions(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n = max(n, 0); n == m.maxSessions {
		return
	}
	m.maxSessions = n
	m.movedLocked(true, false) // the list says the limit
}

func (m *SessionManager) limit() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maxSessions
}

// SetIdleReaper changes WithIdleReaper while the manager runs; with zero or less no session
// is reaped any more, but for those whose end has begun. The time without a client until
// now counts: with nobody connected for longer than d, every session ends at once. An app
// that wants to spare them holds a PageOpen for the page that makes the change.
func (m *SessionManager) SetIdleReaper(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d = max(d, 0); m.closed || d == m.idleWindow {
		return
	}
	m.idleWindow = d
	if m.reaperCancel == nil {
		m.startReaper()
	}
	select {
	case m.idleMoved <- struct{}{}:
	default:
	}
}

// startReaper starts the loop, while sweepLoop still runs, so that no wait for both is
// over. Caller holds m.mu, or nobody else has m yet.
func (m *SessionManager) startReaper() {
	ctx, cancel := context.WithCancel(context.Background())
	m.reaperCancel = cancel
	m.wg.Go(func() { m.reapLoop(ctx) })
}

func (m *SessionManager) reapLoop(ctx context.Context) {
	for {
		m.mu.Lock()
		window := m.idleWindow
		m.mu.Unlock()
		var look <-chan time.Time
		if window > 0 {
			look = time.After(min(window, 30*time.Second))
		}
		select {
		case <-ctx.Done():
			return
		case <-m.idleMoved:
		case <-look:
		}
		m.maybeReap()
	}
}

// maybeReap reaps every session when no client has been connected for the idle
// window. It reaps all sessions together (not per-session): with no client the
// owning browser is gone, so every session is orphaned. A backgrounded tab with
// no socket is safe as long as any client (another tab's WS, or the status
// stream) keeps activeClients above zero. A restore is not interrupted: no page can show
// what it brings back before it is over.
func (m *SessionManager) maybeReap() {
	m.mu.Lock()
	if m.idleWindow <= 0 || !m.list.complete() || m.activeClients > 0 || len(m.sessions) == 0 || time.Since(m.idleSince) < m.idleWindow {
		m.mu.Unlock()
		return
	}
	victims := make([]*session, 0, len(m.sessions))
	endings := m.trackLocked(len(m.sessions))
	for _, s := range m.sessions {
		victims = append(victims, s)
		m.list.closed.add(s.terminal, m.saver.removedSession(s.handler.resume), time.Now())
	}
	m.sessions = make(map[SessionID]*session)
	m.order = nil
	m.layout = defaultPaneLayout()
	m.publishLocked()
	m.mu.Unlock()
	for i, s := range victims {
		endings[i].end(s.handler)
	}
	for _, s := range victims { // a log that hangs holds up no end
		m.logger.Info("session: reaped (no client for idle window)", "session", LogID(s.id))
	}
}

// newSessionID returns a 128-bit crypto-random hex id, used as both the routing
// id (/ws?session=<id>) and the resume id.
func newSessionID() SessionID {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return SessionID(hex.EncodeToString(b[:]))
}

// writeJSON writes a session-surface JSON response: the bodies that carry
// session ids in full (create, list, the layout read).
// A session id is the /ws credential (see LogID), and a 2xx JSON body without
// Cache-Control is heuristically cacheable under RFC 9111, so no-store is also
// set here, at the write, where nothing can replace it.
func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set(cacheControlHeader, noStorePolicy)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // #nosec G104 -- client hangup is not actionable
}
