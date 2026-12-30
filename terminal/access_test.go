package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
			_, url, end := accessHandler(t, []string{"/bin/sh", "-c", "stty -echo; printf ready; while read -r line; do printf '<%s>' \"$line\"; done"}, nil, tc.opts...)
			a := dialWS(t, url)
			resumeAs(t, a, "a", 0)
			readUntil(t, a, []byte("ready"), waitPatience)
			b := dialWS(t, url)
			resumeAs(t, b, "b", 0)
			awaitResumeAck(t, b)
			writeBinary(t, a, []byte("before\n"))
			readUntil(t, a, []byte("<before>"), waitPatience)

			end(tc.cause)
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
	state := r.Add(newClientState(sws))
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
	// Under the typist's own key: a reader takes nobody's place.
	sendControl(t, reader, map[string]any{"type": "resume", "sessionId": "typist", "haveThrough": -1, "protocolVersion": WireProtocolVersion})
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

	text(map[string]any{"type": "history", "fromAbs": 0, "maxLines": 10})
	if awaitFrame(frames, typeIs(wireMsgScroll), waitPatience) == nil {
		t.Error("the reader gets no page of history")
	}

	writeBinary(t, typist, []byte("typed\n"))
	if awaitFrame(frames, containsBytes([]byte("<typed>")), waitPatience) == nil {
		t.Fatal("the reader does not see what others type")
	}
	output := readUntil(t, typist, []byte("<typed>"), waitPatience)
	for _, s := range []string{"one", "two", "three"} {
		if bytes.Contains(output, []byte(s)) {
			t.Errorf("the reader's %q reached the program: %q", s, output)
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

// TestWithUse_tellsFirstUseAtOnce pins that use after a minute without any does not wait
// for the next minute: the sign-in may end before it.
func TestWithUse_tellsFirstUseAtOnce(t *testing.T) {
	prev := useInterval
	useInterval = time.Hour
	t.Cleanup(func() { useInterval = prev })
	reports := make(chan Use, 16)
	_, url, _ := accessHandler(t, []string{"/bin/cat"}, nil, WithUse(func(_ *http.Request, use Use) {
		reports <- use
		panic("an app's fault") // must not end the server, nor the reports
	}))
	ws := dialWS(t, url)
	resumeAs(t, ws, "a", 0)
	sendControl(t, ws, map[string]any{"type": "visible", "visible": true})
	select {
	case use := <-reports:
		if use != (Use{Visible: true}) {
			t.Fatalf("report = %+v, want the page in front", use)
		}
	case <-time.After(waitPatience):
		t.Fatal("the first use waits for the interval")
	}
	writeBinary(t, ws, []byte("x"))
	select {
	case use := <-reports:
		t.Errorf("a second report within the interval: %+v", use)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestAccessEnded_handsOn pins that what a cut-off client held is another's at once: its
// size, though the session waits a moment for a sender that only lost its connection, and
// its ledger, for the same page signed in again.
func TestAccessEnded_handsOn(t *testing.T) {
	h, url, end := accessHandler(t, []string{"/bin/cat"}, nil)
	a := attachSized(t, h, url, "a", 100, 40)
	typeInto(t, h, a)
	attachSized(t, h, url, "b", 70, 20)
	wantScreen(t, h, 100, 40)
	end(errSignedOut)
	for deadline := time.Now().Add(waitPatience); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cols, rows := screenSize(h); cols == 70 && rows == 20 {
			break
		}
	}
	wantScreen(t, h, 70, 20)

	again := dialWS(t, url)
	sendControl(t, again, map[string]any{"type": "resume", "sessionId": "a", "haveThrough": -1, "sentBytes": 0})
	awaitResumeAck(t, again)
	writeBinary(t, again, []byte("back"))
	readUntil(t, again, []byte("back"), waitPatience)
}

// TestAccessEnded_statusStream pins that the list of sessions, its first full sync
// included, goes to nobody whose sign-in is over.
func TestAccessEnded_statusStream(t *testing.T) {
	m := NewSessionManager(catFactory, WithManagerLogger(nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.Create(); err != nil {
		t.Fatal(err)
	}
	over, cancel := context.WithCancelCause(t.Context())
	cancel(errSignedOut)
	rec := httptest.NewRecorder()
	m.EventsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, SessionEventsPath, nil).WithContext(over))
	if got := rec.Body.String(); strings.Contains(got, "data:") {
		t.Errorf("the stream says %q after the end", got)
	}
}

// TestAccessEnded_beforeAnything pins a sign-in that is over before the connection has
// said its first word: its input goes nowhere and it gets no frame.
func TestAccessEnded_beforeAnything(t *testing.T) {
	h, url, _ := accessHandler(t, []string{"/bin/cat"}, func(ctx context.Context) context.Context {
		over, cancel := context.WithCancelCause(ctx)
		cancel(errSignedOut)
		return over
	}, WithAccessEnded(func(cause error) bool { return errors.Is(cause, errSignedOut) }))
	ws := dialWS(t, url)
	_ = ws.Write(t.Context(), websocket.MessageBinary, []byte("secret\n"))
	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	_, msg, err := ws.Read(ctx)
	if got := websocket.CloseStatus(err); got != statusAccessEnded {
		t.Errorf("first word of the server = %q, %v (code %d), want the close 4401", msg, err, got)
	}
	if got := h.registry.input.len(); got != 0 {
		t.Errorf("%d bytes wait for the program", got)
	}
}

// TestFence_dropsWhatCameOverTheSocket pins that input is dropped by the socket it came
// over, before a resume too, and that a ledger counts it, so that a page which signs in
// again under the same key does not send it once more.
func TestFence_dropsWhatCameOverTheSocket(t *testing.T) {
	r := newClientRegistry(nil)
	early, a, other := newClientState(nil), newClientState(nil), newClientState(nil)
	r.ResolveSession(a, "a")
	r.ResolveSession(other, "b")
	for _, in := range []struct {
		from *clientState
		data string
	}{{early, "early"}, {a, "typed"}, {other, "kept"}} {
		if applied, err := r.ApplyInput(in.from, []byte(in.data)); !applied || err != nil {
			t.Fatalf("ApplyInput(%q) = (%v, %v)", in.data, applied, err)
		}
	}
	r.Fence(early)
	r.Fence(a)
	for _, state := range []*clientState{early, a} {
		if applied, _ := r.ApplyInput(state, []byte("late")); applied {
			t.Error("input after the end was taken")
		}
		if applied, _ := r.ApplyUncounted(state, []byte("late")); applied {
			t.Error("a mouse report after the end was taken")
		}
	}
	again := newClientState(nil)
	again.claimed = uint64(len("typed"))
	if ack, _, _ := r.ResolveSession(again, "a"); ack != uint64(len("typed")) {
		t.Errorf("a resume acknowledges %d bytes, want all, so that none comes again", ack)
	}
	if got := drainQueue(r.input); got != "kept" {
		t.Errorf("the program gets %q, want the other client's input alone", got)
	}
}

// TestAccessEnded_nothingWaitingIsWritten pins the moment before the clean-up: the
// context has ended, nobody has fenced the client yet, and the writer comes for the next
// frame. A client whose ledger another socket took keeps its frames: they were counted.
func TestAccessEnded_nothingWaitingIsWritten(t *testing.T) {
	r := newClientRegistry(nil)
	access := make(chan struct{})
	gone, moved, other := newClientState(nil), newClientState(nil), newClientState(nil)
	gone.access = access
	r.ResolveSession(gone, "a")
	r.ResolveSession(moved, "b")
	for _, in := range []struct {
		from *clientState
		data string
	}{{gone, "secret"}, {moved, "kept"}} {
		if applied, err := r.ApplyInput(in.from, []byte(in.data)); !applied || err != nil {
			t.Fatalf("ApplyInput(%q) = (%v, %v)", in.data, applied, err)
		}
	}
	if _, _, displaced := r.ResolveSession(other, "b"); displaced != moved {
		t.Fatal("the fixture wants the ledger taken over")
	}
	close(access)
	if applied, _ := r.ApplyInput(gone, []byte("late")); applied {
		t.Error("input after the end was taken")
	}
	r.input.release(gone) // its connection goes too late to save anything
	if got := drainQueue(r.input); got != "kept" {
		t.Errorf("the program gets %q, want what the moved client typed", got)
	}
	if got := r.input.len(); got != len("kept") { // taken, and not yet reported as written
		t.Errorf("%d bytes count as waiting, want the kept ones", got)
	}
}

// TestFence_wakesWhoWaitsForRoom pins that a dropped queue makes room for the others.
func TestFence_wakesWhoWaitsForRoom(t *testing.T) {
	r := newClientRegistry(nil)
	full := newClientState(nil)
	if applied, _ := r.ApplyInput(full, make([]byte, maxQueuedInput)); !applied {
		t.Fatal("the fixture wants a full queue")
	}
	woken := make(chan bool, 1)
	go func() { woken <- r.input.awaitRoom(t.Context(), nil, nil) }()
	select {
	case <-woken:
		t.Fatal("there is no room yet")
	case <-time.After(50 * time.Millisecond):
	}
	r.Fence(full)
	select {
	case ok := <-woken:
		if !ok {
			t.Error("the waiting client is told that it is gone")
		}
	case <-time.After(waitPatience):
		t.Error("the other client waits on")
	}
}

// TestInput_outlivesItsConnection pins that a connection which closes is no sign-in that
// ends: what waited for a busy program reaches it, and the page that comes back is told so.
func TestInput_outlivesItsConnection(t *testing.T) {
	const frame, frames = 32 << 10, 16
	free := filepath.Join(t.TempDir(), "free")
	h, url, _ := accessHandler(t, []string{"/bin/sh", "-c", fmt.Sprintf(
		"stty raw -echo; printf ready; while [ ! -e '%s' ]; do sleep 0.05; done; printf 'got <%%s>' $(head -c %d | wc -c); exec cat", free, frame*frames,
	)}, nil)
	a := dialWS(t, url)
	resumeAs(t, a, "a", 0)
	readUntil(t, a, []byte("ready"), waitPatience)
	for range frames {
		writeBinary(t, a, bytes.Repeat([]byte("x"), frame))
	}
	sendControl(t, a, map[string]any{"type": "ping"})
	awaitPong(t, a)
	_ = a.CloseNow()
	if !awaitAttached(h, 0) {
		t.Fatal("the server keeps the closed connection")
	}
	if err := os.WriteFile(free, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b := dialWS(t, url)
	resumeAs(t, b, "b", 0)
	readUntil(t, b, fmt.Appendf(nil, "got <%d>", frame*frames), waitPatience)

	again := dialWS(t, url)
	resumeAs(t, again, "a", frame*frames)
	if ack := awaitResumeAck(t, again); ack != frame*frames {
		t.Errorf("the resume acknowledges %d bytes, want %d", ack, frame*frames)
	}
}
