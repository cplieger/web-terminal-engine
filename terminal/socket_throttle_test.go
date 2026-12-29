package terminal

import (
	"testing"
	"time"

	"github.com/cplieger/go/core/ratelimit"
)

// Each socket throttle has its own burst and refill period, starts full, and
// shares no fill with the socket's other throttles or with another socket's.
func TestClientState_throttles(t *testing.T) {
	throttles := []struct {
		name  string
		of    func(*clientState) *ratelimit.Bucket
		burst int
		every time.Duration
	}{
		{"resume", func(s *clientState) *ratelimit.Bucket { return s.resume }, 10, 2 * time.Second},
		{"history", func(s *clientState) *ratelimit.Bucket { return s.history }, 4, 1500 * time.Millisecond},
		{"ephemeral input", func(s *clientState) *ratelimit.Bucket { return s.ephemeral }, 240, 2 * time.Millisecond},
	}
	for _, tt := range throttles {
		t.Run(tt.name, func(t *testing.T) {
			st, other := newClientState(nil), newClientState(nil)
			now := time.Now()
			b := tt.of(st)
			for i := range tt.burst {
				if !b.Take(now) {
					t.Fatalf("take %d of the burst of %d refused", i+1, tt.burst)
				}
			}
			if b.Take(now) || b.Take(now.Add(tt.every-time.Nanosecond)) {
				t.Fatal("a take past the burst granted before one refill period")
			}
			if !b.Take(now.Add(tt.every)) || b.Take(now.Add(tt.every)) {
				t.Error("one refill period did not grant exactly one take")
			}
			for _, u := range throttles {
				s := st
				if u.name == tt.name {
					s = other
				}
				for i := range u.burst {
					if !u.of(s).Take(now) {
						t.Fatalf("%s refused take %d after %s emptied", u.name, i+1, tt.name)
					}
				}
			}
		})
	}
}
