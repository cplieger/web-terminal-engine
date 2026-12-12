//go:build unix

package terminal

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// relayoutText is six logical lines written at width 20 on a 4-row screen:
// "a"x30 wraps into two rows, "b"x20 fills a row exactly and ends in a
// newline, so at any wider width it must stay apart from the line after it.
// At width 20 history holds a20, a10, b20, c5 (indices 0 to 3) and the screen
// d20, d5, e3, f4 (window base 4).
var relayoutText = strings.Repeat("a", 30) + "\r\n" + strings.Repeat("b", 20) + "\r\n" + "ccccc\r\n" +
	strings.Repeat("d", 25) + "\r\n" + "eee\r\n" + "ffff"

// relayoutLines are relayoutText's logical lines, which every width keeps.
var relayoutLines = []string{strings.Repeat("a", 30), strings.Repeat("b", 20), "ccccc", strings.Repeat("d", 25), "eee", "ffff"}

// wireFrame is the part of a decoded frame these tests read.
type wireFrame struct {
	rows        map[int]string // screen: changed row -> text; scroll: line offset -> text
	points      []supersedePoint
	index       uint64 // screen: base; scroll: first index; supersede: below
	kind        byte
	height      int
	curRow      int
	ed3         bool
	numChanged  int
	numPoints   int
	frameLength int
}

// decodeWire reads a screen, scroll or supersede frame per the layouts in
// docs/wire-protocol.md; any other type comes back with only kind set.
func decodeWire(t *testing.T, msg []byte) wireFrame {
	t.Helper()
	f := wireFrame{kind: msg[0], frameLength: len(msg), rows: map[int]string{}}
	switch f.kind {
	case wireMsgScreen:
		f.index = binary.LittleEndian.Uint64(msg[9:17])
		f.curRow = int(binary.LittleEndian.Uint16(msg[17:19]))
		f.height = int(binary.LittleEndian.Uint16(msg[21:23]))
		f.numChanged = int(binary.LittleEndian.Uint16(msg[23:25]))
		f.ed3 = msg[26]&16 != 0
		off := 27
		for range f.numChanged {
			y := int(binary.LittleEndian.Uint16(msg[off:]))
			var text string
			text, off = decodeRowText(msg, off+2)
			f.rows[y] = text
		}
	case wireMsgScroll:
		f.index = binary.LittleEndian.Uint64(msg[9:17])
		n := int(binary.LittleEndian.Uint16(msg[17:19]))
		off := 19
		for i := range n {
			var text string
			text, off = decodeRowText(msg, off)
			f.rows[i] = text
		}
	case wireMsgSupersede:
		f.index = binary.LittleEndian.Uint64(msg[9:17])
		f.numPoints = int(binary.LittleEndian.Uint16(msg[17:19]))
		for i := range f.numPoints {
			p := msg[19+16*i:]
			f.points = append(f.points, supersedePoint{binary.LittleEndian.Uint64(p), binary.LittleEndian.Uint64(p[8:])})
		}
	}
	return f
}

// decodeRowText reads one row's runs from off and returns their text, less
// the wide-character spacer, and the offset past the row.
func decodeRowText(msg []byte, off int) (string, int) {
	var b strings.Builder
	runs := int(binary.LittleEndian.Uint16(msg[off:]))
	off += 2
	for range runs {
		n := int(binary.LittleEndian.Uint16(msg[off:]))
		b.WriteString(strings.ReplaceAll(string(msg[off+2:off+2+n]), "\uFFFF", ""))
		off += 2 + n + 4 + 4 + 2 + 4
		u := int(binary.LittleEndian.Uint16(msg[off:]))
		off += 2 + u
	}
	return b.String(), off
}

// relayoutProbe is a handler with no process behind it and two attached
// sockets: one whose resume declared supersede frames and one that did not.
type relayoutProbe struct {
	h          *Handler
	declared   <-chan []byte
	undeclared <-chan []byte
	decl       *clientState
	undecl     *clientState
	declWS     *websocket.Conn
	undeclWS   *websocket.Conn
}

func newRelayoutProbe(t *testing.T, opts ...Option) *relayoutProbe {
	t.Helper()
	h := NewHandler([]string{"true"}, append([]Option{WithLogger(nil)}, opts...)...)
	h.started.Store(true)
	h.sizeEstablished = true
	h.screen.Resize(4, 20)
	p := &relayoutProbe{h: h}
	var cws *websocket.Conn
	var cleanup func()
	p.declWS, cws, cleanup = wsPair(t)
	t.Cleanup(cleanup)
	p.declared = framePump(t, cws)
	p.decl = h.registry.Add(p.declWS)
	p.decl.supersedeFrames.Store(true)
	p.undeclWS, cws, cleanup = wsPair(t)
	t.Cleanup(cleanup)
	p.undeclared = framePump(t, cws)
	p.undecl = h.registry.Add(p.undeclWS)
	return p
}

// resize changes the screen size the way resizeToOwner does, without a PTY.
func (p *relayoutProbe) resize(rows, cols int) {
	p.h.mu.Lock()
	p.h.resizeScreenLocked(rows, cols)
	p.h.builder.RepaintWindow()
	p.h.mu.Unlock()
}

// flush runs one flush pass and returns the frames each socket received.
func (p *relayoutProbe) flush(t *testing.T) (declared, undeclared []wireFrame) {
	t.Helper()
	frame, _ := p.h.buildFrame()
	if frame == nil {
		t.Fatal("buildFrame returned nil, want a frame")
	}
	p.h.dispatchFrame(frame)
	return drainWire(t, p.declared), drainWire(t, p.undeclared)
}

// drainWire decodes every frame that arrives before a 300 ms quiet gap.
func drainWire(t *testing.T, frames <-chan []byte) []wireFrame {
	t.Helper()
	var out []wireFrame
	for {
		msg := nextFrame(frames, 300*time.Millisecond)
		if msg == nil {
			return out
		}
		out = append(out, decodeWire(t, msg))
	}
}

// kindAt is the position of the first frame of kind, or -1.
func kindAt(frames []wireFrame, kind byte) int {
	for i, f := range frames {
		if f.kind == kind {
			return i
		}
	}
	return -1
}

func framesOf(frames []wireFrame, kind byte) []wireFrame {
	var out []wireFrame
	for _, f := range frames {
		if f.kind == kind {
			out = append(out, f)
		}
	}
	return out
}

// maxIndexSeen is one past the highest line index any screen or scroll frame
// carried.
func maxIndexSeen(frames []wireFrame) uint64 {
	var top uint64
	for _, f := range frames {
		switch f.kind {
		case wireMsgScreen:
			top = max(top, f.index+uint64(f.height))
		case wireMsgScroll:
			top = max(top, f.index+uint64(len(f.rows)))
		}
	}
	return top
}

// screenRows is a full-repaint screen frame's rows in order.
func screenRows(t *testing.T, f wireFrame) []string {
	t.Helper()
	if f.numChanged != f.height {
		t.Fatalf("screen frame changed %d of %d rows, want a full repaint", f.numChanged, f.height)
	}
	out := make([]string, f.height)
	for y := range out {
		out[y] = f.rows[y]
	}
	return out
}

// scrollText is every scroll frame's lines by absolute index.
func scrollText(frames []wireFrame) map[uint64]string {
	out := map[uint64]string{}
	for _, f := range framesOf(frames, wireMsgScroll) {
		for i, text := range f.rows {
			out[f.index+uint64(i)] = text
		}
	}
	return out
}

// checkWidened checks one socket's frames after the screen reached width 40:
// the window frame at base holds the pulled-back "ccccc" line on top, so no
// blank row sits below the cursor, and the history tail at the indices below
// it holds the re-joined lines, "b"x20 apart from the line after it.
func checkWidened(t *testing.T, who string, frames []wireFrame, base uint64, wantED3 bool) {
	t.Helper()
	screens := framesOf(frames, wireMsgScreen)
	if len(screens) != 1 {
		t.Fatalf("%s: %d screen frames, want 1", who, len(screens))
	}
	s := screens[0]
	if s.index != base {
		t.Errorf("%s: window base %d, want %d", who, s.index, base)
	}
	if s.ed3 != wantED3 {
		t.Errorf("%s: scrollbackCleared %v, want %v", who, s.ed3, wantED3)
	}
	want := []string{"ccccc", strings.Repeat("d", 25), "eee", "ffff"}
	got := screenRows(t, s)
	if strings.Join(got, "|") != strings.Join(want, "|") || s.curRow != 3 {
		t.Errorf("%s: screen %q cursor row %d, want %q cursor row 3", who, got, s.curRow, want)
	}
	tail := scrollText(frames)
	if tail[base-2] != relayoutLines[0] || tail[base-1] != relayoutLines[1] {
		t.Errorf("%s: tail at %d and %d = %q, %q; want %q, %q", who, base-2, base-1,
			tail[base-2], tail[base-1], relayoutLines[0], relayoutLines[1])
	}
}

// TestHistoryRelayoutRejoinsHistoryOnEveryClient narrows the screen to 10
// columns, flushes, then widens it to 40. xterm.js's reflow gives, at 40,
// history a30, b20 and the screen ccccc, d25, eee, ffff: the widening frees a
// row and the newest history line comes back onto the screen.
func TestHistoryRelayoutRejoinsHistoryOnEveryClient(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	first, _ := p.flush(t)
	seen := maxIndexSeen(first)
	if seen != 8 {
		t.Fatalf("setup: indices seen through %d, want 8 (history 0-3, window 4-7)", seen)
	}

	// At 10 columns the lines take 3, 2, 1, 3, 1 and 1 rows: history keeps
	// eleven rows less the four on screen and the one the fit pushed off.
	p.resize(4, 10)
	narrowed, _ := p.flush(t)
	sups := framesOf(narrowed, wireMsgSupersede)
	if len(sups) != 1 || sups[0].index != seen {
		t.Fatalf("narrow: supersede frames %+v, want one with below %d", sups, seen)
	}
	seen = max(seen, maxIndexSeen(narrowed))

	p.resize(4, 40)
	decl, undecl := p.flush(t)
	sups = framesOf(decl, wireMsgSupersede)
	if len(sups) != 1 {
		t.Fatalf("widen: %d supersede frames on the declared socket, want 1", len(sups))
	}
	below := sups[0].index
	if below < seen {
		t.Errorf("widen: supersede below %d, under index %d already sent", below, seen)
	}
	if kindAt(decl, wireMsgSupersede) > kindAt(decl, wireMsgScreen) {
		t.Error("widen: the screen frame came before the supersede")
	}
	checkWidened(t, "declared", decl, below+2, false)

	// Old line starts in the narrow layout: a 8, b 11, c 13, d 14 (drained),
	// e 17, f 18 (screen rows 15-18). New: a, b at below and below+1, then
	// the screen from below+2.
	for _, c := range []struct{ old, new uint64 }{{8, below}, {11, below + 1}, {13, below + 2}, {14, below + 3}, {17, below + 4}, {18, below + 5}} {
		if got := translateSuperseded(below, sups[0].points, c.old); got != c.new {
			t.Errorf("widen: line at old index %d translates to %d, want %d", c.old, got, c.new)
		}
	}

	if n := len(framesOf(undecl, wireMsgSupersede)); n != 0 {
		t.Errorf("undeclared socket got %d supersede frames, want 0", n)
	}
	checkWidened(t, "undeclared", undecl, below+2, true)
}

// TestHistoryRelayoutComposesChangesBeforeOneFrame narrows and widens with no
// frame between, as a drag held by the redraw-settle hold does: one supersede
// must map every line start of the first layout to its row in the last.
func TestHistoryRelayoutComposesChangesBeforeOneFrame(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	first, _ := p.flush(t)
	seen := maxIndexSeen(first)

	p.resize(4, 10)
	p.resize(4, 40)
	decl, undecl := p.flush(t)
	sups := framesOf(decl, wireMsgSupersede)
	if len(sups) != 1 {
		t.Fatalf("%d supersede frames, want 1", len(sups))
	}
	below := sups[0].index
	if below < seen {
		t.Errorf("supersede below %d, under index %d already sent", below, seen)
	}
	// Line starts at width 20: a 0, b 2, c 3, d 4, e 6, f 7.
	for _, c := range []struct{ old, new uint64 }{{0, below}, {2, below + 1}, {3, below + 2}, {4, below + 3}, {6, below + 4}, {7, below + 5}} {
		if got := translateSuperseded(below, sups[0].points, c.old); got != c.new {
			t.Errorf("line at old index %d translates to %d, want %d", c.old, got, c.new)
		}
	}
	checkWidened(t, "declared", decl, below+2, false)
	checkWidened(t, "undeclared", undecl, below+2, true)
}

// TestHistoryRelayoutSkippedAtZeroCapacity: with no retained history the
// server re-wraps only the screen, as before, and sends no supersede.
func TestHistoryRelayoutSkippedAtZeroCapacity(t *testing.T) {
	p := newRelayoutProbe(t, WithScrollbackCapacity(0))
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	p.resize(4, 40)
	decl, _ := p.flush(t)
	if n := len(framesOf(decl, wireMsgSupersede)); n != 0 {
		t.Errorf("%d supersede frames at capacity 0, want 0", n)
	}
	screens := framesOf(decl, wireMsgScreen)
	if len(screens) != 1 || screens[0].ed3 {
		t.Fatalf("screen frames %+v, want one without scrollbackCleared", screens)
	}
	// The screen's own lines re-join; nothing comes back from history, so a
	// blank row is left below the cursor.
	want := []string{strings.Repeat("d", 25), "eee", "ffff", ""}
	if got := screenRows(t, screens[0]); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("screen %q, want %q", got, want)
	}
}

// resumeFrames resumes st on its socket with haveThrough and returns the
// frames up to and including the window frame.
func resumeFrames(t *testing.T, h *Handler, ws *websocket.Conn, st *clientState, frames <-chan []byte, id SessionID, haveThrough int64) []wireFrame {
	t.Helper()
	if h.handleResume(ws, st, id, haveThrough, 0, nil) {
		t.Fatal("resume reported superseded")
	}
	var out []wireFrame
	for {
		msg := nextFrame(frames, 5*time.Second)
		if msg == nil {
			t.Fatalf("no window frame after the resume; got %+v", out)
		}
		f := decodeWire(t, msg)
		out = append(out, f)
		if f.kind == wireMsgScreen {
			return out
		}
	}
}

// TestResumeAfterRelayoutSupersedesOldHistory: a declaring client that was
// away for a width change claims old indices, so the floor supersede reaches
// it before its window frame; a client that does not declare gets none.
func TestResumeAfterRelayoutSupersedesOldHistory(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	p.resize(4, 40)
	decl, _ := p.flush(t)
	below := framesOf(decl, wireMsgSupersede)[0].index

	got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-decl", 3)
	sups := framesOf(got, wireMsgSupersede)
	if len(sups) != 1 || sups[0].index != below || sups[0].numPoints != 0 {
		t.Fatalf("declared resume: supersede frames %+v, want one with below %d and no points, before the window", sups, below)
	}
	if win := got[len(got)-1]; win.index <= below {
		t.Errorf("declared resume: window base %d, want above %d", win.index, below)
	}

	got = resumeFrames(t, p.h, p.undeclWS, p.undecl, p.undeclared, "s-undecl", 3)
	if n := len(framesOf(got, wireMsgSupersede)); n != 0 {
		t.Errorf("undeclared resume: %d supersede frames, want 0", n)
	}
}

// TestResumeAfterMissedED3SupersedesErasedHistory: a client away while the
// application erased scrollback must drop the erased lines on its resume,
// and a client that already holds lines past the erase is sent nothing.
func TestResumeAfterMissedED3SupersedesErasedHistory(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	// Four history rows are committed (0 to 3), so ED3 erases below 4. No
	// frame follows before the resume: the client was away.
	p.h.handlePTYData([]byte("\x1b[3J"))

	got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-ed3", 2)
	sups := framesOf(got, wireMsgSupersede)
	if len(sups) != 1 || sups[0].index != 4 || sups[0].numPoints != 0 {
		t.Fatalf("resume after a missed ED3: supersede frames %+v, want one with below 4 and no points", sups)
	}

	got = resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-ed3", 4)
	if n := len(framesOf(got, wireMsgSupersede)); n != 0 {
		t.Errorf("resume holding lines past the erase: %d supersede frames, want 0", n)
	}
}

// TestHistoryRelayoutStartsAboveAResumeWindow: a resume's window frame is the
// only frame the client holds, so a width change must commit its history
// above that window, never at indices the client holds other lines at.
func TestHistoryRelayoutStartsAboveAResumeWindow(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	seen := maxIndexSeen(resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-window", -1))
	if seen != 8 {
		t.Fatalf("setup: the resume sent indices through %d, want 8 (history 0-3, window 4-7)", seen)
	}
	drainWire(t, p.declared)
	drainWire(t, p.undeclared)
	p.resize(4, 40)
	decl, _ := p.flush(t)
	sups := framesOf(decl, wireMsgSupersede)
	if len(sups) != 1 || sups[0].index < seen {
		t.Fatalf("supersede frames %+v, want one with below at or above %d", sups, seen)
	}
}

// TestResumeControlRecordsTheSupersedeDeclaration: each resume sets the
// socket's declaration from its own supersedeFrames field.
func TestResumeControlRecordsTheSupersedeDeclaration(t *testing.T) {
	h := NewHandler([]string{"/bin/cat"}, WithLogger(nil))
	defer h.Close()
	ws, cleanup := serverSideConn(t)
	defer cleanup()
	state := &clientState{}
	for _, declare := range []bool{true, false} {
		payload := mustJSON(t, map[string]any{"type": ctlTypeResume, "sessionId": "sid", "supersedeFrames": declare})
		h.handleControl(ws, state, payload, nil)
		if got := state.supersedeFrames.Load(); got != declare {
			t.Errorf("after a resume declaring supersedeFrames %v the socket records %v", declare, got)
		}
	}
}
