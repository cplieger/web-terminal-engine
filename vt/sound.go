package vt

// SoundNote is one DECPS (Play Sound) note in the sequence's own units: Volume
// 0-7, Duration in 1/32 s (0-255) and Note 0-25, where 1-25 are C5 to C7 and 0
// is a rest of that duration.
type SoundNote struct {
	Volume   uint8
	Duration uint8
	Note     uint8
}

// maxQueuedNotes is the VT525's sound buffer: "The terminal's sound buffer can
// store 16 notes of specified volume and duration"
// (https://github.com/microsoft/terminal/issues/8687).
const maxQueuedNotes = 16

// playSound queues DECPS, CSI Pvol ; Pdur ; Pnote [; Pnote …] , ~, clamping
// each value to its range as Windows Terminal's PlaySounds does
// (src/terminal/adapter/adaptDispatch.cpp). A sequence with no note queues one
// rest, because VTParameters::for_each yields one default value for an empty
// list.
func (s *Screen) playSound() {
	vol := clampUint8(s.paramVal(0, 0), 7)
	dur := clampUint8(s.paramVal(1, 0), 255)
	n := s.paramCount()
	if n <= 2 {
		s.queueNote(SoundNote{Volume: vol, Duration: dur})
		return
	}
	for i := 2; i < n; i++ {
		s.queueNote(SoundNote{Volume: vol, Duration: dur, Note: clampUint8(s.paramVal(i, 0), 25)})
	}
}

func (s *Screen) queueNote(n SoundNote) {
	if len(s.sound) < maxQueuedNotes {
		s.sound = append(s.sound, n)
	}
}

func clampUint8(v, hi int) uint8 {
	return uint8(min(max(v, 0), hi)) // #nosec G115 -- bounded [0,hi], hi <= 255
}

// TakeSound returns the DECPS notes queued since the last take, in play order,
// and clears the queue (nil when none). The caller owns the returned slice:
// later writes to the screen never change it. At most 16 notes queue between
// takes; a later note is dropped. No escape sequence, RIS included, removes a
// queued note.
func (s *Screen) TakeSound() []SoundNote {
	notes := s.sound
	s.sound = nil
	return notes
}
