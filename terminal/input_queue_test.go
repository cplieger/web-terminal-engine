package terminal

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// TestInputQueue_order pins that frames come out whole and in the order they went in,
// that a queued frame is a copy, and that a closed queue takes and gives nothing.
func TestInputQueue_order(t *testing.T) {
	q := newInputQueue()
	buf := []byte("one")
	for _, s := range []string{"one", "two"} {
		copy(buf, s)
		if n, err := q.Write(buf); n != 3 || err != nil {
			t.Fatalf("Write(%q) = (%d, %v), want (3, nil)", s, n, err)
		}
	}
	for _, want := range []string{"one", "two"} {
		got, ok := q.next()
		if !ok || string(got) != want {
			t.Errorf("next() = (%q, %v), want %q", got, ok, want)
		}
	}
	if _, ok := q.next(); ok {
		t.Error("next() on an empty queue reports a frame")
	}
	_, _ = q.Write([]byte("three"))
	q.close()
	if _, ok := q.next(); ok {
		t.Error("next() after close reports a frame")
	}
	if _, err := q.Write([]byte("four")); err == nil {
		t.Error("Write after close = nil error, want a refusal")
	}
}

// TestInputQueue_awaitRoom pins who a full queue lets go, and when: a written frame's
// room, the queue's end, and a sender that is gone.
func TestInputQueue_awaitRoom(t *testing.T) {
	for name, tc := range map[string]struct {
		free func(q *inputQueue, cancel context.CancelFunc, displaced chan struct{})
		want bool
	}{
		"a frame is written": {func(q *inputQueue, _ context.CancelFunc, _ chan struct{}) {
			frame, _ := q.next()
			q.wrote(len(frame))
		}, true},
		"the session ends":       {func(q *inputQueue, _ context.CancelFunc, _ chan struct{}) { q.close() }, true},
		"the socket closes":      {func(_ *inputQueue, cancel context.CancelFunc, _ chan struct{}) { cancel() }, false},
		"another socket took it": {func(_ *inputQueue, _ context.CancelFunc, displaced chan struct{}) { close(displaced) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newInputQueue()
				_, _ = q.Write(make([]byte, maxQueuedInput))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				displaced := make(chan struct{})
				got := make(chan bool, 1)
				go func() { got <- q.awaitRoom(ctx, displaced) }()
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

func resumeAs(t *testing.T, ws *websocket.Conn, key SessionID) {
	t.Helper()
	sendControl(t, ws, map[string]any{"type": "resize", "cols": 80, "rows": 24})
	sendControl(t, ws, map[string]any{"type": "resume", "sessionId": key, "haveThrough": -1})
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
// is answered, and a page that reconnects gets its screen at once, with an ack for
// every byte the old socket delivered, so it sends none of them again.
func TestInput_aReconnectDoesNotWaitForTheProgram(t *testing.T) {
	_, url := fenceHandler(t, []string{"/bin/sh", "-c", "stty raw -echo; printf ready; exec sleep 600"})
	a := dialWS(t, url)
	resumeAs(t, a, "paste")
	awaitResumeAck(t, a)
	readUntil(t, a, []byte("ready"), waitPatience) // raw mode: the kernel holds unread input back
	const frame, frames = 32 << 10, 16
	for range frames {
		writeBinary(t, a, bytes.Repeat([]byte("x"), frame))
	}
	sendControl(t, a, map[string]any{"type": "ping"})
	awaitPong(t, a)

	b := dialWS(t, url)
	resumeAs(t, b, "paste")
	ack := awaitResumeAck(t, b)
	if got := ack; got != frame*frames {
		t.Errorf("the reconnect's ack = %d bytes, want all %d", got, frame*frames)
	}
}

// TestInput_everythingArrivesOnceAndInOrder pins the queue end to end, past its limit
// and over a reconnect in the middle: the program reads every line once and in order.
func TestInput_everythingArrivesOnceAndInOrder(t *testing.T) {
	out := filepath.Join(t.TempDir(), "read")
	const line, lines = 1024, 2048 // twice maxQueuedInput
	_, url := fenceHandler(t, []string{"/bin/sh", "-c", fmt.Sprintf(
		"stty raw -echo; printf ready; sleep 1; head -c %d > %q.tmp; mv %q.tmp %q; exec sleep 600", line*lines, out, out, out,
	)})
	text := func(i int) []byte { return fmt.Appendf(nil, "%-*d\n", line-1, i) }

	a := dialWS(t, url)
	resumeAs(t, a, "once")
	awaitResumeAck(t, a)
	readUntil(t, a, []byte("ready"), waitPatience) // raw mode: the kernel holds unread input back
	const half = lines / 2
	for i := range half {
		writeBinary(t, a, text(i))
	}
	b := dialWS(t, url)
	resumeAs(t, b, "once")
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
	resumeAs(t, a, "ended")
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

// TestWriteUncounted_onlyFromTheOwner pins that a mouse report of a socket that lost its
// ledger is not written, and that the owner's is written and not counted.
func TestWriteUncounted_onlyFromTheOwner(t *testing.T) {
	r := newClientRegistry(nil)
	a, b := newClientState(nil), newClientState(nil)
	r.ResolveSession(a, "sid")
	r.ResolveSession(b, "sid")
	var pty bytes.Buffer
	if applied, err := r.WriteUncounted(a, &pty, []byte("old")); applied || err != nil {
		t.Errorf("the displaced socket's report = (%v, %v), want (false, nil)", applied, err)
	}
	if applied, err := r.WriteUncounted(b, &pty, []byte("new")); !applied || err != nil {
		t.Errorf("the owner's report = (%v, %v), want (true, nil)", applied, err)
	}
	if got := pty.String(); got != "new" {
		t.Errorf("written %q, want %q", got, "new")
	}
	if got := b.session.Load().received.Load(); got != 0 {
		t.Errorf("received = %d, want 0: a report is not counted", got)
	}
}
