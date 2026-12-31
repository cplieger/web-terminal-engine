package terminal

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
)

// maxQueuedInput is how much input of one sender waits for a program that does not read
// before the sender's read loop waits too, its pings with it. A web client stops before
// that: it keeps 1 MiB unacknowledged (MAX_OUTBOX_BYTES), and queued input is not
// acknowledged.
const maxQueuedInput = 2 << 20

// maxQueuedBeforeReport is how much may wait when a mouse report comes. With more the
// program does not read, and by the time it does the report's screen is gone.
const maxQueuedBeforeReport = 64 << 10

var errInputClosed = errors.New("terminal: the session takes no more input")

// queuedInput is one frame, the socket it came over, nil once that is gone (release), and
// its sender's ledger, nil before the first resume.
type queuedInput struct {
	by      *clientState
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
	// room is closed and replaced whenever a frame leaves the queue or the queue closes.
	room    chan struct{}
	frames  []queuedInput
	size    int // bytes queued or being written
	unowned int // bytes queued from sockets that have not resumed
	mu      sync.Mutex
	closed  bool
}

func newInputQueue() *inputQueue {
	return &inputQueue{wake: make(chan struct{}, 1), room: make(chan struct{})}
}

// put queues a copy of data, or reports false once by is cut off: it is asked under the
// lock that drop takes, so nothing comes in behind a drop. It never waits.
func (q *inputQueue) put(data []byte, by *clientState, from *sessionState, counted bool) (queued bool, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, errInputClosed
	}
	if by != nil && by.over() {
		return false, nil
	}
	q.frames = append(q.frames, queuedInput{by: by, from: from, data: bytes.Clone(data), counted: counted && from != nil})
	q.size += len(data)
	if from == nil {
		q.unowned += len(data)
	} else if counted {
		from.waiting += len(data)
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return true, nil
}

// next takes the oldest frame and counts it on its ledger, passing over those whose
// client's access has ended. It reports false when there is none.
func (q *inputQueue) next() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.frames) > 0 {
		frame := q.frames[0]
		q.frames[0] = queuedInput{}
		q.frames = q.frames[1:]
		q.takenLocked(&frame)
		q.signalLocked()
		if frame.by == nil || !frame.by.accessEnded() {
			return frame, true
		}
		q.size -= len(frame.data)
	}
	return queuedInput{}, false
}

// withdraw takes back every waiting frame of from, a mouse report too, which would
// overtake what the client types again, and returns the ack for its resume: from's
// count, which no frame can change in between. A client that claims to have sent less
// than from holds does not have the waiting frames to send again: they stay, and count.
func (q *inputQueue) withdraw(from *sessionState, sent uint64) (ack uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if held := from.received.Load() + uint64(from.waiting); sent < held { // #nosec G115 -- never negative
		return held
	}
	q.frames = slices.DeleteFunc(q.frames, func(f queuedInput) bool {
		if f.from != from {
			return false
		}
		q.size -= len(f.data)
		return true
	})
	from.waiting = 0
	return from.received.Load()
}

// drop discards every waiting frame that came over by's socket. A ledger counts its own
// as taken, so that no client sends them again.
func (q *inputQueue) drop(by *clientState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.frames = slices.DeleteFunc(q.frames, func(f queuedInput) bool {
		if f.by != by {
			return false
		}
		q.size -= len(f.data)
		q.takenLocked(&f)
		return true
	})
	q.signalLocked()
}

// release lets by's waiting frames go on without it, as its socket is gone: they are the
// session's. Its request's context ends with the handler, so from then on it no longer
// says whether a sign-in is over; one that is over by now leaves them to drop.
func (q *inputQueue) release(by *clientState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if by.accessEnded() {
		return
	}
	for i := range q.frames {
		if q.frames[i].by == by {
			q.frames[i].by = nil
		}
	}
}

// takenLocked moves a frame that leaves the queue from what waits to what is counted.
func (q *inputQueue) takenLocked(f *queuedInput) {
	if f.from == nil {
		q.unowned -= len(f.data)
	} else if f.counted {
		f.from.received.Add(uint64(len(f.data)))
		f.from.waiting -= len(f.data)
	}
}

// wrote ends the write of the n bytes of a frame next returned.
func (q *inputQueue) wrote(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.size -= n
	}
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

// awaitRoom returns once from, nil for a socket that has not resumed, has room or the
// queue is closed, or, with false, once the sender is gone: ctx ended or displaced closed.
func (q *inputQueue) awaitRoom(ctx context.Context, from *sessionState, displaced <-chan struct{}) bool {
	for {
		q.mu.Lock()
		room, waiting := q.room, q.unowned
		if from != nil {
			waiting = from.waiting
		}
		ok := q.closed || waiting < maxQueuedInput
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
			h.cfg.logger.Debug("terminal.program.write_failed", "detail", "What was typed did not reach the program.", "error", err)
		}
		h.registry.input.wrote(len(frame.data))
	}
}
