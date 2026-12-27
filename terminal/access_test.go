package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var errSignedOut = errors.New("signed out")

// accessHandler serves a real Handler behind a middleware that holds each request's
// context open, as one for a sign-in does. end cancels the oldest connection's context
// that is still open, with a cause.
func accessHandler(t *testing.T, cmd []string, wrap func(context.Context) context.Context, opts ...Option) (h *Handler, url string, end func(cause error)) {
	t.Helper()
	h = NewHandler(cmd, append([]Option{WithWorkDir("/"), WithLogger(nil)}, opts...)...)
	inner := http.NewServeMux()
	h.RegisterRoutes(inner)
	var mu sync.Mutex
	var held []context.CancelCauseFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		mu.Lock()
		held = append(held, cancel)
		mu.Unlock()
		if wrap != nil {
			ctx = wrap(ctx)
		}
		inner.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	return h, "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws", func(cause error) {
		mu.Lock()
		defer mu.Unlock()
		held[0](cause)
		held = held[1:]
	}
}

// TestAccessEnded_cutsTheClientOff pins what must hold when a person was signed out: with
// the option forgotten too, their open terminal takes no key and shows nothing more, and
// the program runs on for others. Only the close code depends on the cause.
func TestAccessEnded_cutsTheClientOff(t *testing.T) {
	named := WithAccessEnded(func(cause error) bool { return errors.Is(cause, errSignedOut) })
	for name, tc := range map[string]struct {
		opts  []Option
		cause error
		told  bool // the client learns why, by the close code
	}{
		"signed out":                           {[]Option{named}, fmt.Errorf("session 7: %w", errSignedOut), true},
		"signed out, and the option forgotten": {nil, errSignedOut, false},
		"another cause":                        {[]Option{named}, errors.New("the server stops"), false},
		"no cause":                             {[]Option{named}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, url, end := accessHandler(t, []string{"/bin/sh", "-c", "stty -echo; printf ready; while read -r line; do printf '<%s>' \"$line\"; done"}, nil, tc.opts...)
			a := dialWS(t, url)
			resumeAs(t, a, "a", 0)
			readUntil(t, a, []byte("ready"), waitPatience)
			_, writers, _ := h.registry.Snapshot()
			b := dialWS(t, url)
			resumeAs(t, b, "b", 0)
			awaitResumeAck(t, b)
			writeBinary(t, a, []byte("before\n"))
			readUntil(t, a, []byte("<before>"), waitPatience)

			end(tc.cause)
			for _, state := range writers { // a's alone
				select {
				case <-state.displaced:
				case <-time.After(waitPatience):
					t.Fatal("the client is not cut off")
				}
			}
			_ = a.Write(t.Context(), websocket.MessageBinary, []byte("secret\n")) // fails once the socket is gone
			writeBinary(t, b, []byte("later\n"))
			if got := readUntil(t, b, []byte("<later>"), waitPatience); bytes.Contains(got, []byte("secret")) {
				t.Errorf("the program got a line typed after the end: %q", got)
			}
			ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
			defer cancel()
			for {
				_, msg, err := a.Read(ctx)
				if err != nil {
					if got := websocket.CloseStatus(err); (got == statusAccessEnded) != tc.told {
						t.Errorf("closed with %d (%v), want 4401: %v", got, err, tc.told)
					}
					return
				}
				if bytes.Contains(msg, []byte("later")) {
					t.Errorf("the client is shown what happened after the end: %q", msg)
				}
			}
		})
	}
}

// TestAccessEnded_dropsWaitingInput pins that what a signed-out person had typed ahead,
// into a program that was busy, never reaches it.
func TestAccessEnded_dropsWaitingInput(t *testing.T) {
	h, url, end := accessHandler(t, []string{"/bin/sh", "-c", "stty raw -echo; printf ready; exec sleep 600"}, nil)
	a := dialWS(t, url)
	resumeAs(t, a, "a", 0)
	readUntil(t, a, []byte("ready"), waitPatience)
	const frame = 32 << 10
	for range 16 {
		writeBinary(t, a, bytes.Repeat([]byte("x"), frame))
	}
	sendControl(t, a, map[string]any{"type": "ping"})
	awaitPong(t, a)
	if got := h.registry.input.len(); got < 8*frame {
		t.Fatalf("%d bytes wait, the fixture wants a busy program", got)
	}
	end(errSignedOut)
	for deadline := time.Now().Add(waitPatience); h.registry.input.len() > frame; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d bytes still wait for the program", h.registry.input.len())
		}
	}
}

// TestSend_nothingToAFencedClient pins that no frame begins for a client that is cut off,
// whichever part of the engine writes it.
func TestSend_nothingToAFencedClient(t *testing.T) {
	sws, cws, cleanup := wsPair(t)
	defer cleanup()
	r := newClientRegistry(nil)
	state := r.Add(sws)
	r.ResolveSession(state, "a")
	frames := framePump(t, cws)
	send(t.Context(), sws, state, encodePongMsg())
	if got := awaitFrame(frames, typeIs(wireMsgPong), waitPatience); got == nil {
		t.Fatal("no frame before the end")
	}
	r.Fence(state)
	r.Fence(state) // again, as a resume elsewhere may have come first
	send(t.Context(), sws, state, encodePongMsg())
	if got := nextFrame(frames, 200*time.Millisecond); got != nil {
		t.Errorf("a frame after the end: %q", got)
	}
}

// TestReadOnly_changesNothing pins that a connection which may only read has no way to
// touch the session, in either framing, and gets what others type.
func TestReadOnly_changesNothing(t *testing.T) {
	first := true
	h, url, _ := accessHandler(t, []string{"/bin/sh", "-c", "stty -echo; printf ready; while read -r line; do printf '<%s>' \"$line\"; done"},
		func(ctx context.Context) context.Context {
			if first {
				first = false
				return ctx
			}
			return WithReadOnly(ctx)
		})
	typist := dialWS(t, url)
	resumeAs(t, typist, "typist", 0)
	readUntil(t, typist, []byte("ready"), waitPatience)

	reader := dialWS(t, url)
	frames := framePump(t, reader)
	sendControl(t, reader, map[string]any{"type": "resize", "cols": 33, "rows": 11})
	sendControl(t, reader, map[string]any{"type": "resume", "sessionId": "reader", "haveThrough": -1, "protocolVersion": WireProtocolVersion})
	ack := awaitFrame(frames, typeIs(wireMsgResumeAck), waitPatience)
	if len(ack) < 35 || ack[34]&resumeAckFlagReadOnly == 0 {
		t.Fatalf("resumeAck %v does not say read only", ack)
	}
	writeBinary(t, reader, []byte("one\n"))
	text := func(v any) {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		sendText(t, reader, body)
	}
	text(map[string]any{"type": "upgrade"})
	writeBinary(t, reader, []byte("two\n"))
	text(map[string]any{"type": "ephemeralInput", "data": "three\n"})
	text(map[string]any{"type": "focus", "focused": true})
	text(map[string]any{"type": "resize", "cols": 44, "rows": 12})
	text(map[string]any{"type": "ping"})
	if got := awaitFrame(frames, typeIs(wireMsgPong), waitPatience); got == nil {
		t.Fatal("no pong: the reader was cut off")
	}

	writeBinary(t, typist, []byte("typed\n"))
	seen := awaitFrame(frames, containsBytes([]byte("<typed>")), waitPatience)
	if seen == nil {
		t.Fatal("the reader does not see what others type")
	}
	for _, s := range []string{"one", "two", "three"} {
		if bytes.Contains(seen, []byte(s)) {
			t.Errorf("the reader's %q reached the program: %q", s, seen)
		}
	}
	if cols, rows, _ := h.registry.OwnerSize(); cols != 80 || rows != 24 {
		t.Errorf("the terminal's size = %dx%d, want the typist's 80x24", cols, rows)
	}
	if h.registry.AnyClientFocused() {
		t.Error("the reader's focus counts")
	}
}

// TestWithUse_saysWhatHappened pins each fact of a report alone, with a report for a
// connection that is only open too.
func TestWithUse_saysWhatHappened(t *testing.T) {
	prev := useInterval
	useInterval = 20 * time.Millisecond
	t.Cleanup(func() { useInterval = prev })
	reports := make(chan Use, 4096)
	_, url, _ := accessHandler(t, []string{"/bin/sh", "-c", "stty -echo; printf ready; while read -r line; do printf \"$line\"; done"}, nil,
		WithUse(func(r *http.Request, use Use) {
			if r.URL.Path != "/ws" {
				t.Errorf("report for %q, want the request that opened the connection", r.URL.Path)
			}
			reports <- use
		}))
	ws := dialWS(t, url)
	resumeAs(t, ws, "a", 0)
	readUntil(t, ws, []byte("ready"), waitPatience)
	go func() { // keep the socket's frames flowing
		for {
			if _, _, err := ws.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	await := func(want Use) {
		t.Helper()
		deadline := time.After(waitPatience)
		for {
			select {
			case got := <-reports:
				if got == want {
					return
				}
			case <-deadline:
				t.Fatalf("no report %+v", want)
			}
		}
	}
	await(Use{})
	writeBinary(t, ws, []byte("x\n"))
	await(Use{Typed: true})
	await(Use{})
	sendControl(t, ws, map[string]any{"type": "visible", "visible": true})
	await(Use{Visible: true})
	sendControl(t, ws, map[string]any{"type": "visible", "visible": false})
	await(Use{})
	writeBinary(t, ws, []byte(`\033]9;4;3\007`+"\n"))
	await(Use{Working: true})
	writeBinary(t, ws, []byte(`\033]9;4;0\007`+"\n"))
	await(Use{})
}
