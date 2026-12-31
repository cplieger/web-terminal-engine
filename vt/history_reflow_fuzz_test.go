package vt

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// lineText keeps data's letters, digits and spaces, and turns each newline
// into CR LF, 0x01 into a wide character, 0x02 into a wide character that
// ends its line, written with autowrap off when cut, and 0x03 into a combining
// mark: soft wraps, written blanks, real newlines, the pad a wide character
// leaves at a row's end and the cut one DECAWM leaves in the last column, with
// no URL for the autolinker to stamp.
func lineText(data []byte, cut bool) string {
	var b strings.Builder
	for _, c := range data {
		switch {
		case c == '\n':
			b.WriteString("\r\n")
		case c == 0x01:
			b.WriteString("中")
		case c == 0x02 && cut:
			b.WriteString("\x1b[?7l中\x1b[?7h\r\n")
		case c == 0x02:
			b.WriteString("中\r\n")
		case c == 0x03:
			b.WriteString("\u0301")
		case c == ' ' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z':
			b.WriteByte(c)
		}
	}
	return b.String()
}

// writeLines writes data into s as lineText has it, and answers what stands there then and
// the same text with autowrap on throughout. A row that is full keeps no wide character
// that comes with autowrap off, so neither has that one.
func writeLines(t *testing.T, s *Screen, data []byte) (text, wrapped string) {
	t.Helper()
	var cut, whole strings.Builder
	for i := range data {
		c := data[i : i+1]
		if c[0] == 0x02 && s.pendingWrap {
			writeString(t, s, lineText(c, true))
			cut.WriteString("\r\n")
			whole.WriteString("\r\n")
			continue
		}
		writeString(t, s, lineText(c, true))
		cut.WriteString(lineText(c, true))
		whole.WriteString(lineText(c, false))
	}
	return cut.String(), whole.String()
}

// bufferLayout is history then the main screen as rows, with the cursor.
type bufferLayout struct {
	history []HistoryRow
	screen  [][]WireRun
	wrapped []bool
	cursor  [3]int
}

func layoutOf(history []HistoryRow, s *Screen) bufferLayout {
	l := bufferLayout{history: history, wrapped: slices.Clone(s.wrapped)}
	for y := range s.Height {
		l.screen = append(l.screen, s.RenderRowWire(y))
	}
	l.cursor = [3]int{s.curY, s.curX, 0}
	if s.pendingWrap {
		l.cursor[2] = 1
	}
	return l
}

func (l bufferLayout) String() string {
	return fmt.Sprintf("history %+v screen %+v wrapped %v cursor %v", l.history, l.screen, l.wrapped, l.cursor)
}

// lineStarts is the buffer position of each line's first row, up to the
// cursor's line.
func (l bufferLayout) lineStarts() []int {
	flags := append(historyWrapped(l.history), l.wrapped...)
	end := len(l.history) + l.cursor[0]
	var starts []int
	for i := 0; i <= end && i < len(flags); i++ {
		if i == 0 || !flags[i] {
			starts = append(starts, i)
		}
	}
	return starts
}

// FuzzResizeHistory_pathIndependent pins the re-wrap to its definition in
// xterm.js: the layout depends only on the logical lines, so text written at
// one width and resized through another reads, history and screen alike, as
// the same text written at the final width, and every line's first row maps
// through the points to where that line now starts. A re-wrap lays a wide
// character DECAWM cut as autowrap lays it, so once the width has changed the
// text compared is written with autowrap on.
func FuzzResizeHistory_pathIndependent(f *testing.F) {
	f.Add([]byte("aaaaabbbbb\nccccceeeee\nfffffggggg"), uint8(2), uint8(5), uint8(10), uint8(3))
	f.Add([]byte("0123456789abcdefghij\nshort\n"), uint8(3), uint8(10), uint8(5), uint8(10))
	f.Add([]byte("abcd\x01\nxy\nz"), uint8(2), uint8(5), uint8(10), uint8(4))
	f.Add([]byte("ab \x01\x01\x01 cd\n\n\nefghijklmnopq rstu\x01"), uint8(4), uint8(7), uint8(3), uint8(11))
	f.Add([]byte("aaaaa\nbbbbb\nccc"), uint8(2), uint8(5), uint8(10), uint8(2))
	f.Add([]byte("     \n   x    \n\x01\x01\x01\x01\x01\x01"), uint8(1), uint8(4), uint8(9), uint8(2))
	f.Add([]byte("abcd\x01\nxy"), uint8(1), uint8(8), uint8(2), uint8(5))
	f.Add([]byte("00 0"), uint8(0), uint8(4), uint8(9), uint8(1))
	f.Add([]byte("    \x02ab\nc"), uint8(1), uint8(4), uint8(9), uint8(1))
	f.Add([]byte("a\x01b\x01\nc"), uint8(2), uint8(0), uint8(7), uint8(2))
	f.Add([]byte("000"), uint8(1), uint8(9), uint8(0), uint8(0))
	f.Add([]byte("\x01"), uint8(0), uint8(19), uint8(0), uint8(29))
	f.Add([]byte("00\x01\x02"), uint8(0), uint8(22), uint8(4), uint8(4))
	f.Add([]byte("\x01\x01\x01\na\nb\nc"), uint8(0), uint8(4), uint8(0), uint8(4))
	f.Add([]byte("ab\x03c\x01\x03de\x03f \x03\ngh\x01\x03i\x03\n\x03jk"), uint8(1), uint8(3), uint8(9), uint8(0))
	f.Add([]byte("a\x01\x03\x01\x03\n\x01\x03\nb"), uint8(0), uint8(0), uint8(4), uint8(1))
	f.Fuzz(func(t *testing.T, data []byte, h, w0, w1, w2 uint8) {
		if len(data) > 300 {
			return
		}
		rows := int(h)%6 + 1
		widths := []int{int(w0)%31 + 1, int(w1)%31 + 1, int(w2)%31 + 1}
		s := New(rows, widths[0])
		text, wrapped := writeLines(t, s, data)
		history := s.DrainScrollback()
		for i, w := range widths[1:] {
			if w != widths[i] {
				text = wrapped
			}
			before := layoutOf(history, s)
			var lay HistoryLayout
			history, lay = resizeHistory(s, rows, w, history)
			got := layoutOf(history, s)

			direct := New(rows, w)
			writeString(t, direct, text)
			if want := layoutOf(direct.DrainScrollback(), direct); got.String() != want.String() {
				t.Fatalf("written at %v, resized to %d:\n%s\nwritten at %d:\n%s", widths, w, got, w, want)
			}
			if !lay.Changed {
				continue
			}
			oldStarts, newStarts := before.lineStarts(), got.lineStarts()
			for i := range min(len(oldStarts), len(newStarts)) {
				if p := translatePosition(lay.Points, oldStarts[i]); p != newStarts[i] {
					t.Fatalf("width %v to %d: line %d starts at row %d, maps through %v to %d, want %d", widths, w, i, oldStarts[i], lay.Points, p, newStarts[i])
				}
			}
		}
	})
}
