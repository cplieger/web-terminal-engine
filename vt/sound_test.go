package vt

// DECPS (Play Sound) conformance, written against DEC's VT520/VT525 rules as
// Windows Terminal's PlaySounds applies them and mintty's DECPS table.

import (
	"slices"
	"testing"
)

func TestDECPSQueuesNotes(t *testing.T) {
	cases := []struct {
		name string
		seq  string
		want []SoundNote
	}{
		{name: "one note", seq: "\x1b[3;5;13,~", want: []SoundNote{{3, 5, 13}}},
		{name: "three notes in order", seq: "\x1b[7;8;1;3;5,~", want: []SoundNote{{7, 8, 1}, {7, 8, 3}, {7, 8, 5}}},
		{name: "clamped", seq: "\x1b[9;300;30,~", want: []SoundNote{{7, 255, 25}}},
		{name: "no note is one rest", seq: "\x1b[3;5,~", want: []SoundNote{{3, 5, 0}}},
		{name: "no parameter is one rest", seq: "\x1b[,~", want: []SoundNote{{0, 0, 0}}},
		{name: "silent rest", seq: "\x1b[0;8;0,~", want: []SoundNote{{0, 8, 0}}},
		{name: "sub-parameter ignored", seq: "\x1b[3:2;5;13,~", want: []SoundNote{{3, 5, 13}}},
		{name: "two sequences in order", seq: "\x1b[3;5;13,~\x1b[3;5;17,~", want: []SoundNote{{3, 5, 13}, {3, 5, 17}}},
		{name: "? marker is not DECPS", seq: "\x1b[?3;5;13,~"},
		{name: "> marker is not DECPS", seq: "\x1b[>3;5;13,~"},
		{name: "a second intermediate is not DECPS", seq: "\x1b[3;5;13,!~"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New(10, 10)
			s.Write([]byte(c.seq))
			if got := s.TakeSound(); !slices.Equal(got, c.want) {
				t.Errorf("TakeSound() after %q = %v, want %v", c.seq, got, c.want)
			}
		})
	}
}

func TestDECPSDropsPastSixteenNotes(t *testing.T) {
	s := New(10, 10)
	s.Write([]byte("\x1b[3;1;1;2;3;4;5;6;7;8;9;10;11;12;13;14;15;16;17,~"))
	got := s.TakeSound()
	if len(got) != maxQueuedNotes {
		t.Fatalf("len(TakeSound()) = %d, want %d", len(got), maxQueuedNotes)
	}
	if got[15].Note != 16 {
		t.Errorf("last queued note = %d, want 16 (the 17th dropped)", got[15].Note)
	}
	s.Write([]byte("\x1b[3;1;20,~"))
	if got := s.TakeSound(); !slices.Equal(got, []SoundNote{{3, 1, 20}}) {
		t.Errorf("TakeSound() after a take = %v, want the new note alone", got)
	}
}

func TestTakeSoundEmptiesTheQueue(t *testing.T) {
	s := New(10, 10)
	if got := s.TakeSound(); got != nil {
		t.Errorf("TakeSound() on a fresh screen = %v, want nil", got)
	}
	s.Write([]byte("\x1b[3;5;13,~"))
	s.TakeSound()
	if got := s.TakeSound(); got != nil {
		t.Errorf("second TakeSound() = %v, want nil", got)
	}
}

func TestTakeSoundReturnsADetachedSlice(t *testing.T) {
	s := New(10, 10)
	s.Write([]byte("\x1b[3;5;13;17,~"))
	a := s.TakeSound()
	s.Write([]byte("\x1b[7;9;1;2,~"))
	if want := []SoundNote{{3, 5, 13}, {3, 5, 17}}; !slices.Equal(a, want) {
		t.Errorf("batch A after batch B's write = %v, want %v", a, want)
	}
}

func TestDECPSSurvivesHardReset(t *testing.T) {
	s := New(10, 10)
	s.Write([]byte("\x1b[3;5;13,~\x1bc"))
	if got := s.TakeSound(); !slices.Equal(got, []SoundNote{{3, 5, 13}}) {
		t.Errorf("TakeSound() after RIS = %v, want the note written before it", got)
	}
}

func TestCSICommaPrefixIsConsumed(t *testing.T) {
	s := New(10, 10)
	s.Write([]byte("\x1b[6;6H\x1b[3,A"))
	if row, col := s.CursorPos(); row != 5 || col != 5 {
		t.Errorf("cursor after CSI 3 , A = (%d, %d), want (5, 5): the sequence must not run CUU", row, col)
	}
	if got := s.TakeSound(); got != nil {
		t.Errorf("TakeSound() after CSI 3 , A = %v, want nil", got)
	}
}

func TestCSICommaPrefixKeepsPendingWrap(t *testing.T) {
	s := New(3, 3)
	s.Write([]byte("ABC\x1b[3,AZ"))
	if got, want := screenRows(s), []string{"ABC", "Z", ""}; !slices.Equal(got, want) {
		t.Errorf("rows after a full row, CSI 3 , A and Z = %q, want %q", got, want)
	}
}
