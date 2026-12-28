package vt

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// everyQuery yields the escape sequences a terminal could answer: each CSI final
// byte under each private marker and intermediate, each OSC number asked with ?,
// and the DCS requests for a setting and a capability.
func everyQuery(yield func(string) bool) {
	params := []string{"", "0", "1", "2", "0;1", "1;0;1;1;1;1"}
	numbers := make([]string, 0, 130+len(params))
	numbers = append(numbers, params...)
	for n := 3; n < 130; n++ {
		numbers = append(numbers, fmt.Sprint(n))
	}
	for _, marker := range []string{"", "<", "=", ">", "?"} {
		for inter := byte(0x1f); inter < 0x30; inter++ {
			middle, args := string(inter), params
			if inter == 0x1f {
				middle, args = "", numbers
			}
			for final := byte(0x40); final < 0x7f; final++ {
				for _, arg := range args {
					if !yield("\x1b[" + marker + arg + middle + string(final)) {
						return
					}
				}
			}
		}
	}
	for _, mode := range []string{"4", "20", "?1", "?25", "?1049", "?2004", "?2026", "?2048"} {
		if !yield("\x1b[" + mode + "$p") {
			return
		}
	}
	for n := range 120 {
		for _, ask := range []string{"?", "0;?", "c;?"} {
			if !yield(fmt.Sprintf("\x1b]%d;%s\x07", n, ask)) {
				return
			}
		}
	}
	for _, q := range []string{"\x1b]7501;?\x07", "\x1b]7501;?\x1b\\", "\x05", "\x1bZ"} {
		if !yield(q) {
			return
		}
	}
	for final := byte(0x20); final < 0x7f; final++ {
		for _, ask := range []string{"$q", "$q ", "$q\"", "$q$", "$q*", "+q", "+Q"} {
			if !yield("\x1bP" + ask + string(final) + "\x1b\\") {
				return
			}
		}
	}
	yield("\x1bP+q544e\x1b\\") // XTGETTCAP of TN
}

// Shown text can ask for any answer that is on by default, and the answer is
// typed into whatever reads the terminal, a shell prompt included. So none may
// hold what makes a shell name a path, redirect, pipe or run a line, or the
// ESC \ that readline's vi mode and zsh complete on. And none may be a query
// itself: a program that echoes its input would then be answered for ever.
func TestDefaultAnswersAreHarmless(t *testing.T) {
	setDefaultLogger(t, slog.DiscardHandler) // a line for each query nobody handles
	answers := map[string]string{}           // the answer, and one query that gives it
	for q := range everyQuery {
		s := New(2, 10)
		s.Write([]byte(q))
		if a := string(s.TakeResponse()); a != "" {
			answers[a] = q
		}
	}
	for _, want := range []string{"\x1b[0n", "\x1b[1;1R", "\x1b[?0u", "\x1b[?27;0;0;0n"} {
		if answers[want] == "" {
			t.Errorf("the answer %q was not seen, so its query was not sent", want)
		}
	}
	for a, q := range answers {
		if i := strings.IndexAny(a, "/<>|&`\r\n"); i >= 0 {
			t.Errorf("%q is answered with %q, which holds %q", q, a, a[i])
		}
		if strings.Contains(a, "\x1b\\") {
			t.Errorf("%q is answered with %q, which holds ESC \\", q, a)
		}
		s := New(2, 10)
		s.Write([]byte(a))
		if again := s.TakeResponse(); len(again) != 0 {
			t.Errorf("the answer %q to %q is itself answered, with %q", a, q, again)
		}
	}
}
