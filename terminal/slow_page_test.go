package terminal

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// pipeListener serves connections that hold nothing back: a write waits until the
// other side reads, as on a line whose buffers are full.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error { return nil }

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe"} }

// slowProbe is a handler without a process and its running scheduler, for pages on lines
// without a buffer.
type slowProbe struct {
	h *Handler
	l *pipeListener
	// accepted hands over each server side.
	accepted chan *websocket.Conn
}

func newSlowProbe(t *testing.T, opts ...Option) *slowProbe {
	t.Helper()
	h := NewHandler([]string{"true"}, append([]Option{WithLogger(nil)}, opts...)...)
	h.started.Store(true)
	h.sizeEstablished = true
	h.screen.Resize(4, 20)
	p := &slowProbe{
		h: h, accepted: make(chan *websocket.Conn),
		l: &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		p.accepted <- ws
		<-p.l.done
		_ = ws.CloseNow()
	})}
	go func() { _ = srv.Serve(p.l) }()
	ctx, cancel := context.WithCancel(context.Background())
	go h.flushLoop(ctx)
	t.Cleanup(func() {
		cancel()
		close(p.l.done)
		_ = srv.Close()
	})
	return p
}

// attach opens a page that reads nothing until its frames are pumped.
func (p *slowProbe) attach(t *testing.T, declared bool) *slowPageModel {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			near, far := net.Pipe()
			p.l.conns <- far
			return near, nil
		},
	}}
	dialed := make(chan *websocket.Conn, 1)
	go func() {
		//nolint:bodyclose // library contract: Body is nil on success
		c, _, err := websocket.Dial(context.Background(), "ws://term.example/", &websocket.DialOptions{HTTPClient: client})
		if err != nil {
			t.Errorf("Dial: %v", err)
		}
		dialed <- c
	}()
	sws := <-p.accepted
	m := &slowPageModel{ws: <-dialed, lines: map[uint64]string{}, declared: declared}
	if m.ws == nil {
		t.FailNow()
	}
	m.ws.SetReadLimit(-1)
	t.Cleanup(func() { _ = m.ws.CloseNow() })
	m.state = newClientState(sws)
	m.state.supersedeFrames.Store(declared)
	p.h.registry.Add(m.state)
	return m
}

// slowPageModel is what a page holds after the frames it has read.
type slowPageModel struct {
	ws        *websocket.Conn
	state     *clientState
	frames    <-chan []byte
	lines     map[uint64]string
	window    []string
	clipboard []string
	titles    []string
	base      uint64
	bells     int
	declared  bool
	alt       bool
}

func (m *slowPageModel) read(t *testing.T) { m.frames = framePump(t, m.ws) }

// The flags of a screen frame these tests read (docs/wire-protocol.md, "Screen frame").
const (
	screenFlagBell = 2
	screenFlagAlt  = 8
)

// apply takes one frame as docs/wire-protocol.md tells a page to.
func (m *slowPageModel) apply(t *testing.T, msg []byte) {
	t.Helper()
	switch msg[0] {
	case wireMsgClipboard:
		m.clipboard = append(m.clipboard, string(msg[11:])) // after the length
		return
	case wireMsgTitle:
		m.titles = append(m.titles, string(msg[11:]))
		return
	}
	f := decodeWire(t, msg)
	switch f.kind {
	case wireMsgScreen:
		if f.ed3 {
			m.dropBelow(f.index)
		}
		m.base, m.alt = f.index, msg[26]&screenFlagAlt != 0
		if len(m.window) != f.height {
			m.window = make([]string, f.height)
		}
		for y, text := range f.rows {
			m.window[y] = text
		}
		if msg[26]&screenFlagBell != 0 {
			m.bells++
		}
	case wireMsgScroll:
		for i, text := range f.rows {
			// While the alternate screen is up, only lines below the last base count.
			if at := f.index + uint64(i); !m.alt || at < m.base {
				m.lines[at] = text
			}
		}
	case wireMsgSupersede:
		m.dropBelow(f.index)
	}
}

func (m *slowPageModel) dropBelow(index uint64) {
	maps.DeleteFunc(m.lines, func(i uint64, _ string) bool { return i < index })
}

// settle applies every frame until none comes for a second.
func (m *slowPageModel) settle(t *testing.T) {
	t.Helper()
	for {
		select {
		case msg, ok := <-m.frames:
			if !ok {
				return
			}
			m.apply(t, msg)
		case <-time.After(time.Second):
			return
		}
	}
}

func (p *slowProbe) print(from, to int) {
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "line %d\r\n", i)
	}
	p.h.handlePTYData([]byte(b.String()))
}

// narrow changes the width as a resize does.
func (p *slowProbe) narrow(cols int) {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	p.h.resizeScreenLocked(4, cols)
	p.h.builder.RepaintWindow()
}

// endWrite ends the write a test pretended was under way to m's socket.
func (p *slowProbe) endWrite(m *slowPageModel) {
	for missed, again := m.state.turn.giveBack(); again; missed, again = m.state.turn.giveBack() {
		p.h.makeUp(m.state.ws, m.state, &missed)
	}
}

// checkSameAs fails unless m holds what the other page does.
func (m *slowPageModel) checkSameAs(t *testing.T, other *slowPageModel) {
	t.Helper()
	if !maps.Equal(m.lines, other.lines) || m.base != other.base {
		t.Errorf("slow page holds %d lines before screen %d, the other %d before %d", len(m.lines), m.base, len(other.lines), other.base)
	}
	if !slices.Equal(m.window, other.window) {
		t.Errorf("screen of the slow page = %q, of the other %q", m.window, other.window)
	}
}

// checkLines fails unless m holds line i at index i for every line below n, and the
// screen after them.
func (m *slowPageModel) checkLines(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		want := fmt.Sprintf("line %d", i)
		if got := strings.TrimRight(m.lines[uint64(i)], " "); got != want {
			t.Fatalf("history line %d = %q, want %q (%d held)", i, got, want, len(m.lines))
		}
	}
	if m.base != uint64(n) {
		t.Errorf("screen base = %d, want %d, right after the history", m.base, n)
	}
}

// One page that stops reading, such as a phone that lost its network, keeps no frame from
// the other pages of the same terminal.
func TestSlowPageHoldsUpNoOtherPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		stuck, fast := p.attach(t, true), p.attach(t, true)
		fast.read(t)
		p.print(0, 1)
		began := time.Now()
		for i := 1; i <= 10; i++ {
			p.print(i, i+1)
			want := fmt.Sprintf("line %d", i)
			if awaitFrame(fast.frames, func(msg []byte) bool { return bytes.Contains(msg, []byte(want)) }, 20*time.Second) == nil {
				t.Fatalf("%q never reached the page that reads", want)
			}
		}
		if took := time.Since(began); took > time.Second {
			t.Errorf("ten lines took %v while another page did not read, want under a second", took)
		}
		stuck.read(t)
		stuck.settle(t)
	})
}

// What a page missed while it was slow reaches it once it reads again: every line in its
// place, the screen, the newest copy, a bell and the title.
func TestSlowPageCatchesUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lines    int // in 20 passes while the page does not read
		declared bool
	}{
		{"a few lines", 60, true},
		{"more lines than go with one screen", 5 * catchUpLines, true},
		{"more lines than a resume brings", 2*maxReplayLines + 500, true},
		{"a page that decodes no supersede frame", 60, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newSlowProbe(t)
				slow, fast := p.attach(t, tc.declared), p.attach(t, true)
				fast.read(t)
				p.print(0, 3)
				step := tc.lines / 20
				for i := range 20 {
					p.print(3+i*step, 3+(i+1)*step)
					time.Sleep(20 * time.Millisecond)
				}
				copied := base64.StdEncoding.EncodeToString([]byte("copied"))
				p.h.handlePTYData([]byte("\x1b]52;c;" + copied + "\x07\x07\x1b]2;the title\x07$ "))
				time.Sleep(20 * time.Millisecond)

				slow.read(t)
				slow.settle(t)
				fast.settle(t)

				n := 3 + 20*step - 3 // the screen holds the last three lines and the prompt
				slow.checkLines(t, n)
				fast.checkLines(t, n)
				if !slices.Equal(slow.window, fast.window) || !strings.HasPrefix(slow.window[3], "$") {
					t.Errorf("screen of the slow page = %q, of the other %q", slow.window, fast.window)
				}
				if !slices.Equal(slow.clipboard, []string{"copied"}) {
					t.Errorf("copies on the slow page = %q, want the one", slow.clipboard)
				}
				if slow.bells != 1 || !slices.Contains(slow.titles, "the title") {
					t.Errorf("slow page heard %d bells and the titles %q, want one bell and the title", slow.bells, slow.titles)
				}
			})
		})
	}
}

// A width change numbers the history anew. A page that missed it drops what it holds and
// gets the lines under their new numbers.
func TestSlowPageCatchesUpAcrossAWidthChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow, fast := p.attach(t, true), p.attach(t, true)
		fast.read(t)
		p.print(0, 30)
		time.Sleep(20 * time.Millisecond)
		p.narrow(8)
		p.h.handlePTYData([]byte("\r\nmore\r\nlines\r\n"))
		time.Sleep(20 * time.Millisecond)

		slow.read(t)
		slow.settle(t)
		fast.settle(t)
		slow.checkSameAs(t, fast)
	})
}

// A program that leaves its full screen and goes on writing: the page that missed both
// leaves the full screen first, so it takes every line that follows.
func TestSlowPageCatchesUpAfterAFullScreenProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow, fast := p.attach(t, true), p.attach(t, true)
		slow.read(t)
		fast.read(t)
		p.print(0, 30)
		p.h.handlePTYData([]byte("\x1b[?1049h\x1b[Hfull screen"))
		slow.settle(t)
		slow.state.turn.take(missed{}) // as if a write to it were under way
		p.h.handlePTYData([]byte("\x1b[?1049l"))
		p.print(30, 30+3*catchUpLines)
		time.Sleep(2 * flushInterval)
		p.endWrite(slow)
		slow.settle(t)
		fast.settle(t)
		slow.checkSameAs(t, fast)
		slow.checkLines(t, 27+3*catchUpLines)
	})
}

// In a full-screen program a page keeps only lines below the base it knows, so the screen,
// which brings the new base, goes ahead of lines that a width change numbered anew.
func TestSlowPageCatchesUpInAFullScreenProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow, fast := p.attach(t, true), p.attach(t, true)
		slow.read(t)
		fast.read(t)
		p.print(0, 30)
		p.h.handlePTYData([]byte("\x1b[?1049h\x1b[Hfull screen"))
		slow.settle(t)
		slow.state.turn.take(missed{}) // as if a write to it were under way
		p.narrow(6)
		p.h.markDirty()
		time.Sleep(2 * flushInterval)
		p.endWrite(slow)
		slow.settle(t)
		fast.settle(t)

		if len(slow.lines) == 0 || !maps.Equal(slow.lines, fast.lines) {
			t.Errorf("slow page holds %v,\nthe other %v", slow.lines, fast.lines)
		}
	})
}

// A page so far behind that the history has dropped lines it never got is closed with a
// code after which it reconnects, instead of a hole nobody tells it of.
func TestSlowPageTooFarBehindReconnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t, WithScrollbackCapacity(50))
		slow := p.attach(t, true)
		p.print(0, 10)
		for i := range 10 {
			time.Sleep(2 * slowPage) // the pass goes on without the page
			p.print(10+i*30, 10+(i+1)*30)
		}
		time.Sleep(2 * slowPage)
		for {
			if _, _, err := slow.ws.Read(t.Context()); err != nil {
				if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
					t.Errorf("socket ended with %v (%v), want %v", got, err, websocket.StatusTryAgainLater)
				}
				return
			}
		}
	})
}

// An erase takes the lines before it from a page that missed it, and every line after it
// arrives, however many there are: rows of the old screen hide none of them.
func TestSlowPageCatchesUpAcrossAnErase(t *testing.T) {
	for name, declared := range map[string]bool{"told by a supersede frame": true, "told by the screen": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newSlowProbe(t)
				slow := p.attach(t, declared)
				p.print(0, 10)
				time.Sleep(2 * slowPage)
				p.h.handlePTYData([]byte("\x1b[3J"))
				p.print(10, 10+maxReplayLines+500)
				time.Sleep(2 * slowPage)
				slow.read(t)
				slow.settle(t)

				const first, end = 7, 7 + maxReplayLines + 500 // three lines were on the screen
				for i := range uint64(end) {
					want := ""
					if i >= first {
						want = fmt.Sprintf("line %d", i)
					}
					if got := strings.TrimRight(slow.lines[i], " "); got != want {
						t.Fatalf("history line %d = %q, want %q", i, got, want)
					}
				}
			})
		})
	}
}

// Many lines at once over a slow line are no reason to end the connection: only a part
// that does not arrive is.
func TestSlowPageMayTakeLongForOneUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow := p.attach(t, true)
		p.print(0, 5*maxScrollLinesPerFrame)
		for deadline := time.Now().Add(time.Minute); len(slow.lines) < 5*maxScrollLinesPerFrame-3; {
			time.Sleep(4 * time.Second)
			_, msg, err := slow.ws.Read(t.Context())
			if err != nil {
				t.Fatalf("the connection ended with %d lines there: %v", len(slow.lines), err)
			}
			slow.apply(t, msg)
			if time.Now().After(deadline) {
				t.Fatalf("%d lines after a minute, want them all", len(slow.lines))
			}
		}
	})
}

// A page behind gets no half-drawn screen: what it lacks waits for the end of a redraw.
func TestSlowPageIsShownNoHalfDrawnScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow := p.attach(t, true)
		slow.read(t)
		p.print(0, 1)
		slow.settle(t)
		slow.state.turn.take(missed{}) // as if a write to it were under way
		p.print(1, 2)
		time.Sleep(2 * flushInterval)
		p.h.handlePTYData([]byte("\x1b[?2026h\x1b[H\x1b[J"))
		go p.endWrite(slow)
		time.Sleep(50 * time.Millisecond)
		p.h.handlePTYData([]byte("drawn again\x1b[?2026l"))
		slow.apply(t, <-slow.frames)
		if got := slow.window[0]; !strings.HasPrefix(got, "drawn again") {
			t.Errorf("the page behind is shown %q first, want the finished screen", got)
		}
	})
}

// A socket picked for an ack that resumes on another ledger before the write is told
// nothing of the old one: a count too high makes the page forget input nobody has.
func TestAckAfterAResumeIsTheNewLedgers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		page := p.attach(t, true)
		page.read(t)
		p.h.registry.ResolveSession(page.state, "one")
		applyN(t, p.h.registry, page.state, 40)
		picked := p.h.registry.AckSweepTargets()
		if len(picked) != 1 {
			t.Fatalf("the sweep picks %d sockets, want the one", len(picked))
		}
		p.h.registry.ResolveSession(page.state, "two")
		go sendAck(picked[0].ws, picked[0])
		select {
		case msg := <-page.frames:
			t.Errorf("the page got %v, want no ack: the new ledger has received nothing", msg)
		case <-time.After(time.Second):
		}
	})
}

// A bell in a frame that a catch-up overtook is heard all the same.
func TestBellOfAnOvertakenFrameIsHeard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		page := p.attach(t, true)
		page.read(t)
		p.print(0, 1)
		page.settle(t)
		p.h.mu.Lock()
		p.h.screen.Write([]byte("\x07")) //nolint:errcheck // screen.Write always returns nil
		p.h.mu.Unlock()
		frame, _ := p.h.buildFrame()
		page.state.batchGen.Add(1) // as a batch taken since does
		p.h.dispatchFrame(frame)
		page.settle(t)
		if page.bells != 1 {
			t.Errorf("the page heard %d bells, want the one", page.bells)
		}
	})
}

// The last output of a program reaches a page that is behind before the exit is told.
func TestLastOutputWaitsForAPageThatIsBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSlowProbe(t)
		slow := p.attach(t, true)
		p.print(0, 10)
		time.Sleep(20 * time.Millisecond)
		p.print(10, 20)
		flushed := make(chan struct{})
		began := time.Now()
		go func() {
			p.h.flushFinalOutput(t.Context())
			close(flushed)
		}()
		time.Sleep(300 * time.Millisecond)
		slow.read(t)
		<-flushed
		if took := time.Since(began); took < 300*time.Millisecond || took >= exitDrainBound {
			t.Errorf("the last output waited %v, want until the page read it at 300ms", took)
		}
		slow.settle(t)
		slow.checkLines(t, 17)
	})
}
