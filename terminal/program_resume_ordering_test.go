//go:build linux

package terminal

import (
	"testing"
	"time"
)

// TestProgramResume_ordering: a report earlier than the last accepted one is
// ignored whatever its pid, since every pid names the session's one record; a
// report at the same second applies.
func TestProgramResume_ordering(t *testing.T) {
	r := newTestRecords(t, nil)
	now := time.Now()
	at := now.Unix()
	r.apply([]string{resumeBody(r.token, 10, at, resumeArgv("new"))}, now, r.beginRead())
	cases := []struct {
		name string
		body string
		want string
	}{
		{"an earlier command from the same pid", resumeBody(r.token, 10, at-1, resumeArgv("old")), "new"},
		{"an earlier command from another pid", resumeBody(r.token, 11, at-1, resumeArgv("old")), "new"},
		{"an earlier clear", resumeBody(r.token, 11, at-1, "clear=1"), "new"},
		{"an earlier rejection", resumeBody(r.token, 11, at-1, resumeArgv("./old")), "new"},
		{"a command at the same second", resumeBody(r.token, 11, at, resumeArgv("same")), "same"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r.apply([]string{c.body}, now, r.beginRead())
			if got := recordArgv0(r, now); got != c.want {
				t.Errorf("record = %q, want %q", got, c.want)
			}
		})
	}
	t.Run("a rejection does not move the order", func(t *testing.T) {
		r := newTestRecords(t, nil)
		r.apply([]string{resumeBody(r.token, 10, at-5, resumeArgv("a"))}, now, r.beginRead())
		r.apply([]string{resumeBody(r.token, 10, at, resumeArgv("./b"))}, now, r.beginRead())
		r.apply([]string{resumeBody(r.token, 10, at-3, resumeArgv("c"))}, now, r.beginRead())
		if got := recordArgv0(r, now); got != "c" {
			t.Errorf("record = %q, want c, later than the last accepted report", got)
		}
	})
}
