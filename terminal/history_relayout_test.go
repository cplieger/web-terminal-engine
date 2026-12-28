package terminal

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	complete    bool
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
		f.complete = msg[17]&1 != 0
		f.numPoints = int(binary.LittleEndian.Uint32(msg[18:22]))
		off := 22
		var prev supersedePoint
		for range f.numPoints {
			dOld, n := binary.Uvarint(msg[off:])
			dNew, m := binary.Uvarint(msg[off+n:])
			if n <= 0 || m <= 0 {
				t.Fatalf("supersede point %d: bad uvarint at byte %d", len(f.points), off)
			}
			off += n + m
			prev = supersedePoint{prev.oldIdx + dOld, prev.newIdx + dNew}
			f.points = append(f.points, prev)
		}
		if off != len(msg) {
			t.Fatalf("supersede frame has %d bytes past its %d points", len(msg)-off, f.numPoints)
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
	p.decl = h.registry.Add(newClientState(p.declWS))
	p.decl.supersedeFrames.Store(true)
	p.undeclWS, cws, cleanup = wsPair(t)
	t.Cleanup(cleanup)
	p.undeclared = framePump(t, cws)
	p.undecl = h.registry.Add(newClientState(p.undeclWS))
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
	if !sups[0].complete {
		t.Error("widen: supersede not marked complete, though the ring trimmed nothing")
	}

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

// TestHistoryRelayoutSkippedAtZeroCapacity checks that resizing with no
// retained history re-wraps the screen without sending a supersede.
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
	if !sups[0].complete {
		t.Error("declared resume: supersede not marked complete, though the ring holds every line from the floor")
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
// application erased scrollback must drop the erased lines on its resume, also one
// that claims lines past the erase, which can still hold some from before it.
func TestResumeAfterMissedED3SupersedesErasedHistory(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	// Four history rows are committed (0 to 3), so ED3 erases below 4. No
	// frame follows before the resume: the client was away.
	p.h.handlePTYData([]byte("\x1b[3J"))

	for _, haveThrough := range []int64{-1, 2, 7} {
		got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-ed3", haveThrough)
		checkFloor(t, fmt.Sprintf("resume holding lines through %d", haveThrough), got, 4)
	}
}

// TestED3AloneMakesAFrame: an erase that changes nothing on the screen reaches the
// clients at once, not with the next output.
func TestED3AloneMakesAFrame(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	p.h.handlePTYData([]byte("\x1b[3J"))
	decl, undecl := p.flush(t)
	checkFloor(t, "declared", decl, 4)
	if got := framesOf(undecl, wireMsgScreen); len(got) != 1 || !got[0].ed3 {
		t.Errorf("undeclared: screen frames %+v, want one with scrollbackCleared", got)
	}
	if got := framesOf(undecl, wireMsgSupersede); len(got) != 0 {
		t.Errorf("undeclared: supersede frames %+v, want none", got)
	}
	if frame, _ := p.h.buildFrame(); frame != nil {
		t.Errorf("a second frame changes rows %v, want none after the erase was told", frame.changed)
	}
}

// TestED3TellsOfLinesTrimmedSince: a small ring that dropped lines from after the
// erase, while nobody was connected, leaves the history incomplete.
func TestED3TellsOfLinesTrimmedSince(t *testing.T) {
	p := newRelayoutProbe(t, WithScrollbackCapacity(1))
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	p.h.registry.Remove(p.declWS)
	p.h.registry.Remove(p.undeclWS)
	p.h.handlePTYData([]byte("\x1b[3J\r\nggg\r\nhhh"))
	if frame, _ := p.h.buildFrame(); frame != nil {
		t.Fatal("setup: a frame with nobody connected")
	}
	p.decl, p.undecl = p.h.registry.Add(newClientState(p.declWS)), p.h.registry.Add(newClientState(p.undeclWS))
	p.decl.supersedeFrames.Store(true)
	p.h.builder.RepaintWindow()
	decl, _ := p.flush(t)
	if sups := framesOf(decl, wireMsgSupersede); len(sups) != 1 || sups[0].index != 4 || sups[0].complete {
		t.Errorf("supersede frames %+v, want one with below 4, not complete", sups)
	}
}

// historyStream is every history line in frames as "index:text", in wire order.
func historyStream(frames []wireFrame) []string {
	var out []string
	for _, f := range framesOf(frames, wireMsgScroll) {
		for i := range len(f.rows) {
			out = append(out, fmt.Sprintf("%d:%s", f.index+uint64(i), f.rows[i]))
		}
	}
	return out
}

// TestAResumeKeepsNoLineFromTheOthers: a resume replays the lines that scrolled off
// since the last frame. The next frame still brings them to the other pages, once
// and in order, also when little or no history is kept.
func TestAResumeKeepsNoLineFromTheOthers(t *testing.T) {
	for name, capacity := range map[string]int{"history kept": 100, "one line kept": 1, "no history kept": 0} {
		t.Run(name, func(t *testing.T) {
			p := newRelayoutProbe(t, WithScrollbackCapacity(capacity))
			resume := func(haveThrough int64) []string {
				t.Helper()
				got := resumeFrames(t, p.h, p.undeclWS, p.undecl, p.undeclared, "s-one", haveThrough)
				return historyStream(append(got, drainWire(t, p.undeclared)...))
			}
			p.h.handlePTYData([]byte("l0\r\nl1\r\nl2\r\nl3"))
			p.flush(t)
			p.h.handlePTYData([]byte("\r\nl4"))
			if got := resume(-1); !slices.Equal(got, []string{"0:l0"}) {
				t.Errorf("the first resume replays %q, want line 0", got)
			}
			p.h.handlePTYData([]byte("\r\nl5"))
			if got := resume(0); !slices.Equal(got, []string{"1:l1"}) {
				t.Errorf("a resume that holds line 0 replays %q, want line 1", got)
			}
			p.h.handlePTYData([]byte("\r\nl6"))
			decl, _ := p.flush(t)
			if got := historyStream(decl); !slices.Equal(got, []string{"0:l0", "1:l1", "2:l2"}) {
				t.Errorf("the other page got %q, want lines 0 to 2", got)
			}
			p.h.handlePTYData([]byte("\r\nl7"))
			decl, _ = p.flush(t)
			if got := historyStream(decl); !slices.Equal(got, []string{"3:l3"}) {
				t.Errorf("the frame after it brings %q, want line 3 alone", got)
			}
		})
	}
}

// TestED3SpendsTheIndicesAResumeRead: lines a resume replayed and an erase took
// before any frame leave their indices unused, since a client reads another line at
// one of them as a repeat.
func TestED3SpendsTheIndicesAResumeRead(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte("l0\r\nl1\r\nl2\r\nl3"))
	p.flush(t)
	p.h.handlePTYData([]byte("\r\nl4\r\nl5"))
	got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-spent", -1)
	if lines := historyStream(append(got, drainWire(t, p.declared)...)); !slices.Equal(lines, []string{"0:l0", "1:l1"}) {
		t.Fatalf("setup: the resume replays %q, want lines 0 and 1", lines)
	}
	p.h.handlePTYData([]byte("\x1b[3J\r\nl6"))
	decl, _ := p.flush(t)
	checkFloor(t, "erase", decl, 2)
	if lines := historyStream(decl); !slices.Equal(lines, []string{"2:l2"}) {
		t.Errorf("the line after the erase came as %q, want it at index 2", lines)
	}
}

// TestAPageReadsALineNoFrameHasCarried: a page request reaches the lines that
// scrolled off since the last frame, takes none of them from the other page, and an
// erase spends their indices too. It brings no more lines than it was asked for.
func TestAPageReadsALineNoFrameHasCarried(t *testing.T) {
	setup := func(t *testing.T) *relayoutProbe {
		t.Helper()
		p := newRelayoutProbe(t, WithScrollbackCapacity(MinPagingCapacity))
		p.h.handlePTYData([]byte("l0\r\nl1\r\nl2\r\nl3"))
		p.flush(t)
		resumeFrames(t, p.h, p.undeclWS, p.undecl, p.undeclared, "s-page", -1)
		p.h.handlePTYData([]byte("\r\nl4\r\nl5"))
		return p
	}
	page := func(t *testing.T, p *relayoutProbe, from int64) []string {
		t.Helper()
		p.h.historyControl(p.undeclWS, p.undecl, &controlMsg{Type: ctlTypeHistory, FromAbs: from, MaxLines: 10})
		return historyStream(drainWire(t, p.undeclared))
	}
	t.Run("both pages get it", func(t *testing.T) {
		p := setup(t)
		if got := page(t, p, 1); !slices.Equal(got, []string{"1:l1"}) {
			t.Errorf("the page reply brings %q, want line 1", got)
		}
		decl, _ := p.flush(t)
		if got := historyStream(decl); !slices.Equal(got, []string{"0:l0", "1:l1"}) {
			t.Errorf("the other page got %q, want lines 0 and 1", got)
		}
	})
	t.Run("no more than asked", func(t *testing.T) {
		p := setup(t)
		p.h.historyControl(p.undeclWS, p.undecl, &controlMsg{Type: ctlTypeHistory, FromAbs: 0, MaxLines: 1})
		if got := historyStream(drainWire(t, p.undeclared)); !slices.Equal(got, []string{"0:l0"}) {
			t.Errorf("a page of one line brings %q, want line 0", got)
		}
	})
	t.Run("an erase after it", func(t *testing.T) {
		p := setup(t)
		page(t, p, 0)
		p.h.handlePTYData([]byte("\x1b[3J"))
		decl, _ := p.flush(t)
		checkFloor(t, "erase", decl, 2)
	})
}

// TestAResumeBesideAWidthChangeChangesNothingForTheOthers: with one line kept, a
// resume just before or after a width change takes no row the change or the next
// frame needs: the other page gets what it gets without that resume.
func TestAResumeBesideAWidthChangeChangesNothingForTheOthers(t *testing.T) {
	stream := func(t *testing.T, scrollFirst, resume bool) []string {
		t.Helper()
		p := newRelayoutProbe(t, WithScrollbackCapacity(1))
		p.h.handlePTYData([]byte("l0\r\nl1\r\nl2\r\nl3"))
		p.flush(t)
		steps := []func(){
			func() { p.h.handlePTYData([]byte("\r\n" + strings.Repeat("w", 30) + "\r\nl5\r\nl6")) },
			func() { p.resize(4, 40) },
		}
		if !scrollFirst {
			slices.Reverse(steps)
		}
		for i, step := range steps {
			step()
			if resume && (i == 0) == scrollFirst {
				resumeFrames(t, p.h, p.undeclWS, p.undecl, p.undeclared, "s-one", -1)
			}
		}
		decl, _ := p.flush(t)
		var text []string
		for _, line := range historyStream(decl) {
			_, line, _ = strings.Cut(line, ":") // a resume moves the indices on
			text = append(text, line)
		}
		screens := framesOf(decl, wireMsgScreen)
		return append(text, screenRows(t, screens[len(screens)-1])...)
	}
	for _, scrollFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("scroll first %v", scrollFirst), func(t *testing.T) {
			want := stream(t, scrollFirst, false)
			if got := stream(t, scrollFirst, true); !slices.Equal(got, want) {
				t.Errorf("with a resume the other page gets %q, without it %q", got, want)
			}
		})
	}
}

// checkFloor checks that a declaring socket is told of an erase below floor by one
// supersede ahead of the screen, whose own flag would erase up to its window.
func checkFloor(t *testing.T, who string, frames []wireFrame, floor uint64) {
	t.Helper()
	sups := framesOf(frames, wireMsgSupersede)
	if len(sups) != 1 || sups[0].index != floor || sups[0].numPoints != 0 || !sups[0].complete {
		t.Errorf("%s: supersede frames %+v, want one complete with below %d and no points", who, sups, floor)
	}
	if kindAt(frames, wireMsgSupersede) > kindAt(frames, wireMsgScreen) {
		t.Errorf("%s: the supersede follows the screen", who)
	}
	for _, s := range framesOf(frames, wireMsgScreen) {
		if s.ed3 {
			t.Errorf("%s: the screen at base %d has scrollbackCleared set", who, s.index)
		}
	}
}

// TestED3KeepsTheLinesScrolledSince: lines that scroll off after an erase and
// before its frame lie below that frame's window, so the erase must end at the
// floor. It comes again after a resume that already told of it.
func TestED3KeepsTheLinesScrolledSince(t *testing.T) {
	const erase = "\x1b[3J\r\nggg\r\nhhh"
	for name, tc := range map[string]struct {
		opts   []Option
		resume bool
	}{
		"live":                  {},
		"live, no history kept": {opts: []Option{WithScrollbackCapacity(0)}},
		"after a resume":        {resume: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newRelayoutProbe(t, tc.opts...)
			p.h.handlePTYData([]byte(relayoutText))
			p.flush(t)
			p.h.handlePTYData([]byte(erase))
			var got []wireFrame
			if tc.resume {
				got = resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-since", 3)
				checkFloor(t, "resume", got, 4)
				got = append(got, drainWire(t, p.declared)...)
				if n := len(scrollText(got)); n != 2 {
					t.Errorf("the resume replayed %d lines, want 2", n)
				}
			}
			decl, _ := p.flush(t)
			checkFloor(t, "frame", decl, 4)
			got = append(got, decl...)
			if s := framesOf(got, wireMsgScreen); len(s) == 0 || s[len(s)-1].index != 6 {
				t.Fatalf("screen frames %+v, want the last at base 6", s)
			}
			lines := scrollText(got)
			if lines[4] != strings.Repeat("d", 20) || lines[5] != "ddddd" {
				t.Errorf("history rows %v, want the two that scrolled off at 4 and 5", lines)
			}
		})
	}
}

// TestResumeAfterED3BeforeAnyHistory: an erase before the first line scrolled off
// ends at 0, and a resume tells of that floor too. The page may have been told of
// the erase by a flag that reaches further.
func TestResumeAfterED3BeforeAnyHistory(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte("one\r\ntwo\r\nthree\r\nfour"))
	p.flush(t)
	p.h.handlePTYData([]byte("\x1b[3J\r\nfive\r\nsix"))
	got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-zero", -1)
	checkFloor(t, "resume", got, 0)
	if lines := scrollText(append(got, drainWire(t, p.declared)...)); lines[0] != "one" || lines[1] != "two" {
		t.Errorf("replay %v, want the two lines that scrolled off at 0 and 1", lines)
	}
}

// TestED3BesideAWidthChange: when one frame tells of both, an erase before the
// change leads it, so no erased line is translated, and the change maps the rows
// that scrolled off since. An erase after the change leaves nothing to translate.
func TestED3BesideAWidthChange(t *testing.T) {
	setup := func(t *testing.T) *relayoutProbe {
		t.Helper()
		p := newRelayoutProbe(t)
		p.h.handlePTYData([]byte(relayoutText))
		p.flush(t)
		return p
	}
	// The two rows of the "d" line scroll off after the erase, so a wider screen
	// has a line to join.
	const eraseThenScroll = "\x1b[3J\r\nggg\r\nhhh"

	t.Run("erase first", func(t *testing.T) {
		p := setup(t)
		p.h.handlePTYData([]byte(eraseThenScroll))
		p.resize(4, 40)
		change := *p.h.supersedePending
		decl, _ := p.flush(t)
		sups := framesOf(decl, wireMsgSupersede)
		if len(sups) != 2 || sups[0].index != 4 || sups[0].numPoints != 0 {
			t.Fatalf("supersede frames %+v, want the erase's below 4 first, then the change's", sups)
		}
		if got := sups[1]; got.index != change.below || !slices.Equal(got.points, change.points) || !got.complete {
			t.Errorf("the change's supersede %+v, want below %d, points %v and complete", got, change.below, change.points)
		}
		if first := sups[1].points[0].oldIdx; first < 4 {
			t.Errorf("the change maps line %d, which was erased", first)
		}
	})

	t.Run("change first", func(t *testing.T) {
		p := setup(t)
		p.resize(4, 40)
		change := p.h.supersedePending.below
		p.h.handlePTYData([]byte("\x1b[3J"))
		if p.h.historyFloor <= change {
			t.Fatalf("setup: the erase's floor %d is not above the change's %d", p.h.historyFloor, change)
		}
		decl, _ := p.flush(t)
		checkFloor(t, "erase", decl, p.h.historyFloor)
	})

	t.Run("change, erase, change", func(t *testing.T) {
		p := setup(t)
		p.h.scrollback.capacity = 3 // the first change trims, which the erase makes void
		p.resize(4, 10)
		p.h.handlePTYData([]byte(eraseThenScroll))
		p.resize(4, 40)
		decl, _ := p.flush(t)
		sups := framesOf(decl, wireMsgSupersede)
		if len(sups) != 2 || !sups[1].complete {
			t.Errorf("supersede frames %+v, want the erase's, then the second change's as complete", sups)
		}
	})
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
	state := newClientState(nil)
	for _, declare := range []bool{true, false} {
		payload := mustJSON(t, map[string]any{"type": ctlTypeResume, "sessionId": "sid", "supersedeFrames": declare})
		h.handleControl(ws, state, payload, nil)
		if got := state.supersedeFrames.Load(); got != declare {
			t.Errorf("after a resume declaring supersedeFrames %v the socket records %v", declare, got)
		}
	}
}

// TestHistoryRelayoutMarksATrimmedHistoryIncomplete: the supersede says the
// history from below is whole only when the ring dropped nothing, neither
// before the width change nor through it.
func TestHistoryRelayoutMarksATrimmedHistoryIncomplete(t *testing.T) {
	for _, c := range []struct {
		name     string
		capacity int
		cols     int
		want     bool
	}{
		// At width 20 history is a20, a10, b20, c5: four rows.
		{"nothing trimmed", 4, 40, true},
		{"trimmed before the change", 3, 40, false},
		// At width 10 the history lines take 3, 2 and 1 rows, past 4.
		{"trimmed by a narrowing", 4, 10, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newRelayoutProbe(t, WithScrollbackCapacity(c.capacity))
			p.h.handlePTYData([]byte(relayoutText))
			p.flush(t)
			p.resize(4, c.cols)
			decl, _ := p.flush(t)
			sups := framesOf(decl, wireMsgSupersede)
			if len(sups) != 1 {
				t.Fatalf("%d supersede frames, want 1", len(sups))
			}
			if sups[0].complete != c.want {
				t.Errorf("complete = %v, want %v", sups[0].complete, c.want)
			}
			again := framesOf(resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-trim", -1), wireMsgSupersede)
			if len(again) != 1 || again[0].complete != c.want {
				t.Errorf("the next resume's supersede frames %+v, want one with complete %v", again, c.want)
			}
		})
	}
}

// longHistory is wire-golden/supersede-long.json: logical line lengths, each
// line its own letter, written at oldCols and widened to newCols.
type longHistory struct {
	Lengths []int `json:"lengths"`
	OldCols int   `json:"oldCols"`
	NewCols int   `json:"newCols"`
}

// lineStarts is each line's first row, from base, at width cols: a line of n
// cells takes ceil(n/cols) rows, as autowrap lays it out.
func (l longHistory) lineStarts(base uint64, cols int) []uint64 {
	out := make([]uint64, len(l.Lengths))
	at := base
	for i, n := range l.Lengths {
		out[i] = at
		at += uint64((n + cols - 1) / cols)
	}
	return out
}

// TestHistoryRelayoutTranslatesEveryLineOfALongHistory widens a history whose
// map needs thousands of points: every old line start must translate to the
// row that line now starts on, deep in history as at its bottom.
// web/src/wire-golden.node.test.ts decodes the same frame and checks the same.
func TestHistoryRelayoutTranslatesEveryLineOfALongHistory(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "wire-golden", "supersede-long.json"))
	if err != nil {
		t.Fatalf("read supersede-long.json: %v", err)
	}
	var spec longHistory
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse supersede-long.json: %v", err)
	}
	p := newRelayoutProbe(t)
	p.h.screen.Resize(24, spec.OldCols)
	var text strings.Builder
	for i, n := range spec.Lengths {
		text.WriteString(strings.Repeat(string(rune('a'+i%26)), n) + "\r\n")
	}
	p.h.handlePTYData([]byte(text.String()))
	p.flush(t)

	p.resize(24, spec.NewCols)
	frame, _ := p.h.buildFrame()
	if frame == nil || frame.supersede == nil {
		t.Fatal("the widening built no frame with a supersede")
	}
	msg := encodeSupersedeMsg(0, *frame.supersede)
	sup := decodeWire(t, msg)
	olds, news := spec.lineStarts(0, spec.OldCols), spec.lineStarts(sup.index, spec.NewCols)
	wrong := 0
	for i := range olds {
		if got := translateSuperseded(sup.index, sup.points, olds[i]); got != news[i] {
			if wrong++; wrong <= 5 {
				t.Errorf("line %d: old start %d translates to %d, want %d", i, olds[i], got, news[i])
			}
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d line starts translate wrong", wrong, len(olds))
	}

	path := filepath.Join("..", "wire-golden", "supersede-long.bin")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, msg, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s (run UPDATE_GOLDEN=1 go test ./terminal/ -run TestHistoryRelayoutTranslatesEveryLineOfALongHistory): %v", path, err)
	}
	if !bytes.Equal(msg, want) {
		t.Errorf("supersede frame drifted from %s (%d bytes now, %d in the fixture); regenerate with UPDATE_GOLDEN=1", path, len(msg), len(want))
	}
}

// TestStaleFrameAfterAFloorResumeKeepsOnlyItsClipboard: a frame built before
// a width change and written after a resume in the new space carries
// superseded indices; only its clipboard copy may reach the client.
func TestStaleFrameAfterAFloorResumeKeepsOnlyItsClipboard(t *testing.T) {
	p := newRelayoutProbe(t)
	p.h.handlePTYData([]byte(relayoutText))
	p.flush(t)
	p.h.handlePTYData([]byte("\r\ng1\r\ng2\r\ng3\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("copied")) + "\x07"))
	stale, _ := p.h.buildFrame()
	if stale == nil || len(stale.scrollLines) == 0 || stale.clipboardPayload == nil {
		t.Fatal("setup: the stale frame carries no scroll lines or clipboard")
	}
	p.resize(4, 40)
	got := resumeFrames(t, p.h, p.declWS, p.decl, p.declared, "s-stale", 3)
	floor := framesOf(got, wireMsgSupersede)[0].index
	drainWire(t, p.declared)

	p.h.dispatchFrame(stale)
	after := drainWire(t, p.declared)
	for _, f := range after {
		if f.kind == wireMsgScroll && f.index < floor || f.kind == wireMsgSupersede {
			t.Errorf("stale frame wrote kind %d at index %d, under the resume's floor %d", f.kind, f.index, floor)
		}
	}
	if kindAt(after, wireMsgClipboard) < 0 {
		t.Error("stale frame's clipboard copy was dropped")
	}
}
