package terminal

import (
	"bytes"
	"context"
	"errors"
	"sync"
)

// maxQueuedInput is how much input waits for a program that does not read before a
// sender's read loop waits too, its pings with it. A web client stops far below: it
// keeps 1 MiB unacknowledged (MAX_OUTBOX_BYTES), and only written input is
// acknowledged. A reconnect or another client adds 1 MiB at most.
const maxQueuedInput = 4 << 20

var errInputClosed = errors.New("terminal: the session takes no more input")

// queuedInput is one frame, with the ledger that counted it, nil for an uncounted one.
type queuedInput struct {
	from *sessionState
	data []byte
}

// inputQueue holds accepted input until inputLoop writes it to the PTY, one frame per
// write and in order. The ledger counts a frame as received once it is queued, so a
// reconnect, whose ack covers every queued byte, does not wait for the program.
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
func (q *inputQueue) put(data []byte, from *sessionState) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errInputClosed
	}
	q.frames = append(q.frames, queuedInput{from: from, data: bytes.Clone(data)})
	q.size += len(data)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// next takes the oldest frame, and reports false when there is none.
func (q *inputQueue) next() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return queuedInput{}, false
	}
	frame := q.frames[0]
	q.frames[0] = queuedInput{}
	q.frames = q.frames[1:]
	return frame, true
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
		if _, err := h.ptmx.Write(frame.data); err != nil {
			h.cfg.logger.Debug("terminal: pty write", "error", err)
		} else if frame.from != nil {
			frame.from.written.Add(uint64(len(frame.data)))
			// The program may print nothing (read -s): the pass's ack sweep then trims
			// the client's outbox.
			h.markDirty()
		}
		h.input.wrote(len(frame.data))
	}
}
