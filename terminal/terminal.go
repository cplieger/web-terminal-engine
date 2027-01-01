// Package terminal bridges a PTY to a browser WebSocket.
//
// Each session runs the configured command in its own PTY. The VT screen is
// the persistence layer: a reconnecting client receives the current cell
// snapshot, with no external multiplexer.
//
// The client sends raw input bytes, and JSON control messages prefixed with
// 0x00 (no valid terminal input starts with NUL). The server sends binary
// frames of absolute-indexed cell runs, never raw PTY bytes.
// docs/wire-protocol.md has the full format.
//
// A manager's process credential is fixed for its life: the engine reads the
// real and effective user ids when it parses, restores or captures a session
// set, and does not follow a change made while sessions run.
package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/cplieger/go/core/jsonx"
	"github.com/cplieger/go/core/ratelimit"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/web-terminal-engine/v6/vt"
	"github.com/creack/pty"
)

const (
	// wsReadLimit bounds one client message; the client splits input to it.
	// wire-golden/limits.json holds it and every other limit the client mirrors.
	wsReadLimit = 64 * 1024
	ptyReadBuf  = 4096
	// defaultCols and defaultRows are the spawn size before any client reports
	// one: 80x24, the VT100 screen and xterm's default geometry, so a program
	// that lays out by the width it reads at start stays readable.
	defaultCols   = 80
	defaultRows   = 24
	flushInterval = 50 * time.Millisecond
	// defaultStartBound is how long a deferred start waits for a client's first
	// resize before it spawns at 80x24. A browser client waits up to 3 s for its
	// web font before that resize, and the rest covers the create's answer and
	// the socket dial on a slow link.
	defaultStartBound = 5 * time.Second
	// maxPendingInput bounds the input queued before the spawn at one client
	// message (wsReadLimit): a client that keeps the wire contract sends no input
	// before its first resize, so only one that breaks it passes the cap, and
	// that ends the session (endBeforeStart).
	maxPendingInput = wsReadLimit

	// After a size change, armRedrawSettle holds flushes until the child's
	// redraw has been quiet for redrawSettleQuiet, which must exceed a DEC 2026
	// batch's inter-chunk gaps. Lapsing redrawSettleCap lets one full repaint
	// through and re-arms, at most redrawSettleMaxRearms times, so a redraw
	// longer than the cap still shows whole screens, and once the budget is
	// spent output streams normally (`tail -f`). Never drain vt.Screen on a
	// held pass: only flushFrameBuilder.Build turns drained lines into a frame
	// clients receive.
	redrawSettleQuiet     = 150 * time.Millisecond
	redrawSettleCap       = time.Second
	redrawSettleMaxRearms = 3

	// sizeHoldGrace is how long the size owner's sender keeps the size after its
	// last socket left, so a reconnect (iOS wake, network blip) moves nothing.
	sizeHoldGrace = 3 * time.Second

	// statusProcessExited tells a client the session is dead (close the tab),
	// not transiently disconnected. 4000-4999 is the private close-code range.
	statusProcessExited websocket.StatusCode = 4001

	// WireIncompatibleCloseCode is the definitive WebSocket close code for an
	// explicitly declared peer revision below the receiver's supported floor.
	// The server sends it to a stale client; a client may send it to a server
	// whose declared revision is below its own floor.
	WireIncompatibleCloseCode websocket.StatusCode = 4002

	// wireIncompatibleClientReason must fit the WebSocket close-reason limit
	// (RFC 6455 section 5.5: 123 bytes); the detailed versions are logged.
	wireIncompatibleClientReason = "client wire protocol is below the server minimum; reload or upgrade the client"

	// statusUnknownSession closes an accepted upgrade whose ?session= id the
	// manager does not know. A pre-upgrade 404 reaches JS only as an opaque
	// 1006, which a client must treat as transient and would retry forever.
	// Like 4001 it is definitive, and clients route both to the ended state.
	statusUnknownSession websocket.StatusCode = 4004

	// exitedAttachReplayGrace is how long after its attach a client whose
	// session has exited keeps the socket, so its resumeAck and final-screen
	// replay land before the 4001 close. A client sends resume as its first
	// frame, so only a client that never speaks resume waits the full grace.
	exitedAttachReplayGrace = 3 * time.Second

	// maxScrollLinesPerFrame keeps a scroll frame under the wire's uint16
	// num_lines and splits a large drained burst into small frames.
	maxScrollLinesPerFrame = 1000

	// historyPageSize makes one page reply exactly one scroll frame;
	// pageByteBudget can shorten it further.
	historyPageSize = maxScrollLinesPerFrame
	// paginationMinRing is the ring depth at which the server declares paging
	// (exported as MinPagingCapacity). It must stay derived from maxReplayLines:
	// a deeper ring withholds rows from the bounded resume replay, and paging is
	// the only way a client can fetch them.
	paginationMinRing = maxReplayLines + 1
	// maxReplayLines caps controlMsg.ReplayMax, sized to bound the resume
	// batch's bytes within its write context, not to the ring depth. The client
	// clamps to the same constant, so the sent value equals the honored one,
	// which its replay-jump prediction depends on.
	maxReplayLines = 2000
	// historyBurst/historyRefill are the per-socket history token bucket, a
	// floor against bursts and socket churn, not an aggregate abuse bound. The
	// client paces itself at one token per 2 s, so a healthy client stays under.
	historyBurst  = 4
	historyRefill = 1500 * time.Millisecond
	// historyWriteTimeout matches the resume batch, not live dispatch: a page
	// reply holds writeMu, which dispatchFrame's fan-out waits on. The client's
	// 8 s data timeout fires first by design.
	historyWriteTimeout = 10 * time.Second

	// A resize below the minimum is floored, not dropped: an iPad keyboard
	// slide reports near-zero sizes, and the start path must still fire.
	minResizeCols = 20
	minResizeRows = 5

	// maxResizeCols/maxResizeRows must not exceed vt.Screen's grid cap, or the
	// PTY is sized past the screen; TestResizeCeilingFitsScreen pins them.
	maxResizeCols = 1000
	maxResizeRows = 1000

	ctlTypeResize = "resize"
	ctlTypeResume = "resume"
	// ctlTypeUpgrade, the first TEXT message from a client that saw resumeAck
	// serverWireVersion >= 4, latches the connection to typed framing.
	ctlTypeUpgrade = "upgrade"
	ctlTypePing    = "ping"
	// ctlTypeHistory requests a page of retained scrollback by absolute index.
	ctlTypeHistory = "history"
	// ctlTypeFocus reports the client widget's focus; focusReportLocked derives
	// the DEC 1004 answer. Against a server without resumeAckFlagServerFocus the
	// client drops it, so one party alone answers for a session.
	ctlTypeFocus = "focus"
	// ctlTypeEphemeralInput carries best-effort input outside the resume ledger
	// (ephemeralInputControl).
	ctlTypeEphemeralInput = "ephemeralInput"
	// visible says whether the client's page is in front, for WithUse.
	ctlTypeVisible = "visible"
	// maxLoggedControlTypeBytes bounds the client-chosen type an unrecognized
	// control logs; every real control type is under 16 bytes.
	maxLoggedControlTypeBytes = 32

	// defaultScrollbackCapacity is sized from measured long sessions (p99 about
	// 61,000 lines). The ring grows on demand at about 345 bytes per line,
	// about 34 MB at this ceiling.
	defaultScrollbackCapacity = 100_000
)

// ScrollbackEnvVar names the environment variable an operator sets to override
// the retained-history depth. The engine never reads it: a consumer reads it
// and passes the value through ClampScrollbackCapacity to
// WithScrollbackCapacity, so every embedding app interprets it alike.
const ScrollbackEnvVar = "SCROLLBACK"

// DefaultScrollbackCapacity is the retained-history depth a handler uses when a
// consumer sets none, exported so a consumer can report the effective depth.
const DefaultScrollbackCapacity = defaultScrollbackCapacity

// MinPagingCapacity is the retained-history depth at or above which the handler
// declares demand-paged scrollback to its client. Below it the resume replay
// carries the whole ring, so there is nothing to page.
// Prefer ClampScrollbackCapacity over comparing against it.
const MinPagingCapacity = paginationMinRing

// ClampScrollbackCapacity turns an operator-supplied retained-history depth into
// the one to configure, plus a human-readable reason when it changed it; the
// reason is empty otherwise. The reason names ScrollbackEnvVar and never n, so
// a consumer may log it as given. A negative depth becomes 0, which disables
// scrollback. A depth between 1 and MinPagingCapacity is clamped up: too shallow
// to declare paging, it would make the browser hold its whole legacy buffer, so
// less server history would cost more client memory. There is no upper bound: the ring
// allocates only what it fills, so a depth no session reaches keeps everything.
func ClampScrollbackCapacity(n int) (capacity int, reason string) {
	if n < 0 {
		return 0, ScrollbackEnvVar + " is negative; treating it as 0 (scrollback disabled)"
	}
	if n > 0 && n < MinPagingCapacity {
		return MinPagingCapacity, fmt.Sprintf(
			"%s is below the %d lines needed to offer demand-paged history, which would make the browser "+
				"hold its whole legacy buffer instead of paging: using %d",
			ScrollbackEnvVar, MinPagingCapacity, MinPagingCapacity,
		)
	}
	return n, ""
}

// Option configures optional behavior of the Handler.
type Option func(*handlerConfig)

// handlerConfig holds optional configuration applied via functional options.
type handlerConfig struct {
	logger        *slog.Logger
	originPolicy  *OriginPolicy
	onProcessExit func(error)
	// accessEnded is WithAccessEnded's, use WithUse's or nil.
	accessEnded func(cause error) bool
	use         func(r *http.Request, use Use)
	// errs writes the origin refusal; a manager that builds the handler
	// replaces the default with its own.
	errs  ErrorResponder
	theme *vt.Theme
	// A nil containment, the default, disables process containment.
	containment *Containment
	// restoredProgram is WithRestoredProgram's record, nil without one.
	restoredProgram    *ProgramResume
	containmentID      SessionID
	workDir            string
	commandLogValue    string
	env                []string
	containSample      time.Duration
	scrollbackCapacity int
	// minContrast of 0, like 1, leaves the contrast floor off.
	minContrast   float64
	startBound    time.Duration
	keepUnfocused bool
	programResume bool
}

// WithWorkDir sets the working directory for the spawned process.
func WithWorkDir(dir string) Option {
	return func(c *handlerConfig) { c.workDir = dir }
}

// WithLogger injects a structured logger; nil disables logging.
func WithLogger(l *slog.Logger) Option {
	return func(c *handlerConfig) {
		if l == nil {
			// A nil *slog.Logger panics on method calls; use a discard handler.
			l = slog.New(slog.DiscardHandler)
		}
		c.logger = l
	}
}

// WithCommandLogValue replaces the child's argv in the process-start log
// line's "command" attribute, the engine's only argv-bearing log site. Pass a
// fixed marker such as "[redacted]" when argv may carry a credential
// (CWE-532). An empty v is ignored, keeping the default argv logging.
func WithCommandLogValue(v string) Option {
	return func(c *handlerConfig) {
		if v != "" {
			c.commandLogValue = v
		}
	}
}

// WithEnv sets additional environment variables for the spawned process.
func WithEnv(env []string) Option {
	return func(c *handlerConfig) { c.env = env }
}

// WithScrollbackCapacity sets how many scrollback lines are retained for
// resume replay and demand-paged history; the default is
// DefaultScrollbackCapacity. A negative n is treated as 0, which disables
// scrollback: nothing survives scrolling off the live screen. The buffer grows
// on demand, so for "unlimited" pass a number no session will reach. Below
// MinPagingCapacity the handler does not declare paging; pass the value
// through ClampScrollbackCapacity first.
func WithScrollbackCapacity(n int) Option {
	return func(c *handlerConfig) {
		c.scrollbackCapacity = max(n, 0)
	}
}

// WithOriginPolicy widens the browser origins allowed to open this handler's
// WebSocket beyond same-origin. Build the policy with NewOriginPolicy; a nil
// policy (the default) means same-origin only.
//
// Pass the same policy to WithManagerOriginPolicy when the handler is served
// through a SessionManager, so a widened origin also reaches the manager's
// unknown-session socket.
func WithOriginPolicy(p *OriginPolicy) Option {
	return func(c *handlerConfig) { c.originPolicy = p }
}

// WithOnProcessExit registers a callback invoked when the child process exits.
// The child's final output is on the screen by then, unless a process still
// holding the terminal keeps it open past a one-second drain bound. It also runs,
// with the error, when a session that starts at its first client's resize ends
// before its process starts: the start failed or the queued input passed 64 KiB.
// It does not run for a session closed before its process started. The teardown
// waits for fn, so fn may call Close but never Shutdown, which would wait for it.
func WithOnProcessExit(fn func(error)) Option {
	return func(c *handlerConfig) { c.onProcessExit = fn }
}

// WithKeepUnfocused holds the child, when keep is true, in the unfocused DEC
// 1004 state: whenever it enables focus reporting the server writes a
// focus-out and never a focus-in, so a program that emits OSC 9 notifications
// only while unfocused keeps emitting them. The default false reports real
// focus; the last WithKeepUnfocused wins.
func WithKeepUnfocused(keep bool) Option {
	return func(c *handlerConfig) { c.keepUnfocused = keep }
}

// WithTheme sets the default foreground, background, and cursor colors. Pass
// the colors your client actually renders: the background decides what
// COLORFGBG tells programs, dark or light, and WithMinimumContrast measures
// against it where the program set no background of its own. Sessions answer no
// color query (docs/security-model.md).
// Defaults to vt.DefaultTheme (a dark scheme). Build colors with vt.RGB.
func WithTheme(t vt.Theme) Option {
	return func(c *handlerConfig) { c.theme = &t }
}

// WithMinimumContrast sets a floor on the WCAG contrast ratio between a run's
// text and its background, clamped to 1..21; off (1) by default. A foreground
// below the floor is blended toward white or black; backgrounds and default
// foregrounds are untouched. 4.5 is the WCAG AA floor for body text.
// vt.WithMinimumContrast owns the details.
func WithMinimumContrast(ratio float64) Option {
	return func(c *handlerConfig) { c.minContrast = ratio }
}

// sessionState is one sender's input ledger, kept across WS reconnects and
// named by the resume control message. received is the ack the client compares
// to its sent count to decide what to retransmit. A sender has one live
// transport, so a ledger has at most one owner socket: a resume transfers
// ownership and fences the previous owner, and a non-owner's input is dropped.
type sessionState struct {
	// lastSeen is guarded by clientRegistry.mu.
	lastSeen time.Time
	// owner is guarded by mu.
	owner *clientState
	// claimSeq orders this sender's last size claim and firstAttach its first
	// socket's attach (see clientRegistry.OwnerSize). Guarded by
	// clientRegistry.mu.
	claimSeq    uint64
	firstAttach uint64
	// received counts the input the PTY's writer has taken (inputQueue.next).
	received atomic.Uint64
	// waiting is what the ledger will count once taken. Guarded by inputQueue.mu.
	waiting int
	// mu serializes a transfer of the ledger with its owner's queueing. Lock order:
	// never take mu while holding clientRegistry.mu.
	mu sync.Mutex
}

// clientState tracks per-WS-connection state. session is atomic so the input
// path can test for an attached ledger without taking clientRegistry.mu. Build
// it with newClientState: its throttles have no usable zero value.
type clientState struct {
	// ws is set once by clientRegistry.Add, so a superseding resume can close it.
	ws      *websocket.Conn
	session atomic.Pointer[sessionState]
	// The throttles take no lock: the socket's serial read loop is their only
	// caller.
	resume    *ratelimit.Bucket
	history   *ratelimit.Bucket
	ephemeral *ratelimit.Bucket
	// lastAckSent is the last inputAck written to this socket, by dispatchFrame,
	// the ackOnly sweep or handleResume; the sweep compares it to the ledger's
	// count so input into a silent app is still acknowledged. Written under
	// writeMu; atomic because AckSweepTargets reads it without.
	lastAckSent atomic.Uint64
	// cols/rows/attachSeq are guarded by clientRegistry.mu and feed OwnerSize.
	cols      int
	rows      int
	attachSeq uint64
	// focused is guarded by clientRegistry.mu and feeds AnyClientFocused.
	focused bool
	// typed, visible and wasVisible feed WithUse's reports.
	typed      atomic.Bool
	visible    atomic.Bool
	wasVisible atomic.Bool
	used       chan struct{} // 1-buffered
	// access closes when the context of the request that opened the socket ends; nil
	// never does.
	access <-chan struct{}
	// readOnly is WithReadOnly's mark, set before the read loop starts.
	readOnly bool
	// claimed is the sentBytes of the last resume, the read loop's alone.
	claimed uint64
	// displaced closes when fenced is set.
	displaced chan struct{}
	// fenced is set under the ledger's mu once a resume moved ownership to
	// another socket, and never cleared: this socket's input is dropped.
	fenced atomic.Bool
	// writeMu serializes content-frame sequences: coder/websocket serializes
	// single Writes only. A resume and a catch-up hold it across snapshot and
	// batch, so no older frame lands after a newer one.
	writeMu sync.Mutex
	// historyFloor, guarded by writeMu, is the floor the socket was last told
	// of: a frame built under a lower one names superseded indices, so
	// writeClientPayloads keeps only its clipboard.
	historyFloor uint64
	// batchGen is bumped in the h.mu section of a batch's snapshot (batchLocked).
	// writeClientPayloads strips a frame built under an older generation to
	// its durable payloads.
	batchGen atomic.Uint64
	// resumed is set by the socket's first resume.
	resumed atomic.Bool
	// modesTold/titleTold/gridTold are the announcement versions this socket
	// was sent, written under writeMu by announceTo; handleResume zeroes them.
	modesTold atomic.Uint64
	titleTold atomic.Uint64
	gridTold  atomic.Uint64
	// gridFrames: the socket's latest resume declared it decodes grid frames.
	gridFrames atomic.Bool
	// supersedeFrames: the socket's latest resume declared it decodes
	// supersede frames.
	supersedeFrames atomic.Bool
	// turn is the socket's one writer for frames.
	turn turn
	// through, guarded by writeMu, is one past the last history line the socket was sent.
	through uint64
}

// newClientState returns the state of a new socket, its throttles full.
func newClientState(ws *websocket.Conn) *clientState {
	return &clientState{
		ws:        ws,
		resume:    ratelimit.NewBucket(resumeRefillEvery, resumeBurst),
		history:   ratelimit.NewBucket(historyRefill, historyBurst),
		ephemeral: ratelimit.NewBucket(ephemeralRefill, ephemeralBurst),
		displaced: make(chan struct{}),
		used:      make(chan struct{}, 1),
	}
}

// resumeBurst / resumeRefillEvery parameterize the per-socket resume
// throttle: a full bucket serves resumeBurst back-to-back resumes, then one
// more per resumeRefillEvery. Each resume can write a full replay: the burst
// accommodates back-to-back ledger switches, the refill limits sustained replay
// work on one socket, and each new socket starts with a full bucket.
const (
	resumeBurst       = 10
	resumeRefillEvery = 2 * time.Second
)

// Handler serves /ws and tracks shared screen state. Multiple WS clients
// can attach concurrently; the VT screen is the session state.
//
// h.mu guards screen and PTY state; clientRegistry has its own lock. flushLoop
// writes to sockets outside h.mu, so a slow client cannot block input,
// control messages or new connections.
type Handler struct {
	cmd        *exec.Cmd
	screen     *vt.Screen
	registry   *clientRegistry
	builder    *flushFrameBuilder
	scrollback *scrollbackRing
	cancel     context.CancelFunc
	ptmx       *os.File
	// contain is nil with containment off. The process monitor and cost sampler
	// read it lock-free only because ensureStarted starts them after the write;
	// any other reader, Close included, needs h.mu or an atomic.
	contain *sessionCgroup
	// reap is this session's marker reap domain, nil until a spawn starts, after
	// a failed spawn, or when its marker could not be minted. Read under exactly the same rules as
	// contain above: written before the monitor goroutine is created, read only
	// by that goroutine.
	reap *sessionReap
	// resume is nil unless WithProgramResume(true) took effect.
	resume *resumeRecords
	// supersedePending is the supersede a width change left for the next
	// frame, composed with any later change made before that frame. Guarded
	// by h.mu.
	supersedePending *supersedeMap
	// setChanged is the saving manager's change signal, nil outside one; set
	// before the session starts.
	setChanged func() uint64
	// head probes whether the first process has terminated before the
	// monitor sees it; nil before the start and once the exit is latched.
	// Guarded by h.mu.
	head *headProbe
	// exit is the monitor's latch, stored once under h.mu before the drain;
	// nil until then.
	exit        atomic.Pointer[exitLatch]
	exitLatched chan struct{}
	procExitCh  chan struct{}
	// finalFlush, when non-nil, is closed by the first scheduler pass that began
	// after it was set (flushFinalOutput). Guarded by h.mu.
	finalFlush chan struct{}
	// done closes once every goroutine this handler started, teardown included,
	// has returned. It is derived from h.wg, never closed by hand, so it cannot
	// claim teardown finished while a loop still unwinds. Nil until
	// ensureStarted, which makes wait() a no-op on an unspawned handler.
	// Guarded by h.mu.
	done chan struct{}
	// readDone closes when readLoop returns. Nil until ensureStarted. Guarded
	// by h.mu.
	readDone chan struct{}
	// dirty is 1-buffered so markDirty pokes coalesce; an idle flushLoop
	// sleeps on it with no ticker.
	dirty     chan struct{}
	replyWake chan struct{}
	// pendingReplies holds device-query answers for replyLoop. Guarded by h.mu.
	pendingReplies []byte
	sizeHoldTimer  *time.Timer
	// startTimer is the deferred start's fallback (deferStart). Guarded by h.mu.
	startTimer *time.Timer
	// The redraw-settle hold's fields are guarded by h.mu; a zero
	// redrawSettleUntil means the hold is inactive.
	redrawSettleUntil time.Time
	redrawLastData    time.Time
	// closedAt is when the first Close began, stamped before its probe so a
	// reap the probe found running cannot precede it. Guarded by h.mu.
	closedAt         time.Time
	pendingClipboard []byte
	command          []string
	// exitErr retains what cmd.Wait() reported when the process monitor reaped
	// the child: nil for a clean exit, an *exec.ExitError for a non-zero or
	// signalled one. Guarded by h.mu and written exactly once, BEFORE
	// procExitCh closes, so Exited() == true implies this value is final (see
	// the monitor in ensureStarted). Read through ExitError.
	exitErr error
	// endReason is the 4001 close reason endBeforeStart set, nil for a process
	// that ran. Atomic, not under h.mu: List and the status snapshot read it and
	// must not stall on a handler wedged under its own lock.
	endReason atomic.Pointer[string]
	cfg       handlerConfig
	bootEpoch uint64
	// historyFloor is the index below which every line is superseded: raised
	// to the re-wrapped history's first index by a width change and to
	// Committed by ED3. Guarded by h.mu.
	historyFloor uint64
	// floorTrimmed is whether the ring had dropped lines before the width change
	// that set historyFloor. Guarded by h.mu.
	floorTrimmed bool
	// sentThrough is one past the highest line index any frame put on a
	// socket, so a width change commits its history above every index a
	// client holds. Guarded by h.mu.
	sentThrough  uint64
	lastActivity atomic.Int64
	// wg counts every goroutine ensureStarted launches, so the handler can answer
	// "is anything of mine still running" instead of leaving the caller to assume
	// it from the process having exited. Added to only from ensureStarted, which
	// holds h.mu, and never after done is armed.
	wg sync.WaitGroup
	mu sync.Mutex
	// redrawRearms counts how many times the redraw-settle cap has lapsed
	// mid-redraw and coalesced instead of releasing, bounding the coalescing at
	// redrawSettleMaxRearms. Guarded by h.mu. Placed ahead of the atomic.Bool
	// and bool block so that block packs (govet fieldalignment).
	redrawRearms int
	started      atomic.Bool
	// shutdownRequested latches when Close ends the session, keeping that exit
	// out of crashedExit's crashed class. Atomic: the monitor reads it without h.mu.
	shutdownRequested atomic.Bool
	// sizeEstablished is latched true once the PTY has real dimensions (the
	// eager start's default size, or a client resize) and never cleared: the
	// flush builder emits nothing before it, so clients never see a frame
	// rendered against the zero-size screen.
	sizeEstablished          bool
	scrollbackClearedPending bool
	// eraseFloor is where the pending clear's erase ended. Unlike historyFloor
	// it stays there when a width change follows before the frame.
	eraseFloor            uint64
	paletteChangedPending bool
	// clipboardRefused and pendingClipboard are never both set. A later copy or
	// refusal replaces the one still waiting; an empty or non-base64 payload (a
	// clear) changes neither. Guarded by h.mu.
	clipboardRefused bool
	// redrawCoalesceNow marks the one flush pass that must build a FULL repaint
	// because the redraw-settle cap lapsed while the child was still writing
	// (see redrawHoldUntil). Consumed by buildFrame. Guarded by h.mu.
	redrawCoalesceNow bool
	// ptyClosed latches once closePTYLocked closed the PTY master. Guarded by
	// h.mu.
	ptyClosed bool
	// autoTitleWarned makes the automatic-title probe's failure note once-per-
	// session rather than once-per-sweep (see probeAutoTitle). Guarded by h.mu.
	autoTitleWarned bool
	// endedBeforeStart latches once endBeforeStart or Close has ended the session; every
	// later start and input is refused. Guarded by h.mu.
	endedBeforeStart bool
	// headAtClose is what Close's probe found of a started first process
	// whose exit the monitor had not latched; headRunning otherwise. Guarded
	// by h.mu.
	headAtClose headState
	// focusTold is the DEC 1004 state this session's process has been told, so
	// the derivation writes on transitions only (see focusReportLocked), and
	// focusEnableSeen the screen's FocusEnableSeq it last saw. Guarded by h.mu.
	focusTold       toldFocus
	focusEnableSeen uint64
	// soundSeq numbers each statusSnapshot that took DECPS notes. Guarded by h.mu.
	soundSeq uint64
}

// NewHandler returns a terminal handler. command is the argv to spawn
// (required, must be non-empty). Optional behavior is configured via
// functional Option values.
func NewHandler(command []string, opts ...Option) *Handler {
	cfg := handlerConfig{
		scrollbackCapacity: defaultScrollbackCapacity,
		startBound:         defaultStartBound,
		logger:             slog.Default(),
		errs:               writeError,
		accessEnded:        func(error) bool { return false },
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	var vtOpts []vt.Option
	if cfg.theme != nil {
		vtOpts = append(vtOpts, vt.WithTheme(*cfg.theme))
	}
	if cfg.minContrast > vt.MinimumContrastOff {
		vtOpts = append(vtOpts, vt.WithMinimumContrast(cfg.minContrast))
	}
	resume := newResumeRecords(&cfg)
	if resume != nil {
		vtOpts = append(vtOpts, vt.WithProgramResume(true))
	}
	h := &Handler{
		command:     command,
		cfg:         cfg,
		resume:      resume,
		screen:      vt.New(defaultRows, defaultCols, vtOpts...),
		registry:    newClientRegistry(cfg.logger),
		builder:     &flushFrameBuilder{},
		scrollback:  newScrollbackRing(cfg.scrollbackCapacity),
		bootEpoch:   newEpoch(),
		procExitCh:  make(chan struct{}),
		exitLatched: make(chan struct{}),
		dirty:       make(chan struct{}, 1),
		replyWake:   make(chan struct{}, 1),
	}
	h.screen.ProgramReads = h.programReads
	return h
}

// noteSetChange tells a saving manager the session's exit may change the
// saved set.
func (h *Handler) noteSetChange() {
	if h.setChanged != nil {
		h.setChanged()
	}
}

// markDirty pokes the flush scheduler: some state that could produce a frame
// changed (PTY output, resize, resume, input needing an ack sweep). Non-
// blocking — the 1-buffered channel coalesces any number of pokes into one
// pending wakeup, which is all the scheduler needs.
func (h *Handler) markDirty() {
	select {
	case h.dirty <- struct{}{}:
	default:
	}
}

// RegisterRoutes wires /ws on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/ws", h.handleWS)
}

// ServeHTTP implements http.Handler, delegating to the WebSocket handler.
// Used by the host application to wire the terminal as an http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.handleWS(w, r)
}

// Close ends the session and returns without waiting for the teardown it
// starts. It is safe before any start and safe to repeat, and every later start
// is refused. It kills the child (SIGKILL via the cancelled context) and closes
// the PTY; reaping the child, ending the containment cgroup, sweeping escapees
// and telling clients the process is gone continue on the process monitor's
// goroutine. Call Shutdown to wait for that work. The child's exit then counts
// as server-initiated, never as a crash (see crashedExit).
func (h *Handler) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Stored before cancel() so the store is ordered ahead of the kill it
	// triggers, and therefore ahead of the cmd.Wait() return the monitor
	// classifies. Only the first Close probes: a later one would find the
	// kill the first dealt and take it for an exit before the close.
	now := time.Now()
	first := !h.shutdownRequested.Swap(true)
	if first {
		h.closedAt = now
	}
	if first && h.started.Load() && h.exit.Load() == nil {
		h.headAtClose = h.head.state()
		if h.headAtClose == headGone {
			h.resume.endUnseen()
		}
	}
	if first && !h.started.Load() && !h.endedBeforeStart {
		// No process monitor will tell the clients that wait for the start.
		h.endedBeforeStart = true
		close(h.procExitCh)
	}
	h.resume.freeze(now)
	if h.startTimer != nil {
		h.startTimer.Stop()
	}
	h.registry.input.close()
	if h.cancel != nil {
		h.cancel()
	}
	h.closePTYLocked()
}

// closePTYLocked closes the PTY master once and stops the size hold; from then
// on resizeToOwner and armSizeHold do nothing. Caller holds h.mu. h.ptmx keeps
// its value: readLoop and the input paths read it without the lock, so a nil
// store here would race them.
func (h *Handler) closePTYLocked() {
	if h.sizeHoldTimer != nil {
		h.sizeHoldTimer.Stop()
	}
	if h.ptmx == nil || h.ptyClosed {
		return
	}
	_ = h.ptmx.Close() // best-effort during teardown
	h.ptyClosed = true
	h.registry.input.close()
}

// Shutdown ends the session and waits for its teardown to finish, bounded by
// ctx. It returns ctx.Err() if the budget expires first and nil once every
// goroutine the handler started has returned, but for a write to a client that
// takes no data, which ends with its connection. Call it, not Close, before the
// process exits: Close leaves the cgroup teardown, the /proc sweep and the
// client notification in flight. An expiry is the only sign a teardown overran,
// so log it. Size ctx for the child's reap, at most 5s, plus the escape
// teardown: about a second for a tree that must be killed, under ten for one
// that keeps forking or cannot act on SIGKILL.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.Close()
	return h.wait(ctx)
}

// wait blocks until every goroutine ensureStarted launched has returned, or ctx
// expires. Returns nil for a handler that never started one.
func (h *Handler) wait(ctx context.Context) error {
	done := h.teardownDone()
	if done == nil {
		return nil
	}
	return waitClosed(ctx, done)
}

// teardownDone returns the channel that closes once every goroutine the
// handler started has returned, nil when none started; final after Close.
// SessionManager closes every session before waiting on any, so their
// teardown windows overlap instead of summing.
func (h *Handler) teardownDone() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.done
}

// waitRead blocks, after Close, until every report of a read begun before it
// has applied, or ctx expires, which it returns. It does not wait for what
// the reader does after applying, such as logging. Returns nil at once for a
// handler that never started.
func (h *Handler) waitRead(ctx context.Context) error {
	h.mu.Lock()
	done := h.readDone
	h.mu.Unlock()
	if done == nil {
		return nil
	}
	settled := h.resume.settledChan()
	select {
	case <-done:
		return nil
	case <-settled:
		return nil
	default:
	}
	select {
	case <-done:
	case <-settled:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// waitClosed blocks until done closes or ctx expires, preferring done when both
// are already ready. The first non-blocking check is required: a two-case
// select picks a ready case at random, so a finished teardown would report an
// expiry half the time once the caller's budget has also run out.
func waitClosed(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Title returns the current window title (set by the process via OSC 0/2), for
// a session manager or UI to label the session. Empty until the process sets a
// title. Safe for concurrent use; read under the same lock that guards the VT
// screen.
func (h *Handler) Title() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screen.Title
}

// Exited reports whether the child process has exited, or the session ended
// before its process started (endBeforeStart, Close). Non-blocking and race-free
// (procExitCh is closed exactly once). False for a handler whose process has not
// started yet.
func (h *Handler) Exited() bool {
	select {
	case <-h.procExitCh:
		return true
	default:
		return false
	}
}

// ExitError returns what cmd.Wait() reported for the child, the error
// WithOnProcessExit's callback receives: an *exec.ExitError for a non-zero or
// signalled exit, and nil for a clean exit, a process not yet exited, or one
// that never started, closed or not. A session that ended before its process started
// returns the start error or input overflow that ended it. Pair it with Exited
// to tell "not dead yet" from "died cleanly"; the value is final once Exited
// reports true. Safe for concurrent use.
func (h *Handler) ExitError() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.exitErr
}

// setExitError retains the reaped child's wait error. Called exactly once, by
// the process monitor, before procExitCh closes.
func (h *Handler) setExitError(werr error) {
	h.mu.Lock()
	h.exitErr = werr
	h.mu.Unlock()
}

// headState is what a headProbe knows of the first process.
type headState uint8

const (
	headRunning headState = iota
	headGone
	headUnknown
)

// exitLatch is a first process's end as the process monitor saw it.
type exitLatch struct {
	err error
	// beforeClose is whether the exit preceded Close: the monitor saw it
	// first, or Close found the process already terminated.
	beforeClose bool
}

// latchExit records the reaped child's wait status, and reapedAt, when the
// wait returned, before the PTY drains, so a capture taken during the drain
// already counts the exit. Under h.mu it is ordered against Close, which
// decides whether the exit preceded the close. Called exactly once, by the
// process monitor.
func (h *Handler) latchExit(werr error, reapedAt time.Time) {
	if hold := testWaitHold.Load(); hold != nil {
		(*hold)()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	closed := h.shutdownRequested.Load()
	h.exit.Store(&exitLatch{err: werr, beforeClose: !closed || h.headAtClose == headGone})
	h.head.close()
	h.head = nil
	// A reap stamped before the first Close was no kill of Close's, whatever
	// signal ended it.
	if closed && h.headAtClose == headUnknown && (reapedAt.Before(h.closedAt) || !killedByClose(werr)) {
		h.resume.endUnseen()
	}
	h.resume.headExited(reapedAt)
	// Last: whoever waits for it then reads the record, as the last save does.
	close(h.exitLatched)
}

// killedByClose reports whether werr is the death Close deals, SIGKILL or
// the PTY's SIGHUP: a process Close found unprobed and then killed, reaped
// after the close, was running at it. Any other end may have preceded it.
func killedByClose(werr error) bool {
	ee, ok := errors.AsType[*exec.ExitError](werr)
	if !ok {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && (ws.Signal() == syscall.SIGKILL || ws.Signal() == syscall.SIGHUP)
}

// awaitUnseenExit waits, bounded by ctx, for the monitor to latch an exit
// Close could not place before the close; nil at once for any other session.
func (h *Handler) awaitUnseenExit(ctx context.Context) error {
	h.mu.Lock()
	unseen := h.headAtClose != headRunning
	h.mu.Unlock()
	if !unseen {
		return nil
	}
	return waitClosed(ctx, h.exitLatched)
}

// exitedCleanly reports whether the first process ended before any close and
// not as a crash (crashedExit), by the monitor's latch: the session a capture
// leaves out unless it holds a record. Lock-free.
func (h *Handler) exitedCleanly() bool {
	l := h.exit.Load()
	return l != nil && l.beforeClose && !crashedExit(l.err, false)
}

// exitOutcome reports whether the child has exited and, when it has, whether the
// exit counts as a crash under crashedExit's rule. One call so the status sweep
// reads liveness and outcome as a pair rather than deriving the second from a
// second, later observation.
func (h *Handler) exitOutcome() (exited, crashed bool) {
	if !h.Exited() {
		return false, false
	}
	return true, crashedExit(h.ExitError(), h.shutdownRequested.Load())
}

// crashedExit classifies a reaped child's exit: true means a failure an operator
// should see (StatusCrashed), false a normal end (StatusExited). Exit 0 is clean.
// serverInitiated wins over the wait status: a killed or hung-up child of Close,
// Shutdown or the idle reaper is not a crash, or every closed tab would show red.
// SIGHUP is excluded independently, because only the engine closes the PTY
// master. Any other *exec.ExitError (non-zero status, unrequested signal) is the
// crash case. Any other Wait error carries no evidence about the program, so it
// is not a crash: a false crash is the expensive direction.
func crashedExit(werr error, serverInitiated bool) bool {
	if werr == nil || serverInitiated {
		return false
	}
	ee, isExitErr := errors.AsType[*exec.ExitError](werr)
	if !isExitErr {
		return false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGHUP {
		return false
	}
	return true
}

// LastActivity returns the time of the most recent PTY output, or the zero time
// if the process has produced nothing yet. The status stream uses it to derive
// working (recent output) vs idle (quiescent). Lock-free.
func (h *Handler) LastActivity() time.Time {
	ns := h.lastActivity.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// Notification returns the last OSC 9 notification message and its sequence
// number (vt.Screen.NotificationSeq). A reader detects a fresh notification when
// the sequence advances, even if the message text repeats. Safe for concurrent
// use.
func (h *Handler) Notification() (msg string, seq uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screen.Notification, h.screen.NotificationSeq
}

// Progress returns the session's last ConEmu OSC 9;4 progress state: -1 when
// none has been seen (the process never reported progress), else the state
// (0 off, 1 value, 2 error, 3 indeterminate, 4 paused). While the program has
// sent no OSC 7501 report since the last RIS, the status stream maps an active
// state (1 or 3) to working, so OSC 9;4 progress drives the working indicator
// without relying on raw output activity. Safe for concurrent use.
func (h *Handler) Progress() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screen.Progress
}

// ProgressValue returns the percentage carried by the session's last OSC 9;4
// progress sequence: -1 when absent or unknown (no sequence seen, or a state
// that carries no percentage), else 0-100; -1 is not 0%. It omits an OSC 7501
// report's progress, which the status stream's progressValue, the value a
// determinate bar draws, prefers. Safe for concurrent use.
//
// The engine's own status sweep reads the same field through statusSnapshot,
// which batches every status input under one lock.
func (h *Handler) ProgressValue() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screen.ProgressValue
}

// ScrollbackBounds returns the absolute-index bounds of the retained
// scrollback: every index in [oldest, committed) is still retained, and
// committed is the absolute index of the top screen row in the last frame. The
// resume handshake reports the same oldest, and a committed that also counts the
// lines scrolled off since. Both are 0 before the first commit. Indices are
// monotonic and never reused. The pair is read under one lock, so it is always
// consistent. Safe for concurrent use.
func (h *Handler) ScrollbackBounds() (committed, oldest uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.scrollback.Committed(), h.scrollback.OldestIndex()
}

// screenStatus is one atomic read of the status-relevant screen state.
type screenStatus struct {
	notifMsg string // the last OSC 9 notification message
	title    string // the OSC 0/2 window title
	// sound is the DECPS notes taken by this read, numbered by soundSeq.
	sound    []vt.SoundNote
	program  vt.ProgramStatus // the folded OSC 7501 status
	notifSeq uint64           // rises per captured notification (a repeat is still new)
	// programSeq rises per accepted OSC 7501 report, on notifSeq's counter.
	programSeq uint64
	progress   int // OSC 9;4 state: -1 none, 0 clear, 1 value, 2 error, 3 indeterminate, 4 paused
	// progressValue is the OSC 9;4 percentage: -1 absent/unknown, else 0-100.
	progressValue int
	soundSeq      uint64
	// programSeen is whether an OSC 7501 report arrived since the last RIS.
	programSeen bool
}

// statusSnapshot returns every status input the sweep reads (OSC 9;4 state
// and percentage, OSC 9 notification and sequence, OSC 7501 status, title)
// under ONE lock. Reading them through the individual getters can pair a stale
// active progress with a fresh turn-end notification, or a bar with a state
// that has moved on, a torn read computeStatus must never see.
//
// It also takes the queued DECPS notes, so every call drains them: the sweep
// (statusRaw.read) must stay its only production caller.
func (h *Handler) statusSnapshot() screenStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	sound := h.screen.TakeSound()
	if len(sound) > 0 {
		h.soundSeq++
	}
	return screenStatus{
		sound:         sound,
		soundSeq:      h.soundSeq,
		notifMsg:      h.screen.Notification,
		title:         h.screen.Title,
		notifSeq:      h.screen.NotificationSeq,
		progress:      h.screen.Progress,
		progressValue: h.screen.ProgressValue,
		program:       h.screen.ProgramStatus(),
		programSeq:    h.screen.ProgramReportSeq(),
		programSeen:   h.screen.ProgramReported(),
	}
}

// StartEager starts the child process now at the default 80x24 rather than at
// the first client resize, so the process and its activity signal exist before
// any client attaches; the first attach still sends the real resize.
// Idempotent. On a handler closed before its first start it returns an error.
func (h *Handler) StartEager() error {
	return h.ensureStarted(0, 0)
}

// deferStart arms the fallback of a handler that starts at its first client
// resize: with no resize within the start bound, the process spawns at 80x24.
// A no-op once armed, started or closed.
func (h *Handler) deferStart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.startTimer != nil || h.started.Load() || h.shutdownRequested.Load() || h.endedBeforeStart {
		return
	}
	h.startTimer = time.AfterFunc(h.cfg.startBound, func() { h.startDeferred(0, 0) })
}

// startDeferred starts a process that waited for its first client, and ends the
// session when the start fails, so no client is left on a session that never
// runs. It reports whether the start was refused or failed.
func (h *Handler) startDeferred(cols, rows int) (failed bool) {
	err := h.ensureStarted(cols, rows)
	if err == nil {
		return false
	}
	h.logStartFailure(err)
	if !errors.Is(err, errHandlerClosed) {
		h.endBeforeStart(err, EndReasonStartFailed)
	}
	return true
}

// endBeforeStart ends a session whose process has not started, as an exit ends
// one that ran: cause becomes the exit error, procExitCh closes, so every
// client closes with 4001 and reason, and the exit callback runs. A no-op once
// the process has started, the session is closed, or it already ended.
func (h *Handler) endBeforeStart(cause error, reason string) {
	h.mu.Lock()
	ended := h.latchEndBeforeStartLocked(cause, reason)
	h.mu.Unlock()
	if ended {
		h.finishEndBeforeStart(cause)
	}
}

// latchEndBeforeStartLocked records the end under h.mu, so a start waiting on
// h.mu is refused (ensureStarted), and reports whether it did. Called with h.mu
// held.
func (h *Handler) latchEndBeforeStartLocked(cause error, reason string) bool {
	if h.started.Load() || h.shutdownRequested.Load() || h.endedBeforeStart {
		return false
	}
	h.endedBeforeStart = true
	h.endReason.Store(&reason)
	h.exitErr = cause
	now := time.Now()
	h.exit.Store(&exitLatch{err: cause, beforeClose: true})
	h.resume.headExited(now)
	close(h.exitLatched)
	h.registry.input.close()
	if h.startTimer != nil {
		h.startTimer.Stop()
	}
	return true
}

// finishEndBeforeStart announces an end latchEndBeforeStartLocked recorded,
// without h.mu.
func (h *Handler) finishEndBeforeStart(cause error) {
	close(h.procExitCh)
	h.markProgramExited()
	h.noteSetChange()
	if h.cfg.onProcessExit != nil {
		// Runs on a client's read loop or the fallback timer, which a callback
		// panic must not take down, as the process monitor does not.
		defer func() {
			if r := recover(); r != nil {
				h.cfg.logger.Error(callbackPanicked, "callback", "process_exit", "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		h.cfg.onProcessExit(cause)
	}
}

// writeInput queues msg for the PTY, for state's ledger. applied is false when another
// socket has taken the ledger over. Past maxQueuedInput it waits for the program to
// read. Before the spawn, input that takes the queue past maxPendingInput ends the
// session and returns errHandlerClosed, as does input after the session ended.
func (h *Handler) writeInput(ctx context.Context, state *clientState, msg []byte) (applied bool, err error) {
	if !h.started.Load() {
		if started, applied, err := h.queueBeforeStart(state, msg); !started {
			return applied, err
		}
	}
	if !h.registry.input.awaitRoom(ctx, state.session.Load(), state.displaced) {
		return false, nil
	}
	return h.registry.ApplyInput(state, msg)
}

// queueBeforeStart is writeInput while no process runs. It reports started, with
// nothing queued, when one has started meanwhile.
func (h *Handler) queueBeforeStart(state *clientState, msg []byte) (started, applied bool, err error) {
	h.mu.Lock()
	if h.started.Load() {
		h.mu.Unlock()
		return true, false, nil
	}
	if h.shutdownRequested.Load() || h.endedBeforeStart {
		h.mu.Unlock()
		return false, false, errHandlerClosed
	}
	applied, err = h.registry.ApplyInput(state, msg)
	// Latched before the unlock: a start waiting on h.mu would otherwise spawn
	// in the gap with the over-cap input queued.
	if h.registry.input.len() > maxPendingInput &&
		h.latchEndBeforeStartLocked(errInputOverflow, EndReasonInputOverflow) {
		h.mu.Unlock()
		inputOverflowHook()
		h.cfg.logger.Warn("terminal.input.overflowed", "detail", "Too much was typed before the program started, so the terminal was closed.",
			"cap_bytes", maxPendingInput)
		h.finishEndBeforeStart(errInputOverflow)
		return false, false, errHandlerClosed
	}
	h.mu.Unlock()
	return false, applied, err
}

// exitAwareClose returns statusProcessExited (4001) and the session's end
// reason when the child process has exited (procExitCh is closed), otherwise a
// normal closure. The non-blocking receive is race-free: channel operations
// synchronize and a closed channel is always ready.
func (h *Handler) exitAwareClose() (code websocket.StatusCode, reason string) {
	select {
	case <-h.procExitCh:
		return statusProcessExited, h.exitReason()
	default:
		return websocket.StatusNormalClosure, ""
	}
}

// exitReason is the 4001 close reason: endReason, empty for a process that ran.
func (h *Handler) exitReason() string {
	if p := h.endReason.Load(); p != nil {
		return *p
	}
	return ""
}

// closeOnProcExit closes the client WS with statusProcessExited when the child
// exits, or returns when ctx is done. It closes the socket directly: canceling
// the read's context makes coder/websocket fail with 1006 instead of a clean
// 4001. A client whose resume is still on its way, because it attached after the
// exit or a moment before, gets until exitedAttachReplayGrace after its attach for
// resumeServed (closed once handleResume wrote the final state) before the close.
func (h *Handler) closeOnProcExit(ctx, access context.Context, ws *websocket.Conn, resumeServed <-chan struct{}) {
	grace := time.NewTimer(exitedAttachReplayGrace)
	defer grace.Stop()
	select {
	case <-ctx.Done():
		return
	case <-h.procExitCh:
	}
	select {
	case <-ctx.Done():
		return
	case <-resumeServed:
	case <-grace.C:
	}
	code, reason := h.closeFor(access)
	ws.Close(code, reason) // #nosec G104 -- best-effort
}

// errHandlerClosed is ensureStarted's refusal to start a child once Close has
// run or the session ended before its start.
var errHandlerClosed = errors.New("terminal: session closed")

// inputOverflowHook runs between the overflow's latch and its announcement; a
// test seam for a start that waits on h.mu meanwhile. A no-op in production.
var inputOverflowHook = func() {}

// errInputOverflow is the exit error of a session whose queued input passed
// maxPendingInput before its process started.
var errInputOverflow = errors.New("terminal: input before the process started passed its cap")

// logStartFailure logs a client-triggered start that failed. A refusal after
// Close is the expected end of a session, not a failure.
func (h *Handler) logStartFailure(err error) {
	if errors.Is(err, errHandlerClosed) {
		h.cfg.logger.Debug("terminal.program.start_too_late", "detail", "The terminal was closed before its program started.")
		return
	}
	h.cfg.logger.Error("terminal.program.start_failed", "detail", "The program could not be started, so the terminal closes.", "error", err)
}

// ensureStarted spawns the process if not already running, sized at
// the given dimensions. cols/rows ≤ 0 fall back to defaults so callers
// who don't yet know the client size can still start the process.
// Idempotent: concurrent callers all see started==true after the
// first returns; cols/rows on subsequent calls are ignored.
func (h *Handler) ensureStarted(cols, rows int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started.Load() {
		return nil
	}
	// Shutdown may already have returned, so a child started now would outlive
	// it. Close stores the latch under h.mu, which orders this check against it.
	if h.shutdownRequested.Load() || h.endedBeforeStart {
		return errHandlerClosed
	}
	if len(h.command) == 0 {
		return errors.New("terminal: empty command")
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	cmd := exec.CommandContext(ctx, h.command[0], h.command[1:]...) // #nosec G204
	// Force-kill a child that ignores the PTY-close SIGHUP: Close/reap cancels ctx
	// (default Cancel = SIGKILL) and WaitDelay bounds the grace so cmd.Wait cannot
	// block the monitor goroutine forever.
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = h.cfg.workDir
	h.reap = h.newSessionReap()
	cmd.Env = h.childEnv(h.reap)
	if cols < 1 {
		cols = defaultCols
	}
	if rows < 1 {
		rows = defaultRows
	}
	h.contain = h.beginContainment(cmd)
	ptmx, err := startSessionPTY(cmd, cols, rows)
	// The cgroup fd is only needed at clone time; holding it would leak one
	// descriptor per session. Released on the failure path too.
	h.contain.releaseFD()
	if err != nil {
		h.contain.teardown()
		h.contain = nil
		// A spawn that never produced a process has no tree to reap, but the
		// domain is dropped anyway so a later teardown cannot scan for a marker
		// nothing ever carried.
		h.reap = nil
		return err
	}
	h.ptmx = ptmx
	h.cmd = cmd
	h.head = openHeadProbe(cmd.Process.Pid)
	h.started.Store(true)
	if h.startTimer != nil {
		h.startTimer.Stop()
	}
	h.sizeEstablished = true
	h.screen.Resize(rows, cols)
	loggedCommand := any(h.command)
	if h.cfg.commandLogValue != "" {
		loggedCommand = h.cfg.commandLogValue
	}
	// Captured once: the monitor below needs it after cmd.Wait, where reading
	// cmd.Process would race the exec package's own bookkeeping.
	pid := cmd.Process.Pid
	h.cfg.logger.Info("terminal.program.started",
		"pid", pid, "command", loggedCommand, "cols", cols, "rows", rows)

	// PTY reader goroutine — feeds VT screen and notifies clients.
	readDone := make(chan struct{})
	h.readDone = readDone
	h.wg.Go(func() {
		defer close(readDone)
		h.readLoop(ctx)
	})
	// Flush scheduler — sends screen updates to all clients.
	h.wg.Go(func() { h.flushLoop(ctx) })
	h.wg.Go(func() { h.replyLoop(ctx) })
	h.wg.Go(func() { h.inputLoop(ctx) })
	// Periodic per-session cost line, when the consumer asked for one. Stopped
	// explicitly by the monitor before teardown, not just by ctx.
	stopSampler := h.startCostSampler(ctx)
	// Process monitor — reaps the child (so it does not linger as a
	// zombie), fires the documented onProcessExit callback with the
	// exit status, and cancels the read/flush loops on natural child
	// exit so the scheduler goroutine does not leak after the process dies.
	h.wg.Go(func() {
		werr := cmd.Wait() // reap; werr carries the exit status
		reapedAt := time.Now()
		// Nothing in latchExit or setExitError can panic, so both are safe
		// ahead of the teardown defer below.
		h.latchExit(werr, reapedAt)
		awaitReadDrain(readDone)
		h.flushFinalOutput(ctx)
		// Retain the outcome BEFORE procExitCh closes, so any reader that sees
		// Exited() == true also sees the final exit error (exitOutcome reads
		// the pair).
		h.setExitError(werr)
		// Deferred first so it runs last: the /proc walk must not delay the
		// procExitCh broadcast, Exited() and every client's 4001 close.
		defer h.reap.teardown()
		// Guarantee client notification (procExitCh drives the 4001 close) and
		// loop teardown even if the consumer onProcessExit callback panics; a
		// callback panic must not crash the server or strand attached clients.
		// procExitCh is closed exactly once: this monitor runs once per handler.
		defer func() {
			// Broadcast process exit so attached WS clients close with
			// statusProcessExited (4001) rather than a normal closure.
			close(h.procExitCh)
			// After the close, and statusRaw.read snapshots before exitOutcome,
			// so a sweep that reads the dropped records also reads the exit.
			h.markProgramExited()
			h.noteSetChange()
			cancel() // stop readLoop/flushLoop on child exit
			// Free the PTY master fd immediately on natural exit; otherwise an
			// exited-but-undeleted session holds it until Close/reap (reaper
			// is off by default).
			h.mu.Lock()
			h.closePTYLocked()
			h.mu.Unlock()
			if r := recover(); r != nil {
				h.cfg.logger.Error(callbackPanicked, "callback", "process_exit", "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		// Containment teardown runs only here, Close's path included (its cancel
		// kills the head, so this Wait returns). Stop sampling before removal.
		stopSampler()
		h.contain.teardown()

		// INFO, not WARN: a non-zero exit is an ordinary session end. The peaks
		// are cgroup high-water marks; tasks_peak counts TIDs (pids.peak), and
		// both are 0 with containment off.
		memPeak, tasksPeak := h.contain.peaks()
		h.cfg.logger.Info("terminal.program.ended",
			"pid", pid, "error", werr,
			"mem_peak_bytes", memPeak, "tasks_peak", tasksPeak)
		if h.cfg.onProcessExit != nil {
			h.cfg.onProcessExit(werr)
		}
	})
	// Arm the completion signal. A bare `go` on purpose: this goroutine's whole
	// job is to observe h.wg, so counting it in h.wg would deadlock. It holds no
	// session state and ends with the four above.
	h.done = make(chan struct{})
	go func(done chan struct{}) {
		h.wg.Wait()
		close(done)
	}(h.done)
	return nil
}

// childEnv assembles a session's environment. TERM/COLORTERM advertise 256-color
// and truecolor; TERM_PROGRAM=iTerm.app at version 3.6.6 advertises an iTerm2
// identity, whose OSC 9;4 progress and DEC 2026 synchronized output the engine
// implements. COLORFGBG stands in for the color answers where programReads keeps
// them back. h.cfg.env is appended last so WithEnv wins. The reap marker goes
// FIRST so the reap scan reads a bounded environ prefix. stripEngineKeys owns
// why both sources lose the engine's keys.
func (h *Handler) childEnv(reap *sessionReap) []string {
	inherited := stripEngineKeys(os.Environ())
	consumer := stripEngineKeys(h.cfg.env)
	env := make([]string, 0, len(inherited)+len(consumer)+7)
	if pair := reap.envPair(); pair != "" {
		env = append(env, pair)
	}
	env = append(env, inherited...)
	env = append(env,
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"TERM_PROGRAM=iTerm.app",
		"TERM_PROGRAM_VERSION=3.6.6",
		"COLORFGBG="+colorFGBG(h.cfg.theme),
	)
	if pair := h.resume.envPair(); pair != "" {
		env = append(env, pair)
	}
	return append(env, consumer...)
}

// colorFGBG returns white on black for a dark theme background and black on
// white for a light one: programs that read COLORFGBG tell only that from it.
func colorFGBG(theme *vt.Theme) string {
	if theme != nil {
		bg := theme.Background
		r, g, b := bg>>16&0xff, bg>>8&0xff, bg&0xff
		if 299*r+587*g+114*b >= 128_000 { // ITU-R BT.601 brightness of 128 or more
			return "0;15"
		}
	}
	return "15;0"
}

// stripEngineKeys returns env without any assignment to the reap marker or
// the OSC 7577 token, leaving env itself untouched. os/exec keeps the last
// value of a repeated key, so a later marker would disable reaping; and an
// inherited marker or token belongs to an outer session (a server started
// inside one), which the Program Resume Protocol forbids passing on.
func stripEngineKeys(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, reapMarkerEnv+"=") && !strings.HasPrefix(kv, programResumeTokenEnv+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// startSessionPTY forks the session's process on a new PTY.
func startSessionPTY(cmd *exec.Cmd, cols, rows int) (*os.File, error) {
	return pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}) // #nosec G115 -- cols/rows are floored above and bounded by the client protocol
}

// markProgramExited tells the screen the process exited (vt.Screen.ProgramExited
// owns what that drops).
func (h *Handler) markProgramExited() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.screen.ProgramExited()
}

// exitDrainBound caps how long the process monitor waits, after the child is
// reaped, for readLoop to drain the PTY to EOF/EIO. It must be finite: a
// backgrounded process still holding the slave keeps the master open,
// so the read may never end on its own.
const exitDrainBound = time.Second

// awaitReadDrain blocks until readDone closes or exitDrainBound elapses, so the
// exit callback, procExitCh and the ptmx close all follow the child's final
// output instead of racing it.
func awaitReadDrain(readDone <-chan struct{}) {
	if hold := testExitDrainHold.Load(); hold != nil {
		(*hold)()
	}
	t := time.NewTimer(exitDrainBound)
	defer t.Stop()
	select {
	case <-readDone:
	case <-t.C:
	}
}

// flushFinalOutput waits for one scheduler pass over the drained screen, so
// attached clients get the child's last output before their 4001 close. The wait
// ends with ctx, so a session the server closes is not held up, and a client that
// stopped reading delays the exit by exitDrainBound at most.
func (h *Handler) flushFinalOutput(ctx context.Context) {
	done := make(chan struct{})
	h.mu.Lock()
	h.finalFlush = done
	h.mu.Unlock()
	h.markDirty()
	t := time.NewTimer(exitDrainBound)
	defer t.Stop()
	select {
	case <-done:
	case <-ctx.Done():
	case <-t.C:
	}
}

// testExitDrainHold, when non-nil, is invoked by awaitReadDrain before it waits,
// and testPTYReadHold by readLoop after a read returns data and before the data
// reaches the screen. Test-only: together they hold the reader at the instant the
// monitor starts draining, which no real timing reaches deterministically.
// testWaitHold holds the monitor between the reap and its latch, as a
// descheduled monitor would. Never set in production.
var (
	testExitDrainHold atomic.Pointer[func()]
	testWaitHold      atomic.Pointer[func()]
	testPTYReadHold   atomic.Pointer[func()]
)

func (h *Handler) readLoop(ctx context.Context) {
	buf := make([]byte, ptyReadBuf)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// Begun before the syscall: the reports of a read begun before Close
		// still apply, however late the read returns.
		open := h.resume.beginRead()
		n, err := h.ptmx.Read(buf)
		if n > 0 {
			if hold := testPTYReadHold.Load(); hold != nil {
				(*hold)()
			}
			h.handlePTYRead(buf[:n], open)
		}
		if err != nil {
			return
		}
	}
}

// handlePTYRead feeds raw PTY output to the screen under h.mu and hands any
// query response to replyLoop, which owns PTY replies. open is whether the
// read that returned data began before the session was closed.
func (h *Handler) handlePTYRead(data []byte, open bool) {
	h.lastActivity.Store(time.Now().UnixNano())
	h.mu.Lock()
	if !h.redrawSettleUntil.IsZero() {
		// Redraw-settle hold armed (post-resize): every PTY byte is redraw
		// output, so it extends the quiet window (redrawHoldUntil).
		h.redrawLastData = time.Now()
	}
	end := h.historyEnd()
	h.screen.Write(data) //nolint:errcheck // screen.Write always returns nil
	if h.screen.TakeScrollbackCleared() {
		// ED3 (erase scrollback): the app discarded its saved lines (an inline
		// TUI does this on every resize redraw). Clear the retained ring to
		// match a real terminal and flag the next frame to tell clients to drop
		// history. The lines no frame had carried yet are gone too, but a resume
		// or a page may have, so their indices are spent.
		h.scrollback.Clear(end)
		h.scrollbackClearedPending = true
		h.historyFloor = h.scrollback.Committed()
		h.floorTrimmed = false
		h.eraseFloor = h.historyFloor
		// A width change not sent yet maps old lines to rows that are gone now.
		h.supersedePending = nil
	}
	if h.screen.TakePaletteChanged() {
		// OSC 4/104 changed the palette; defer a full repaint to the next frame.
		h.paletteChangedPending = true
	}
	if clip := h.screen.TakeClipboard(); len(clip) > 0 {
		// OSC 52 copy; hand it to the next frame as a clipboard message.
		h.pendingClipboard = clip
		h.clipboardRefused = false
	}
	if h.screen.TakeClipboardRefused() {
		h.pendingClipboard = nil
		h.clipboardRefused = true
	}
	resp := h.screen.TakeResponse()
	h.queueReplyLocked(resp)
	// A 1004 enable edge re-reports the session's current focus state.
	reply := len(resp) > 0 || h.screen.FocusEnableSeq != h.focusEnableSeen
	_, refused := h.resume.apply(h.screen.TakeProgramResumeReports(), time.Now(), open)
	h.mu.Unlock()
	h.resume.logRefused(refused)
	// PTY output is the primary dirty source: wake the flush scheduler.
	h.markDirty()
	if reply {
		h.wakeReplies()
	}
}

// flushFrame is the per-flush snapshot built under h.mu and consumed
// outside the lock. Holding the lock during the network write would
// stall every other goroutine on a slow client; the snapshot pattern
// keeps the lock window bounded to local memory work.
type flushFrame struct {
	clients map[*websocket.Conn]uint64
	// writers/gens carry the dispatch-safety metadata captured with the same
	// registry snapshot as clients: the per-socket state whose writeMu/
	// batchGen gate the actual writes, and the batch generation this frame
	// was built against (see clientState.batchGen and dispatchFrame).
	writers     map[*websocket.Conn]*clientState
	gens        map[*websocket.Conn]uint64
	rows        [][]vt.WireRun
	scrollLines []vt.HistoryRow
	// supersede and historyTail carry a width change: the supersede for a
	// declaring socket and the newest retained rows, from historyTailFirst, at
	// their new indices for every socket.
	supersede        *supersedeMap
	historyTail      [][]vt.WireRun
	changed          []int
	clipboardPayload []byte
	announce         announcement
	historyTailFirst uint64
	historyFloor     uint64 // h.historyFloor once the frame was built, the space its indices are in
	base             uint64 // absolute index of the top screen row (changed[y] -> base+y)
	scrollFirstIdx   uint64 // absolute index of scrollLines[0]
	curRow           int
	curCol           int
	screenHeight     int
	cursorStyle      uint8
	cursorHidden     bool
	cursorBlink      bool
	altActive        bool
	bell             bool
	// scrollbackCleared signals the client to drop its scrollback history
	// (all indices below base) because the app issued ED3 (erase scrollback).
	scrollbackCleared bool
	// eraseComplete is whether the ring and this frame hold every line from
	// eraseFloor on. Both are set with scrollbackCleared.
	eraseComplete bool
	eraseFloor    uint64
}

// historyThrough is one past the last history line a socket holds once it has the frame,
// 0 for a frame that carries only a clipboard event.
func (f *flushFrame) historyThrough() uint64 {
	return f.scrollFirstIdx + uint64(len(f.scrollLines))
}

// retainSuspendedScrollback drains lines produced with no attached clients into
// the retained main-screen history. The caller holds h.mu. One-shot signals
// deliberately remain pending for the next attach.
func (h *Handler) retainSuspendedScrollback() {
	if !h.sizeEstablished {
		return
	}
	h.commitDrained()
}

// commitDrained appends the screen's pending drain to the retained ring. The
// caller holds h.mu.
func (h *Handler) commitDrained() {
	if drained := h.screen.DrainScrollback(); len(drained) > 0 {
		h.scrollback.Append(drained)
	}
}

// historyEnd is one past the last main-screen history line: the retained ones, then
// those that scrolled off since the last frame. Only a frame commits these, so that
// it brings them to every client, whatever one of them has read of them before. The
// caller holds h.mu.
func (h *Handler) historyEnd() uint64 {
	return h.scrollback.Committed() + uint64(len(h.screen.Drained))
}

// historyFrom returns up to maxLines history lines from index abs on for one client,
// the ones no frame has carried yet included, and the index of the first. The caller
// holds h.mu.
func (h *Handler) historyFrom(abs uint64, maxLines int) (first uint64, lines [][]vt.WireRun) {
	first, lines = h.scrollback.LinesRange(abs, maxLines)
	committed := h.scrollback.Committed()
	skip := min(max(abs, committed)-committed, uint64(len(h.screen.Drained)))
	if len(lines) == 0 {
		first = committed + skip
	}
	for _, row := range h.screen.Drained[skip:] {
		if len(lines) >= maxLines {
			break
		}
		lines = append(lines, copyLine(row.Runs))
	}
	return first, lines
}

// buildFrame computes the next outbound frame under h.mu. Returns a nil frame
// if there is nothing to send (no resize yet, flush held, no attached
// clients, or no changed rows and no scroll lines). holdUntil is non-zero
// when a flush hold is active — a DEC 2026 synchronized-output hold or the
// post-resize redraw-settle hold — and the scheduler arms a retry at that
// deadline so a final held redraw with no subsequent PTY byte still flushes
// (a trigger-only scheduler would strand it).
func (h *Handler) buildFrame() (frame *flushFrame, holdUntil time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()

	clients, writers, gens := h.registry.Snapshot()
	if len(clients) == 0 {
		// Zero-client suspension: nobody to render for. Retain history
		// but skip RenderRowWire/diff entirely. One-shot signals (palette
		// repaint, ED3 clear, OSC 52 clipboard) stay pending for a later pass
		// with clients.
		h.retainSuspendedScrollback()
		return nil, time.Time{}
	}
	// An OSC 4/104 palette change re-colors already-drawn cells; force a full
	// repaint so every visible row re-resolves through the new palette. The
	// repaint persists if Build produces no frame this pass (flush held / no
	// resize yet), so it still lands on the next frame.
	if h.paletteChangedPending {
		h.builder.RepaintWindow()
		h.paletteChangedPending = false
	}
	holdUntil = h.flushHoldLocked()
	committedBefore := h.scrollback.Committed()
	if holdUntil.IsZero() {
		if h.redrawCoalesceNow {
			// A cap lapse's coalesced update is a full repaint, never a diff of a
			// mid-redraw screen. Consumed here, not at the lapse, so an
			// overlapping DEC 2026 hold cannot swallow it.
			h.builder.RepaintWindow()
			h.redrawCoalesceNow = false
		}
		if h.scrollbackClearedPending {
			// The clear rides only a screen payload, and the erase itself changes
			// no row of the window.
			h.builder.ResendCursorRow()
		}
		frame = h.builder.Build(h.screen, h.sizeEstablished, clients, writers, committedBefore)
	}
	if frame != nil {
		h.sentThrough = max(h.sentThrough, frame.base+uint64(frame.screenHeight)) // #nosec G115 -- the screen height is positive
	}
	if frame != nil && h.supersedePending != nil {
		h.attachRelayoutLocked(frame, committedBefore)
	}
	if frame != nil && len(frame.scrollLines) > 0 {
		h.scrollback.Append(frame.scrollLines)
	}
	if frame != nil && h.scrollbackClearedPending {
		frame.scrollbackCleared = true
		frame.eraseFloor = h.eraseFloor
		// This frame still brings the lines a small ring has dropped already.
		frame.eraseComplete = min(h.scrollback.OldestIndex(), frame.scrollFirstIdx) <= h.eraseFloor
		h.scrollbackClearedPending = false
	}
	frame = h.attachClipboardLocked(frame, clients)
	if frame != nil {
		frame.writers, frame.gens = writers, gens
		frame.historyFloor = h.historyFloor
	}
	return frame, holdUntil
}

// flushHoldLocked returns the deadline of the active flush hold, or zero for
// none. Caller holds h.mu.
func (h *Handler) flushHoldLocked() time.Time {
	if h.exit.Load() != nil {
		// A hold waits for the rest of a redraw, which an exited child never sends.
		h.screen.ReleaseFlush()
		return time.Time{}
	}
	var until time.Time
	if h.screen.IsFlushHeld() {
		until = h.screen.FlushHoldUntil
	}
	// The redraw-settle hold (armRedrawSettle) gates frames exactly like a
	// DEC 2026 hold but is immune to the child's ESU; fold its deadline in so
	// the scheduler arms a retry at whichever hold lapses last.
	if hu := h.redrawHoldUntil(time.Now()); hu.After(until) {
		until = hu
	}
	return until
}

// attachRelayoutLocked moves the pending width change onto frame, with the
// newest retained rows up to committed, the index of frame's first scroll
// line. Caller holds h.mu, before frame's scroll lines are committed.
func (h *Handler) attachRelayoutLocked(frame *flushFrame, committed uint64) {
	frame.supersede = h.supersedePending
	from := max(h.scrollback.OldestIndex(), committed-min(committed, maxReplayLines))
	frame.historyTailFirst, frame.historyTail = h.scrollback.LinesFrom(from)
	// An undeclared socket reads the change as ED3 on the screen payload, which
	// needs a changed row.
	frame.changed = appendRowIfMissing(frame.changed, frame.curRow, len(frame.rows))
	h.supersedePending = nil
}

// attachClipboardLocked moves a pending OSC 52 copy or refusal onto frame,
// creating one when Build produced none: the event can arrive with no screen
// change and must still reach the clients. Caller holds h.mu.
func (h *Handler) attachClipboardLocked(frame *flushFrame, clients map[*websocket.Conn]uint64) *flushFrame {
	if len(h.pendingClipboard) == 0 && !h.clipboardRefused {
		return frame
	}
	if frame == nil {
		frame = &flushFrame{clients: clients}
	}
	if h.clipboardRefused {
		frame.clipboardPayload = encodeClipboardRefusedMsg()
	} else {
		frame.clipboardPayload = encodeClipboardMsg(h.pendingClipboard)
	}
	h.pendingClipboard = nil
	h.clipboardRefused = false
	return frame
}

// flushPass runs one scheduler pass: build, then dispatch the frame or sweep
// bare acks (input into a silent app must still trim the client outbox).
// Returns the DEC 2026 hold deadline when the pass was suppressed by a hold.
func (h *Handler) flushPass() (holdUntil time.Time) {
	h.mu.Lock()
	final := h.finalFlush
	h.finalFlush = nil
	h.mu.Unlock()
	if final != nil {
		defer func() {
			h.awaitWriters(exitDrainBound) // a page behind gets the last output too
			close(final)
		}()
	}
	frame, holdUntil := h.buildFrame()
	if frame != nil {
		h.dispatchFrame(frame)
		return holdUntil
	}
	h.sweepAcks()
	return holdUntil
}

// flushLoop is the coalescing flush scheduler. Idle, it sleeps on h.dirty with
// no wakeups. The first output after idle flushes at once, so a keystroke echo
// waits on no tick; sustained output keeps frames at least flushInterval
// apart. A DEC 2026 hold arms a retry at its release deadline, so the final
// held redraw flushes even when no PTY byte follows it.
func (h *Handler) flushLoop(ctx context.Context) {
	for h.waitForDirty(ctx) {
		if !h.flushBurst(ctx) {
			return
		}
	}
}

// flushBurst passes immediately, then keeps passing while work arrives with
// passes spaced one flushInterval apart. A full quiet window ends the burst;
// context cancellation ends the scheduler.
func (h *Handler) flushBurst(ctx context.Context) bool {
	for {
		holdUntil := h.flushPass()
		if !holdUntil.IsZero() {
			if !h.waitForHoldRetry(ctx, holdUntil) {
				return false
			}
			continue
		}
		gotMore, alive := h.waitForBatchWindow(ctx)
		if !alive {
			return false
		}
		if !gotMore {
			return true
		}
	}
}

// waitForDirty blocks without a timer while the scheduler is idle.
func (h *Handler) waitForDirty(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-h.dirty:
		return true
	}
}

// waitForHoldRetry waits until the current synchronized-output hold expires,
// or returns early on another dirty poke so the live deadline can be re-read.
func (h *Handler) waitForHoldRetry(ctx context.Context, holdUntil time.Time) bool {
	timer := time.NewTimer(max(time.Until(holdUntil), 0))
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-h.dirty:
		timer.Stop()
		return true
	case <-timer.C:
		return true
	}
}

// A dirty poke during the batch window waits out its remainder. A quiet
// window returns gotMore=false so the scheduler can idle without a timer.
func (h *Handler) waitForBatchWindow(ctx context.Context) (gotMore, alive bool) {
	timer := time.NewTimer(flushInterval)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false, false
	case <-h.dirty:
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, false
		case <-timer.C:
			return true, true
		}
	case <-timer.C:
		// A poke racing the timer edge stays buffered in h.dirty and
		// re-enters through waitForDirty immediately.
		return false, true
	}
}

// sweepAcks sends a bare ackOnly frame to every client whose session ledger
// advanced without a content frame carrying the new value this pass — input
// into a silent app (no echo, no output; e.g. `read -s`) would otherwise stay
// unacked indefinitely, leaving the client outbox untrimmed and widening the
// window where a later ledger loss drops or duplicates input.
// Called from flushLoop only on passes that produced no frame; passes WITH a
// frame stamp the fresh ack on every payload via withClientAck instead.
func (h *Handler) sweepAcks() {
	targets := h.registry.AckSweepTargets()
	if len(targets) == 0 {
		return
	}
	all := make([]delivery, 0, len(targets))
	for _, state := range targets {
		all = append(all, delivery{ws: state.ws, state: state, note: missed{ack: true}, write: func() {
			sendAck(state.ws, state)
		}})
	}
	h.deliver(all)
}

// dispatchFrame encodes a frame's payloads once and fans them out to
// every connected client as binary WebSocket frames (deliver). It is called from
// flushLoop with h.mu NOT held.
func (h *Handler) dispatchFrame(frame *flushFrame) {
	if len(frame.changed) > 0 || len(frame.scrollLines) > 0 {
		h.cfg.logger.Debug("terminal.frame.sent",
			"changed", len(frame.changed),
			"scroll_lines", len(frame.scrollLines),
			"clients", len(frame.clients))
	}

	// Pre-encode payloads once.
	screenPayload, clearingPayload := frame.encodeScreens()
	history := slices.Concat(scrollChunks(frame.historyTailFirst, frame.historyTail),
		scrollChunks(frame.scrollFirstIdx, historyRuns(frame.scrollLines)))

	// Assemble the shared write sequences once; announceTo leads each socket's
	// copy with what it was not told. After a width change or an ED3 a declaring
	// socket gets supersedes ahead of the screen, and any other socket a screen
	// payload flagged as ED3.
	plain := assemblePayloads(frame.clipboardPayload, nil, clearingPayload, history)
	declared := assemblePayloads(frame.clipboardPayload, frame.supersedes(), screenPayload, history)
	note := missed{bell: frame.bell, clipboard: frame.clipboardPayload}
	note.frame = frame.clipboardPayload == nil || frame.screenHeight > 0 // else a clipboard event alone
	all := make([]delivery, 0, len(frame.clients))
	for ws, ack := range frame.clients {
		st := frame.writers[ws]
		all = append(all, delivery{ws: ws, state: st, note: note, write: func() {
			seq := plain
			if st != nil && st.supersedeFrames.Load() {
				seq = declared
			}
			writeClientPayloads(ws, ack, st, frame, seq)
		}})
	}
	h.deliver(all)
}

// encodeScreens returns the frame's screen payload, and the one for a socket that
// decodes no supersede, which tells it to drop its history after a width change or
// an ED3; the same payload when there was neither, nil for both without a changed
// row.
func (f *flushFrame) encodeScreens() (screen, clearing []byte) {
	if len(f.changed) == 0 {
		return nil, nil
	}
	encode := func(cleared bool) []byte {
		return encodeScreenMsg(f.base, f.screenHeight, f.curRow, f.curCol,
			0, f.changed, f.rows, f.cursorStyle, f.cursorHidden, f.cursorBlink, f.bell, f.altActive, cleared)
	}
	screen = encode(false)
	if f.scrollbackCleared || f.supersede != nil {
		return screen, encode(true)
	}
	return screen, screen
}

// supersedes returns the frame's supersede frames: an ED3's, then that of a width
// change after it. The ED3's ends where the erase did. The screen payload's flag
// means "below the window" instead, and lines that scrolled off since the erase lie
// there too: the client would drop them, and refuse them when they arrive with this
// frame or arrived with a resume before it.
func (f *flushFrame) supersedes() [][]byte {
	var out [][]byte
	if f.scrollbackCleared {
		out = append(out, encodeSupersedeMsg(0, supersedeMap{below: f.eraseFloor, complete: f.eraseComplete}))
	}
	if f.supersede != nil {
		out = append(out, encodeSupersedeMsg(0, *f.supersede))
	}
	return out
}

// scrollChunks encodes lines from index first as scroll frames of at most
// maxScrollLinesPerFrame lines, so num_lines never overflows its uint16 and no
// frame reaches multiple MB. Each chunk keeps its absolute first index, so the
// client applies every line at the right index.
func scrollChunks(first uint64, lines [][]vt.WireRun) [][]byte {
	var out [][]byte
	for i := 0; i < len(lines); i += maxScrollLinesPerFrame {
		end := min(i+maxScrollLinesPerFrame, len(lines))
		out = append(out, encodeScrollMsg(0, first+uint64(i), lines[i:end]))
	}
	return out
}

// socketPayloads is one socket's write sequence for a dispatch pass, the part
// of it that survives a resume-generation mismatch, and the part that survives
// one whose resume moved the history floor.
type socketPayloads struct{ all, durable, clipboard [][]byte }

// assemblePayloads orders a pass's payloads as clipboard, supersedes, screen,
// then history; a nil payload is skipped. Only the screen is not durable.
func assemblePayloads(clipboard []byte, supersedes [][]byte, screen []byte, history [][]byte) socketPayloads {
	all := make([][]byte, 0, 2+len(supersedes)+len(history))
	if clipboard != nil {
		all = append(all, clipboard)
	}
	all = append(all, supersedes...)
	if screen != nil {
		all = append(all, screen)
	}
	all = append(all, history...)
	out := socketPayloads{all: all, durable: durableSubset(clipboard, slices.Concat(supersedes, history))}
	if clipboard != nil {
		out.clipboard = [][]byte{clipboard}
	}
	return out
}

// durableSubset assembles the payloads that survive a resume-generation
// mismatch: the ones a resume batch does NOT re-deliver (see
// writeClientPayloads). Relative order matches the full dispatch sequence
// (clipboard, then scroll chunks). Returns nil when the frame carries no
// durable payloads — the common case for pure screen/modes diffs — and
// returns scrollPayloads as-is when there is no clipboard (no copy; the
// slice and its payloads are read-only downstream).
func durableSubset(clipboardPayload []byte, scrollPayloads [][]byte) [][]byte {
	if clipboardPayload == nil {
		return scrollPayloads
	}
	durable := make([][]byte, 0, 1+len(scrollPayloads))
	durable = append(durable, clipboardPayload)
	return append(durable, scrollPayloads...)
}

// writeClientPayloads writes one dispatch pass's payloads to one client under
// the resume gate and records the ack they carried, so the sweep does not send
// it again. A nil state (test frames built without a registry snapshot) is
// written ungated, with any announcement.
func writeClientPayloads(ws *websocket.Conn, ack uint64, st *clientState, frame *flushFrame, seq socketPayloads) {
	var payloads [][]byte
	if st == nil {
		payloads = announceTo(nil, &frame.announce, seq.all)
	} else {
		// A resume batch in flight delays this frame rather than dropping it:
		// buildFrame already committed its scroll lines to the ring, and a resume
		// replays only above haveThrough.
		st.writeMu.Lock()
		defer st.writeMu.Unlock()
		payloads, ack = payloadsFor(st, frame, frame.gens[ws], ack, seq)
		st.through = max(st.through, frame.historyThrough())
	}
	if len(payloads) == 0 {
		return // a state-only frame stripped bare carries no ack to record
	}
	for _, p := range payloads {
		sendWithin(ws, st, withClientAck(p, ack))
	}
	if st != nil {
		noteAckSent(st, ack)
	}
}

// payloadsFor picks what of frame's payloads st gets, led by announceTo's frames,
// and the ack to stamp on them: ack, unless a batch was taken since gen, the
// generation the frame was built in. The caller holds st.writeMu.
func payloadsFor(st *clientState, frame *flushFrame, gen, ack uint64, seq socketPayloads) (payloads [][]byte, stamp uint64) {
	if st.batchGen.Load() == gen {
		if frame.screenHeight > 0 { // else a clipboard event alone, which tells of no floor
			st.historyFloor = frame.historyFloor
		}
		return announceTo(st, &frame.announce, seq.all), ack
	}
	// Built before the batch's snapshot: drop screen, modes and title, which would
	// regress the client. Scroll lines and clipboard stay, since the batch's replay
	// does not resend them. The ED3 flag rides the dropped screen payload, and the
	// batch told a declaring client of the erase.
	if frame.bell {
		st.turn.miss(missed{frame: true, bell: true})
	}
	payloads = seq.durable
	if frame.historyFloor < st.historyFloor {
		// The scroll lines and supersede are superseded indices the client dropped.
		payloads = seq.clipboard
	}
	// The captured ack predates the resume and, after a ledger-loss resume, can
	// exceed the client's reset outbox, falsely trimming unacked input. lastAckSent
	// is the latest resumeAck, or what the same ledger received since, which the
	// client's monotone applyAck takes either way.
	return payloads, st.lastAckSent.Load()
}

// announceTo returns payloads led by the frames of ann that st has not been
// told, and records them as told; the caller holds st.writeMu. A nil st gets
// every frame ann carries except the grid, which only a declaring socket decodes.
// The grid leads: the client releases queued input when the modes arrive, and
// encodes it against the grid it holds by then.
func announceTo(st *clientState, ann *announcement, payloads [][]byte) [][]byte {
	var lead [][]byte
	if ann.grid != nil && st != nil && st.gridFrames.Load() && st.gridTold.Load() != ann.gridVer {
		lead = append(lead, ann.grid)
		st.gridTold.Store(ann.gridVer)
	}
	if ann.modes != nil && (st == nil || st.modesTold.Load() != ann.modesVer) {
		lead = append(lead, ann.modes)
		if st != nil {
			st.modesTold.Store(ann.modesVer)
		}
	}
	if ann.title != nil && (st == nil || st.titleTold.Load() != ann.titleVer) {
		lead = append(lead, ann.title)
		if st != nil {
			st.titleTold.Store(ann.titleVer)
		}
	}
	if lead == nil {
		return payloads
	}
	return append(lead, payloads...)
}

// controlMsg is a JSON control message from the client. Its field order follows
// govet fieldalignment, not meaning.
type controlMsg struct {
	// HaveThrough is the client's replay boundary (docs/wire-protocol.md, "The
	// resume control"): the replay starts after it (replayStart); -1 holds none.
	HaveThrough *int64    `json:"haveThrough"`
	Type        string    `json:"type"`
	SessionID   SessionID `json:"sessionId,omitempty"`
	// Data carries an `ephemeralInput` payload: the input bytes as a JSON string.
	// An ESC is \u001b, so every escape sequence this channel exists for is
	// expressible.
	Data string `json:"data,omitempty"`
	// ReplayMax asks for a resume replay smaller than maxReplayLines. Decoded
	// as RawMessage and parsed FIELD-LOCALLY (parseReplayMax) because this
	// handler drops any control whose unmarshal returns an error: a malformed
	// value on an ADVISORY field must read as absent, never cost the client
	// its whole resume.
	ReplayMax json.RawMessage `json:"replayMax,omitempty"`
	// ServerEpoch names the server process HaveThrough's lines came from (resume
	// only). Advisory, so parsed field-locally like ReplayMax (fromOtherProcess).
	ServerEpoch json.RawMessage `json:"serverEpoch,omitempty"`
	SentBytes   uint64          `json:"sentBytes,omitempty"`
	// FromAbs/MaxLines carry a `history` request: serve at most MaxLines
	// retained lines starting at absolute index FromAbs. Signed on the wire and
	// validated BEFORE any conversion to uint64 — the subtraction-form
	// overflow guard in historyControl is the reason these are int64 rather
	// than uint64.
	FromAbs  int64 `json:"fromAbs,omitempty"`
	MaxLines int64 `json:"maxLines,omitempty"`
	Cols     int   `json:"cols,omitempty"`
	Rows     int   `json:"rows,omitempty"`
	// ProtocolVersion is the client's wire-protocol revision (resume only).
	// 0 means version-silent legacy client and remains tolerated. A declared
	// revision below MinSupportedClientWireVersion is refused; a higher-than-
	// current revision warns but continues because it may retain this server's
	// compatible baseline.
	ProtocolVersion int `json:"protocolVersion,omitempty"`
	// Focused carries a `focus` control: whether the client's terminal widget is
	// focused. A plain bool, because the client always writes the field and a
	// missing one reading as unfocused needs no separate arm.
	Focused bool `json:"focused,omitempty"`
	// Visible carries a `visible` control, as Focused does a `focus` one.
	Visible bool `json:"visible,omitempty"`
	// GridFrames (resume only) declares the client decodes grid frames (type 8);
	// a client that never declares it is never sent one.
	GridFrames bool `json:"gridFrames,omitempty"`
	// SupersedeFrames (resume only) declares the client decodes supersede
	// frames (type 11); a client that never declares it reads a width change
	// as ED3.
	SupersedeFrames bool `json:"supersedeFrames,omitempty"`
}

// handleWS upgrades to WebSocket and bridges the session's PTY with the
// client until either side closes.
func (h *Handler) handleWS(w http.ResponseWriter, r *http.Request) {
	ws, err := acceptWS(w, r, h.cfg.originPolicy, h.cfg.errs)
	if err != nil {
		h.cfg.logger.Warn("terminal.connection.refused", "error", err)
		return
	}
	ws.SetReadLimit(wsReadLimit)

	// The process starts at the first resize, so it boots at the client's size;
	// deferStart spawns it at 80x24 if none comes.
	h.deferStart()

	// Register this client.
	state := newClientState(ws)
	state.readOnly = isReadOnly(r.Context())
	state.access = r.Context().Done()
	h.registry.Add(state)
	// The next flush sends this client the whole window, even if it never
	// resumes; its modes and title follow from its own record (announceTo).
	h.mu.Lock()
	h.builder.RepaintWindow()
	h.mu.Unlock()
	// A bare reader that never sends resume or resize still gets the screen,
	// and the poke ends any zero-client suspension.
	h.markDirty()
	// The first attach is the first derivation; later ones keep the trigger set
	// complete, and the derivation reports transitions only.
	h.reportFocus()

	defer func() {
		h.registry.input.release(state)
		if state.accessEnded() {
			h.cutOff(state) // the read loop can see the end before endAccess runs
		}
		hold := h.registry.Remove(ws)
		// A departing client can drop the session's focus to nobody, and it
		// emits no focus-out of its own on the way out.
		h.reportFocus()
		if hold != 0 {
			h.armSizeHold(hold)
		}
		code, reason := h.closeFor(r.Context())
		ws.Close(code, reason) // #nosec G104 -- best-effort
	}()

	// pingLoop cancels ctx if the WS becomes unresponsive (Jacobson/Karels RTO
	// timeout), and the read loop below exits then, because ws.Read honors it. It
	// does not end with the request's own context, which would drop the socket
	// before endAccess has told the client why.
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	defer context.AfterFunc(r.Context(), func() {
		h.endAccess(r.Context(), ws, state)
		cancel()
	})()
	go pingLoop(ctx, cancel, ws, h.cfg.logger)
	if h.cfg.use != nil {
		go h.reportUse(ctx, r, state)
	}

	// Close promptly with 4001 when the child process exits, so the client can
	// distinguish "process ended" from a transient drop (see closeOnProcExit
	// and exitAwareClose). resumeServed defers that close on an
	// attach-to-already-exited session until the first resume exchange has been
	// written, so the client renders the final screen before the 4001.
	resumeServed := make(chan struct{})
	var resumeOnce sync.Once
	markResumeServed := func() { resumeOnce.Do(func() { close(resumeServed) }) }
	go h.closeOnProcExit(ctx, r.Context(), ws, resumeServed)

	// Read input from this client and write to the shared PTY.
	h.clientReadLoop(ctx, ws, state, markResumeServed)
}

// clientReadLoop pumps one client's messages until the socket dies, a
// protocol violation closes it, or a resume on another socket fences it.
//
// v4 typed framing (contract: WireProtocolVersion in wire_binary.go): a binary
// resume declaring protocolVersion >= 4 ARMS the connection; the first valid
// recognized TEXT control then LATCHES typed mode (text is control, binary is
// PTY input). Until the latch, binary frames keep exact v3 semantics (the 0x00
// sentinel plus the parse-fallback), so v3 and version-silent clients stay there.
func (h *Handler) clientReadLoop(ctx context.Context, ws *websocket.Conn, state *clientState, markResumeServed func()) {
	var armed, latched bool
	for {
		typ, msg, err := ws.Read(ctx)
		if err != nil || state.over() {
			return
		}
		if typ == websocket.MessageText {
			var closed bool
			armed, latched, closed = h.handleTextControl(ws, state, msg, armed, latched, markResumeServed)
			if closed {
				return
			}
			continue
		}
		if len(msg) == 0 {
			continue // ignored without latching
		}
		var ok bool
		armed, ok = h.handleBinaryFrame(ctx, ws, state, msg, armed, latched, markResumeServed)
		if !ok {
			return
		}
	}
}

// handleBinaryFrame routes one binary message: pre-latch, a 0x00-leading
// frame is tried as a v3 sentinel control (with the parse-fallback delivering
// non-JSON frames to the PTY whole, leading NUL included, so no input byte is
// ever silently swallowed and acks stay on frame boundaries); post-latch, and
// for all non-sentinel frames, the bytes are PTY input. Returns the updated
// armed state and ok=false when the connection must end (PTY start/write
// failure, or the socket's ledger has moved to another socket).
func (h *Handler) handleBinaryFrame(ctx context.Context, ws *websocket.Conn, state *clientState, msg []byte, armed, latched bool, onResumeServed func()) (newArmed, ok bool) {
	if !latched && msg[0] == 0x00 {
		if d := h.handleControl(ws, state, msg[1:], onResumeServed); d.parsed {
			return armed || d.armsV4, !d.closed
		}
		// Parse-fallback: fall through and deliver the WHOLE frame as input.
	}
	if state.readOnly {
		return armed, true // uncounted, so the client's window closes by itself
	}
	applied, err := h.writeInput(ctx, state, msg)
	if err != nil {
		if errors.Is(err, errHandlerClosed) {
			h.logStartFailure(err)
		} else {
			h.cfg.logger.Debug("terminal.program.write_failed", "detail", "What was typed did not reach the program.", "error", err)
		}
		return armed, false
	}
	if !applied {
		return armed, false
	}
	state.typed.Store(true)
	state.noteUse()
	if h.registry.Claim(state) {
		h.resizeToOwner("size owner typed")
	}
	return armed, true
}

// handleTextControl applies the v4 text-frame policy (see
// WireProtocolVersion in wire_binary.go) to one text message: text is only ever a
// control channel, it can never become PTY input, and anything that is not a
// valid control on an armed connection closes the connection rather than
// risking framing-state poison. Returns the updated (armed, latched) state and
// closed=true when the read loop must end: the connection is then either closed
// by this call or left open for the caller's deferred close.
func (h *Handler) handleTextControl(ws *websocket.Conn, state *clientState, msg []byte, armed, latched bool, onResumeServed func()) (newArmed, newLatched, closed bool) {
	if !utf8.Valid(msg) {
		// RFC 6455 §5.6 requires valid UTF-8 in text messages and
		// coder/websocket does not validate it; Go's encoding/json would
		// silently replace invalid sequences, so reject explicitly.
		h.cfg.logger.Warn("terminal.message.not_utf8", "detail", "A page sent something that is no UTF-8 text. The connection is closed.", "bytes", len(msg))
		_ = ws.Close(websocket.StatusInvalidFramePayloadData, "control frames must be valid UTF-8")
		return armed, latched, true
	}
	if len(msg) == 0 || !armed {
		// No v3 peer ever sends text, so pre-arm (or empty) text is a
		// protocol violation; closing is the only response that cannot
		// poison the framing state.
		h.cfg.logger.Warn("terminal.message.unexpected", "detail", "A page sent text where none belongs. The connection is closed.", "armed", armed, "bytes", len(msg))
		_ = ws.Close(websocket.StatusUnsupportedData, "unexpected text frame")
		return armed, latched, true
	}
	d := h.handleControl(ws, state, msg, onResumeServed)
	switch {
	case d.closed:
		return armed, latched, true
	case !d.parsed:
		h.cfg.logger.Warn("terminal.message.unreadable", "detail", "A page sent something that cannot be read. The connection is closed.", "bytes", len(msg))
		_ = ws.Close(websocket.StatusUnsupportedData, "unparseable control frame")
		return armed, latched, true
	case d.known:
		latched = true // the transition (and every later recognized text control) latches
		if d.armsV4 {
			armed = true // a text resume keeps the arm current (idempotent)
		}
	case !latched:
		// Require a recognized control to latch typed framing. Unknown types
		// are ignored only after the latch.
		h.cfg.logger.Warn("terminal.message.unknown", "detail", "A page sent something that this server does not know. The connection is closed.")
		_ = ws.Close(websocket.StatusUnsupportedData, "unrecognized control before upgrade")
		return armed, latched, true
	}
	return armed, latched, false
}

// controlDisposition reports how handleControl classified one control payload,
// so the read loop can drive the v4 framing state machine (arm/latch) and the
// v3 parse-fallback without re-parsing the JSON.
type controlDisposition struct {
	parsed bool // payload was valid control JSON
	known  bool // c.Type was a recognized control type
	armsV4 bool // a resume declaring protocolVersion >= typedFramingMinVersion
	closed bool // the connection was closed, or must end
}

// resumeControl is handleControl's resume case: the wire-version gate, the
// v4 framing latch, the per-socket spam throttle, and the handleResume
// dispatch.
func (h *Handler) resumeControl(ws *websocket.Conn, state *clientState, c *controlMsg, d controlDisposition, onResumeServed func()) controlDisposition {
	d.known = true
	if c.ProtocolVersion != 0 && c.ProtocolVersion < minSupportedClientWireVersion {
		h.cfg.logger.Warn("terminal.page.too_old", "detail", "The page is older than this server can speak to.",
			"client", c.ProtocolVersion, "server", wireProtocolVersion,
			"min_supported", minSupportedClientWireVersion,
			"hint", "reload or upgrade the client")
		_ = ws.Close(WireIncompatibleCloseCode, wireIncompatibleClientReason)
		d.closed = true
		return d
	}
	d.armsV4 = c.ProtocolVersion >= typedFramingMinVersion
	// A higher revision may retain this server's compatible baseline, so it
	// warns but is not refused. Version-silent clients remain tolerated.
	if c.ProtocolVersion > wireProtocolVersion {
		h.cfg.logger.Warn("terminal.page.newer", "detail", "The page is newer than this server.",
			"client", c.ProtocolVersion, "server", wireProtocolVersion,
			"min_supported", minSupportedClientWireVersion,
			"hint", "upgrade the server if terminal behavior is incorrect")
	}
	if c.SessionID == "" {
		return d
	}
	if !state.resume.Take(time.Now()) {
		// An over-limit resume is dropped with no resumeAck, indistinguishable
		// from network loss; the v4 framing latch above stays armed.
		h.cfg.logger.Warn("terminal.resume.throttled", "detail", "A page asks for more than is given in this time.",
			"session_id", LogID(c.SessionID))
		return d
	}
	// A nil (omitted) haveThrough means the client holds nothing and wants
	// full history (-1), not "have line 0" (which would drop index 0).
	ht := int64(-1)
	if c.HaveThrough != nil && !fromOtherProcess(c.ServerEpoch, h.bootEpoch) {
		ht = *c.HaveThrough
	}
	replayMax := parseReplayMax(c.ReplayMax)
	state.gridFrames.Store(c.GridFrames)
	state.supersedeFrames.Store(c.SupersedeFrames)
	if h.handleResume(ws, state, c.SessionID, ht, c.SentBytes, replayMax) {
		d.closed = true
		return d
	}
	if onResumeServed != nil {
		onResumeServed()
	}
	return d
}

// shrinkToBudget returns how many leading lines, plus the scroll header, fit
// pageByteBudget, always at least one (capRowRuns guarantees a row fits). It
// keeps a PREFIX by necessity: shrinking from the low end would move the
// reply's firstIndex above fromAbs, which the client reads as the CLAMP signal
// and paints as a false "history permanently trimmed" marker.
func shrinkToBudget(lines [][]vt.WireRun) int {
	size := encodedScrollHeaderSize
	for i, line := range lines {
		size += encodedRowSize(capRowRuns(line))
		if size > pageByteBudget {
			return max(i, 1)
		}
	}
	return len(lines)
}

// historyControl serves a `history` request for at most maxLines retained lines
// from fromAbs, inline on the read loop and under writeMu so a reply never
// interleaves into a resume batch. It serves the INTERSECTION of the request
// and the retained range, so a non-empty reply's firstIndex lies in
// [fromAbs, end); an empty reply carries the request's own fromAbs and means
// "nothing here is retained", which the client reads as a permanent trim.
func (h *Handler) historyControl(ws *websocket.Conn, state *clientState, c *controlMsg) {
	// A history control before the socket's first successful resume has no
	// attached session to answer for, and ignoring it keeps pre-resume sockets
	// cost-free. The client orders this by construction (its bootstrap sends
	// resume first and controls are FIFO).
	// A read-only socket resumes without a ledger.
	if state.session.Load() == nil && !state.resumed.Load() {
		h.cfg.logger.Debug("terminal.history.too_early")
		return
	}
	if !h.historyPagingDeclared() {
		// Not advertised for this ring depth, so a client should never have
		// sent one. Debug rather than Warn: a stale bundle is a pairing
		// artifact, not abuse.
		h.cfg.logger.Debug("terminal.history.not_declared",
			"scrollback_capacity", h.cfg.scrollbackCapacity)
		return
	}
	// Validation order is normative: maxLines FIRST, then fromAbs against the
	// SUBTRACTION form of the safe-integer bound. Absolute line indices cross
	// the wire as JSON numbers, so a value above jsonx.MaxSafeInteger cannot be
	// represented exactly in the browser and is rejected rather than silently
	// rounded. The addition form (fromAbs+maxLines <= jsonx.MaxSafeInteger) is
	// itself the overflow it exists to reject, so `end` below is exact in both
	// languages.
	if c.MaxLines < 1 || c.MaxLines > historyPageSize {
		h.cfg.logger.Debug("terminal.history.out_of_range", "max_lines", c.MaxLines)
		return
	}
	if c.FromAbs < 0 || c.FromAbs > jsonx.MaxSafeInteger-c.MaxLines {
		h.cfg.logger.Debug("terminal.history.out_of_range", "from_abs", c.FromAbs)
		return
	}
	if !state.history.Take(time.Now()) {
		h.cfg.logger.Warn("terminal.history.throttled", "detail", "A page asks for more than is given in this time.")
		return
	}

	fromAbs := uint64(c.FromAbs) // #nosec G115 -- validated non-negative above
	end := fromAbs + uint64(c.MaxLines)

	h.mu.Lock()
	oldest := h.scrollback.OldestIndex()
	committed := h.historyEnd()
	start := max(fromAbs, oldest)
	lim := min(end, committed)
	var lines [][]vt.WireRun
	if start < lim {
		_, lines = h.historyFrom(start, int(lim-start)) // #nosec G115 -- bounded by maxLines
	}
	h.mu.Unlock()

	firstIndex := fromAbs
	if len(lines) > 0 {
		// The byte budget can serve FEWER lines than asked for. A short page is
		// never a terminator: the client's next paced trigger requests the
		// remainder.
		lines = lines[:shrinkToBudget(lines)]
		firstIndex = start
	}

	ctx, cancel := context.WithTimeout(context.Background(), historyWriteTimeout)
	defer cancel()
	// Stamped with the socket's current ack but deliberately NOT recorded in
	// lastAckSent: the next ack-only sweep may send one redundant ack, which is
	// harmless because the client's apply is monotonic.
	ack := state.lastAckSent.Load()
	state.writeMu.Lock()
	defer state.writeMu.Unlock()
	send(ctx, ws, state, encodeScrollMsg(ack, firstIndex, lines))
}

// handleControl dispatches one client control message (binary sentinel payload
// or whole text message — the transport is the caller's concern). onResumeServed
// is invoked after a resume exchange has been fully written to the socket
// (resumeAck + modes/title + window frame + history replay); handleWS uses it to
// release the deferred process-exited close for a client that attached to an
// already-exited session (see closeOnProcExit).
func (h *Handler) handleControl(ws *websocket.Conn, state *clientState, payload []byte, onResumeServed func()) controlDisposition {
	var c controlMsg
	if err := json.Unmarshal(payload, &c); err != nil {
		h.cfg.logger.Debug("terminal.control.malformed", "error", err, "bytes", len(payload))
		return controlDisposition{}
	}
	d := controlDisposition{parsed: true}
	switch c.Type {
	case ctlTypeResume:
		return h.resumeControl(ws, state, &c, d, onResumeServed)
	case ctlTypeResize:
		d.known = true
		if !state.readOnly {
			d.closed = h.handleResize(state, c.Cols, c.Rows)
		}
	case ctlTypePing:
		d.known = true
		h.handlePing(ws, state)
	case ctlTypeHistory:
		d.known = true
		h.historyControl(ws, state, &c)
	case ctlTypeFocus:
		d.known = true
		if !state.readOnly {
			h.focusControl(state, c.Focused)
		}
	case ctlTypeEphemeralInput:
		d.known = true
		if !state.readOnly {
			h.ephemeralInputControl(state, &c)
		}
	case ctlTypeVisible:
		d.known = true
		h.visibleControl(state, c.Visible)
	case ctlTypeUpgrade:
		// The v4 transition control: recognizing it is what latches typed
		// framing in the read loop; nothing else to do.
		d.known = true
	default:
		h.cfg.logger.Debug("terminal.control.unknown", "detail", "A page sent a message that this server does not know. It is passed over.",
			"type", textsafe.SanitizeSingleLineBounded(c.Type, maxLoggedControlTypeBytes))
	}
	return d
}

// handlePing answers a client liveness probe with a pong. The client
// sends a ping only after a stretch of inbound silence to tell apart an
// idle-but-healthy socket from one iOS froze during sleep; the pong (or
// any other frame) clears its probe. Best-effort: a write failure means
// the socket is already gone, which the client's probe timeout will catch.
func (*Handler) handlePing(ws *websocket.Conn, state *clientState) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	send(ctx, ws, state, encodePongMsg())
}

// testResumeBatchHold, when non-nil, is invoked by handleResume after its
// batch writes complete but BEFORE the write-lock release. Test-only
// (resume_ordering_test.go): it lets a test hold a REAL resume batch open at
// its most adversarial instant and drive live output against the dispatch
// gate deterministically. Atomic so a test's store cannot race a straggling
// handler goroutine (httptest.Close does not wait for hijacked conns).
// Never set in production.
var testResumeBatchHold atomic.Pointer[func()]

// historyPagingDeclared reports whether this server advertises demand-paged
// scrollback (resumeAckFlagHistoryPaging) and so serves the `history` control.
// It keys on paginationMinRing: a ring the resume replay can TRUNCATE must
// declare paging, or the withheld rows are unreachable for the life of the
// session.
func (h *Handler) historyPagingDeclared() bool {
	return h.cfg.scrollbackCapacity >= paginationMinRing
}

// parseReplayMax extracts controlMsg.ReplayMax's advisory value: nil for an
// absent, null, malformed (fractional, string, overflowing) or < 1 value, so
// replayStart applies maxReplayLines alone; otherwise the value clamped DOWN to
// maxReplayLines. The clamp mirrors the client's own pre-send clamp, so the
// sent and honored values are the same number, which the client's replay-jump
// prediction depends on.
func parseReplayMax(raw json.RawMessage) *int64 {
	if len(raw) == 0 {
		return nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil
	}
	if n < 1 {
		return nil
	}
	bounded := min(n, maxReplayLines)
	return &bounded
}

// fromOtherProcess reports whether a resume's serverEpoch names another process than
// boot. The client drops that process's lines at the resumeAck, so its haveThrough
// counts for nothing. Absent, null, 0 and malformed values claim nothing.
func fromOtherProcess(raw json.RawMessage, boot uint64) bool {
	if len(raw) == 0 {
		return false
	}
	var epoch uint64
	if err := json.Unmarshal(raw, &epoch); err != nil || epoch == 0 {
		return false
	}
	return epoch != boot
}

// newEpoch names a server process: random, so that no clock can repeat it, and below
// 2^53, since the client holds it as a double.
func newEpoch() uint64 {
	return 1 + rand.Uint64N(1<<53-1) //nolint:gosec // G404: a name, not a secret
}

// replayStart returns the index of the first line the resume replay carries:
// haveThrough + 1, raised to the oldest retained line and to committed minus the
// bound. The bound (at most maxReplayLines) is UNCONDITIONAL: replaying a deep
// ring is tens of megabytes under one write lock in one 10s context. Clamping
// the START, not the end, lets the client see the jump, and the client predicts
// this same index (web/src/replay.ts; wire-golden/replay-start.json).
func replayStart(committed, oldest uint64, haveThrough int64, replayMax *int64) uint64 {
	from := oldest
	if haveThrough >= 0 {
		from = max(from, uint64(haveThrough)+1)
	}
	bound := uint64(maxReplayLines)
	if replayMax != nil {
		bound = min(bound, uint64(*replayMax)) // #nosec G115 -- parseReplayMax guarantees 1..maxReplayLines
	}
	// uint64 guard: when committed is at or below the bound the floor is 0, so
	// the clamp contributes nothing and `from` stands.
	if committed > bound {
		return max(from, committed-bound)
	}
	return from
}

// handleResume attaches state to sessionID's input ledger and replies with a
// resumeAck (the ledger's received count, the retained index bounds, and a
// ledger-lost flag when the key missed the registry while sentBytes > 0), then
// sends the window frame and replays lines after haveThrough (-1 = none),
// bounded by replayMax. On the main screen the frame goes first so a stale-alt
// client leaves alt before history lands; in alt the replay goes first, ahead
// of the alt flag and its frozen-base gate (store.ts applyScroll). It reports
// superseded, sending nothing, when another socket already took the ledger.
func (h *Handler) handleResume(ws *websocket.Conn, state *clientState, sessionID SessionID, haveThrough int64, sentBytes uint64, replayMax *int64) (superseded bool) {
	state.claimed = sentBytes
	var ack uint64
	var created bool
	var displaced *clientState
	if !state.readOnly { // a reader sends nothing to count, and takes nobody's place
		ack, created, displaced = h.registry.ResolveSession(state, sessionID)
	}
	if displaced != nil {
		h.cfg.logger.Info("terminal.resume.taken_over", "detail", "The page has a new connection, so its old one is closed.",
			"session_id", LogID(sessionID))
		// Close waits on the displaced socket's close handshake, which must not
		// block this resume.
		go func(prev *websocket.Conn) { _ = prev.Close(websocket.StatusNormalClosure, "superseded") }(displaced.ws)
	}
	if state.fenced.Load() {
		return true
	}
	// Linking may hand the size back to this sender; resize before the snapshot.
	h.resizeToOwner("size owner resumed")
	paging := h.historyPagingDeclared()
	ledgerLost := created && sentBytes > 0
	if ledgerLost {
		// The client half of the event gcIdleSessions logged server-side;
		// together the two lines make a forgotten-ledger incident correlatable
		// end to end.
		h.cfg.logger.Info("terminal.resume.input_unknown", "detail", "The page is told that its last input may not have arrived.",
			"session_id", LogID(sessionID), "sent_bytes", sentBytes)
	}

	// writeMu spans snapshot and batch, and the generation bump shares the
	// snapshot's h.mu section: an earlier flush finished before this snapshot,
	// and a later one waits and is stripped if built before it, so no stale
	// screen lands after the batch.
	state.writeMu.Lock()
	defer state.writeMu.Unlock()
	h.mu.Lock()
	from := replayStart(h.historyEnd(), h.scrollback.OldestIndex(), haveThrough, replayMax)
	b := h.batchLocked(state, from, maxReplayLines)
	b.resume = true
	h.mu.Unlock()
	state.resumed.Store(true)
	b.ack = ack

	// resumeAck first, so the client trims its outbox and learns the history
	// bounds before the replay lands. This handler always serves focus and
	// ephemeral input, WithKeepUnfocused included.
	flags := resumeAckFlags{LedgerLost: ledgerLost, HistoryPaging: paging, ServerFocus: true, EphemeralInput: true, ReadOnly: state.readOnly}
	sendWithin(ws, state, encodeResumeAck(ack, h.bootEpoch, b.end, b.oldest, flags))
	state.lastAckSent.Store(ack)

	// A resume announces every lead frame again, ahead of the window and replay.
	state.gridTold.Store(0)
	state.modesTold.Store(0)
	state.titleTold.Store(0)
	sendBatch(ws, state, b)

	// Test seam: lets resume_ordering_test hold a REAL batch open (writeMu
	// still held, batch writes done) to drive live output against the gate
	// deterministically. Nil in production.
	if hold := testResumeBatchHold.Load(); hold != nil {
		(*hold)()
	}

	// A fresh attach ends any zero-client suspension: poke the scheduler so
	// the full-repaint flush (against the window repaint taken with the
	// snapshot above) repaints the window idempotently on the first pass.
	// The deferred writeMu.Unlock runs right after this poke; the pass it
	// wakes waits for the lock no longer than for any busy socket.
	h.markDirty()
	return false
}

// batch is the screen and the history lines a socket lacks, as one h.mu section saw them.
type batch struct {
	ann   announcement
	rows  [][]vt.WireRun // the screen, every row
	lines [][]vt.WireRun // history from first on

	first  uint64
	end    uint64 // one past the last history line there was
	oldest uint64
	floor  uint64 // h.historyFloor
	ack    uint64

	curRow, curCol int
	cursorStyle    uint8
	cursorHidden   bool
	cursorBlink    bool
	alt            bool
	bell           bool
	floorComplete  bool // the ring holds every line from floor on
	resume         bool
	cleared        bool // the socket has yet to hear that what is below floor is gone
}

// batchLocked snapshots the screen and at most maxLines history lines from index from on
// for state. The caller holds state.writeMu and h.mu.
func (h *Handler) batchLocked(state *clientState, from uint64, maxLines int) *batch {
	b := &batch{
		end: h.historyEnd(), oldest: h.scrollback.OldestIndex(), floor: h.historyFloor,
		alt: h.screen.InAltScreen,
	}
	b.first, b.lines = h.historyFrom(from, maxLines)
	b.floorComplete = b.oldest == b.floor && !h.floorTrimmed
	state.batchGen.Add(1)
	// Repaint inside the snapshot's h.mu section, so the first frame built after
	// it is a full repaint, never a diff against a cache this client lacks.
	h.builder.RepaintWindow()
	b.rows = make([][]vt.WireRun, h.screen.Height)
	for y := range b.rows {
		b.rows[y] = h.screen.RenderRowWire(y)
	}
	b.curRow, b.curCol = h.screen.CursorPos()
	b.cursorStyle, b.cursorHidden, b.cursorBlink = h.screen.CursorStyle, h.screen.CursorHidden, h.screen.CursorBlink
	// The window sits just past the history: on the main screen by definition, and in
	// alt its base is frozen there.
	h.sentThrough = max(h.sentThrough, b.end+uint64(len(b.rows)))
	b.ann = h.builder.refreshAnnouncement(h.screen)
	return b
}

// sendWithin writes one frame within writeTimeout.
func sendWithin(ws *websocket.Conn, state *clientState, frame []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	send(ctx, ws, state, frame)
}

// sendBatch writes b: what was announced since, what is gone, then the screen and the lines.
// The caller holds state.writeMu.
func sendBatch(ws *websocket.Conn, state *clientState, b *batch) {
	for _, f := range announceTo(state, &b.ann, nil) {
		sendWithin(ws, state, withClientAck(f, b.ack))
	}
	// A client that missed a width change or an ED3 still holds lines below
	// the floor; the supersede drops them before the replay lands. Every resume
	// carries it: haveThrough says nothing of the lines below it, and an ED3
	// flagged to this socket before its resume ends here, at 0 too.
	declared := state.supersedeFrames.Load()
	if declared && (b.resume || b.cleared) {
		sendWithin(ws, state, encodeSupersedeMsg(b.ack, supersedeMap{below: b.floor, complete: b.floorComplete}))
	}
	state.historyFloor = b.floor

	// The window frame sets the client's alt flag to alt, and in alt the
	// client keeps only scroll rows below its frozen main base (store.ts
	// applyScroll), which a resumeAck and an alt frame raise. So on a resume in
	// alt the replay lands before the flag is set. Everywhere else the window goes
	// first: out of alt it clears a stale flag, and on a catch-up it raises the base.
	windowFirst := !b.alt || !b.resume
	if windowFirst {
		sendWithin(ws, state, b.encodeWindow(declared))
	}
	// Each chunk is tagged with its absolute first index, so the client applies
	// the lines idempotently.
	const replayChunk = 50
	for i := 0; i < len(b.lines); i += replayChunk {
		end := min(i+replayChunk, len(b.lines))
		sendWithin(ws, state, encodeScrollMsg(b.ack, b.first+uint64(i), b.lines[i:end]))
	}
	if !windowFirst {
		sendWithin(ws, state, b.encodeWindow(declared))
	}
	state.through = b.first + uint64(len(b.lines))
}

// encodeWindow is b's screen as a full repaint. An undeclared socket reads on a catch-up's
// that what is below the window is gone, as on any screen after a width change or an ED3.
func (b *batch) encodeWindow(declared bool) []byte {
	changed := make([]int, len(b.rows))
	for y := range changed {
		changed[y] = y
	}
	return encodeScreenMsg(b.end, len(b.rows), b.curRow, b.curCol, b.ack, changed, b.rows,
		b.cursorStyle, b.cursorHidden, b.cursorBlink, b.bell, b.alt, b.cleared && !declared)
}

// clampResize floors the requested dimensions to a sane minimum and caps them
// at the eager-allocation ceiling. Floored (rather than dropped) so a near-zero
// reading from an iPad keyboard-slide animation still starts the process at
// the client's size on first connect; a dropped resize would leave it to the
// start bound's 80x24.
func clampResize(cols, rows int) (clampedCols, clampedRows int) {
	clampedCols = min(max(cols, minResizeCols), maxResizeCols)
	clampedRows = min(max(rows, minResizeRows), maxResizeRows)
	return clampedCols, clampedRows
}

// handleResize records a client's requested size on its socket and resizes
// the shared PTY and screen to the size owner's (clientRegistry.OwnerSize), so
// a resize from any other client changes nothing. It reports whether the start
// was refused or failed (startDeferred), so the caller ends that client's socket.
func (h *Handler) handleResize(state *clientState, cols, rows int) (closed bool) {
	cols, rows = clampResize(cols, rows)
	h.registry.RecordSize(state, cols, rows)
	// Start the child process on first resize so it knows the correct dimensions
	// from the start (avoids initial paint at wrong size).
	if !h.started.Load() {
		if ownerCols, ownerRows, ok := h.registry.OwnerSize(); ok {
			cols, rows = ownerCols, ownerRows
		}
		if h.startDeferred(cols, rows) {
			return true
		}
	}
	h.resizeToOwner("resize received")
	return false
}

// armRedrawSettle starts the redraw-settle hold: flushes stay suppressed until
// the child's redraw output has been quiet for redrawSettleQuiet, capped at
// redrawSettleCap from now. Caller holds h.mu. vt.Screen.HoldFlush cannot hide
// a SIGWINCH redraw: it shares DEC 2026's deadline, so the first CSI ?2026l of
// an inline TUI's chunked reprint releases it and clients see the reprint churn.
// This hold is handler state escape sequences cannot touch: the redraw ends when
// the child goes quiet, not when it closes a bracket.
func (h *Handler) armRedrawSettle(now time.Time) {
	h.redrawSettleUntil = now.Add(redrawSettleCap)
	// The arm itself counts as activity so the hold lasts at least
	// redrawSettleQuiet even if the child's first redraw byte is still in
	// flight (SIGWINCH delivery latency); flushing before it arrives would
	// show the pre-redraw reflowed screen — the state the hold exists to hide.
	h.redrawLastData = now
	// A fresh arm is a fresh redraw, so it gets the full coalescing budget.
	h.redrawRearms = 0
	h.redrawCoalesceNow = false
}

// disarmRedrawSettle ends the hold for good and records which exit fired, so a
// program that never goes quiet after a resize is observable rather than silent.
// Caller holds h.mu.
func (h *Handler) disarmRedrawSettle(reason string) {
	h.redrawSettleUntil = time.Time{}
	h.cfg.logger.Debug("terminal.redraw.released", "reason", reason, "rearms", h.redrawRearms)
}

// redrawHoldUntil returns the moment the redraw-settle hold could next change
// state, or the zero time when the hold is inactive or this pass may flush.
// Caller holds h.mu. The hold releases for good when the child goes quiet or
// the re-arm budget is spent; a cap lapse with budget left lets one full
// repaint through and re-arms.
func (h *Handler) redrawHoldUntil(now time.Time) time.Time {
	if h.redrawSettleUntil.IsZero() {
		return time.Time{}
	}
	quietAt := h.redrawLastData.Add(redrawSettleQuiet)
	if !now.Before(quietAt) {
		h.disarmRedrawSettle("settled")
		return time.Time{}
	}
	if !now.Before(h.redrawSettleUntil) {
		if h.redrawRearms >= redrawSettleMaxRearms {
			// The child has been writing continuously for the whole budget, so
			// this is a stream rather than a redraw. Stop holding it.
			h.disarmRedrawSettle("rearm budget exhausted")
			return time.Time{}
		}
		h.redrawRearms++
		h.redrawCoalesceNow = true
		h.redrawSettleUntil = now.Add(redrawSettleCap)
		return time.Time{}
	}
	if h.redrawSettleUntil.Before(quietAt) {
		return h.redrawSettleUntil
	}
	return quietAt
}

// resizeToOwner is the only writer of the PTY winsize and the screen size: it
// sets both to the size owner's recorded size when that differs, and holds
// flushes over the SIGWINCH redraw window so clients don't see the child's
// transient cleared-screen / mid-reprint states (see armRedrawSettle). The
// owner is read under h.mu, so two calls apply in the order they read it.
func (h *Handler) resizeToOwner(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.started.Load() || h.ptmx == nil || h.ptyClosed {
		return
	}
	cols, rows, ok := h.registry.OwnerSize()
	if !ok || (cols == h.screen.Width && rows == h.screen.Height) {
		return
	}
	if err := pty.Setsize(h.ptmx, &pty.Winsize{
		// #nosec G115 -- handleResize records only clampResize'd sizes, within [minResize, maxResize<=1000]; no uint16 overflow.
		Cols: uint16(cols), Rows: uint16(rows),
	}); err != nil {
		// The PTY keeps the winsize it had, so the child never learns the new one
		// and keeps painting at the width it last read. Moving the screen anyway
		// would lay that output out at a width it was not written for.
		h.cfg.logger.Warn("terminal.size.not_applied", "detail", "The program keeps the size it had.", "asked_by", reason,
			"error", err,
			"cols", h.screen.Width, "rows", h.screen.Height,
			"requested_cols", cols, "requested_rows", rows)
		return
	}
	h.resizeScreenLocked(rows, cols)
	h.armRedrawSettle(time.Now())
	h.cfg.logger.Info("terminal.size.changed", "asked_by", reason, "rows", rows, "cols", cols)
	h.sizeEstablished = true
	h.builder.RepaintWindow()
	// The resize hold suppresses passes until the app's redraw settles; the
	// poke makes the scheduler arm the release deadline so the repaint
	// flushes even if the app writes nothing after the hold window.
	h.markDirty()
}

// resizeScreenLocked resizes the screen and, on a width change with a ring to
// hold history, re-wraps the retained history with it. The re-wrapped history
// is committed at fresh indices from above everything sent, never rewritten in
// place: clients and resumes key lines by index, so an old index must never
// name other content. The supersede for the next frame tells clients where the
// old lines went. Caller holds h.mu.
func (h *Handler) resizeScreenLocked(rows, cols int) {
	if h.scrollback.capacity == 0 {
		h.screen.Resize(rows, cols)
		return
	}
	oldest := h.scrollback.OldestIndex()
	complete := oldest == h.historyFloor && !h.floorTrimmed
	first := max(h.sentThrough, h.scrollback.Committed()+uint64(len(h.screen.Drained)))
	rel := h.screen.ResizeHistory(rows, cols, h.scrollback.retained)
	if !rel.Changed {
		return
	}
	h.scrollback.Relayout(first, rel.Rows)
	h.historyFloor = first
	points := make([]supersedePoint, len(rel.Points))
	for i, p := range rel.Points {
		points[i] = supersedePoint{oldest + uint64(p.Old), first + uint64(p.New)} // #nosec G115 -- positions are non-negative
	}
	next := supersedeMap{below: first, points: points, complete: complete && h.scrollback.OldestIndex() == first}
	h.floorTrimmed = !next.complete
	if h.supersedePending != nil {
		next = composeTranslation(*h.supersedePending, next)
	}
	h.supersedePending = &next
}

// armSizeHold keeps the departed size owner's sender as the owner for
// sizeHoldGrace, then drops it and resizes to the next owner. A newer hold
// replaces the timer; the registry ignores a stale one.
func (h *Handler) armSizeHold(hold uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ptyClosed {
		return
	}
	if h.sizeHoldTimer != nil {
		h.sizeHoldTimer.Stop()
	}
	h.sizeHoldTimer = time.AfterFunc(sizeHoldGrace, func() {
		h.registry.EndHold(hold)
		h.resizeToOwner("size owner left")
	})
}
