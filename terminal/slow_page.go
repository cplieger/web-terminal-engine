package terminal

import (
	"sync"
	"time"

	"github.com/coder/websocket"
)

// slowPage is how long a pass waits for its sockets before it goes on without the ones
// still writing. A page on a working line takes a frame in far less, so passes stay in
// step with the pages; one that stopped reading costs the others this once.
const slowPage = 50 * time.Millisecond

// batchWriteTimeout bounds each write of a resume or catch-up batch, never the batch: a
// long replay over a slow line is progress as long as each part arrives.
const batchWriteTimeout = 10 * time.Second

// catchUpLines is how many history lines go with each screen a page behind is sent. A
// slow page so sees the screen of now again and again while its history fills up.
const catchUpLines = 500

// missed is what passes had for a socket while its writer was busy.
type missed struct {
	clipboard []byte // the newest one
	frame     bool
	bell      bool
	ack       bool
}

// turn is a socket's one writer for frames and swept acks. While it is taken, a pass only
// notes what the socket misses; the writer makes up for it before it gives the turn back.
type turn struct {
	missed missed
	idle   []chan<- struct{} // told once the turn is free
	mu     sync.Mutex
	taken  bool
}

// take takes the turn, or notes m for its writer and reports false.
func (t *turn) take(m missed) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.taken {
		t.taken = true
		return true
	}
	t.note(m)
	return false
}

// miss notes m for the writer that holds the turn.
func (t *turn) miss(m missed) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.note(m)
}

// note adds m to what the socket missed. The caller holds t.mu.
func (t *turn) note(m missed) {
	if m.clipboard != nil {
		t.missed.clipboard = m.clipboard
	}
	t.missed.frame = t.missed.frame || m.frame
	t.missed.bell = t.missed.bell || m.bell
	t.missed.ack = t.missed.ack || m.ack
}

// giveBack frees the turn, unless the socket missed something meanwhile: then the writer
// keeps it and gets what was missed.
func (t *turn) giveBack() (m missed, again bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.missed.frame || t.missed.ack || t.missed.clipboard != nil {
		m, t.missed = t.missed, missed{}
		return m, true
	}
	t.taken = false
	for _, c := range t.idle {
		c <- struct{}{}
	}
	t.idle = nil
	return missed{}, false
}

// tellIdle has c told once the turn is free, and reports false when it is free already.
// c needs room for the message.
func (t *turn) tellIdle(c chan<- struct{}) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.taken {
		t.idle = append(t.idle, c)
	}
	return t.taken
}

// delivery is one pass's write to one socket. A nil state is a socket without a record.
type delivery struct {
	ws    *websocket.Conn
	state *clientState
	write func()
	note  missed
}

// deliver runs each write whose socket's turn is free, side by side, and waits for them
// slowPage at most. So one page on a bad line holds up neither the other pages nor the
// scheduler, and is brought up to date once it takes data again.
func (h *Handler) deliver(all []delivery) {
	written := make(chan struct{}, len(all))
	n := 0
	for _, d := range all {
		if d.state != nil && !d.state.turn.take(d.note) {
			continue
		}
		n++
		go func() {
			d.write()
			if d.state == nil {
				written <- struct{}{}
				return
			}
			m, again := d.state.turn.giveBack()
			written <- struct{}{}
			for again {
				h.makeUp(d.ws, d.state, &m)
				m, again = d.state.turn.giveBack()
			}
		}()
	}
	awaitAll(written, n, slowPage)
}

// makeUp sends what a socket missed while its writer was busy.
func (h *Handler) makeUp(ws *websocket.Conn, state *clientState, m *missed) {
	if m.frame || m.clipboard != nil {
		h.catchUp(ws, state, m)
		return
	}
	sendAck(ws, state)
}

// sendAck tells a socket how much of its input arrived, unless it knows. The ledger is
// read under writeMu: a count read before a resume may belong to a ledger that is gone,
// and one too high makes the page forget input nobody has.
func sendAck(ws *websocket.Conn, state *clientState) {
	state.writeMu.Lock()
	defer state.writeMu.Unlock()
	sess := state.session.Load()
	if sess == nil {
		return
	}
	if ack := sess.received.Load(); ack != state.lastAckSent.Load() {
		sendWithin(ws, state, encodeAckOnly(ack))
		state.lastAckSent.Store(ack)
	}
}

// awaitWriters waits until no socket is being written to, bound at most.
func (h *Handler) awaitWriters(bound time.Duration) {
	_, writers, _ := h.registry.Snapshot()
	idle := make(chan struct{}, len(writers))
	n := 0
	for _, state := range writers {
		if state.turn.tellIdle(idle) {
			n++
		}
	}
	awaitAll(idle, n, bound)
}

// awaitAll receives n messages from c, for bound at most.
func awaitAll(c <-chan struct{}, n int, bound time.Duration) {
	t := time.NewTimer(bound)
	defer t.Stop()
	for range n {
		select {
		case <-c:
		case <-t.C:
			return
		}
	}
}

// catchUp sends a socket that missed frames the screen as it stands and the next lines it
// lacks. While it lacks more the turn comes round again, so a resume waits for one part
// only. A socket that frames alone cannot help is closed: the page comes back by itself,
// and its resume says what is gone.
func (h *Handler) catchUp(ws *websocket.Conn, state *clientState, m *missed) {
	h.awaitRedraw()
	if h.sendMissed(ws, state, m) {
		return
	}
	h.cfg.logger.Info("terminal: a page fell too far behind; it reconnects")
	// The turn stays taken meanwhile: a frame now would hide the lines it lacks.
	_ = ws.Close(websocket.StatusTryAgainLater, "too far behind")
}

// sendMissed is catchUp's one part, and reports false for a socket it cannot help.
func (h *Handler) sendMissed(ws *websocket.Conn, state *clientState, m *missed) bool {
	state.writeMu.Lock()
	defer state.writeMu.Unlock()
	if m.clipboard != nil {
		sendWithin(ws, state, withClientAck(m.clipboard, state.lastAckSent.Load()))
	}
	if !m.frame || state.over() {
		return true
	}
	b := h.catchUpBatch(state)
	if b == nil {
		return false
	}
	b.bell = m.bell
	sendBatch(ws, state, b)
	noteAckSent(state, b.ack)
	if state.through < b.end {
		state.turn.miss(missed{frame: true})
	}
	return true
}

// catchUpBatch takes the screen and the next lines of a socket that missed frames, or nil
// when the history has dropped lines it never got, or when it has to drop lines and
// decodes no frame that says which. The caller holds state.writeMu.
func (h *Handler) catchUpBatch(state *clientState) *batch {
	h.mu.Lock()
	defer h.mu.Unlock()
	oldest, end := h.scrollback.OldestIndex(), h.historyEnd()
	cleared := h.historyFloor != state.historyFloor
	if cleared && !state.supersedeFrames.Load() {
		return nil
	}
	from := state.through
	if from < h.historyFloor {
		// Its lines were numbered anew or erased. It gets the newest ones, as every page
		// does then, and asks for older ones itself.
		from = max(oldest, end-min(end, maxReplayLines))
	}
	if from < oldest {
		return nil
	}
	b := h.batchLocked(state, from, catchUpLines)
	if sess := state.session.Load(); sess != nil {
		b.ack = sess.received.Load()
	}
	b.cleared = cleared
	return b
}

// awaitRedraw waits until no redraw is under way, redrawSettleCap at most, so a page
// behind is shown no half-drawn screen, as no other is. It only looks: the holds are the
// scheduler's to end (flushHoldLocked).
func (h *Handler) awaitRedraw() {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for end := time.Now().Add(redrawSettleCap); h.redrawing() && time.Now().Before(end); {
		<-t.C
	}
}

func (h *Handler) redrawing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	settling := now.Before(h.redrawSettleUntil) && now.Before(h.redrawLastData.Add(redrawSettleQuiet))
	return h.exit.Load() == nil && (settling || h.screen.IsFlushHeld())
}
