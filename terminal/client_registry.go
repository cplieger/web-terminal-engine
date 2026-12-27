package terminal

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// maxResumeSessions caps the number of retained resume sessions. The session
// map is keyed by client-supplied sessionID, so without a cap a client
// sending many distinct sessionIDs could grow it unbounded (CWE-770)
// until the 60-minute idle GC reclaims them. The cap is generous enough
// that legitimate multi-tab reconnects never hit it; only abusive clients
// do, so there is no behavior change for normal use.
const maxResumeSessions = 1024

// clientRegistry tracks connected WebSocket clients and their session
// state. It owns its own mutex so client add/remove and session
// lookup don't contend with the screen/PTY lock in Handler.
type clientRegistry struct {
	clients  map[*websocket.Conn]*clientState
	sessions map[SessionID]*sessionState
	logger   *slog.Logger
	// input is the clients' input on its way to the PTY, from before the spawn on.
	input *inputQueue
	// held is the size owner's sender after its last socket left, kept a
	// candidate for sizeHoldGrace so a reconnect does not move the size.
	held *heldSender
	// lastClaimed is the sender that most recently claimed the size.
	lastClaimed *sessionState
	// seq orders attaches and size claims. heldGen numbers held entries.
	seq     uint64
	heldGen uint64
	mu      sync.Mutex
	// anyFocused mirrors "some registered client reports its widget focused" so
	// the DEC 1004 derivation reads it with one load. replyLoop reads it under
	// h.mu on each pass handlePTYRead wakes, and r.mu is the lock the flush
	// dispatcher, the input path and every attach already contend for.
	anyFocused atomic.Bool
}

// newClientRegistry returns an initialized registry. The logger receives
// session-GC notices; pass the handler's configured logger so WithLogger(nil)
// silences them and a custom logger receives them.
func newClientRegistry(logger *slog.Logger) *clientRegistry {
	return &clientRegistry{
		clients:  make(map[*websocket.Conn]*clientState),
		sessions: make(map[SessionID]*sessionState),
		logger:   logger,
		input:    newInputQueue(),
	}
}

// Add registers a new WebSocket connection and returns its state.
func (r *clientRegistry) Add(ws *websocket.Conn) *clientState {
	state := newClientState(ws)
	r.mu.Lock()
	r.seq++
	state.attachSeq = r.seq
	r.clients[ws] = state
	r.refreshAnyFocusedLocked()
	r.mu.Unlock()
	return state
}

// Remove unregisters a WebSocket connection. When it was the last socket of
// the size owner's sender, that sender stays the owner, at the departed size,
// until EndHold(hold) or its next socket links; hold is 0 otherwise. It stamps
// lastSeen on detach so idle GC ages a read-only tab's ledger from the detach. A
// departing owner gives up its ledger, so a later resume there supersedes nobody.
func (r *clientRegistry) Remove(ws *websocket.Conn) (hold uint64) {
	var st *clientState
	var sess *sessionState
	r.mu.Lock()
	before, hadOwner := r.ownerLocked()
	if st = r.clients[ws]; st != nil {
		if sess = st.session.Load(); sess != nil {
			sess.lastSeen = time.Now()
		}
	}
	delete(r.clients, ws)
	r.refreshAnyFocusedLocked()
	if after, ok := r.ownerLocked(); hadOwner && before.socket == st && (!ok || after.sess != before.sess || before.sess == nil) {
		r.heldGen++
		hold = r.heldGen
		r.held = &heldSender{sess: before.sess, order: before.order, cols: before.cols, rows: before.rows, gen: hold}
	}
	r.mu.Unlock()
	if sess != nil {
		sess.release(st)
	}
	return hold
}

// Fence ends state's part in the session while its socket is still open: its input is
// refused from here on, what waits of it is dropped, and nothing more is sent to it.
func (r *clientRegistry) Fence(state *clientState) {
	sess := state.session.Load()
	if sess == nil {
		if !state.fenced.Swap(true) {
			close(state.displaced)
		}
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if !state.fenced.Swap(true) {
		close(state.displaced)
	}
	if sess.owner == state {
		sess.owner = nil
		r.input.drop(sess)
	}
}

// State returns the state of a connected client, or nil.
func (r *clientRegistry) State(ws *websocket.Conn) *clientState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clients[ws]
}

// EndHold drops the held sender Remove reported as hold, if it is still held.
func (r *clientRegistry) EndHold(hold uint64) {
	r.mu.Lock()
	if r.held != nil && r.held.gen == hold {
		r.held = nil
	}
	r.mu.Unlock()
}

// heldSender is a departed size owner kept as a candidate (see Remove).
type heldSender struct {
	sess       *sessionState // nil for a socket that never resumed
	order      uint64
	gen        uint64
	cols, rows int
}

// sizeCandidate is one sender's bid for the shared PTY size.
type sizeCandidate struct {
	sess   *sessionState // nil for a socket that never resumed
	socket *clientState  // nil for the held sender
	claim  uint64        // the sender's last claim; 0 when it never sent input
	order  uint64        // the sender's first attach
	cols   int
	rows   int
}

// beats reports whether c owns the size over o: the latest claim wins, then
// the earliest-attached sender; between two sockets of one sender, the newer.
func (c *sizeCandidate) beats(o *sizeCandidate) bool {
	if c.claim != o.claim {
		return c.claim > o.claim
	}
	if c.sess != nil && c.sess == o.sess {
		return c.socket != nil && (o.socket == nil || c.socket.attachSeq > o.socket.attachSeq)
	}
	return c.order < o.order
}

// ownerLocked returns the size owner among the live, unfenced sockets with a
// recorded size and the held sender. The caller holds r.mu.
func (r *clientRegistry) ownerLocked() (owner sizeCandidate, ok bool) {
	consider := func(c sizeCandidate) {
		if !ok || c.beats(&owner) {
			owner, ok = c, true
		}
	}
	if h := r.held; h != nil {
		c := sizeCandidate{sess: h.sess, order: h.order, cols: h.cols, rows: h.rows}
		if h.sess != nil {
			c.claim = h.sess.claimSeq
		}
		consider(c)
	}
	for _, st := range r.clients {
		if st.cols <= 0 || st.rows <= 0 || st.fenced.Load() {
			continue
		}
		c := sizeCandidate{socket: st, order: st.attachSeq, cols: st.cols, rows: st.rows}
		if sess := st.session.Load(); sess != nil {
			c.sess, c.claim, c.order = sess, sess.claimSeq, sess.firstAttach
		}
		consider(c)
	}
	return owner, ok
}

// OwnerSize returns the size of the PTY size owner: the sender that most
// recently sent input, or, before anyone has, the earliest-attached one. ok is
// false when no candidate has a size. Only Handler.resizeToOwner calls it.
func (r *clientRegistry) OwnerSize() (cols, rows int, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner, ok := r.ownerLocked()
	return owner.cols, owner.rows, ok
}

// Claim makes state's sender the size owner, as its input just reached the
// PTY, and reports whether the owner changed. A socket with no ledger claims
// nothing.
func (r *clientRegistry) Claim(state *clientState) bool {
	sess := state.session.Load()
	if sess == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastClaimed == sess {
		return false
	}
	r.seq++
	sess.claimSeq = r.seq
	r.lastClaimed = sess
	return true
}

// release gives up st's ownership of the ledger; a no-op when another socket
// already owns it.
func (s *sessionState) release(st *clientState) {
	s.mu.Lock()
	if s.owner == st {
		s.owner = nil
	}
	s.mu.Unlock()
}

// RecordSize stores a client's most recently requested terminal size on its
// per-socket state, its bid in OwnerSize. Guarded by r.mu.
func (r *clientRegistry) RecordSize(state *clientState, cols, rows int) {
	r.mu.Lock()
	state.cols = cols
	state.rows = rows
	r.mu.Unlock()
}

// SetClientFocus stores whether one client reports its terminal widget focused.
// Per-socket like RecordSize, because focus is a property of the viewer and
// several devices share one session. Guarded by r.mu.
func (r *clientRegistry) SetClientFocus(state *clientState, focused bool) {
	r.mu.Lock()
	state.focused = focused
	r.refreshAnyFocusedLocked()
	r.mu.Unlock()
}

// refreshAnyFocusedLocked recomputes the focus aggregate from the client set.
// Every mutation of a client's focus, and every attach and detach, runs it, so
// the cached value cannot drift from the map. The caller MUST hold r.mu.
func (r *clientRegistry) refreshAnyFocusedLocked() {
	for _, st := range r.clients {
		if st.focused {
			r.anyFocused.Store(true)
			return
		}
	}
	r.anyFocused.Store(false)
}

// AnyClientFocused reports whether at least one registered socket says its
// terminal widget is focused. With no client attached it is false, which is also
// the answer the DEC 1004 derivation owes an unattached session — so
// "attached && anyFocused" collapses into this one predicate and the caller
// needs no separate attachment test. One atomic load: it is read per PTY chunk.
func (r *clientRegistry) AnyClientFocused() bool {
	return r.anyFocused.Load()
}

// Snapshot returns the connected clients with everything a dispatch pass
// needs to write to them safely without the lock: each client's session ack
// value, its clientState (whose writeMu/resumeGen gate the actual writes —
// see dispatchFrame), and the resume generation observed NOW. A frame built
// against this snapshot is written to a client only while its generation is
// unchanged; a resume that begins after the snapshot bumps the generation,
// which is what keeps a frame built before the resume's own screen snapshot
// from being written after it (the stale-after-newer inversion).
func (r *clientRegistry) Snapshot() (
	acks map[*websocket.Conn]uint64,
	writers map[*websocket.Conn]*clientState,
	gens map[*websocket.Conn]uint64,
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	acks = make(map[*websocket.Conn]uint64, len(r.clients))
	writers = make(map[*websocket.Conn]*clientState, len(r.clients))
	gens = make(map[*websocket.Conn]uint64, len(r.clients))
	for ws, state := range r.clients {
		var ack uint64
		if sess := state.session.Load(); sess != nil {
			ack = sess.received.Load()
		}
		acks[ws] = ack
		writers[ws] = state
		gens[ws] = state.resumeGen.Load()
	}
	return acks, writers, gens
}

// testLedgerMoveHold, when non-nil, runs inside ResolveSession after the state
// is attached to its new ledger and before it leaves the old one, so a test can
// take the old ledger over at that instant. Never set in production.
var testLedgerMoveHold atomic.Pointer[func()]

// ResolveSession looks up or creates the ledger for sessionID, attaches it to
// state, and returns its received count and whether it was created (a key miss,
// which the caller pairs with the client's sentBytes to signal ledger loss). A
// key hit refreshes lastSeen, so a viewer that never types stays retained.
// state becomes the owner; displaced is the previous owner, already fenced, for
// the caller to close. Input of the ledger that still waits in the queue is taken back
// in the same critical section as the transfer (inputQueue.withdraw), so the ack counts
// every byte that goes to the PTY and none that the client sends again.
// A fenced state takes nothing: it was superseded and the caller ends it.
func (r *clientRegistry) ResolveSession(state *clientState, sessionID SessionID) (ack uint64, created bool, displaced *clientState) {
	r.mu.Lock()
	sess, ok := r.sessions[sessionID]
	if !ok {
		created = true
		sess = &sessionState{lastSeen: time.Now(), firstAttach: state.attachSeq}
		r.sessions[sessionID] = sess
		r.gcIdleSessions()
		r.evictOldestSession()
	} else {
		sess.lastSeen = time.Now()
	}
	if r.held != nil && r.held.sess == sess {
		r.held = nil
	}
	prev := state.session.Swap(sess)
	r.mu.Unlock()

	if hold := testLedgerMoveHold.Load(); hold != nil {
		(*hold)()
	}
	// Leave the old ledger before reading the fence: from then on nothing can
	// fence state through it, so the check below sees every supersession.
	if prev != nil && prev != sess {
		prev.release(state)
	}
	sess.mu.Lock()
	if state.fenced.Load() {
		sess.mu.Unlock()
		return 0, created, nil
	}
	if sess.owner != nil && sess.owner != state {
		displaced = sess.owner
		if !displaced.fenced.Swap(true) {
			close(displaced.displaced)
		}
	}
	sess.owner = state
	ack = r.input.withdraw(sess, state.claimed)
	sess.mu.Unlock()
	return ack, created, displaced
}

// ApplyInput queues one input frame for state's ledger. applied is false, with nothing
// queued, when another socket has taken the ledger over; the caller then ends this
// socket. A socket that has not resumed yet has no ledger: its input is queued but
// counted nowhere.
func (r *clientRegistry) ApplyInput(state *clientState, msg []byte) (applied bool, err error) {
	sess := state.session.Load()
	if state.fenced.Load() {
		return false, nil
	}
	if sess == nil {
		err = r.input.put(msg, nil, false)
		return err == nil, err
	}
	sess.mu.Lock()
	if sess.owner != state {
		sess.mu.Unlock()
		return false, nil
	}
	err = r.input.put(msg, sess, true)
	sess.mu.Unlock()
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	sess.lastSeen = time.Now()
	r.mu.Unlock()
	return true, nil
}

// ApplyUncounted is ApplyInput for best-effort input: the same check for the ledger's
// owner, and no count.
func (r *clientRegistry) ApplyUncounted(state *clientState, msg []byte) (applied bool, err error) {
	sess := state.session.Load()
	if sess != nil {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.owner != state {
			return false, nil
		}
	}
	err = r.input.put(msg, sess, false)
	return err == nil, err
}

// attachedSessions returns the set of sessions currently attached to a live
// client, so the GC and the cap eviction never reclaim a ledger out from
// under a connected socket. The caller MUST hold r.mu.
func (r *clientRegistry) attachedSessions() map[*sessionState]bool {
	m := make(map[*sessionState]bool, len(r.clients))
	for _, st := range r.clients {
		if s := st.session.Load(); s != nil {
			m[s] = true
		}
	}
	return m
}

// gcIdleSessions deletes ledgers no live client holds whose lastSeen (stamped
// on attach, input and detach) is past the 60-minute retention window. A
// reclaimed ledger that had received bytes is logged, as the server half of
// the ledger-lost resumeAck a later reconnect gets. The caller must hold r.mu.
func (r *clientRegistry) gcIdleSessions() {
	attached := r.attachedSessions()
	for id, s := range r.sessions {
		if attached[s] {
			continue
		}
		if time.Since(s.lastSeen) > 60*time.Minute {
			if received := s.received.Load(); received > 0 {
				r.logger.Info("terminal: gc'd idle session with received bytes",
					"session_id", LogID(id),
					"bytes_received", received,
					"idle", time.Since(s.lastSeen).Round(time.Second))
			}
			delete(r.sessions, id)
		}
	}
}

// evictOldestSession caps the retained session count at maxResumeSessions by
// evicting the oldest-lastSeen entry (backstops the idle GC against a
// client minting many sessionIDs inside the 60-minute window). Sessions
// attached to a live client are preferred-last victims: an abuser minting
// ids can then only evict other abandoned ledgers, not a connected
// client's resume state. If every retained session is attached
// (pathological), the cap still holds by evicting the oldest overall.
// The caller MUST hold r.mu.
func (r *clientRegistry) evictOldestSession() {
	if len(r.sessions) <= maxResumeSessions {
		return
	}
	attached := r.attachedSessions()
	var oldestID SessionID
	var oldest time.Time
	var oldestAnyID SessionID
	var oldestAny time.Time
	for id, sx := range r.sessions {
		if oldestAnyID == "" || sx.lastSeen.Before(oldestAny) {
			oldestAnyID, oldestAny = id, sx.lastSeen
		}
		if attached[sx] {
			continue
		}
		if oldestID == "" || sx.lastSeen.Before(oldest) {
			oldestID, oldest = id, sx.lastSeen
		}
	}
	if oldestID == "" {
		oldestID = oldestAnyID // every session attached: cap still binds
	}
	if oldestID != "" {
		delete(r.sessions, oldestID)
	}
}

// AckSweepTargets returns the clients whose session's received count has
// advanced past the last ack actually written to them, and optimistically
// records the new value as sent. flushLoop calls it on ticks that produced
// no content frame, then writes a bare ackOnly frame to each target — so
// input into a silent app (no echo, no output) still acks within one tick.
// Optimistic recording is deliberate: a failed best-effort write costs one
// deferred trim (the next content frame, sweep advance, or resume re-syncs),
// never correctness, because the resume exchange is the authoritative sync.
func (r *clientRegistry) AckSweepTargets() map[*websocket.Conn]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var m map[*websocket.Conn]uint64
	for ws, state := range r.clients {
		sess := state.session.Load()
		if sess == nil {
			continue
		}
		if ack := sess.received.Load(); ack != state.lastAckSent.Load() {
			if m == nil {
				m = make(map[*websocket.Conn]uint64)
			}
			m[ws] = ack
			state.lastAckSent.Store(ack)
		}
	}
	return m
}

// NoteAcksSent records the ack each client's content frame carried, so
// AckSweepTargets sends no redundant ackOnly. It only moves lastAckSent
// forward: a stripped durable write lands after a resume batch that recorded
// a newer ack. A deliberate backward re-sync is handleResume's Store.
func (r *clientRegistry) NoteAcksSent(acks map[*websocket.Conn]uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for ws, ack := range acks {
		state, ok := r.clients[ws]
		if !ok {
			continue
		}
		for {
			old := state.lastAckSent.Load()
			if ack <= old || state.lastAckSent.CompareAndSwap(old, ack) {
				break
			}
		}
	}
}
