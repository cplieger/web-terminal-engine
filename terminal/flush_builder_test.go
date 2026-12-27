package terminal

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// noClients is an empty client snapshot for tests that only care
// about the frame contents, not its fan-out.
var noClients = map[*websocket.Conn]uint64{}

// TestBuild_CursorOnlyMoveAddsRowToChanged pins that a cursor move with no
// content change puts the cursor row in changed: the screen payload needs a
// changed row, or the client never sees the move.
func TestBuild_CursorOnlyMoveAddsRowToChanged(t *testing.T) {
	screen := vt.New(10, 40)
	// Establish some content so the cursor is on a row that has runs.
	if _, err := screen.Write([]byte("hello world")); err != nil {
		t.Fatalf("screen write: %v", err)
	}
	b := &flushFrameBuilder{}

	// First frame: full repaint baseline.
	frame := b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatalf("first Build returned nil; expected full repaint")
	}
	if len(frame.changed) != screen.Height {
		t.Fatalf("first Build: want all %d rows changed, got %d", screen.Height, len(frame.changed))
	}
	row, _ := screen.CursorPos()
	if !slices.Contains(frame.changed, row) {
		t.Fatalf("first Build: cursor row %d missing from changed %v", row, frame.changed)
	}

	// Second frame with no input: nothing to send.
	if frame := b.Build(screen, true, noClients, nil, 0); frame != nil {
		t.Fatalf("idle Build returned non-nil frame: changed=%v", frame.changed)
	}

	// Move cursor left without changing any cell content (CSI D).
	prevRow, prevCol := screen.CursorPos()
	if _, err := screen.Write([]byte{0x1b, '[', 'D'}); err != nil {
		t.Fatalf("write CSI D: %v", err)
	}
	curRow, curCol := screen.CursorPos()
	if curRow == prevRow && curCol == prevCol {
		t.Fatalf("CSI D did not move cursor: still at row=%d col=%d", curRow, curCol)
	}

	frame = b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatalf("post-cursor-move Build returned nil; expected a frame so the client can repaint")
	}
	if !slices.Contains(frame.changed, curRow) {
		t.Fatalf("post-cursor-move Build: cursor row %d missing from changed %v", curRow, frame.changed)
	}
	// Ensure the cursor coordinates reported by the frame match the
	// post-move position (this is what the wire encoder reads).
	if frame.curRow != curRow || frame.curCol != curCol {
		t.Fatalf("frame cursor pos = (%d,%d); want (%d,%d)",
			frame.curRow, frame.curCol, curRow, curCol)
	}
}

// TestBuild_CursorBetweenRowsTouchesBothRows covers the other shape:
// when the cursor moves to a different row without altering content,
// both the previous and current cursor rows must be in `changed` so
// the inline cursor span is removed from the old row and inserted on
// the new row.
func TestBuild_CursorBetweenRowsTouchesBothRows(t *testing.T) {
	screen := vt.New(10, 40)
	// Land the cursor at (5, 5) with content on both rows 5 and 7.
	if _, err := screen.Write([]byte("\x1b[6;1Habcde\x1b[8;1Hxyz\x1b[6;6H")); err != nil {
		t.Fatalf("screen write: %v", err)
	}
	b := &flushFrameBuilder{}
	if frame := b.Build(screen, true, noClients, nil, 0); frame == nil {
		t.Fatal("baseline Build returned nil")
	}
	prevRow, _ := screen.CursorPos()
	if prevRow != 5 {
		t.Fatalf("setup: cursor row = %d, want 5", prevRow)
	}

	// Move cursor to (7, 4) — different row, no cell content change.
	if _, err := screen.Write([]byte("\x1b[8;5H")); err != nil {
		t.Fatalf("write CUP: %v", err)
	}
	curRow, _ := screen.CursorPos()
	if curRow != 7 {
		t.Fatalf("post-CUP cursor row = %d, want 7", curRow)
	}

	frame := b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatal("inter-row cursor move Build returned nil")
	}
	if !slices.Contains(frame.changed, prevRow) {
		t.Fatalf("changed missing previous cursor row %d: got %v", prevRow, frame.changed)
	}
	if !slices.Contains(frame.changed, curRow) {
		t.Fatalf("changed missing current cursor row %d: got %v", curRow, frame.changed)
	}
}

// TestBuild_scrollbackProducesScrollLines verifies that when scrollback has
// drained from the screen and we are not in alt-screen, Build surfaces those
// lines as the frame's scrollLines.
func TestBuild_scrollbackProducesScrollLines(t *testing.T) {
	screen := vt.New(3, 20) // tiny screen so writing many lines scrolls
	for range 15 {
		if _, err := screen.Write([]byte("scrollback line\r\n")); err != nil {
			t.Fatalf("screen write: %v", err)
		}
	}

	b := &flushFrameBuilder{}
	frame := b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatalf("Build returned nil; expected a full-repaint baseline frame")
	}
	if len(frame.scrollLines) == 0 {
		t.Errorf("Build: scrollLines empty; want non-empty (scrollback drained, not alt-screen)")
	}
}

// TestRefreshAnnouncement_titleVersion pins that the title's version moves
// when, and only when, the title does.
func TestRefreshAnnouncement_titleVersion(t *testing.T) {
	screen := vt.New(5, 20)
	b := &flushFrameBuilder{}

	screen.Title = "first"
	first := b.refreshAnnouncement(screen)
	if first.titleVer == 0 || !bytes.Equal(first.title, encodeTitleMsg("first")) {
		t.Fatalf("first announcement title = %q version %d, want the title frame at a nonzero version", first.title, first.titleVer)
	}
	if again := b.refreshAnnouncement(screen); again.titleVer != first.titleVer {
		t.Errorf("unchanged title moved the version %d -> %d", first.titleVer, again.titleVer)
	}
	screen.Title = "second"
	changed := b.refreshAnnouncement(screen)
	if changed.titleVer == first.titleVer || !bytes.Equal(changed.title, encodeTitleMsg("second")) {
		t.Errorf("changed title = %q version %d, want the new title at a new version", changed.title, changed.titleVer)
	}
}

// TestAppendRowIfMissing_rowCountBoundary verifies the [0, rowCount) range
// guard: an index equal to rowCount is rejected (out of range) while the last
// in-range index (rowCount-1) is appended.
func TestAppendRowIfMissing_rowCountBoundary(t *testing.T) {
	// y == rowCount is out of [0, rowCount): must NOT be appended.
	if got := appendRowIfMissing(nil, 5, 5); len(got) != 0 {
		t.Errorf("appendRowIfMissing(nil, 5, 5) = %v, want empty (y==rowCount is out of range)", got)
	}
	// y == rowCount-1 is in range: must be appended.
	got := appendRowIfMissing(nil, 4, 5)
	if len(got) != 1 || got[0] != 4 {
		t.Errorf("appendRowIfMissing(nil, 4, 5) = %v, want [4]", got)
	}
}

// TestBuild_AbsoluteIndexIntegrity drives a scrolling sequence through the
// builder + ring exactly as buildFrame does (Build, then Append the scroll
// lines), while a simulated client applies every server write into a map keyed
// by absolute index. It then asserts the client's reconstructed buffer is
// gap-free and correctly ordered: line N always lands at absolute index N,
// with no duplicates and no holes. This is the property that makes resume
// dedup/gap-free.
func TestBuild_AbsoluteIndexIntegrity(t *testing.T) {
	screen := vt.New(3, 20) // tiny screen so each printed line soon scrolls
	ring := newScrollbackRing(1000)
	b := &flushFrameBuilder{}
	client := map[uint64][]vt.WireRun{}

	apply := func() {
		committedBefore := ring.Committed()
		frame := b.Build(screen, true, noClients, nil, committedBefore)
		if frame == nil {
			return
		}
		// Client applies committed history at firstIdx+i ...
		for i, line := range frame.scrollLines {
			client[frame.scrollFirstIdx+uint64(i)] = line.Runs
		}
		// ... and changed window rows at base+y. Idempotent by abs index.
		for _, y := range frame.changed {
			if y >= 0 && y < len(frame.rows) {
				client[frame.base+uint64(y)] = frame.rows[y]
			}
		}
		if len(frame.scrollLines) > 0 {
			ring.Append(frame.scrollLines)
		}
	}

	const n = 10
	for i := range n {
		line := []byte{'l', 'i', 'n', 'e', byte('0' + i/10), byte('0' + i%10), '\r', '\n'}
		if _, err := screen.Write(line); err != nil {
			t.Fatalf("write line %d: %v", i, err)
		}
		apply() // simulate a flush after each write
	}
	apply() // final settle

	if len(client) == 0 {
		t.Fatal("client received no lines")
	}
	// Keys must be contiguous from 0 (no gaps, no negative).
	var maxAbs uint64
	for k := range client {
		if k > maxAbs {
			maxAbs = k
		}
	}
	for k := uint64(0); k <= maxAbs; k++ {
		if _, ok := client[k]; !ok {
			t.Fatalf("gap in client buffer at absolute index %d (max %d)", k, maxAbs)
		}
	}
	// Each printed line N must appear at absolute index N exactly.
	for i := range n {
		want := string([]byte{'l', 'i', 'n', 'e', byte('0' + i/10), byte('0' + i%10)})
		got := runText(client[uint64(i)])
		if got != want {
			t.Errorf("absolute index %d = %q, want %q", i, got, want)
		}
	}
}

// runText joins the text of a row's runs, trimming the trailing blanks the
// renderer pads rows with.
func runText(runs []vt.WireRun) string {
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(r.T)
	}
	return trimTrailingSpaces(b.String())
}

func trimTrailingSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		end--
	}
	return s[:end]
}

// TestBuild_bellOnlyStillEmitsFrame pins the bell fold in Build: a BEL changes
// no cell and moves no cursor, so diffWindow yields no changed rows and the
// cursor is unmoved -- frameEmpty would drop the frame and the bell would never
// reach the client. Build folds the cursor row into `changed` when the bell rang
// so the screen frame is emitted with its bell flag set. The first Build primes
// the previous-window cache so the second sees a genuinely idle (bell-only) screen.
func TestBuild_bellOnlyStillEmitsFrame(t *testing.T) {
	screen := vt.New(10, 40)
	if _, err := screen.Write([]byte("hello world")); err != nil {
		t.Fatalf("screen write: %v", err)
	}
	b := &flushFrameBuilder{}

	// Prime the prev-window cache with a full-repaint baseline.
	if frame := b.Build(screen, true, noClients, nil, 0); frame == nil {
		t.Fatal("baseline Build returned nil; expected full repaint")
	}

	// Ring the bell only: no cell change, no cursor move.
	if _, err := screen.Write([]byte{0x07}); err != nil {
		t.Fatalf("write BEL: %v", err)
	}

	frame := b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatal("bell-only Build returned nil; the bell fold must emit a frame so the bell reaches the client")
	}
	if !frame.bell {
		t.Error("bell-only frame has bell=false; want true")
	}
	curRow, _ := screen.CursorPos()
	if !slices.Contains(frame.changed, curRow) {
		t.Errorf("bell-only frame changed=%v missing cursor row %d (needed so the screen payload, and its bell bit, is emitted)", frame.changed, curRow)
	}
}

// TestBuild_cursorLookOnlyStillEmitsFrame: a program that hides the cursor or
// changes its shape without writing anything must see it happen on the page.
func TestBuild_cursorLookOnlyStillEmitsFrame(t *testing.T) {
	screen := vt.New(10, 40)
	if _, err := screen.Write([]byte("hello world")); err != nil {
		t.Fatalf("screen write: %v", err)
	}
	b := &flushFrameBuilder{}
	if frame := b.Build(screen, true, noClients, nil, 0); frame == nil {
		t.Fatal("baseline Build returned nil; expected full repaint")
	}
	for _, step := range []struct {
		name, seq string
		want      cursorLook
	}{
		{"hide", "\x1b[?25l", cursorLook{style: screen.CursorStyle, hidden: true, blink: screen.CursorBlink}},
		{"steady bar while hidden", "\x1b[6 q", cursorLook{style: 6, hidden: true}},
		{"show", "\x1b[?25h", cursorLook{style: 6}},
		{"blink", "\x1b[?12h", cursorLook{style: 6, blink: true}},
	} {
		if _, err := screen.Write([]byte(step.seq)); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		frame := b.Build(screen, true, noClients, nil, 0)
		if frame == nil {
			t.Fatalf("%s: Build returned nil, want a frame", step.name)
		}
		if got := (cursorLook{style: frame.cursorStyle, hidden: frame.cursorHidden, blink: frame.cursorBlink}); got != step.want {
			t.Errorf("%s: frame says %+v, want %+v", step.name, got, step.want)
		}
		if row, _ := screen.CursorPos(); !slices.Equal(frame.changed, []int{row}) {
			t.Errorf("%s: changed = %v, want the cursor row %d alone", step.name, frame.changed, row)
		}
		if frame := b.Build(screen, true, noClients, nil, 0); frame != nil {
			t.Errorf("%s: idle Build after it returned a frame: changed=%v", step.name, frame.changed)
		}
	}
}

// TestRefreshAnnouncement_kittyKeyboardFlag closes the flag->wire loop:
// enabling the kitty disambiguate flag (CSI > 1 u) moves the modes version and
// the modes frame's kbdFlags byte becomes 1; an unchanged screen keeps the
// version. The wire->client half is the cross-language golden test.
func TestRefreshAnnouncement_kittyKeyboardFlag(t *testing.T) {
	screen := vt.New(5, 20)
	b := &flushFrameBuilder{}

	// kbdFlags is byte 12: type 1 + ack 8 + flags 1 + mouseMode 2.
	first := b.refreshAnnouncement(screen)
	if len(first.modes) < 13 || first.modesVer == 0 {
		t.Fatalf("first modes frame = %d bytes at version %d, want >= 13 bytes at a nonzero version", len(first.modes), first.modesVer)
	}
	if first.modes[12] != 0 {
		t.Errorf("initial kbdFlags byte = %d, want 0", first.modes[12])
	}
	if _, err := screen.Write([]byte("\x1b[>1u")); err != nil {
		t.Fatalf("screen write: %v", err)
	}
	changed := b.refreshAnnouncement(screen)
	if changed.modesVer == first.modesVer {
		t.Errorf("CSI >1u left the modes version at %d, want it moved", first.modesVer)
	}
	if len(changed.modes) < 13 || changed.modes[12] != 1 {
		t.Errorf("modes frame after CSI >1u = %v, want kbdFlags byte 1", changed.modes)
	}
	if again := b.refreshAnnouncement(screen); again.modesVer != changed.modesVer {
		t.Errorf("unchanged modes moved the version %d -> %d", changed.modesVer, again.modesVer)
	}
}

// TestBuild_announcesOnlyToSocketsBehind pins the per-socket announcement: an
// idle screen makes a frame while some socket has not been told the current
// modes or title, the frame leads only that socket's payloads with them, and a
// window repaint re-announces nothing.
func TestBuild_announcesOnlyToSocketsBehind(t *testing.T) {
	screen := vt.New(3, 20)
	screen.Title = "shell"
	b := &flushFrameBuilder{}
	told, fresh := newClientState(nil), newClientState(nil)
	toldConn, freshConn := &websocket.Conn{}, &websocket.Conn{}
	only := map[*websocket.Conn]*clientState{toldConn: told}
	both := map[*websocket.Conn]*clientState{toldConn: told, freshConn: fresh}

	first := b.Build(screen, true, noClients, only, 0)
	if first == nil {
		t.Fatal("first Build = nil, want the baseline frame")
	}
	if got := announceTo(told, &first.announce, nil); len(got) != 2 {
		t.Fatalf("first frame led the socket with %d frames, want modes and title", len(got))
	}
	if frame := b.Build(screen, true, noClients, only, 0); frame != nil {
		t.Errorf("idle Build with every socket told = %+v, want nil", frame)
	}

	frame := b.Build(screen, true, noClients, both, 0)
	if frame == nil {
		t.Fatal("idle Build with an untold socket = nil, want a frame for it")
	}
	if got := announceTo(told, &frame.announce, nil); got != nil {
		t.Errorf("the told socket was led with %d frames, want none", len(got))
	}
	if got := announceTo(fresh, &frame.announce, nil); len(got) != 2 {
		t.Errorf("the untold socket was led with %d frames, want modes and title", len(got))
	}

	b.RepaintWindow()
	repaint := b.Build(screen, true, noClients, both, 0)
	if repaint == nil || len(repaint.changed) != screen.Height {
		t.Fatalf("Build after RepaintWindow = %+v, want a full repaint", repaint)
	}
	if got := announceTo(fresh, &repaint.announce, nil); got != nil {
		t.Errorf("a window repaint re-announced %d frames, want none", len(got))
	}
}

// TestAnnounceTo_gridLeadsModes: a declaring socket behind on both the grid and
// the modes gets the grid first, so the client holds this grid when the modes
// release its queued input.
func TestAnnounceTo_gridLeadsModes(t *testing.T) {
	screen := vt.New(10, 40)
	b := &flushFrameBuilder{}
	st := newClientState(nil)
	st.gridFrames.Store(true)
	frame := b.Build(screen, true, noClients, map[*websocket.Conn]*clientState{{}: st}, 0)
	if frame == nil {
		t.Fatal("Build = nil, want the baseline frame")
	}
	got := announceTo(st, &frame.announce, nil)
	if len(got) != 3 || got[0][0] != wireMsgGrid || got[1][0] != wireMsgModes {
		t.Fatalf("lead frame types = %v, want grid, modes, title", frameTypes(got))
	}
}

// TestBuild_WrapExtensionResendsFirstURLRow checks that a later flush
// extends a wrapped URL's href and resends the first row even when its cells
// are unchanged. Without that resend, the client keeps a truncated href.
func TestBuild_WrapExtensionResendsFirstURLRow(t *testing.T) {
	screen := vt.New(10, 20)
	// Fill row 0 to the wrap edge with the URL head. No wrap has occurred yet.
	if _, err := screen.Write([]byte("https://ex.com/aaaaa")); err != nil { // exactly 20 cols
		t.Fatalf("screen write: %v", err)
	}
	b := &flushFrameBuilder{}
	if frame := b.Build(screen, true, noClients, nil, 0); frame == nil {
		t.Fatalf("baseline Build returned nil")
	}

	// The continuation arrives in a later tick: the deferred wrap fires, row 1
	// becomes a soft continuation, and the chain-joined match now extends.
	if _, err := screen.Write([]byte("bbb")); err != nil {
		t.Fatalf("screen write 2: %v", err)
	}
	frame := b.Build(screen, true, noClients, nil, 0)
	if frame == nil {
		t.Fatalf("Build after wrap extension returned nil")
	}
	if !slices.Contains(frame.changed, 0) {
		t.Errorf("row 0 not re-sent after its autolink stamp extended; changed = %v", frame.changed)
	}
	if !slices.Contains(frame.changed, 1) {
		t.Errorf("continuation row 1 missing from changed = %v", frame.changed)
	}
	// And the re-sent row 0 must now carry the FULL joined href.
	full := "https://ex.com/aaaaabbb"
	var got string
	for _, r := range frame.rows[0] {
		if r.A&vt.AttrAutolink != 0 {
			got = r.U
		}
	}
	if got != full {
		t.Errorf("row 0 href after extension = %q, want %q", got, full)
	}
}
