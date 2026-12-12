package vt

import (
	"fmt"
	"strings"
	"testing"
)

func numbered(prefix string, n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%s %d\r\n", prefix, i)
	}
	return b.String()
}

func drainedText(s *Screen) []string {
	out := make([]string, 0, len(s.Drained))
	for _, line := range s.Drained {
		out = append(out, strings.TrimRight(wireRowText(line.Runs), " "))
	}
	return out
}

// TestDrainedHoldsMainScreenHistoryOnly pins Drained as main-screen history,
// the xterm model: the alternate screen keeps no scrollback, and only an
// erase of saved lines discards lines already scrolled off the main screen.
func TestDrainedHoldsMainScreenHistoryOnly(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"alt-screen scrolling adds nothing", "\x1b[?1049h" + numbered("alt", 10), nil},
		{"main lines before an alt enter survive the alt session", numbered("main", 4) + "\x1b[?1049h" + numbered("alt", 10) + "\x1b[?1049l", []string{"main 1", "main 2"}},
		{"an alt exit while on the main screen keeps them", numbered("main", 4) + "\x1b[?1049l", []string{"main 1", "main 2"}},
		{"ED 2 erases the screen, not lines already scrolled off", numbered("main", 4) + "\x1b[2J", []string{"main 1", "main 2"}},
		{"DECCOLM erases the screen, not lines already scrolled off", numbered("main", 4) + "\x1b[?3l", []string{"main 1", "main 2"}},
		{"ED 3 erases them", numbered("main", 4) + "\x1b[3J", nil},
		{"RIS erases them", numbered("main", 4) + "\x1bc", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := New(3, 20)
			if _, err := s.Write([]byte(tc.input)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			got := drainedText(s)
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("Drained = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDrainedRowCarriesItsTextLength pins HistoryRow.Text and Wrapped: a row
// the next row continues is text to its last column, bar the pad autowrap
// leaves before a wide character that did not fit; a line's last row is text
// up to its last written cell, so a written blank counts and an erase's paint
// does not.
func TestDrainedRowCarriesItsTextLength(t *testing.T) {
	type row struct {
		text    uint16
		wrapped bool
	}
	tests := []struct {
		name  string
		input string
		want  []row
	}{
		{"a full row continued below", "abcdefg\r\nh\r\ni", []row{{5, false}, {2, true}}},
		{"a row ending in a wide-character pad", "abcd漢\r\nx\r\ny", []row{{4, false}, {2, true}}},
		{"a written trailing blank and painted blanks", "hi \r\n\x1b[41mab\x1b[K\x1b[0m\r\nx\r\ny", []row{{3, false}, {2, false}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := New(2, 5)
			if _, err := s.Write([]byte(tc.input)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			got := make([]row, 0, len(s.Drained))
			for _, d := range s.Drained {
				got = append(got, row{d.Text, d.Wrapped})
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("drained (Text, Wrapped) = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDrainedRowOnAOneRowScreenKeepsItsWrap pins the soft wrap of a row an
// autowrap scrolls off a one-row screen, where the row it wraps from is the
// row that drains: its trailing written blanks are mid-line content, as on
// any row the next row continues (xterm.js #1286), and a URL the wrap splits
// links on the continuation too.
func TestDrainedRowOnAOneRowScreenKeepsItsWrap(t *testing.T) {
	t.Run("trailing blanks", func(t *testing.T) {
		s := New(1, 3)
		writeString(t, s, "ab c\r\n")
		if len(s.Drained) != 2 {
			t.Fatalf("drained %d rows, want 2", len(s.Drained))
		}
		if got := wireRowText(s.Drained[0].Runs); got != "ab " {
			t.Errorf("first row text = %q, want %q", got, "ab ")
		}
		if !s.Drained[1].Wrapped {
			t.Error("second row Wrapped = false, want true")
		}
	})
	t.Run("a split URL", func(t *testing.T) {
		const url = "http://example.com/x"
		s := New(1, 10)
		writeString(t, s, url+"\r\n")
		if len(s.Drained) != 2 {
			t.Fatalf("drained %d rows, want 2", len(s.Drained))
		}
		runs := s.Drained[1].Runs
		if len(runs) == 0 || runs[0].U != url || runs[0].A&AttrAutolink == 0 {
			t.Errorf("continuation runs = %+v, want the autolink %q", runs, url)
		}
	})
}
