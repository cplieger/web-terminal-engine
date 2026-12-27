package terminal

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// drainQueue takes every queued frame.
func drainQueue(q *inputQueue) string {
	var out strings.Builder
	for {
		frame, ok := q.next()
		if !ok {
			return out.String()
		}
		out.Write(frame.data)
	}
}

// TestInputQueue_order pins that frames come out whole and in the order they went in,
// that a queued frame is a copy, and that a closed queue takes and gives nothing.
func TestInputQueue_order(t *testing.T) {
	q := newInputQueue()
	buf := []byte("one")
	for _, s := range []string{"one", "two"} {
		copy(buf, s)
		if _, err := q.put(buf, nil, nil, false); err != nil {
			t.Fatalf("put(%q) = %v, want nil", s, err)
		}
	}
	for _, want := range []string{"one", "two"} {
		got, ok := q.next()
		if !ok || string(got.data) != want {
			t.Errorf("next() = (%q, %v), want %q", got.data, ok, want)
		}
	}
	if _, ok := q.next(); ok {
		t.Error("next() on an empty queue reports a frame")
	}
	_, _ = q.put([]byte("three"), nil, nil, false)
	q.close()
	if _, ok := q.next(); ok {
		t.Error("next() after close reports a frame")
	}
	if _, err := q.put([]byte("four"), nil, nil, false); err == nil {
		t.Error("put after close = nil error, want a refusal")
	}
}

// TestInputQueue_awaitRoom pins who a full queue lets go, and when: a written frame's
// room, the queue's end, and a sender that is gone.
func TestInputQueue_awaitRoom(t *testing.T) {
	for name, tc := range map[string]struct {
		free func(q *inputQueue, cancel context.CancelFunc, displaced chan struct{})
		want bool
	}{
		"a frame is taken":       {func(q *inputQueue, _ context.CancelFunc, _ chan struct{}) { _, _ = q.next() }, true},
		"the session ends":       {func(q *inputQueue, _ context.CancelFunc, _ chan struct{}) { q.close() }, true},
		"the socket closes":      {func(_ *inputQueue, cancel context.CancelFunc, _ chan struct{}) { cancel() }, false},
		"another socket took it": {func(_ *inputQueue, _ context.CancelFunc, displaced chan struct{}) { close(displaced) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newInputQueue()
				_, _ = q.put(make([]byte, maxQueuedInput), nil, nil, false)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				displaced := make(chan struct{})
				got := make(chan bool, 1)
				go func() { got <- q.awaitRoom(ctx, nil, displaced) }()
				synctest.Wait()
				select {
				case v := <-got:
					t.Fatalf("awaitRoom on a full queue returned %v at once", v)
				default:
				}
				tc.free(q, cancel, displaced)
				synctest.Wait()
				select {
				case v := <-got:
					if v != tc.want {
						t.Errorf("awaitRoom = %v, want %v", v, tc.want)
					}
				default:
					t.Error("awaitRoom still waits")
				}
			})
		})
	}
}

func resumeAs(t *testing.T, ws *websocket.Conn, key SessionID, sent int) {
	t.Helper()
	sendControl(t, ws, map[string]any{"type": "resize", "cols": 80, "rows": 24})
	sendControl(t, ws, map[string]any{"type": "resume", "sessionId": key, "haveThrough": -1, "sentBytes": sent})
}

func awaitPong(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	for {
		_, msg, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for a pong: %v", err)
		}
		if len(msg) > 0 && msg[0] == wireMsgPong {
			return
		}
	}
}

// TestInput_aReconnectDoesNotWaitForTheProgram pins what a person sees after a large
// paste into a program that reads nothing, such as one that computes: the page's ping
// is answered, and a page that reconnects gets its screen at once. The page keeps 1 MiB
// unacknowledged at most and sends that again after each reconnect, so what waits on the
// server does not grow with them.
func TestInput_aReconnectDoesNotWaitForTheProgram(t *testing.T) {
	h, url := fenceHandler(t, []string{"/bin/sh", "-c", "stty raw -echo; printf ready; exec sleep 600"})
	const outbox, frame = 1 << 20, 32 << 10
	var acked uint64
	for i, sent := 0, 0; i < 6; i, sent = i+1, int(acked)+outbox {
		ws := dialWS(t, url)
		resumeAs(t, ws, "paste", sent)
		ack := awaitResumeAck(t, ws)
		if i == 0 {
			readUntil(t, ws, []byte("ready"), waitPatience) // raw mode: the kernel holds unread input back
		}
		if ack < acked || ack > acked+2*frame {
			t.Fatalf("reconnect %d: ack = %d after %d, want what the PTY took and no more", i, ack, acked)
		}
		acked = ack
		for range outbox / frame {
			writeBinary(t, ws, bytes.Repeat([]byte("x"), frame))
		}
		sendControl(t, ws, map[string]any{"type": "ping"})
		awaitPong(t, ws)
	}
	if got := h.registry.input.len(); got > outbox+frame {
		t.Errorf("%d bytes wait after five reconnects, want one page's %d at most", got, outbox)
	}
}

// TestInput_everythingArrivesOnceAndInOrder pins the queue end to end, past its limit
// and over a reconnect in the middle: the program reads every line once and in order.
func TestInput_everythingArrivesOnceAndInOrder(t *testing.T) {
	out := filepath.Join(t.TempDir(), "read")
	const line, lines = 1024, 6144 // past maxQueuedInput on both sides of the reconnect
	_, url := fenceHandler(t, []string{"/bin/sh", "-c", fmt.Sprintf(
		"stty raw -echo; printf ready; sleep 1; head -c %d > %q.tmp; mv %q.tmp %q; exec sleep 600", line*lines, out, out, out,
	)})
	text := func(i int) []byte { return fmt.Appendf(nil, "%-*d\n", line-1, i) }

	a := dialWS(t, url)
	resumeAs(t, a, "once", 0)
	awaitResumeAck(t, a)
	readUntil(t, a, []byte("ready"), waitPatience) // raw mode: the kernel holds unread input back
	const half = lines / 2
	for i := range half {
		writeBinary(t, a, text(i))
	}
	b := dialWS(t, url)
	resumeAs(t, b, "once", half*line)
	ack := awaitResumeAck(t, b)
	from := int(ack) / line // a frame is taken whole or not at all
	for i := from; i < lines; i++ {
		writeBinary(t, b, text(i))
	}
	var got []byte
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(20 * time.Millisecond) {
		var err error
		if got, err = os.ReadFile(out); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the program did not read %d bytes", line*lines)
		}
	}
	for i := range lines {
		if at := got[i*line : (i+1)*line]; !bytes.Equal(at, text(i)) {
			t.Fatalf("line %d reads %.20q, want %.20q (the reconnect went on from %d)", i, at, text(i), from)
		}
	}
}

// TestInput_refusedAfterTheProgramEnded pins that nothing is queued, and nobody waits
// for room, once the program has ended by itself.
func TestInput_refusedAfterTheProgramEnded(t *testing.T) {
	h, url := fenceHandler(t, []string{"/bin/true"})
	a := dialWS(t, url)
	resumeAs(t, a, "ended", 0)
	select {
	case <-h.procExitCh:
	case <-time.After(waitPatience):
		t.Fatal("the program did not end")
	}
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(5 * time.Millisecond) {
		if _, err := h.writeInput(t.Context(), newClientState(nil), []byte("x")); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("input is still taken")
		}
	}
}

// TestApplyUncounted_onlyFromTheOwner pins that a mouse report of a socket that lost its
// ledger is not queued, and that the owner's is queued and not counted.
func TestApplyUncounted_onlyFromTheOwner(t *testing.T) {
	r := newClientRegistry(nil)
	a, b := newClientState(nil), newClientState(nil)
	r.ResolveSession(a, "sid")
	r.ResolveSession(b, "sid")
	if applied, err := r.ApplyUncounted(a, []byte("old")); applied || err != nil {
		t.Errorf("the displaced socket's report = (%v, %v), want (false, nil)", applied, err)
	}
	if applied, err := r.ApplyUncounted(b, []byte("new")); !applied || err != nil {
		t.Errorf("the owner's report = (%v, %v), want (true, nil)", applied, err)
	}
	if got := drainQueue(r.input); got != "new" {
		t.Errorf("queued %q, want %q", got, "new")
	}
	if got := b.session.Load().received.Load(); got != 0 {
		t.Errorf("received = %d, want 0: a report is not counted", got)
	}
}
