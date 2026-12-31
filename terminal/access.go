package terminal

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// statusAccessEnded closes a connection whose sign-in is over (WithAccessEnded). The
// program runs on, and the client stays away until its page connects it again.
const statusAccessEnded websocket.StatusCode = 4401

// accessEndedReason is that close's reason: never the cause's own text.
const accessEndedReason = "access ended"

// WithAccessEnded names the cause that means "this sign-in is over". A connection lives
// as long as the context of the request that opened it: when that context ends, for any
// cause, the engine takes no more input from the client and sends it no more frames. If
// ended reports true for the context's cause (context.Cause), the client gets the close
// code 4401 and knows to ask for a sign-in; otherwise it sees a lost connection. A
// middleware that holds the request open for a sign-in, such as one that cancels the
// request's context when the session is revoked, needs nothing else.
func WithAccessEnded(ended func(cause error) bool) Option {
	return func(c *handlerConfig) {
		if ended != nil {
			c.accessEnded = ended
		}
	}
}

type readOnlyKey struct{}

// WithReadOnly marks the context of a request whose connection may read the terminal and
// not type into it. Such a client gets every frame; its input, mouse reports, focus and
// size are dropped, and its resumeAck says so. Set it in the middleware that decides who
// may do what, before the terminal's handler runs.
func WithReadOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyKey{}, true)
}

func isReadOnly(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyKey{}).(bool)
	return v
}

// Use is what happened on one connection since the last report (WithUse). All false is a
// connection that is only open.
type Use struct {
	Typed   bool // the server took input from it
	Visible bool // its page was in front, by the page's own word
	Working bool // the program reports, at this moment, that it works
}

// useInterval is a variable so that a test can shorten it.
var useInterval = time.Minute

// WithUse calls report once a minute for each open connection, with the request that
// opened it, so that an app can count what it calls use against the person's sign-in.
// Typing or a page that comes to the front after a minute without either is told at once.
// Calls for one connection never overlap; keep report short.
func WithUse(report func(r *http.Request, use Use)) Option {
	return func(c *handlerConfig) {
		if report != nil {
			c.use = report
		}
	}
}

// reportUse is one connection's WithUse loop. Use after a minute without any is told at
// once, so that a sign-in about to end for want of it goes on.
func (h *Handler) reportUse(ctx context.Context, r *http.Request, state *clientState) {
	t := time.NewTicker(useInterval)
	defer t.Stop()
	quiet := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-state.used:
			if !quiet {
				continue // the tick tells it
			}
			t.Reset(useInterval)
		case <-t.C:
		}
		visible := state.visible.Load()
		use := Use{
			Typed:   state.typed.Swap(false),
			Visible: state.wasVisible.Swap(visible) || visible,
			Working: h.working(),
		}
		quiet = !use.Typed && !use.Visible
		h.callback("use", func() { h.cfg.use(r, use) })
	}
}

func (h *Handler) callback(name string, fn func()) {
	callback(name, fn, func(attrs ...any) { h.cfg.logger.Error(callbackPanicked, attrs...) })
}

const callbackPanicked = "terminal.callback.panicked"

// callback runs an app's function on a goroutine of the engine's, where a panic would
// end the whole server, and hands report the attributes of one, never its value.
func callback(name string, fn func(), report func(attrs ...any)) {
	defer func() {
		if p := recover(); p != nil {
			report("callback", name, "panic_type", fmt.Sprintf("%T", p))
		}
	}()
	fn()
}

// noteUse wakes reportUse.
func (s *clientState) noteUse() {
	select {
	case s.used <- struct{}{}:
	default:
	}
}

// working reports whether the program says that it works: by OSC 7501 once it speaks
// that, else by OSC 9;4 progress.
func (h *Handler) working() bool {
	if h.Exited() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.screen.ProgramReported() {
		return h.screen.ProgramStatus().State == vt.ProgramStateWorking
	}
	status, _ := progressStatus(h.screen.Progress)
	return status == StatusWorking
}

// visibleControl records whether the client's page is in front.
func (*Handler) visibleControl(state *clientState, visible bool) {
	state.visible.Store(visible)
	if visible {
		state.wasVisible.Store(true)
		state.noteUse()
	}
}

// over reports whether nothing may pass between the client and the session any more:
// another socket has its ledger, or the context of its request has ended. The context is
// asked here and not only watched, so nothing slips in before the watcher runs.
func (s *clientState) over() bool { return s.fenced.Load() || s.accessEnded() }

func (s *clientState) accessEnded() bool {
	select {
	case <-s.access:
		return true
	default:
		return false
	}
}

// cutOff ends a client's part in the session: its input, its focus and its say in the
// size. Again is harmless.
func (h *Handler) cutOff(state *clientState) {
	h.registry.Fence(state)
	h.focusControl(state, false)
	h.resizeToOwner("size owner cut off")
}

// endAccess cuts a client off whose request's context has ended.
func (h *Handler) endAccess(access context.Context, ws *websocket.Conn, state *clientState) {
	h.cutOff(state)
	if code, reason := h.closeFor(access); code == statusAccessEnded {
		h.cfg.logger.Info("terminal.access.ended", "detail", "The sign-in behind a connection has ended, so the connection is closed.")
		ws.Close(code, reason) // #nosec G104 -- best-effort
	}
}

// closeFor returns the code and reason a client's socket is closed with, whoever closes
// it: its access ended, or what exitAwareClose says.
func (h *Handler) closeFor(access context.Context) (code websocket.StatusCode, reason string) {
	if access.Err() != nil {
		ended := false
		h.callback("access ended", func() { ended = h.cfg.accessEnded(context.Cause(access)) })
		if ended {
			return statusAccessEnded, accessEndedReason
		}
	}
	return h.exitAwareClose()
}

// send writes one frame to a client, best effort, and nothing once it is over. A nil
// state (writeClientPayloads) is written ungated.
func send(ctx context.Context, ws *websocket.Conn, state *clientState, frame []byte) {
	if state != nil && state.over() {
		return
	}
	ws.Write(ctx, websocket.MessageBinary, frame) //nolint:errcheck // best-effort
}
