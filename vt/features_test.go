package vt

import "testing"

// --- OSC 4 palette ---

// OSC 4 overrides a palette index; the override reaches the wire color for both
// the basic (SGR 3x) and 256-color (38;5;N) forms of that index.
func TestOSC4PaletteOverride(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b]4;1;rgb:00/ff/00\x07")) // index 1 -> pure green
	if !s.paletteChanged {
		t.Errorf("OSC 4 set did not mark PaletteChanged")
	}
	s.Write([]byte("\x1b[31mX")) // SGR 31 = basic fg index 1
	runs := s.RenderRowWire(0)
	if len(runs) == 0 || runs[0].F != 0x00ff00 {
		t.Errorf("OSC 4 override (basic): run F = %#06x, want 0x00ff00", runs[0].F)
	}
	s2 := New(2, 10)
	s2.Write([]byte("\x1b]4;1;rgb:00/ff/00\x07\x1b[38;5;1mY"))
	if r2 := s2.RenderRowWire(0); len(r2) == 0 || r2[0].F != 0x00ff00 {
		t.Errorf("OSC 4 override (256-color): run F = %#06x, want 0x00ff00", r2[0].F)
	}
}

// OSC 4 with a "?" spec reports the current color of the index.
func TestOSC4Query(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]4;1;?\x07"))
	// Default palette index 1 is 0xcc0403; reported as 16-bit-per-channel.
	want := "\x1b]4;1;rgb:cccc/0404/0303\x1b\\"
	if got := string(s.response); got != want {
		t.Errorf("OSC 4 query = %q, want %q", got, want)
	}
}

// OSC 104 resets a palette override back to the default color.
func TestOSC104Reset(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b]4;1;rgb:00/ff/00\x07"))
	s.Write([]byte("\x1b]104;1\x07")) // reset index 1
	s.Write([]byte("\x1b[31mX"))
	if runs := s.RenderRowWire(0); len(runs) == 0 || runs[0].F != 0xcc0403 {
		t.Errorf("after OSC 104 reset: run F = %#06x, want default 0xcc0403", runs[0].F)
	}
}

// The #RRGGBB color-spec form is also accepted.
func TestOSC4HashSpec(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b]4;2;#0000ff\x07\x1b[32mX")) // index 2 -> blue; SGR 32 = index 2
	if runs := s.RenderRowWire(0); len(runs) == 0 || runs[0].F != 0x0000ff {
		t.Errorf("OSC 4 #RRGGBB: run F = %#06x, want 0x0000ff", runs[0].F)
	}
}

// --- OSC 52 clipboard ---

// OSC 52 SET decodes the base64 payload into PendingClipboard.
func TestOSC52ClipboardSet(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b]52;c;aGVsbG8=\x07")) // base64("hello")
	if got := string(s.pendingClipboard); got != "hello" {
		t.Errorf("OSC 52 set: PendingClipboard = %q, want hello", got)
	}
}

// TestOSC52ClearQueuesNoClipboardPush: a payload that is neither base64 data
// nor "?" clears the session selection (xterm's rule), and clearing must NOT
// queue a clipboard push — the consumer forwards whatever is queued to the
// system clipboard, so an empty push would wipe what the user had copied.
func TestOSC52ClearQueuesNoClipboardPush(t *testing.T) {
	s := New(2, 10)
	if _, err := s.Write([]byte("\x1b]52;c;aGVsbG8=\x07")); err != nil { // base64("hello")
		t.Fatalf("write set: %v", err)
	}
	if got := string(s.TakeClipboard()); got != "hello" {
		t.Fatalf("fixture: TakeClipboard() after set = %q, want hello", got)
	}
	if _, err := s.Write([]byte("\x1b]52;c;\x07")); err != nil { // empty payload: a clear
		t.Fatalf("write clear: %v", err)
	}
	if got := s.TakeClipboard(); got != nil {
		t.Errorf("TakeClipboard() after an OSC 52 clear = %q, want nothing queued", got)
	}
	// The selection itself is gone: an enabled read-back reports empty data.
	s.AllowScreenReport = true
	if _, err := s.Write([]byte("\x1b]52;c;?\x07")); err != nil {
		t.Fatalf("write query: %v", err)
	}
	if got, want := string(s.TakeResponse()), "\x1b]52;c;\x1b\\"; got != want {
		t.Errorf("OSC 52 query after a clear = %q, want %q", got, want)
	}
}

// OSC 52 GET ("?") is denied by default (AllowScreenReport off): no clipboard
// event, no response. The read-back is gated behind AllowScreenReport (the
// DECRQCRA inject-vector precedent); see TestOSC52QueryRoundTrip for the
// enabled path.
func TestOSC52QueryDenied(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b]52;c;?\x07"))
	if s.pendingClipboard != nil {
		t.Errorf("OSC 52 query should be denied, got PendingClipboard %q", s.pendingClipboard)
	}
	if len(s.response) != 0 {
		t.Errorf("OSC 52 query should not respond, got %q", s.response)
	}
}

// --- Mouse mode 1016 (SGR-pixels) ---

func TestMouse1016Tracked(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[?1016h"))
	if !s.MousePixels {
		t.Error("?1016h did not set MousePixels")
	}
	s.response = nil
	s.Write([]byte("\x1b[?1016$p")) // DECRQM
	if got, want := string(s.response), "\x1b[?1016;1$y"; got != want {
		t.Errorf("DECRQM ?1016 = %q, want %q", got, want)
	}
	s.Write([]byte("\x1b[?1016l"))
	if s.MousePixels {
		t.Error("?1016l did not clear MousePixels")
	}
}

// --- DECNKM (?66 application keypad) ---

func TestDECNKM(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[?66h"))
	if !s.AppKeypad {
		t.Error("?66h did not set AppKeypad")
	}
	s.response = nil
	s.Write([]byte("\x1b[?66$p"))
	if got, want := string(s.response), "\x1b[?66;1$y"; got != want {
		t.Errorf("DECRQM ?66 = %q, want %q", got, want)
	}
	s.Write([]byte("\x1b[?66l"))
	if s.AppKeypad {
		t.Error("?66l did not clear AppKeypad")
	}
}

// --- LNM (mode 20, newline mode) ---

func TestLNM(t *testing.T) {
	s := New(3, 10)
	s.Write([]byte("\x1b[20h")) // LNM on
	if !s.LineFeedNewLine {
		t.Error("CSI 20h did not set LineFeedNewLine")
	}
	// With LNM, the LF also carriage-returns, so "cd" starts at column 0.
	s.Write([]byte("ab\ncd"))
	if got := s.RowString(1); got != "cd" {
		t.Errorf("LNM row 1 = %q, want %q", got, "cd")
	}
	s.response = nil
	s.Write([]byte("\x1b[20$p"))
	if got, want := string(s.response), "\x1b[20;1$y"; got != want {
		t.Errorf("DECRQM 20 = %q, want %q", got, want)
	}
	s.Write([]byte("\x1b[20l"))
	if s.LineFeedNewLine {
		t.Error("CSI 20l did not clear LineFeedNewLine")
	}
}

// Without LNM, a bare LF preserves the column (regression guard for the flag).
func TestLNMOffPreservesColumn(t *testing.T) {
	s := New(3, 10)
	s.Write([]byte("ab\ncd"))
	if got := s.RowString(1); got != "  cd" {
		t.Errorf("no LNM: row 1 = %q, want %q", got, "  cd")
	}
}

// --- Reverse-wraparound (mode ?45) ---

func TestReverseWraparound(t *testing.T) {
	s := New(3, 5)
	s.Write([]byte("\x1b[2;1H")) // row 1, col 0

	// Without ?45, BS at the left margin stays put.
	s.Write([]byte("\b"))
	if row, col := s.CursorPos(); row != 1 || col != 0 {
		t.Errorf("BS at col 0 without ?45 -> %d,%d, want 1,0", row, col)
	}

	// With ?45, BS at the left margin wraps to the end of the previous line.
	s.Write([]byte("\x1b[?45h\b"))
	if row, col := s.CursorPos(); row != 0 || col != 4 {
		t.Errorf("BS at col 0 with ?45 -> %d,%d, want 0,4 (end of previous line)", row, col)
	}

	// At the top of the screen, BS under ?45 wraps around to the bottom-right —
	// xterm's version-0 mode-45 behavior (the classic X10.4 upper-left ->
	// lower-right wrap), which esctest asserts by default (--xterm-reverse-wrap=0)
	// via test_BS_ReverseWrapGoesToBottom. The 2023 xterm split that limits ?45
	// and moves the wrap-around to ?1045 is a later, non-default version.
	s.Write([]byte("\x1b[1;1H\b"))
	if row, col := s.CursorPos(); row != 2 || col != 4 {
		t.Errorf("BS at top-left with ?45 -> %d,%d, want 2,4 (wrap around to bottom-right)", row, col)
	}

	s.Write([]byte("\x1b[?45l"))
	if s.ReverseWrap {
		t.Error("?45l did not clear ReverseWrap")
	}
}

// Reverse-wraparound requires DECAWM (autowrap): with ?45 set but ?7 reset, a
// Backspace at the left margin must NOT wrap back (xterm gates ?45 on ?7).
func TestReverseWraparoundRequiresAutowrap(t *testing.T) {
	s := New(3, 5)
	s.Write([]byte("\x1b[?45h\x1b[?7l")) // reverse-wrap on, autowrap OFF
	s.Write([]byte("\x1b[2;1H\b"))       // row 1, col 0, then BS
	if row, col := s.CursorPos(); row != 1 || col != 0 {
		t.Errorf("BS with ?45 but autowrap off -> %d,%d, want 1,0 (no reverse wrap)", row, col)
	}
}

// --- DECRQCRA (rectangular-area checksum, CSI Pid;Pp;Pt;Pl;Pb;Pr * y) ---

// DECRQCRA reports the negated 16-bit ordinal sum of a rectangle as
// DCS Pid ! ~ hhhh ST, matching xterm (patch < 279, esctest's default). This is
// the primitive esctest uses to read the screen back for content assertions.
func TestDECRQCRAChecksum(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("AB")) // row 0: 'A'(0x41) at col0, 'B'(0x42) at col1

	// Single cell containing 'A': checksum = 0x10000 - 0x41 = 0xFFBF.
	s.response = nil
	s.Write([]byte("\x1b[1;0;1;1;1;1*y")) // Pid=1 Pp=0 rect=(top1,left1,bottom1,right1)
	if got, want := string(s.response), "\x1bP1!~FFBF\x1b\\"; got != want {
		t.Errorf("DECRQCRA single cell 'A' = %q, want %q", got, want)
	}

	// Two cells "AB": checksum = 0x10000 - (0x41+0x42) = 0xFF7D.
	s.response = nil
	s.Write([]byte("\x1b[2;0;1;1;1;2*y")) // Pid=2, cols 1..2
	if got, want := string(s.response), "\x1bP2!~FF7D\x1b\\"; got != want {
		t.Errorf("DECRQCRA cells 'AB' = %q, want %q", got, want)
	}

	// A blank (unwritten) cell counts as space (0x20): checksum = 0xFFE0.
	s.response = nil
	s.Write([]byte("\x1b[3;0;1;5;1;5*y")) // Pid=3, a blank cell at col 5
	if got, want := string(s.response), "\x1bP3!~FFE0\x1b\\"; got != want {
		t.Errorf("DECRQCRA blank cell = %q, want %q", got, want)
	}
}

// DECRQCRA is gated: with AllowScreenReport off (production default) it produces
// no response, so it can't be used to scrape and re-inject screen content.
func TestDECRQCRAGatedOff(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("AB"))
	s.response = nil
	s.Write([]byte("\x1b[1;0;1;1;1;1*y"))
	if len(s.response) != 0 {
		t.Errorf("DECRQCRA with AllowScreenReport off should not respond, got %q", s.response)
	}
}

// --- OSC 52 clipboard query (gated behind AllowScreenReport) ---

// With AllowScreenReport enabled, an OSC 52 query round-trips the session
// selection back as base64. An empty request target list is reported as "s0"
// (xterm's default), matching esctest's ManipulateSelectionData contract.
func TestOSC52QueryRoundTrip(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]52;;dGVzdGluZyAxMjM=\x07")) // set, empty target, base64("testing 123")
	if got := string(s.pendingClipboard); got != "testing 123" {
		t.Fatalf("OSC 52 set: PendingClipboard = %q, want %q", got, "testing 123")
	}
	s.response = nil
	s.Write([]byte("\x1b]52;;?\x07")) // query, empty target
	if got, want := string(s.response), "\x1b]52;s0;dGVzdGluZyAxMjM=\x1b\\"; got != want {
		t.Errorf("OSC 52 query = %q, want %q", got, want)
	}
}

// The query reply echoes an explicit request target list (e.g. "p" for primary).
func TestOSC52QueryEchoesTarget(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]52;p;aGk=\x07")) // set primary = base64("hi")
	s.response = nil
	s.Write([]byte("\x1b]52;p;?\x07"))
	if got, want := string(s.response), "\x1b]52;p;aGk=\x1b\\"; got != want {
		t.Errorf("OSC 52 query (target p) = %q, want %q", got, want)
	}
}

// OSC 52 query replies strip controls from the echoed target list because
// the reply is written to the PTY as input.
func TestOSC52QueryStripsControlRunesFromTarget(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]52;p;aGk=\x07")) // set primary = base64("hi")
	s.response = nil
	s.Write([]byte("\x1b]52;p\r\n;?\x07")) // query; CR/LF smuggled into the target
	if got, want := string(s.response), "\x1b]52;p;aGk=\x1b\\"; got != want {
		t.Errorf("OSC 52 query with CR/LF in target = %q, want %q (control runes stripped)", got, want)
	}
	s.response = nil
	s.Write([]byte("\x1b]52;p\u202e\u2028;?\x07")) // query; bidi and line separator in the target
	if got, want := string(s.response), "\x1b]52;p;aGk=\x1b\\"; got != want {
		t.Errorf("OSC 52 query with bidi/U+2028 in target = %q, want %q (unsafe runes stripped)", got, want)
	}
}

// An empty OSC 52 payload clears the selection, so a later query reports empty.
func TestOSC52ClearEmptiesSelection(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]52;c;aGk=\x07")) // set
	s.Write([]byte("\x1b]52;c;\x07"))     // empty payload clears
	s.response = nil
	s.Write([]byte("\x1b]52;c;?\x07"))
	if got, want := string(s.response), "\x1b]52;c;\x1b\\"; got != want {
		t.Errorf("OSC 52 query after clear = %q, want %q", got, want)
	}
}

// The OSC 52 base64 decode is lenient: esctest's harness appends a stray "'"
// (a repr() quirk in strip_binary) that a strict decoder rejects. The selection
// must still round-trip.
func TestOSC52LenientDecodeTolerantOfStrayByte(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]52;;dGVzdGluZyAxMjM='\x07")) // trailing quote, as esctest sends
	s.response = nil
	s.Write([]byte("\x1b]52;;?\x07"))
	if got, want := string(s.response), "\x1b]52;s0;dGVzdGluZyAxMjM=\x1b\\"; got != want {
		t.Errorf("OSC 52 query after stray-byte set = %q, want %q", got, want)
	}
}

func TestDecodeBase64Lenient(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"padded", "dGVzdA==", "test", true},
		{"unpadded", "dGVzdA", "test", true},
		{"trailing_quote", "dGVzdA=='", "test", true},    // esctest strip_binary quirk
		{"embedded_newline", "dGVz\ndA==", "test", true}, // RFC 2045 line break
		{"only_stray", "!!!", "", true},                  // filters to empty (valid empty decode)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := decodeBase64Lenient(c.in)
			if ok != c.ok {
				t.Fatalf("decodeBase64Lenient(%q) ok = %v, want %v", c.in, ok, c.ok)
			}
			if string(got) != c.want {
				t.Errorf("decodeBase64Lenient(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// --- DECNCSM (?95, no clear on column-mode change) ---

// DECRQM reports whether DECNCSM is set or reset at conformance level 5.
func TestDECNCSMDECRQM(t *testing.T) {
	s := New(24, 80)
	s.Write([]byte("\x1b[?95h")) // DECSET DECNCSM
	if !s.noClearOnColumn {
		t.Fatal("?95h did not set noClearOnColumn")
	}
	s.response = nil
	s.Write([]byte("\x1b[?95$p"))
	if got, want := string(s.response), "\x1b[?95;1$y"; got != want {
		t.Errorf("DECRQM ?95 (set) = %q, want %q", got, want)
	}
	s.Write([]byte("\x1b[?95l")) // DECRESET
	s.response = nil
	s.Write([]byte("\x1b[?95$p"))
	if got, want := string(s.response), "\x1b[?95;2$y"; got != want {
		t.Errorf("DECRQM ?95 (reset) = %q, want %q", got, want)
	}
}

// DECCOLM performs its documented clear+home side effect even without
// Allow80To132 (only the declined 80<->132 resize is gated on ?40). The width
// must stay put (the browser owns it).
func TestDECCOLMClearsWithoutAllow80(t *testing.T) {
	s := New(24, 80)
	s.Write([]byte("X"))        // 'X' at (0,0)
	s.Write([]byte("\x1b[?3h")) // DECSET DECCOLM, no Allow80To132
	if got := s.RowString(0); got != "" {
		t.Errorf("DECCOLM should clear the screen without Allow80To132; row 0 = %q, want empty", got)
	}
	if s.Width != 80 {
		t.Errorf("DECCOLM must not resize (browser owns width); Width = %d, want 80", s.Width)
	}
}

// With DECNCSM set at level 5, a DECCOLM column-mode change does NOT clear.
func TestDECNCSMSuppressesClear(t *testing.T) {
	s := New(24, 80)
	s.Write([]byte("\x1b[?95h")) // DECNCSM on (New() is level 5)
	s.Write([]byte("X"))
	s.Write([]byte("\x1b[?3h")) // DECCOLM
	if got := s.RowString(0); got != "X" {
		t.Errorf("DECNCSM should suppress the DECCOLM clear; row 0 = %q, want X", got)
	}
}

// Allow80To132 (?40) is tracked and reported by DECRQM.
func TestAllow80To132DECRQM(t *testing.T) {
	s := New(24, 80)
	s.Write([]byte("\x1b[?40h"))
	s.response = nil
	s.Write([]byte("\x1b[?40$p"))
	if got, want := string(s.response), "\x1b[?40;1$y"; got != want {
		t.Errorf("DECRQM ?40 (set) = %q, want %q", got, want)
	}
}

// --- Set/Reset Title Modes (XTSMTITLE / XTRMTITLE) ---

// With set-hex (mode 0) on, an OSC 0/1/2 title payload is a hex byte string.
func TestTitleSetHexDecodes(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[>0t"))        // XTSMTITLE set-hex
	s.Write([]byte("\x1b]2;6162\x07")) // "6162" == hex "ab"
	if s.Title != "ab" {
		t.Errorf("set-hex title = %q, want ab", s.Title)
	}
}

// TestTitleSetHexInvalidFallsBackToRaw verifies decodeTitle's documented
// contract: with set-hex on, an OSC 0/1/2 payload that is not valid hex falls
// back to the raw string rather than blanking the title.
func TestTitleSetHexInvalidFallsBackToRaw(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[>0t"))       // XTSMTITLE set-hex on
	s.Write([]byte("\x1b]2;xyz\x07")) // "xyz" is not valid hex (odd length, non-hex)
	if s.Title != "xyz" {
		t.Errorf("set-hex title with invalid hex = %q, want %q (raw fallback, not blanked)", s.Title, "xyz")
	}
}

// With query-hex (mode 1) on, the WINOP 21 title report is hex-encoded.
func TestTitleQueryHexEncodes(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Write([]byte("\x1b]2;ab\x07")) // title "ab" (set-hex off)
	s.Write([]byte("\x1b[>1t"))      // XTSMTITLE query-hex
	s.response = nil
	s.Write([]byte("\x1b[21t")) // WINOP 21 report window title
	if got, want := string(s.response), "\x1b]l6162\x1b\\"; got != want {
		t.Errorf("query-hex report = %q, want %q", got, want)
	}
}

// XTRMTITLE (CSI > Pm T) disables the listed title-mode features.
func TestTitleModesResetByXTRMTITLE(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[>0;1t"))      // set-hex + query-hex on
	s.Write([]byte("\x1b[>0;1T"))      // XTRMTITLE reset both
	s.Write([]byte("\x1b]2;6162\x07")) // literal now (set-hex off)
	if s.Title != "6162" {
		t.Errorf("after XTRMTITLE the title should be literal: got %q, want 6162", s.Title)
	}
}

// RIS resets the title modes to their default (all off); DECSTR leaves them.
func TestTitleModesResetByRIS(t *testing.T) {
	s := New(2, 10)
	s.Write([]byte("\x1b[>0t"))        // set-hex on
	s.Write([]byte("\x1bc"))           // RIS
	s.Write([]byte("\x1b]2;6162\x07")) // literal after RIS
	if s.Title != "6162" {
		t.Errorf("RIS should reset title modes: got %q, want 6162", s.Title)
	}
}

// TestWindowTitleDropsUnsafeRunes: the window title a program sets, which a
// tab shows when no name is pinned, holds no control, bidi control or line or
// paragraph separator, whether the payload is raw or hex (set-hex).
func TestWindowTitleDropsUnsafeRunes(t *testing.T) {
	cases := []struct{ name, seq, want string }{
		{"bidi override, OSC 2", "\x1b]2;fix\u202e build\x07", "fix build"},
		{"bidi isolate and mark, OSC 0", "\x1b]0;\u2066a\u2069\u200fb\x07", "ab"},
		{"line and paragraph separators, OSC 2", "\x1b]2;a\u2028b\u2029c\x07", "abc"},
		{"ordinary non-ASCII kept, OSC 2", "\x1b]2;caf\u00e9\u00a0\u4e2d\x07", "caf\u00e9\u00a0\u4e2d"},
		{"set-hex CR, LF and C1", "\x1b[>0t\x1b]2;610d0ac29b62\x07", "ab"},
		{"set-hex bidi override", "\x1b[>0t\x1b]2;61e280ae62\x07", "ab"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New(2, 10)
			s.Write([]byte(c.seq))
			if s.Title != c.want {
				t.Errorf("Title = %q, want %q", s.Title, c.want)
			}
		})
	}
}

// The title and icon label reports are gated: with AllowScreenReport off (the
// default) shown text cannot set a title that reads like a command and have the
// report put it at a shell prompt.
func TestTitleReportsGatedOff(t *testing.T) {
	cases := []struct{ name, set, query, wantOn string }{
		{"window title", "\x1b]2;echo hi\x07", "\x1b[21t", "\x1b]lecho hi\x1b\\"},
		{"icon label", "\x1b]1;echo hi\x07", "\x1b[20t", "\x1b]Lecho hi\x1b\\"},
		{"window title, query-hex", "\x1b[>1t\x1b]2;echo hi\x07", "\x1b[21t", "\x1b]l6563686f206869\x1b\\"},
		{"icon label, query-hex", "\x1b[>1t\x1b]1;echo hi\x07", "\x1b[20t", "\x1b]L6563686f206869\x1b\\"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New(2, 10)
			s.Write([]byte(c.set + c.query))
			if got := string(s.TakeResponse()); got != "" {
				t.Errorf("report with AllowScreenReport off = %q, want none", got)
			}
			s.AllowScreenReport = true
			s.Write([]byte(c.query))
			if got := string(s.TakeResponse()); got != c.wantOn {
				t.Errorf("report with AllowScreenReport on = %q, want %q", got, c.wantOn)
			}
		})
	}
}

// These answers are gated too. Shown text picks the digits of a color, and the
// slashes make the answer a path, which names a file in the directory a shell
// stands in. An answer in DCS form starts and ends with keys that a shell acts on
// (docs/security-model.md).
func TestAnswersThatActAtAPromptAreGatedOff(t *testing.T) {
	cases := []struct{ name, set, query, wantOn string }{
		{"palette", "\x1b]4;1;rgb:61/62/63\x07", "\x1b]4;1;?\x07", "\x1b]4;1;rgb:6161/6262/6363\x1b\\"},
		{"palette, default", "", "\x1b]4;1;?\x07", "\x1b]4;1;rgb:cccc/0404/0303\x1b\\"},
		{"special color through the palette", "\x1b]4;256;rgb:61/62/63\x07", "\x1b]4;256;?\x07", "\x1b]4;256;rgb:6161/6262/6363\x1b\\"},
		{"special color", "\x1b]5;0;rgb:61/62/63\x07", "\x1b]5;0;?\x07", "\x1b]5;0;rgb:6161/6262/6363\x1b\\"},
		{"foreground", "\x1b]10;rgb:61/62/63\x07", "\x1b]10;?\x07", "\x1b]10;rgb:6161/6262/6363\x1b\\"},
		{"background, default", "", "\x1b]11;?\x07", "\x1b]11;rgb:0000/0000/0000\x1b\\"},
		{"terminal name", "", "\x1b[>q", "\x1bP>|web-terminal-engine\x1b\\"},
		{"terminal name with a parameter", "", "\x1b[>0q", "\x1bP>|web-terminal-engine\x1b\\"},
		{"secondary device attributes", "", "\x1b[>c", "\x1b[>64;410;0c"},
		{"tertiary device attributes", "", "\x1b[=c", "\x1bP!|00000000\x1b\\"},
		{"macro checksum", "", "\x1b[?63;7n", "\x1bP7!~0000\x1b\\"},
		{"macro space", "", "\x1b[?62n", "\x1b[0*{"},
		{"setting", "\x1b[1m", "\x1bP$qm\x1b\\", "\x1bP1$r0;1m\x1b\\"},
		{"unknown setting", "", "\x1bP$qz\x1b\\", "\x1bP0$r\x1b\\"},
		{"unknown capability", "", "\x1bP+qfade\x1b\\", "\x1bP0+rfade\x1b\\"},
		{"color count", "", "\x1bP+q436f\x1b\\", "\x1bP1+r436f=323536\x1b\\"},
		{"last dynamic color", "\x1b]19;rgb:61/62/63\x07", "\x1b]19;?\x07", "\x1b]19;rgb:6161/6262/6363\x1b\\"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New(2, 10)
			s.Write([]byte(c.set + c.query))
			if got := string(s.TakeResponse()); got != "" {
				t.Errorf("answer with AllowScreenReport off = %q, want none", got)
			}
			s.AllowScreenReport = true
			s.Write([]byte(c.query))
			if got := string(s.TakeResponse()); got != c.wantOn {
				t.Errorf("answer with AllowScreenReport on = %q, want %q", got, c.wantOn)
			}
		})
	}
}

// A program can echo its input back. An answer that reads as a query would then
// be answered again without end.
func TestNoAnswerIsAQuery(t *testing.T) {
	queries := []string{
		"\x1b[c", "\x1b[>c", "\x1b[=c", "\x1b[>q", "\x1b[5n", "\x1b[6n", "\x1b[?6n", "\x1b[?15n", "\x1b[?25n",
		"\x1b[?26n", "\x1b[?55n", "\x1b[?56n", "\x1b[?62n", "\x1b[?63;1n", "\x1b[?75n", "\x1b[?85n", "\x1b[18t",
		"\x1b[19t", "\x1b[20t", "\x1b[21t", "\x1b[?2026$p", "\x1b[4$p", "\x1b[?u", "\x1b[1;0;1;1;1;1*y",
		"\x1bP$qm\x1b\\", "\x1bP$qz\x1b\\", "\x1bP+q436f\x1b\\", "\x1bP+qfade\x1b\\", "\x1b]4;1;?\x07",
		"\x1b]5;0;?\x07", "\x1b]10;?\x07", "\x1b]52;c;aGk=\x07\x1b]52;c;?\x07", "\x1b]7501;?\x07",
	}
	for _, q := range queries {
		s := New(2, 10)
		s.AllowScreenReport = true
		s.Write([]byte(q))
		answer := s.TakeResponse()
		if len(answer) == 0 {
			t.Errorf("no answer to %q", q)
		}
		s.Write(answer)
		if again := s.TakeResponse(); len(again) != 0 {
			t.Errorf("the answer %q to %q was answered with %q", answer, q, again)
		}
	}
}

// TestTitleReportStripsControlRunes verifies XTWINOPS 20/21 title/icon reports
// carry no unsafe rune on the query-hex-off (default, non-hex) path, for both
// the icon (WINOP 20) and window (WINOP 21) reports, whatever bytes a set-hex
// title carried. The report is injected into the PTY as input.
func TestTitleReportStripsControlRunes(t *testing.T) {
	cases := []struct {
		name, setSeq, report, want string
	}{
		{
			name:   "window title CR/LF stripped (WINOP 21)",
			setSeq: "\x1b]2;61620d0a63\x07", // hex "ab\r\nc": embedded CR+LF
			report: "\x1b[21t",
			want:   "\x1b]labc\x1b\\",
		},
		{
			name:   "icon label NUL/DEL/C1 stripped (WINOP 20)",
			setSeq: "\x1b]1;69007fc29b6e\x07", // hex "i" NUL DEL U+009B "n"
			report: "\x1b[20t",
			want:   "\x1b]Lin\x1b\\",
		},
		{
			// The C1 block's low end. Stripping starts at U+0080, not after it.
			name:   "C1 block start U+0080 stripped (WINOP 21)",
			setSeq: "\x1b]2;61c28062\x07", // hex "a" U+0080 "b"
			report: "\x1b[21t",
			want:   "\x1b]lab\x1b\\",
		},
		{
			// The C1 block's high end. Stripping still covers U+009F.
			name:   "C1 block end U+009F stripped (WINOP 21)",
			setSeq: "\x1b]2;61c29f62\x07", // hex "a" U+009F "b"
			report: "\x1b[21t",
			want:   "\x1b]lab\x1b\\",
		},
		{
			// One past the C1 block: NBSP is ordinary text and survives.
			name:   "U+00A0 above the C1 block is kept (WINOP 21)",
			setSeq: "\x1b]2;61c2a062\x07", // hex "a" U+00A0 "b"
			report: "\x1b[21t",
			want:   "\x1b]la\u00a0b\x1b\\",
		},
		{
			// A space is printable, not a control: a multi-word title must
			// report back with its spaces intact.
			name:   "a space in the title is kept (WINOP 21)",
			setSeq: "\x1b]2;612062\x07", // hex "a" SP "b"
			report: "\x1b[21t",
			want:   "\x1b]la b\x1b\\",
		},
		{
			// An invalid UTF-8 byte reports as U+FFFD, not as the raw byte.
			name:   "invalid UTF-8 byte reported as U+FFFD (WINOP 21)",
			setSeq: "\x1b]2;61ff62\x07", // hex "a" 0xFF "b"
			report: "\x1b[21t",
			want:   "\x1b]la\ufffdb\x1b\\",
		},
		{
			name:   "bidi controls stripped (WINOP 21)",
			setSeq: "\x1b]2;61e280aed89c62e281a9\x07", // hex "a" U+202E U+061C "b" U+2069
			report: "\x1b[21t",
			want:   "\x1b]lab\x1b\\",
		},
		{
			name:   "line and paragraph separators stripped (WINOP 21)",
			setSeq: "\x1b]2;61e280a862e280a9\x07", // hex "a" U+2028 "b" U+2029
			report: "\x1b[21t",
			want:   "\x1b]lab\x1b\\",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(2, 10)
			s.AllowScreenReport = true
			s.Write([]byte("\x1b[>0t")) // XTSMTITLE set-hex on (admits raw bytes)
			s.Write([]byte(tc.setSeq))
			s.response = nil
			s.Write([]byte(tc.report)) // query-hex off -> non-hex encodeTitle path
			if got := string(s.response); got != tc.want {
				t.Errorf("%s report = %q, want %q (control runes stripped)", tc.name, got, tc.want)
			}
		})
	}
}

// TestTitleReportStripsAssignedTitle: Screen.Title is exported and writable,
// so a host can store a title no OSC payload could carry; the report, which is
// PTY input, still holds no CR, LF or bidi control.
func TestTitleReportStripsAssignedTitle(t *testing.T) {
	s := New(2, 10)
	s.AllowScreenReport = true
	s.Title = "a\r\nb\u202ec"
	s.Write([]byte("\x1b[21t"))
	if got, want := string(s.response), "\x1b]labc\x1b\\"; got != want {
		t.Errorf("WINOP 21 report = %q, want %q", got, want)
	}
}
