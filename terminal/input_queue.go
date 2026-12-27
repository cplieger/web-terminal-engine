package terminal

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
)

// maxQueuedInput is how much input waits for a program that does not read before a
// sender's read loop waits too, its pings with it. A web client stops far below: it
// keeps 1 MiB unacknowledged (MAX_OUTBOX_BYTES), and queued input is not acknowledged.
const maxQueuedInput = 4 << 20

// maxQueuedBeforeReport is how much may wait when a mouse report comes. With more the
// program does not read, and by the time it does the report's screen is gone.
const maxQueuedBeforeReport = 64 << 10

var errInputClosed = errors.New("terminal: the session takes no more input")

// queuedInput is one frame and its sender's ledger, nil before the first resume.
type queuedInput struct {
	from    *sessionState
	data    []byte
	counted bool // from counts it
}

// inputQueue holds input until inputLoop writes it to the PTY, one frame per write and in
// order. A ledger counts a frame once the loop takes it. A resume takes the ledger's
// waiting frames out again (withdraw), and the client sends them anew: so its ack never
// waits for the program, and no reconnect adds to what waits.
type inputQueue struct {
	wake chan struct{} // 1-buffered: a frame to write
	// room is closed and replaced whenever a write ends or the queue closes.
	room   chan struct{}
	frames []queuedInput
	size   int // bytes queued or being written
	mu     sync.Mutex
	closed bool
}

func newInputQueue() *inputQueue {
	return &inputQueue{wake: make(chan struct{}, 1), room: make(chan struct{})}
}

// put queues a copy of data. It never waits.
func (q *inputQueue) put(data []byte, from *sessionState, counted bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errInputClosed
	}
	q.frames = append(q.frames, queuedInput{from: from, data: bytes.Clone(data), counted: counted && from != nil})
	q.size += len(data)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// next takes the oldest frame and counts it on its ledger. It reports false when there
// is none.
func (q *inputQueue) next() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return queuedInput{}, false
	}
	frame := q.frames[0]
	q.frames[0] = queuedInput{}
	q.frames = q.frames[1:]
	if frame.counted {
		frame.from.received.Add(uint64(len(frame.data)))
	}
	return frame, true
}

// withdraw takes back every waiting frame of from, a mouse report too, which would
// overtake what the client types again. It returns from's count, which no frame can
// change in between.
func (q *inputQueue) withdraw(from *sessionState) (received uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.frames = slices.DeleteFunc(q.frames, func(f queuedInput) bool {
		if f.from != from {
			return false
		}
		q.size -= len(f.data)
		return true
	})
	if !q.closed {
		q.signalLocked()
	}
	return from.received.Load()
}

// wrote gives back the room of the n bytes of a frame next returned.
func (q *inputQueue) wrote(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.size -= n
	q.signalLocked()
}

func (q *inputQueue) signalLocked() {
	close(q.room)
	q.room = make(chan struct{})
}

func (q *inputQueue) busy() bool { return q.len() >= maxQueuedBeforeReport }

func (q *inputQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.size
}

// awaitRoom returns once the queue is not full or closed, or, with false, once the
// sender is gone: ctx ended or displaced closed.
func (q *inputQueue) awaitRoom(ctx context.Context, displaced <-chan struct{}) bool {
	for {
		q.mu.Lock()
		room := q.room
		ok := q.closed || q.size < maxQueuedInput
		q.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-room:
		case <-displaced:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// close drops what is queued. From then on put fails and awaitRoom returns.
func (q *inputQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	q.frames, q.size = nil, 0
	q.signalLocked()
}

// inputLoop is the only writer of the clients' input to the PTY. A write waits while
// the program does not read; closing the PTY ends it.
func (h *Handler) inputLoop(ctx context.Context) {
	for {
		frame, ok := h.registry.input.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-h.registry.input.wake:
			}
			continue
		}
		// The program may print nothing (read -s): the pass's ack sweep then trims the
		// client's outbox.
		h.markDirty()
		if _, err := h.ptmx.Write(frame.data); err != nil {
			h.cfg.logger.Debug("terminal: pty write", "error", err)
		}
		h.registry.input.wrote(len(frame.data))
	}
}
