package vt

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// HistoryRow is one main-screen row that scrolled into history: its wire runs
// and what a width change needs to lay it out again.
type HistoryRow struct {
	Runs []WireRun
	// marks is each cell's state the runs do not carry, nil when no cell has
	// any, so a row brought back onto the screen keeps it.
	marks []cellMark
	// Text is how many leading cells of the row are line text. Cells past it
	// on a line's last row are paint, and a row the next row continues drops
	// the pad autowrap left before a wide character that did not fit. The runs
	// may hold fewer cells (a trimmed written blank); the missing ones are
	// default blanks.
	Text uint16
	// Wrapped reports that the row soft-wraps from the row before it, set only
	// by autowrap; a row without it starts a logical line.
	Wrapped bool
}

// cellMark is a cell's protection and whether it holds a wide character cut
// off from its right half (Cell.wideCut).
type cellMark uint8

const (
	markProtected cellMark = 1 << iota
	markIsoProtected
	markWideCut
)

// cellMarks is HistoryRow.marks for row.
func cellMarks(row []Cell) []cellMark {
	var marks []cellMark
	for x := range row {
		c := &row[x]
		var m cellMark
		if c.Protected {
			m |= markProtected
		}
		if c.IsoProtected {
			m |= markIsoProtected
		}
		if c.wideCut {
			m |= markWideCut
		}
		if m != 0 {
			if marks == nil {
				marks = make([]cellMark, len(row))
			}
			marks[x] = m
		}
	}
	return marks
}

// cut reports whether r holds a wide character cut off from its right half.
func (r *HistoryRow) cut() bool {
	for _, m := range r.marks {
		if m&markWideCut != 0 {
			return true
		}
	}
	return false
}

// historyTextLen is HistoryRow.Text for row: up to its last text cell, or, when
// the next row continues it, the whole row bar a trailing wide-character pad.
func historyTextLen(row []Cell, continuesBelow bool) uint16 {
	n := len(row)
	switch {
	case !continuesBelow:
		n = contentLen(row)
	case n > 0 && row[n-1].widePad:
		n--
	}
	return uint16(n) // #nosec G115 -- a row is at most maxDimension cells
}

// HistoryLayout is what ResizeHistory did to the history it was given.
type HistoryLayout struct {
	// Rows is the history to keep at the new width, oldest first: the rows
	// given and Drained's, re-wrapped, less those moved onto the screen and
	// those the fit sent to the new Drained. It may share the backing array
	// of the rows given. When Changed is false it is nil: the history given
	// and Drained stand as they were.
	Rows []HistoryRow
	// Points maps row positions in the buffer before the resize to positions
	// after it (IndexPoint); nil when Changed is false.
	Points []IndexPoint
	// Changed reports that history changed: a row moved or changed content,
	// or rows moved between history and the screen.
	Changed bool
}

// IndexPoint pairs a row position in the buffer before a width change with
// the position after it. The buffer is the history given, then Drained, then
// the main screen's rows. Points sit at 0 and at the start and end of every
// line whose row count changed, so between two points every row of the old
// buffer maps linearly.
type IndexPoint struct{ Old, New int }

// ResizeHistory resizes the screen as Resize does and, on a width change,
// re-wraps history with the main screen as one buffer, as xterm.js does: rows
// a soft wrap joined re-join and a row that began a line never does. history
// returns the retained history, oldest first, excluding Drained, which is not
// modified; it is called only when the resize re-wraps. When the re-laid screen holds fewer rows than before, the newest
// history rows move back onto its top, so a widening adds no blank rows below
// the cursor while history lasts. Under the alternate screen this applies to
// the saved main screen.
func (s *Screen) ResizeHistory(rows, cols int, history func() []HistoryRow) HistoryLayout {
	cols = capDimension(max(cols, 1))
	if cols == s.Width || s.InAltScreen && s.savedMainCells == nil {
		s.Resize(rows, cols)
		return HistoryLayout{}
	}
	rows = capDimension(max(rows, 1))
	src := historySeq{history(), s.Drained}
	var g reflowGrid
	if s.InAltScreen {
		g = s.savedMainGrid()
	} else {
		g = s.mainGrid()
	}
	height := len(g.cells)
	hw := historyWrap{src: src, cols: cols, blank: s.makeRunWithURL("", Style{}, ""), points: []IndexPoint{{0, 0}}}
	end := straddleHistory(&g, src)
	hw.rewrap(end)
	hw.relayoutGrid(&g)
	pull := min(height-len(g.cells), hw.kept(end))
	changed := hw.changed || end < src.len() || pull > 0
	var kept []HistoryRow
	if changed {
		kept = hw.rows(end)
		if pull > 0 {
			pullHistory(&g, kept[len(kept)-pull:], cols)
			kept = kept[:len(kept)-pull]
		}
		s.Drained = nil
		s.drainTail = historyChainText(kept, g.wrappedAt(0))
	}
	if s.InAltScreen {
		s.resizeHeight(rows)
		s.resizeAltWidth(cols)
		s.settleResize(true, cols)
		s.installSavedMain(&g, rows, cols)
	} else {
		s.reflowMain(&g, rows, cols)
		s.settleResize(true, cols)
	}
	if !changed {
		return HistoryLayout{}
	}
	return HistoryLayout{Rows: kept, Points: hw.points, Changed: true}
}

// historySeq is the history given to ResizeHistory followed by Drained.
type historySeq struct{ a, b []HistoryRow }

func (q historySeq) len() int { return len(q.a) + len(q.b) }

func (q historySeq) at(i int) HistoryRow {
	if i < len(q.a) {
		return q.a[i]
	}
	return q.b[i-len(q.a)]
}

// prefix returns the first n rows, sharing a's backing array when they all
// come from it.
func (q historySeq) prefix(n int) []HistoryRow {
	if n <= len(q.a) {
		return q.a[:n]
	}
	out := make([]HistoryRow, 0, n)
	out = append(out, q.a...)
	return append(out, q.b[:n-len(q.a)]...)
}

// straddleHistory moves the history rows of the line g's top row continues
// back onto g, so the line is laid out whole, and returns where they began.
func straddleHistory(g *reflowGrid, src historySeq) int {
	end := src.len()
	if end == 0 || !g.wrappedAt(0) {
		return end
	}
	start := end - 1
	for start > 0 && src.at(start).Wrapped {
		start--
	}
	n := end - start
	cells := make([][]Cell, 0, n+len(g.cells))
	wrapped := make([]bool, 0, n+len(g.cells))
	for i := start; i < end; i++ {
		r := src.at(i)
		cells = append(cells, historyCells(r, len(g.cells[0]), true))
		wrapped = append(wrapped, r.Wrapped)
	}
	for y := range g.cells {
		wrapped = append(wrapped, g.wrappedAt(y))
	}
	g.cells, g.wrapped = append(cells, g.cells...), wrapped
	g.shiftDown(n)
	return start
}

// pullHistory puts rows, the newest history rows laid out at cols, on top of g.
func pullHistory(g *reflowGrid, rows []HistoryRow, cols int) {
	cells := make([][]Cell, 0, len(rows)+len(g.cells))
	wrapped := make([]bool, 0, len(rows)+len(g.cells))
	for i, r := range rows {
		continued := g.wrappedAt(0)
		if i+1 < len(rows) {
			continued = rows[i+1].Wrapped
		}
		cells = append(cells, historyCells(r, cols, continued))
		wrapped = append(wrapped, r.Wrapped)
	}
	g.cells, g.wrapped = append(cells, g.cells...), append(wrapped, g.wrapped...)
	g.shiftDown(len(rows))
}

func (g *reflowGrid) shiftDown(n int) {
	g.cursor.y += n
	g.saved.y += n
}

// historyChainText is drainTail for history rows the screen's top row
// continues when topWrapped: the text of the newest rows of their line.
func historyChainText(rows []HistoryRow, topWrapped bool) []string {
	if !topWrapped {
		return nil
	}
	var tail []string
	for i := len(rows) - 1; i >= 0 && len(tail) < maxAutolinkRows-1; i-- {
		tail = append(tail, rowMatchText(historyCells(rows[i], 0, false)))
		if !rows[i].Wrapped {
			break
		}
	}
	slices.Reverse(tail)
	return tail
}

// historyCells turns a history row back into at least width screen cells.
// An autolink is dropped for the screen to detect again; continued says the
// next row wraps from this one, whose last cell is then the pad when Text
// stops one short of it.
func historyCells(r HistoryRow, width int, continued bool) []Cell {
	text := int(r.Text)
	n := runCells(r.Runs)
	row := makeRow(max(width, n, text), Color{})
	x := 0
	for i := range r.Runs {
		run := &r.Runs[i]
		st := wireStyle(run)
		link := run.U
		if run.A&AttrAutolink != 0 {
			link = ""
		}
		for t := run.T; t != ""; x++ {
			cell := t[:cellTextLen(t)]
			ch, size := utf8.DecodeRuneInString(cell)
			if ch == wireSpacer {
				ch = 0
			}
			row[x] = Cell{Ch: ch, Style: st, Hyperlink: link}
			copy(row[x].combining[:], []rune(cell[size:]))
			t = t[len(cell):]
		}
	}
	for x := range text {
		row[x].drawn = true
	}
	for x, m := range r.marks {
		if x < len(row) {
			row[x].Protected, row[x].IsoProtected, row[x].wideCut = m&markProtected != 0, m&markIsoProtected != 0, m&markWideCut != 0
		}
	}
	if continued && n > 0 && text == n-1 {
		row[n-1].widePad, row[n-1].drawn = true, false
	}
	return row
}

// wireSpacer is the rune cellsToRuns writes for a wide character's right half.
const (
	wireSpacer     = '\uFFFF'
	wireSpacerText = string(wireSpacer)
)

func runCells(runs []WireRun) int {
	n := 0
	for _, run := range runs {
		if c := utf8.RuneCountInString(run.T); c == len(run.T) { // ASCII
			n += c
			continue
		}
		for t := run.T; t != ""; t = t[cellTextLen(t):] {
			n++
		}
	}
	return n
}

// wireStyle is the style makeRunWithURL turned into run's colours and bits,
// its colours as RGB.
func wireStyle(run *WireRun) Style {
	a := run.A
	st := Style{
		FG:              wireColor(run.F),
		BG:              wireColor(run.B),
		UnderlineColor:  wireColor(run.Uc),
		Bold:            a&1 != 0,
		Italic:          a&2 != 0,
		Underline:       a&4 != 0,
		Inverse:         a&8 != 0,
		Strikethrough:   a&16 != 0,
		Dim:             a&32 != 0,
		Hidden:          a&64 != 0,
		Blink:           a&128 != 0,
		Overline:        a&256 != 0,
		DoubleUnderline: a&512 != 0,
	}
	if st.Inverse {
		st.FG, st.BG = st.BG, st.FG
	}
	return st
}

func wireColor(v int32) Color {
	if v < 0 {
		return Color{}
	}
	return Color{Type: 3, R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v)} // #nosec G115 -- 0xRRGGBB bytes
}

// lineSeg is a run's text, or part of it: an ASCII stretch laid out one cell
// per byte, or a single cell.
type lineSeg struct {
	run  *WireRun
	text string
	// off is text's byte offset in run.T, -1 when text is not taken from it.
	off int
	n   int
}

func (g lineSeg) ascii() bool { return len(g.text) == g.n }

func (g lineSeg) spacer() bool { return g.text == wireSpacerText }

// appendSegs appends run's text to segs and returns its cell count.
func appendSegs(segs []lineSeg, run *WireRun) (out []lineSeg, cells int) {
	t := run.T
	for i := 0; i < len(t); {
		j, n := i+cellTextLen(t[i:]), 1
		if j == i+1 {
			for j+1 < len(t) && t[j]|t[j+1] < utf8.RuneSelf {
				j++
			}
			// The stretch ends before a character that carries combining marks.
			if j < len(t) && cellTextLen(t[j:]) == 1 {
				j++
			}
			n = j - i
		}
		segs = append(segs, lineSeg{run, t[i:j], i, n})
		cells += n
		i = j
	}
	return segs, cells
}

// splitSegs cuts segs after cell n, in place: head is segs up to it and tail
// what follows, which shares no element with head.
func splitSegs(segs []lineSeg, n int) (head, tail []lineSeg) {
	acc := 0
	for i, g := range segs {
		if acc+g.n <= n {
			acc += g.n
			continue
		}
		k := n - acc
		if k == 0 {
			return segs[:i], segs[i:]
		}
		rest := lineSeg{g.run, g.text[k:], -1, g.n - k}
		if g.off >= 0 {
			rest.off = g.off + k
		}
		segs[i] = lineSeg{g.run, g.text[:k], g.off, k}
		return segs[:i+1], append([]lineSeg{rest}, segs[i+1:]...)
	}
	return segs, nil
}

// blankText holds the most blanks a row can need.
var blankText = strings.Repeat(" ", maxDimension)

// historyWrap re-wraps history lines at cols, keeping each row of a line
// that already fits, and records the IndexPoints of every line whose row
// count changes.
type historyWrap struct {
	src historySeq
	// out is nil while every row so far is kept as it was.
	out    []HistoryRow
	points []IndexPoint
	line   []lineSeg
	tail   []lineSeg
	row    []lineSeg
	// lineMarks and tailMarks are line's and tail's cell marks while marked;
	// rowMarks is row's, up to its last marked cell.
	lineMarks []cellMark
	tailMarks []cellMark
	rowMarks  []cellMark
	blank     WireRun
	cols      int
	oldPos    int
	newPos    int
	// x is the cells placed on row, at the line cells read, wrapped the flag
	// row will carry.
	x       int
	at      int
	wrapped bool
	changed bool
	marked  bool
}

// rewrap lays out src's rows before end.
func (hw *historyWrap) rewrap(end int) {
	for start := 0; start < end; {
		stop := start + 1
		for stop < end && hw.src.at(stop).Wrapped {
			stop++
		}
		if r := hw.src.at(start); stop-start == 1 && int(r.Text) <= hw.cols && runCells(r.Runs) <= hw.cols && !r.cut() {
			if hw.out != nil {
				hw.out = append(hw.out, r)
			}
			hw.advance(1, 1)
		} else {
			if hw.out == nil {
				hw.out = append(make([]HistoryRow, 0, hw.src.len()), hw.src.prefix(start)...)
			}
			n := len(hw.out)
			hw.wrapLine(start, stop)
			hw.advance(stop-start, len(hw.out)-n)
			hw.changed = true
		}
		start = stop
	}
}

// kept is how many history rows rewrap leaves before end.
func (hw *historyWrap) kept(end int) int {
	if hw.out != nil {
		return len(hw.out)
	}
	return end
}

// rows is the history rewrap left before end.
func (hw *historyWrap) rows(end int) []HistoryRow {
	if hw.out != nil {
		return hw.out
	}
	return hw.src.prefix(end)
}

// relayoutGrid lays g out at the new width, recording its lines' points.
func (hw *historyWrap) relayoutGrid(g *reflowGrid) {
	before := lineRowCounts(g)
	g.relayout(hw.cols)
	after := lineRowCounts(g)
	for i := range min(len(before), len(after)) {
		hw.advance(before[i], after[i])
	}
}

func lineRowCounts(g *reflowGrid) []int {
	var counts []int
	for y := range g.cells {
		if y == 0 || !g.wrappedAt(y) {
			counts = append(counts, 0)
		}
		counts[len(counts)-1]++
	}
	return counts
}

// advance moves past a line of oldRows rows that now takes newRows.
func (hw *historyWrap) advance(oldRows, newRows int) {
	if oldRows != newRows {
		hw.point(hw.oldPos, hw.newPos)
		hw.point(hw.oldPos+oldRows, hw.newPos+newRows)
	}
	hw.oldPos += oldRows
	hw.newPos += newRows
}

func (hw *historyWrap) point(o, n int) {
	if last := hw.points[len(hw.points)-1]; last.Old == o && last.New == n {
		return
	}
	hw.points = append(hw.points, IndexPoint{o, n})
}

// wrapLine appends src's rows start to stop, one line, laid out at cols to
// out.
func (hw *historyWrap) wrapLine(start, stop int) {
	line, tail := hw.readLine(start, stop)
	hw.readMarks(start, stop)
	hw.wrapped, hw.x, hw.at = hw.src.at(start).Wrapped, 0, 0
	for i := 0; i < len(line); {
		g := line[i]
		if g.ascii() {
			hw.placeASCII(g)
			i++
			continue
		}
		w := 1
		if !g.spacer() && i+1 < len(line) && line[i+1].spacer() {
			w = 2
		}
		hw.placeRune(line[i:i+w], w)
		i += w
	}
	paint, _ := splitSegs(tail, hw.cols-hw.x)
	for k := range min(hw.cols-hw.x, len(hw.tailMarks)) {
		hw.mark(hw.x+k, hw.tailMarks[k])
	}
	hw.row = append(hw.row, paint...)
	hw.emit(false)
}

// readMarks reads the marks of src's rows start to stop as readLine reads
// their cells: lineMarks for the text, tailMarks for the last row's paint.
func (hw *historyWrap) readMarks(start, stop int) {
	hw.lineMarks, hw.tailMarks, hw.marked = hw.lineMarks[:0], hw.tailMarks[:0], false
	for i := start; i < stop && !hw.marked; i++ {
		hw.marked = hw.src.at(i).marks != nil
	}
	if !hw.marked {
		return
	}
	for i := start; i < stop; i++ {
		r := hw.src.at(i)
		text := int(r.Text)
		hw.lineMarks = appendMarks(hw.lineMarks, r.marks, 0, text)
		if i == stop-1 {
			hw.tailMarks = appendMarks(hw.tailMarks, r.marks, text, runCells(r.Runs))
		}
	}
}

// lineMark is the mark of the line's cell i.
func (hw *historyWrap) lineMark(i int) cellMark {
	if i < len(hw.lineMarks) {
		return hw.lineMarks[i]
	}
	return 0
}

// mark gives row's cell x the mark m.
func (hw *historyWrap) mark(x int, m cellMark) {
	if m == 0 {
		return
	}
	for len(hw.rowMarks) <= x {
		hw.rowMarks = append(hw.rowMarks, 0)
	}
	hw.rowMarks[x] = m
}

// appendMarks appends marks' cells from to to, unmarked past its end.
func appendMarks(dst, marks []cellMark, from, to int) []cellMark {
	for k := from; k < to; k++ {
		var m cellMark
		if k < len(marks) {
			m = marks[k]
		}
		dst = append(dst, m)
	}
	return dst
}

// readLine reads src's rows start to stop as one line: its text is each
// row's first Text cells, and tail is the paint past Text on its last row.
func (hw *historyWrap) readLine(start, stop int) (line, tail []lineSeg) {
	line, tail = hw.line[:0], hw.tail[:0]
	for i := start; i < stop; i++ {
		r := hw.src.at(i)
		from, cells := len(line), 0
		for j := range r.Runs {
			var n int
			line, n = appendSegs(line, &r.Runs[j])
			cells += n
		}
		text := int(r.Text)
		if cells > text {
			head, rest := splitSegs(line[from:], text)
			if i == stop-1 {
				tail = append(tail, rest...)
			}
			line = line[:from+len(head)]
		} else if cells < text {
			line = append(line, lineSeg{&hw.blank, blankText[:text-cells], -1, text - cells})
		}
	}
	hw.line, hw.tail = line, tail
	return line, tail
}

// placeASCII lays out an ASCII stretch, one cell per byte, wrapping at cols.
func (hw *historyWrap) placeASCII(g lineSeg) {
	for t, off := g.text, g.off; t != ""; {
		if hw.x == hw.cols {
			hw.emit(true)
		}
		take := min(hw.cols-hw.x, len(t))
		hw.row = append(hw.row, lineSeg{g.run, t[:take], off, take})
		if hw.marked {
			for k := range take {
				hw.mark(hw.x+k, hw.lineMark(hw.at+k))
			}
		}
		hw.x, hw.at, t = hw.x+take, hw.at+take, t[take:]
		if off >= 0 {
			off += take
		}
	}
}

// placeRune lays out one character of w cells, wrapping before it when it
// does not fit, after the pad autowrap leaves in a column it cannot use. A
// wide character cut off from its right half takes two columns again, as
// reflow.go cellSpan does.
func (hw *historyWrap) placeRune(char []lineSeg, w int) {
	m := hw.lineMark(hw.at)
	span := w
	if m&markWideCut != 0 && hw.cols > 1 {
		span = 2
	}
	if hw.x+span > hw.cols && hw.x > 0 {
		if hw.x < hw.cols {
			pad := *char[0].run
			pad.U, pad.A = "", pad.A&^AttrAutolink
			hw.row = append(hw.row, lineSeg{&pad, " ", -1, 1})
		}
		hw.emit(true)
	}
	// On a one-column row a wide character keeps its glyph, as reflow.go placeChar does.
	n := min(w, hw.cols)
	hw.row = append(hw.row, char[:n]...)
	if hw.cols == 1 && (w == 2 || m&markWideCut != 0) {
		m |= markWideCut
	} else {
		m &^= markWideCut
	}
	hw.mark(hw.x, m)
	if n == 2 {
		hw.mark(hw.x+1, hw.lineMark(hw.at+1))
	}
	if span > w {
		hw.row = append(hw.row, lineSeg{char[0].run, wireSpacerText, -1, 1})
		hw.mark(hw.x+1, m)
		n++
	}
	hw.x += n
	hw.at += w
}

// emit appends the row laid out so far to out; its Text is the cells placed
// before any pad or paint.
func (hw *historyWrap) emit(continued bool) {
	var marks []cellMark
	if len(hw.rowMarks) > 0 {
		marks = slices.Clone(hw.rowMarks)
	}
	hw.out = append(hw.out, HistoryRow{Runs: hw.encode(hw.row, !continued), Text: uint16(hw.x), Wrapped: hw.wrapped, marks: marks}) // #nosec G115 -- x is at most cols
	hw.wrapped, hw.row, hw.rowMarks, hw.x = true, hw.row[:0], hw.rowMarks[:0], 0
}

// encode coalesces segs into runs as cellsToRuns does, dropping trailing
// default blanks when trim. Text taken whole from one run stays a substring
// of it.
func (hw *historyWrap) encode(segs []lineSeg, trim bool) []WireRun {
	for trim && len(segs) > 0 {
		last := &segs[len(segs)-1]
		if !sameRunStyle(last.run, &hw.blank) {
			break
		}
		t := strings.TrimRight(last.text, " ")
		if t != "" {
			last.text, last.n = t, len(t)
			break
		}
		segs = segs[:len(segs)-1]
	}
	if len(segs) == 0 {
		return nil
	}
	runs := make([]WireRun, 0, 1)
	cur, from, off := runWithText(segs[0].run, segs[0].text), segs[0].run, segs[0].off
	for _, g := range segs[1:] {
		switch {
		case g.run == from && off >= 0 && g.off == off+len(cur.T):
			cur.T = from.T[off : g.off+len(g.text)]
		case sameRunStyle(g.run, from):
			cur.T, off = cur.T+g.text, -1
		default:
			runs = append(runs, cur)
			cur, from, off = runWithText(g.run, g.text), g.run, g.off
		}
	}
	return append(runs, cur)
}

func runWithText(style *WireRun, text string) WireRun {
	r := *style
	r.T = text
	return r
}

func sameRunStyle(a, b *WireRun) bool {
	return a == b || a.U == b.U && a.F == b.F && a.B == b.B && a.Uc == b.Uc && a.A == b.A
}
