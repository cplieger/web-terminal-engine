package vt

import (
	"strings"
	"testing"
)

// Shown text can hold thousands of queries, and the owner looks at processes to say who
// reads the answer: one look serves all queries of a Write, and the next Write looks anew.
func TestProgramReads_isAskedOnceInAWrite(t *testing.T) {
	t.Parallel()
	s := New(5, 20)
	asked, reads := 0, true
	s.ProgramReads = func() bool { asked++; return reads }
	write := func(text string) string {
		if _, err := s.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		return string(s.TakeResponse())
	}
	const color = "\x1b]11;?\x1b\\"
	if got := strings.Count(write(strings.Repeat(color, 1000)), "rgb:"); got != 1000 || asked != 1 {
		t.Errorf("%d answers after %d looks, want 1000 after 1", got, asked)
	}
	reads = false
	if got := write(color); got != "" || asked != 2 {
		t.Errorf("answered %q after %d looks, want nothing after 2", got, asked)
	}
	write("plain text")
	if asked != 2 {
		t.Errorf("text without a query looked: %d looks", asked)
	}
}
