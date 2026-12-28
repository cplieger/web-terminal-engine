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
	if m.clipboard != nil {
		t.missed.clipboard = m.clipboard
	}
	t.missed.frame = t.missed.frame || m.frame
	t.missed.bell = t.missed.bell || m.bell
	t.missed.ack = t.missed.ack || m.ack
	return false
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
	sendWithin(ws, state, encodeAckOnly(state.lastAckSent.Load()))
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

// catchUp sends a socket that missed frames the lines since the last one it was sent and
// the screen as it stands, as a resume does. A socket so far behind that the history
// has dropped lines it never got is closed instead: the page comes back by itself, and its
// resume says what is gone.
func (h *Handler) catchUp(ws *websocket.Conn, state *clientState, m *missed) {
	state.writeMu.Lock()
	defer state.writeMu.Unlock()
	if m.clipboard != nil {
		sendWithin(ws, state, withClientAck(m.clipboard, state.lastAckSent.Load()))
	}
	for m.frame && !state.over() {
		b, tooFar := h.catchUpBatch(state)
		if tooFar {
			h.cfg.logger.Info("terminal: a page fell too far behind; it reconnects")
			go func() { _ = ws.Close(websocket.StatusTryAgainLater, "too far behind") }()
			return
		}
		b.bell = m.bell
		sendBatch(ws, state, b)
		noteAckSent(state, b.ack)
		if b.window {
			return
		}
	}
}

// catchUpBatch takes the next batch of a socket that missed frames: at most maxReplayLines
// lines, and the screen once no line is left behind it. The caller holds state.writeMu.
func (h *Handler) catchUpBatch(state *clientState) (b *batch, tooFar bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	oldest, end := h.scrollback.OldestIndex(), h.historyEnd()
	from := state.through
	if from < h.historyFloor {
		// Its lines were numbered anew or erased. It gets the newest ones, as every page
		// does then, and asks for older ones itself.
		from = max(oldest, end-min(end, maxReplayLines))
	}
	if from < oldest {
		return nil, true
	}
	b = h.batchLocked(state, from, false)
	if sess := state.session.Load(); sess != nil {
		b.ack = sess.received.Load()
	}
	b.cleared = b.floor != state.historyFloor
	return b, false
}
