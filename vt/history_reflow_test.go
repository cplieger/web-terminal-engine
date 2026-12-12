package vt

import (
	"slices"
	"strings"
	"testing"
)

// The expected layouts follow xterm.js's reflow (Buffer.ts _reflowLarger,
// _reflowLargerAdjustViewport, _reflowSmaller): the whole buffer, history
// included, re-wraps on a width change; a row joins the one above only when
// autowrap marked it a continuation; a widening moves the viewport up by the
// rows the re-join removed, so history comes back onto the screen and blank
// rows are added at the bottom only once history runs out.

// resizeHistory resizes s at rows by cols with history and returns the
// history it leaves, Drained included, and the layout.
func resizeHistory(s *Screen, rows, cols int, history []HistoryRow) ([]HistoryRow, HistoryLayout) {
	lay := s.ResizeHistory(rows, cols, func() []HistoryRow { return history })
	if !lay.Changed {
		return slices.Concat(history, s.DrainScrollback()), lay
	}
	return slices.Concat(lay.Rows, s.DrainScrollback()), lay
}

// historyText is each row's text, wide-character spacers dropped and trailing
// blanks trimmed.
func historyText(rows []HistoryRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strings.TrimRight(strings.ReplaceAll(wireRowText(r.Runs), "\uFFFF", ""), " ")
	}
	return out
}

func historyWrapped(rows []HistoryRow) []bool {
	out := make([]bool, len(rows))
	for i, r := range rows {
		out[i] = r.Wrapped
	}
	return out
}

// joinedLines reads history then the main screen as logical lines, joining a
// row to the one above when it soft-wraps from it.
func joinedLines(history []HistoryRow, s *Screen) []string {
	rows, wrapped := s.MainScreenText()
	texts := append(historyText(history), rows...)
	flags := append(historyWrapped(history), wrapped...)
	var lines []string
	for i, text := range texts {
		if i > 0 && flags[i] {
			lines[len(lines)-1] += text
			continue
		}
		lines = append(lines, text)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func TestResizeHistoryWiderRejoinsHistoryAndPullsItBack(t *testing.T) {
	s := New(2, 5)
	writeString(t, s, "aaaaabbbbb\r\nccccceeeee\r\nfffffggggg")

	history, lay := resizeHistory(s, 2, 10, s.DrainScrollback())

	if !lay.Changed {
		t.Error("Changed = false, want true: history re-joined")
	}
	if got, want := historyText(history), []string{"aaaaabbbbb"}; !slices.Equal(got, want) {
		t.Errorf("history = %q, want %q", got, want)
	}
	if got, want := historyWrapped(history), []bool{false}; !slices.Equal(got, want) {
		t.Errorf("history wrapped = %v, want %v", got, want)
	}
	if got, want := screenRows(s), []string{"ccccceeeee", "fffffggggg"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q: the row the re-join freed holds the newest history line, not a blank", got, want)
	}
	if got, want := s.wrapped, []bool{false, false}; !slices.Equal(got, want) {
		t.Errorf("wrapped = %v, want %v", got, want)
	}
	if y, x := s.CursorPos(); y != 1 || x != 9 || !s.pendingWrap {
		t.Errorf("cursor = (%d, %d) pending %v, want (1, 9) pending: after the last line's full row", y, x, s.pendingWrap)
	}
}

func TestResizeHistoryJoinsALineThatStraddlesTheScreenTop(t *testing.T) {
	s := New(4, 5)
	writeString(t, s, "abcdefghij\r\nklmnopqrst\r\nuvwxy")

	history, _ := resizeHistory(s, 4, 10, s.DrainScrollback())

	if len(history) != 0 {
		t.Errorf("history = %q, want none: its one row rejoined the line on the screen", historyText(history))
	}
	if got, want := screenRows(s), []string{"abcdefghij", "klmnopqrst", "uvwxy", ""}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if y, x := s.CursorPos(); y != 2 || x != 5 || s.pendingWrap {
		t.Errorf("cursor = (%d, %d) pending %v, want (2, 5) with no wrap pending", y, x, s.pendingWrap)
	}
}

func TestResizeHistoryNarrowThenWidenRestoresTheLayout(t *testing.T) {
	s := New(3, 10)
	writeString(t, s, "0123456789abcdefghij\r\nshort\r\n")

	history, _ := resizeHistory(s, 3, 5, s.DrainScrollback())
	if got, want := historyText(history), []string{"01234", "56789", "abcde"}; !slices.Equal(got, want) {
		t.Fatalf("history at width 5 = %q, want %q", got, want)
	}
	history, _ = resizeHistory(s, 3, 10, history)

	if got, want := historyText(history), []string{"0123456789"}; !slices.Equal(got, want) {
		t.Errorf("history = %q, want %q", got, want)
	}
	if got, want := historyWrapped(history), []bool{false}; !slices.Equal(got, want) {
		t.Errorf("history wrapped = %v, want %v", got, want)
	}
	if got, want := screenRows(s), []string{"abcdefghij", "short", ""}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if got, want := s.wrapped, []bool{true, false, false}; !slices.Equal(got, want) {
		t.Errorf("wrapped = %v, want %v", got, want)
	}
	if got, want := joinedLines(history, s), []string{"0123456789abcdefghij", "short"}; !slices.Equal(got, want) {
		t.Errorf("lines = %q, want %q: a newline after a full row never joins", got, want)
	}
}

func TestResizeHistoryKeepsANewlineAfterAFullRowApart(t *testing.T) {
	s := New(2, 5)
	writeString(t, s, "aaaaa\r\nbbbbb\r\nccc")

	history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())

	rows := append(historyText(history), screenRows(s)...)
	if slices.Contains(rows, "aaaaabbbbb") {
		t.Errorf("rows = %q: two lines ended by a newline joined", rows)
	}
	if got, want := rows, []string{"aaaaa", "bbbbb", "ccc"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

func TestResizeHistoryDropsTheWideCharacterPad(t *testing.T) {
	s := New(2, 5)
	writeString(t, s, "abcd漢\r\nxy\r\nz")

	history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())

	if got, want := historyText(history), []string{"abcd漢"}; !slices.Equal(got, want) {
		t.Errorf("history = %q, want %q: the pad autowrap left before the wide character is not text", got, want)
	}
	if len(history) == 1 && history[0].Text != 6 {
		t.Errorf("Text = %d, want 6: four cells and the wide character's two", history[0].Text)
	}
}

func TestResizeHistoryPadsOnlyARowAWideCharacterDoesNotFit(t *testing.T) {
	tests := []struct {
		name  string
		cols  int
		cells []int
		text  []uint16
	}{
		{"one cell short", 5, []int{5, 2}, []uint16{4, 2}},
		{"a full row", 4, []int{4, 2}, []uint16{4, 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := New(2, 10)
			writeString(t, s, "abcd漢\r\nxy\r\nz")
			history, _ := resizeHistory(s, 2, tc.cols, s.DrainScrollback())
			if got, want := historyText(history), []string{"abcd", "漢"}; !slices.Equal(got, want) {
				t.Fatalf("history = %q, want %q", got, want)
			}
			for i, r := range history {
				if runCells(r.Runs) != tc.cells[i] || r.Text != tc.text[i] {
					t.Errorf("row %d has %d cells and Text %d, want %d and %d", i, runCells(r.Runs), r.Text, tc.cells[i], tc.text[i])
				}
			}
		})
	}
}

func TestResizeHistoryKeepsLinksAndStyles(t *testing.T) {
	const link = "http://x.test/"
	styled := "\x1b]8;;" + link + "\x1b\\\x1b[1;31m" + "abcdefgh" + "\x1b[0m\x1b]8;;\x1b\\"
	// basic16RGB's red, bold and the link, on every cell of the line.
	want := func(t *testing.T, what string, runs []WireRun) {
		t.Helper()
		if got := wireRowText(runs); got != "abcdefgh" {
			t.Fatalf("%s text = %q, want %q", what, got, "abcdefgh")
		}
		for _, r := range runs {
			if r.U != link || r.F != 0xcc0403 || r.B != wireDefaultColor || r.A != 1 {
				t.Errorf("%s run %+v, want the link %q, F 0xcc0403, default B, bold", what, r, link)
			}
		}
	}

	t.Run("in history", func(t *testing.T) {
		s := New(2, 5)
		writeString(t, s, styled+"\r\nl1\r\nl2")
		history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())
		if len(history) != 1 {
			t.Fatalf("history = %q, want one row", historyText(history))
		}
		want(t, "history row", history[0].Runs)
	})
	t.Run("pulled onto the screen", func(t *testing.T) {
		s := New(2, 5)
		writeString(t, s, styled+"\r\nqqqqqrrrrr")
		history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())
		if len(history) != 0 {
			t.Fatalf("history = %q, want none", historyText(history))
		}
		want(t, "screen row 0", s.RenderRowWire(0))
		if c := s.Cells[0][7]; c.Hyperlink != link || !c.Style.Bold {
			t.Errorf("cell 7 = %+v, want the link and bold", c)
		}
	})
	t.Run("inverse pulled onto the screen", func(t *testing.T) {
		s := New(2, 5)
		writeString(t, s, "\x1b[7;31mabcdefgh\x1b[0m\r\nqqqqqrrrrr")
		resizeHistory(s, 2, 10, s.DrainScrollback())
		// SGR 7 draws the red foreground as the background.
		for _, r := range s.RenderRowWire(0) {
			if r.F != wireDefaultColor || r.B != 0xcc0403 || r.A != 8 {
				t.Errorf("run %+v, want default F, B 0xcc0403 and the inverse bit", r)
			}
		}
	})
	t.Run("straddling the screen top", func(t *testing.T) {
		s := New(2, 5)
		writeString(t, s, styled+"\r\nxy")
		history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())
		if len(history) != 0 {
			t.Fatalf("history = %q, want none", historyText(history))
		}
		want(t, "screen row 0", s.RenderRowWire(0))
	})
}

func TestResizeHistoryNarrowerTrimsPaintPastTheWidth(t *testing.T) {
	s := New(2, 10)
	writeString(t, s, "\x1b[44mab\x1b[K\x1b[0m\r\nx\r\ny")

	history, _ := resizeHistory(s, 2, 5, s.DrainScrollback())

	if len(history) != 1 {
		t.Fatalf("history = %q, want one row: paint past the text never wraps", historyText(history))
	}
	r := history[0]
	if r.Text != 2 || runCells(r.Runs) != 5 {
		t.Errorf("row Text %d with %d cells, want Text 2 with 5: the paint is cut at the width", r.Text, runCells(r.Runs))
	}
	if last := r.Runs[len(r.Runs)-1]; last.B != basic16RGB(4) {
		t.Errorf("last run B = %#x, want the blue paint %#x", last.B, basic16RGB(4))
	}
}

func TestResizeHistoryNarrowerKeepsAStyledBlankAsPaint(t *testing.T) {
	s := New(2, 10)
	writeString(t, s, "\x1b[44mabcd\x1b[K\x1b[0m\r\nx\r\ny")
	drained := s.DrainScrollback()

	history, _ := resizeHistory(s, 2, 4, drained)
	if got, want := historyText(history), []string{"abcd"}; !slices.Equal(got, want) {
		t.Errorf("history at width 4 = %q, want %q: the painted blanks are not text to wrap", got, want)
	}

	s = New(2, 10)
	writeString(t, s, "\x1b[44mabcd\x1b[K\x1b[0m\r\nx\r\ny")
	history, _ = resizeHistory(s, 2, 3, s.DrainScrollback())
	if got, want := historyText(history), []string{"abc", "d"}; !slices.Equal(got, want) {
		t.Fatalf("history at width 3 = %q, want %q", got, want)
	}
	if got := history[1]; got.Text != 1 || runCells(got.Runs) != 3 || got.Runs[len(got.Runs)-1].B != basic16RGB(4) {
		t.Errorf("last row = %+v, want Text 1 and the paint after it up to the width", got)
	}
}

func TestResizeHistoryUnderTheAlternateScreen(t *testing.T) {
	s := New(2, 5)
	writeString(t, s, "aaaaabbbbb\r\nccccceeeee")
	writeString(t, s, "\x1b[?1049hALT")

	history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())

	if len(history) != 0 {
		t.Errorf("history = %q, want none: the line moved back onto the saved main screen", historyText(history))
	}
	if got, want := screenRows(s), []string{"ALT", ""}; !slices.Equal(got, want) {
		t.Errorf("alternate screen rows = %q, want %q", got, want)
	}
	writeString(t, s, "\x1b[?1049l")
	if got, want := screenRows(s), []string{"aaaaabbbbb", "ccccceeeee"}; !slices.Equal(got, want) {
		t.Errorf("main screen rows = %q, want %q: no blank row below the cursor", got, want)
	}
	if y, x := s.CursorPos(); y != 1 || x != 9 {
		t.Errorf("cursor = (%d, %d), want (1, 9)", y, x)
	}
}

func TestResizeHistoryReportsNoChangeWhenNothingMoves(t *testing.T) {
	s := New(2, 10)
	writeString(t, s, "ab\r\ncd\r\nef\r\ngh")
	history := s.DrainScrollback()

	lay := s.ResizeHistory(2, 5, func() []HistoryRow { return history })

	if lay.Changed || lay.Points != nil {
		t.Errorf("Changed = %v, Points = %v, want false and none: every history line fits one row", lay.Changed, lay.Points)
	}
	if lay.Rows != nil {
		t.Errorf("Rows = %q, want nil: the history given stands", historyText(lay.Rows))
	}
}

// translatePosition maps old through points, the rule IndexPoint states:
// linear between two points, slope one past the last.
func translatePosition(points []IndexPoint, old int) int {
	i := len(points) - 1
	for i > 0 && points[i].Old > old {
		i--
	}
	p := points[i]
	if i+1 < len(points) && old < points[i+1].Old {
		q := points[i+1]
		return p.New + (old-p.Old)*(q.New-p.New)/(q.Old-p.Old)
	}
	return p.New + old - p.Old
}

func TestResizeHistoryPointsMapEachLineStart(t *testing.T) {
	s := New(2, 5)
	writeString(t, s, "aaaaabbbbb\r\nccccceeeee\r\nfffffggggg")

	lay := s.ResizeHistory(2, 10, s.DrainScrollback)

	if got, want := lay.Points, []IndexPoint{{0, 0}, {2, 1}, {4, 2}, {6, 3}}; !slices.Equal(got, want) {
		t.Errorf("points = %v, want %v", got, want)
	}
	// Old rows 0, 2 and 4 start the three lines, now rows 0, 1 and 2.
	for old, want := range map[int]int{0: 0, 2: 1, 4: 2} {
		if got := translatePosition(lay.Points, old); got != want {
			t.Errorf("line start at old row %d maps to %d, want %d", old, got, want)
		}
	}
}

// The autolinker joins a URL across soft-wrapped rows, history included
// (docs/rendering.md), so the row a widening moves back onto the screen links
// to the URL whose start stays in history.
func TestResizeHistoryKeepsAnAutolinkAcrossTheScreenTop(t *testing.T) {
	const url = "http://example.com/abc"
	s := New(2, 5)
	writeString(t, s, url+"\r\nxxxxxyyyyy")

	history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())

	if got, want := historyText(history), []string{"http://exa", "mple.com/a"}; !slices.Equal(got, want) {
		t.Fatalf("history = %q, want %q", got, want)
	}
	if got := screenRows(s)[0]; strings.TrimRight(got, " ") != "bc" {
		t.Fatalf("row 0 = %q, want the URL's end", got)
	}
	runs := s.RenderRowWire(0)
	if len(runs) == 0 || runs[0].U != url || runs[0].A&AttrAutolink == 0 {
		t.Errorf("row 0 runs = %+v, want the autolink %q", runs, url)
	}
}

// With autowrap off (DECAWM) a wide character written in the last column is
// cut off from its right half. Given room, it takes both cells again, in
// history as on the screen, so the row reads as the same text written at the
// wider width.
func TestResizeHistoryGivesACutWideCharacterItsRightHalf(t *testing.T) {
	t.Run("kept in history", func(t *testing.T) {
		const text = "\x1b[?7l    中\x1b[?7h\r\na\r\nb\r\nc"
		s := New(2, 5)
		writeString(t, s, text)
		history, _ := resizeHistory(s, 2, 10, s.DrainScrollback())
		direct := New(2, 10)
		writeString(t, direct, text)
		want := direct.DrainScrollback()
		if len(history) != len(want) {
			t.Fatalf("history %q, want %q", historyText(history), historyText(want))
		}
		if got, w := wireRowText(history[0].Runs), wireRowText(want[0].Runs); got != w || history[0].Text != want[0].Text {
			t.Errorf("row 0 = %q (text %d), want %q (text %d)", got, history[0].Text, w, want[0].Text)
		}
	})
	t.Run("pulled back onto the screen", func(t *testing.T) {
		const text = "\x1b[?7l    中\x1b[?7h\r\naaaaabbb"
		s := New(2, 5)
		writeString(t, s, text)
		resizeHistory(s, 2, 10, s.DrainScrollback())
		direct := New(2, 10)
		writeString(t, direct, text)
		if got, want := wireRowText(s.RenderRowWire(0)), wireRowText(direct.RenderRowWire(0)); got != want {
			t.Errorf("row 0 = %q, want %q", got, want)
		}
	})
}

// DECSCA-protected text that scrolled into history stays protected when a
// widening brings it back onto the screen, so a selective erase (DECSEL)
// spares it.
func TestResizeHistoryKeepsProtectionOnRowsItPullsBack(t *testing.T) {
	for _, c := range []struct {
		name, text string
		cols, wide int
		want       string
	}{
		{"a row kept as it was", "\x1b[1\"qAB\x1b[0\"q\r\nxxxxxxxxxxyyyyy", 10, 20, "AB"},
		{"a line re-joined in history", "\x1b[1\"qABCDEF\x1b[0\"q\r\n12345", 4, 8, "ABCDEF"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := New(2, c.cols)
			writeString(t, s, c.text)
			resizeHistory(s, 2, c.wide, s.DrainScrollback())
			if got := strings.TrimRight(screenRows(s)[0], " "); got != c.want {
				t.Fatalf("setup: row 0 = %q, want %q pulled back", got, c.want)
			}
			writeString(t, s, "\x1b[1;1H\x1b[?2K")
			if got := strings.TrimRight(screenRows(s)[0], " "); got != c.want {
				t.Errorf("row 0 after DECSEL = %q, want the protected %q", got, c.want)
			}
		})
	}
}
