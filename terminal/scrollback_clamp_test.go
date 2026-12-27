package terminal

import (
	"strconv"
	"strings"
	"testing"
)

// Consumers log the reason as given, so it names the variable and the rule and
// never the value: a miswired variable can carry a numeric credential (CWE-532).
// Each input that gets a reason has digits absent from the fixed text, so
// finding them in the reason proves the value leaked.
func TestClampScrollbackCapacity(t *testing.T) {
	tests := []struct {
		name       string
		in         int
		wantCap    int
		wantReason bool
	}{
		// 0 is a coherent request and passes through: a client cannot page
		// against a server with no history, so there is no inverted outcome to
		// protect the operator from.
		{"zero disables retention and is obeyed silently", 0, 0, false},
		{"negative is not a depth, so it reads as disabled and says so", -7039187, 0, true},
		{"a depth that can offer paging passes through", MinPagingCapacity, MinPagingCapacity, false},
		{"the default passes through", DefaultScrollbackCapacity, DefaultScrollbackCapacity, false},
		// The middle: honoured by the ring, too shallow to declare paging, and
		// the resulting client behavior is the opposite of what was asked for:
		// less server history buys more phone memory. Clamped up and explained.
		{"a shallow depth is raised to the paging floor", 7, MinPagingCapacity, true},
		{"just below the floor is raised", MinPagingCapacity - 1, MinPagingCapacity, true},
		// The ring allocates what it fills, so a depth nobody reaches ends with the
		// host's memory, and every session with it.
		{"the deepest allowed passes through", MaxScrollbackCapacity, MaxScrollbackCapacity, false},
		{"an absurd depth is lowered to a million lines", 1 << 30, 1_000_000, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClampScrollbackCapacity(tc.in)
			if got != tc.wantCap {
				t.Errorf("capacity = %d, want %d", got, tc.wantCap)
			}
			if (reason != "") != tc.wantReason {
				t.Errorf("reason = %q, want a reason: %v", reason, tc.wantReason)
			}
			if reason == "" {
				return
			}
			if !strings.Contains(reason, ScrollbackEnvVar) {
				t.Errorf("reason %q does not name %s", reason, ScrollbackEnvVar)
			}
			if strings.Contains(reason, strconv.Itoa(tc.in)) {
				t.Errorf("reason %q quotes the supplied value %d", reason, tc.in)
			}
		})
	}
}

// The clamp's output must always be a capacity the handler will actually declare
// paging for, or zero. That is the whole point of the middle being clamped, and
// it is a property of two constants that a future edit could move apart.
func TestClampScrollbackCapacityAlwaysPageableOrOff(t *testing.T) {
	for _, in := range []int{-5, 0, 1, 2, 999, MinPagingCapacity - 1, MinPagingCapacity, 20000, DefaultScrollbackCapacity} {
		capacity, _ := ClampScrollbackCapacity(in)
		if capacity == 0 {
			continue // retention disabled: nothing to page for
		}
		h := NewHandler([]string{"/bin/cat"}, WithScrollbackCapacity(capacity), WithLogger(nil))
		if !h.historyPagingDeclared() {
			t.Errorf("clamp(%d) = %d, which does not declare paging: the clamp exists to make that impossible", in, capacity)
		}
	}
}
