package terminal

import (
	"bytes"
	"context"
	"errors"
	"sync"
)

// maxQueuedInput is how much input waits for a program that does not read before its
// sender's read loop waits too: what one web client keeps in flight (MAX_OUTBOX_BYTES).
const maxQueuedInput = 1 << 20

var errInputClosed = errors.New("terminal: the session takes no more input")

// inputQueue holds accepted input until inputLoop writes it to the PTY, one frame per
// write and in order. The ledger counts a frame once it is queued, so a client never
// waits for the program: neither does a reconnect, whose ack covers every queued byte.
type inputQueue struct {
	wake chan struct{} // 1-buffered: a frame to write
	// room is closed and replaced whenever a write ends or the queue closes.
	room   chan struct{}
	frames [][]byte
	size   int // bytes queued or being written
	mu     sync.Mutex
	closed bool
}

func newInputQueue() *inputQueue {
	return &inputQueue{wake: make(chan struct{}, 1), room: make(chan struct{})}
}

// Write queues a copy of frame. It never waits.
func (q *inputQueue) Write(frame []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, errInputClosed
	}
	q.frames = append(q.frames, bytes.Clone(frame))
	q.size += len(frame)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return len(frame), nil
}

// next takes the oldest frame, and reports false when there is none.
func (q *inputQueue) next() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return nil, false
	}
	frame := q.frames[0]
	q.frames[0] = nil
	q.frames = q.frames[1:]
	return frame, true
}

// wrote gives back the room of a frame next returned.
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

func (q *inputQueue) full() bool { return q.len() >= maxQueuedInput }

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

// close drops what is queued. From then on Write fails and awaitRoom returns.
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
		frame, ok := h.input.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-h.input.wake:
			}
			continue
		}
		if _, err := h.ptmx.Write(frame); err != nil {
			h.cfg.logger.Debug("terminal: pty write", "error", err)
		}
		h.input.wrote(len(frame))
	}
}
