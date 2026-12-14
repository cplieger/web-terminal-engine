package vt

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/cplieger/go/textsafe"
)

// decodeTitle applies the XTSMTITLE set-mode to an incoming OSC 0/1/2 title
// payload: when set-hex (mode 0) is active the payload is a hex-encoded byte
// string (xterm), decoded here; otherwise it is used verbatim. Invalid hex
// falls back to the raw string so a malformed sequence can't blank the title.
// Either way the title goes through stripUnsafeRunes, so a stored title is fit
// for a tab label.
func (s *Screen) decodeTitle(data string) string {
	if !s.titleSetHex {
		return stripUnsafeRunes(data)
	}
	if b, err := hex.DecodeString(data); err == nil {
		return stripUnsafeRunes(string(b))
	}
	return stripUnsafeRunes(data)
}

// encodeTitle applies the XTSMTITLE query-mode to a title reported by
// XTWINOPS 20/21: when query-hex (mode 1) is active the label is hex-encoded
// (xterm); otherwise it is reported through stripUnsafeRunes. decodeTitle
// already strips what OSC stores, but Screen.Title is exported and writable,
// and the report is PTY input: an embedded CR/LF would inject a command line.
func (s *Screen) encodeTitle(title string) string {
	if s.titleQueryHex {
		return hex.EncodeToString([]byte(title))
	}
	return stripUnsafeRunes(title)
}

// stripUnsafeRunes drops every rune textsafe.IsUnsafeSingleLine refuses from a
// title or from a string that will be echoed back into the PTY as input.
// Invalid UTF-8 becomes U+FFFD.
func stripUnsafeRunes(t string) string {
	return strings.Map(func(r rune) rune {
		if textsafe.IsUnsafeSingleLine(r) {
			return -1
		}
		return r
	}, t)
}

// oscPut buffers one OSC payload byte. Every OSC stops at maxOSCLen except
// OSC 52, which may grow to MaxOSC52Len; the command is checked once, at the
// generic cap, by the same rule dispatchOsc applies.
func (s *Screen) oscPut(b byte) {
	switch n := len(s.oscBuf); {
	case s.oscOverflow:
	case n < maxOSCLen, s.oscClipboard && n < MaxOSC52Len:
		s.oscBuf = append(s.oscBuf, b)
	case n == maxOSCLen && oscCommand(s.oscBuf) == 52:
		s.oscClipboard = true
		s.oscBuf = append(s.oscBuf, b)
	default:
		s.oscOverflow = true
	}
}

// resetOscBuf empties the OSC buffer and frees one an OSC 52 grew past
// maxOSCLen, so a terminal does not keep a megabyte for its life after one copy.
func (s *Screen) resetOscBuf() {
	if cap(s.oscBuf) > maxOSCLen {
		s.oscBuf = nil
		return
	}
	s.oscBuf = s.oscBuf[:0]
}

// oscCommand returns the numeric OSC command of an OSC payload, or -1 when it
// runs none. The command is the field before the first ';'. An empty one
// before ';' is xterm's omitted Ps, OSC 0 (misc.c do_osc); any other that is
// not a plain decimal below 2^31 runs nothing, so "2x;t" or a wrapping id
// cannot run OSC 2.
func oscCommand(payload []byte) int {
	cmd, _, hasSep := bytes.Cut(payload, []byte{';'})
	if len(cmd) == 0 && hasSep {
		return 0
	}
	n, err := strconv.ParseUint(string(cmd), 10, 31)
	if err != nil {
		return -1
	}
	return int(n)
}

// dispatchOsc processes the buffered OSC payload and resets the buffer; end
// is the byte that ended it, BEL or the ESC of a terminator. A payload over
// its cap is dropped whole: its cut prefix would apply a different value,
// such as a shorter clipboard text or another link target. An OSC 52 over
// MaxOSC52Len is refused instead, so the client can say so.
//
//nolint:gocyclo // flat dispatch over the OSC command ids
func (s *Screen) dispatchOsc(end byte) {
	payload := s.oscBuf
	s.resetOscBuf()

	if s.oscOverflow {
		if s.oscClipboard {
			s.pendingClipboard = nil
			s.clipboardRefused = true
		}
		return
	}

	id := oscCommand(payload)
	if id < 0 {
		return
	}
	_, rest, _ := bytes.Cut(payload, []byte{';'})
	data := string(rest)

	switch id {
	case 0:
		title := s.decodeTitle(data)
		s.Title = title
		s.iconTitle = title
	case 2:
		s.Title = s.decodeTitle(data)
	case 1:
		// Tracked separately from the window title so XTWINOPS 20 (report icon
		// label) round-trips; not sent to the client, which shows the title.
		s.iconTitle = s.decodeTitle(data)
	case 8:
		s.handleOsc8(data)
	case 4:
		// Resolved server-side (colorToWire), so an override reaches the
		// client through the normal RGB runs.
		s.handleOscPalette(data)
	case 5:
		s.handleOscSpecialColor(data)
	case 10, 11, 12, 13, 14, 15, 16, 17, 18, 19:
		s.handleOscColor(id, data)
	case 9:
		// ConEmu subcommand form (numeric first field); subcommand 4 is progress,
		// captured into Progress/ProgressValue. See handleOsc9.
		s.handleOsc9(data)
	case 52:
		// Query is denied by default — letting a remote app read the clipboard
		// is a data-exfiltration risk most terminals disable.
		s.handleOsc52(data)
	case 104:
		s.handleOscPaletteReset(data)
	case 105:
		s.handleSpecialColorReset(data)
	case 133:
		// Only mark A, a shell prompt starting, acts: it ends OSC 7501 work.
		if mark, _, _ := strings.Cut(data, ";"); mark == "A" {
			s.program.apply(&programChange{event: programEventPrompt})
		}
	case 7501:
		s.handleOsc7501(data)
	case 7577:
		s.handleOsc7577(data, end)
	case 110, 111, 112, 113, 114, 115, 116, 117, 118, 119:
		// OSC 11x resets OSC 1x (slot id-100) by dropping its stored override.
		if s.dynColors != nil {
			delete(s.dynColors, id-100)
		}
	default:
	}
}

// maxNotificationLen caps a captured OSC 9 notification message (in runes) so a
// hostile or runaway program cannot grow the stored string without bound.
const maxNotificationLen = 256

// handleOsc9 captures a message into Notification, sanitized and clamped, or
// handles ConEmu subcommand 4 as progress. A purely numeric first field is a
// subcommand, so "4 files changed" is text while a bare "4" stops the bar.
func (s *Screen) handleOsc9(data string) {
	if data == "" {
		return
	}
	head, rest, hasFields := strings.Cut(data, ";")
	if isAllDigits(head) {
		if head == "4" {
			s.setProgress(rest, hasFields)
		}
		// Other ConEmu subcommands (9;7 run process, 9;6 GUI macro, 9;2 message
		// box) are remote-execution/UI-hijack primitives; ignored deliberately.
		return
	}
	msg := sanitizeNotification(data)
	if msg == "" {
		return
	}
	s.Notification = msg
	s.NotificationSeq = s.nextStatusSeq()
}

// nextStatusSeq draws the next number of the counter NotificationSeq and
// ProgramReportSeq share.
func (s *Screen) nextStatusSeq() uint64 {
	return max(s.NotificationSeq, s.program.seq) + 1
}

// OSC 9;4 progress states, and the marker for an absent percentage. State 1
// (determinate value) has no constant because no branch tests for it: it is
// covered by the range check plus the "requires pr" default in progressPercent.
const (
	progressAbsent             = -1 // no percentage reported (ProgressValue) / no state seen (Progress)
	progressStateClear         = 0  // stop / clear the progress bar; pr n/a
	progressStateError         = 2  // error state; pr optional (omitted = indeterminate error)
	progressStateIndeterminate = 3  // indeterminate, animates; pr n/a
	progressStatePaused        = 4  // paused (ConEmu, iTerm2; Windows Terminal draws it as a warning); pr optional
	progressPercentMax         = 100
)

// setProgress records a ConEmu/iTerm2 OSC 9;4 progress report from the payload
// following "4" ("st", "st;pr", or nothing at all). hasFields tells the
// abbreviated form (stops the bar) from a malformed "9;4;". No spec defines
// malformed input: an unparseable field keeps the previous state, pr is clamped
// to 0-100, and extra fields are ignored.
func (s *Screen) setProgress(rest string, hasFields bool) {
	if !hasFields {
		// Abbreviated form: no state field at all means stop the progress bar.
		s.Progress = progressStateClear
		s.ProgressValue = progressAbsent
		return
	}
	fields := strings.Split(rest, ";")
	st, err := strconv.Atoi(fields[0])
	if err != nil || st < progressStateClear || st > progressStatePaused {
		return // unparseable or out-of-range state: ignore, leave Progress alone
	}
	value, ok := progressPercent(st, fields, s.ProgressValue)
	if !ok {
		return // malformed pr for this state: ignore the whole sequence
	}
	s.Progress = st
	s.ProgressValue = value
}

// progressPercent resolves the percentage an OSC 9;4 payload reports for state
// st, given the ';'-split fields after the subcommand (fields[0] is st) and the
// currently stored percentage. It returns the value to store and whether the
// sequence is well-formed; !ok means the caller must leave the previous state
// untouched.
func progressPercent(st int, fields []string, current int) (int, bool) {
	if st == progressStateClear || st == progressStateIndeterminate {
		// pr is n/a for these states, so a stray one is not retained.
		return progressAbsent, true
	}
	if len(fields) < 2 {
		// pr omitted. A pause keeps the current percentage (iTerm2); with none
		// stored it stays absent, where iTerm2 draws a 10% minimum. The error
		// state's indeterminate form carries none; state 1 requires one.
		if st == progressStatePaused {
			return current, true
		}
		return progressAbsent, st == progressStateError
	}
	pr, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false // present but not a number at all: refuse to guess
	}
	return min(max(pr, 0), progressPercentMax), true
}

// isAllDigits reports whether s is non-empty and every byte is an ASCII digit.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// sanitizeNotification drops every rune of textsafe's unsafe classes — C0
// controls (newlines included) + DEL, C1 controls, Bidi_Control (Trojan-Source
// reordering), and U+2028/U+2029 (JS line terminators) — from an OSC 9 message
// and clamps it to maxNotificationLen runes, so the stored text is safe to
// place in a struct field, a log line, or a status event.
func sanitizeNotification(data string) string {
	var b strings.Builder
	n := 0
	for _, r := range data {
		if n >= maxNotificationLen {
			break
		}
		if textsafe.IsUnsafeSingleLine(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// handleOscPalette implements OSC 4: one or more "index ; spec" pairs. A spec
// of "?" queries the current color (answered as OSC 4 ; index ; rgb:.. ST); any
// other spec sets an override for that palette index. A set marks the palette
// changed so the handler forces a repaint (already-drawn cells re-resolve).
func (s *Screen) handleOscPalette(data string) {
	parts := strings.Split(data, ";")
	for i := 0; i+1 < len(parts); i += 2 {
		idx, err := strconv.Atoi(parts[i])
		if err != nil || idx < 0 || idx > maxSpecialColorIndex {
			continue
		}
		spec := parts[i+1]
		// Indices 256+ address the special colors (bold/underline/etc.), which
		// don't drive rendering here — they only round-trip through set/query.
		if idx >= specialColorBase {
			s.setOrQuerySpecialColor(4, idx, idx, spec)
			continue
		}
		if spec == "?" {
			rgb := s.colorToWire(Color{Type: 2, Val: uint8(idx)})
			r, g, b := rgbChannels(rgb)
			s.response = fmt.Appendf(s.response, "\x1b]4;%d;rgb:%02x%02x/%02x%02x/%02x%02x\x1b\\",
				idx, r, r, g, g, b, b)
			continue
		}
		rgb, ok := parseXColor(spec)
		if !ok {
			continue
		}
		if s.paletteOverride == nil {
			s.paletteOverride = make(map[uint8]int32)
		}
		s.paletteOverride[uint8(idx)] = rgb
		s.paletteChanged = true
	}
}

// Special colors (xterm OSC 5 / OSC 4 index >= 256) are the bold, underline,
// blink, reverse, and italic color registers. They live above the 256-color
// palette; the engine tracks them only for the OSC set/query round-trip (they
// don't affect rendering, which follows the client theme).
const (
	specialColorBase     = 256
	maxSpecialColorIndex = 263 // 8 registers: base .. base+7
)

// handleOscSpecialColor implements OSC 5: each "k ; spec" pair addresses special
// color k (== OSC 4 index 256+k). A "?" spec queries; any other sets.
func (s *Screen) handleOscSpecialColor(data string) {
	parts := strings.Split(data, ";")
	for i := 0; i+1 < len(parts); i += 2 {
		k, err := strconv.Atoi(parts[i])
		if err != nil || k < 0 || k > maxSpecialColorIndex-specialColorBase {
			continue
		}
		s.setOrQuerySpecialColor(5, k, specialColorBase+k, parts[i+1])
	}
}

// setOrQuerySpecialColor sets (or, for spec=="?", reports) special color at the
// given internal index. num is the number echoed in the reply and osc is the
// OSC id to echo (4 or 5), so the same register is addressable either way.
func (s *Screen) setOrQuerySpecialColor(osc, num, idx int, spec string) {
	if spec == "?" {
		r, g, b := rgbChannels(s.specialColorRGB(idx))
		s.response = fmt.Appendf(s.response, "\x1b]%d;%d;rgb:%02x%02x/%02x%02x/%02x%02x\x1b\\",
			osc, num, r, r, g, g, b, b)
		return
	}
	rgb, ok := parseXColor(spec)
	if !ok {
		return
	}
	if s.specialColors == nil {
		s.specialColors = make(map[int]int32)
	}
	s.specialColors[idx] = rgb
}

// specialColorRGB returns the override RGB for a special-color index, or black
// (the unset default) when none is set.
func (s *Screen) specialColorRGB(idx int) int32 {
	if c, ok := s.specialColors[idx]; ok {
		return c
	}
	return 0
}

// rgbChannels splits a packed 0xRRGGBB color into its 8-bit red, green, and
// blue components.
func rgbChannels(rgb int32) (r, g, b byte) {
	return byte(rgb >> 16), byte(rgb >> 8), byte(rgb) //nolint:gosec // the low 24 bits are an RGB triple
}

// handleSpecialColorReset implements OSC 105: with no data reset every special
// color, else reset the listed ones (OSC 5 numbering).
func (s *Screen) handleSpecialColorReset(data string) {
	if s.specialColors == nil {
		return
	}
	if data == "" {
		s.specialColors = nil
		return
	}
	for p := range strings.SplitSeq(data, ";") {
		k, err := strconv.Atoi(p)
		if err != nil || k < 0 || k > maxSpecialColorIndex-specialColorBase {
			continue
		}
		delete(s.specialColors, specialColorBase+k)
	}
}

// handleOscPaletteReset implements OSC 104: with no data reset the whole
// palette, else reset the listed indices. Only marks the palette changed if an
// override was actually removed.
func (s *Screen) handleOscPaletteReset(data string) {
	if s.paletteOverride == nil {
		return
	}
	if data == "" {
		s.paletteOverride = nil
		s.paletteChanged = true
		return
	}
	for p := range strings.SplitSeq(data, ";") {
		idx, err := strconv.Atoi(p)
		if err != nil || idx < 0 || idx > 255 {
			continue
		}
		if _, ok := s.paletteOverride[uint8(idx)]; ok {
			delete(s.paletteOverride, uint8(idx))
			s.paletteChanged = true
		}
	}
}

// handleOsc52 implements OSC 52 clipboard manipulation. Payload is
// "<targets>;<data>" where data is base64 (set), "?" (query), or neither
// (clear). SET decodes the text into the session selection buffer, drained by
// TakeClipboard for the handler to push to the browser clipboard. QUERY
// reports that buffer back base64-encoded, but only when AllowScreenReport is
// enabled (the same gate as DECRQCRA): the reply is injected into the PTY as
// input, and clipboard read-back is a data-exfiltration vector, so production
// silently ignores the query.
func (s *Screen) handleOsc52(data string) {
	targets, payload, ok := strings.Cut(data, ";")
	if !ok {
		return
	}
	if payload == "?" {
		if !s.AllowScreenReport {
			return
		}
		// Reply with the target list the request used; an empty request list
		// means the configurable primary/clipboard selection, reported as "s0"
		// (xterm's default), matching the first-selection-found rule.
		if targets == "" {
			targets = "s0"
		}
		enc := base64.StdEncoding.EncodeToString(s.selectionData)
		// Strip unsafe runes from the echoed target list: the reply is injected
		// into the PTY as input, so a CR/LF in an attacker-set target would
		// inject a command line (same hardening as encodeTitle / XTGETTCAP).
		s.response = fmt.Appendf(s.response, "\x1b]52;%s;%s\x1b\\", stripUnsafeRunes(targets), enc)
		return
	}
	// A base64 payload sets the selection (and pushes it to the browser
	// clipboard); anything else — an empty or non-base64 payload — clears it,
	// per xterm's "neither a base64 string nor ?" rule.
	if decoded, ok := decodeBase64Lenient(payload); ok && len(decoded) > 0 {
		s.selectionData = decoded
		s.pendingClipboard = decoded
		s.clipboardRefused = false
		return
	}
	s.selectionData = nil
}

// decodeBase64Lenient decodes an OSC 52 payload, ignoring any bytes outside the
// base64 alphabet before decoding. This matches xterm (and RFC 2045, which says
// a decoder must ignore characters not in the alphabet, e.g. the line breaks
// long base64 is often wrapped at) and tolerates stray bytes such as the
// trailing quote the esctest harness appends via a repr() quirk. Tries padded
// StdEncoding first, then unpadded RawStdEncoding.
func decodeBase64Lenient(payload string) ([]byte, bool) {
	var b strings.Builder
	b.Grow(len(payload))
	for i := range len(payload) {
		switch c := payload[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '+', c == '/', c == '=':
			b.WriteByte(c)
		}
	}
	cleaned := b.String()
	if decoded, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return decoded, true
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(cleaned, "=")); err == nil {
		return decoded, true
	}
	return nil, false
}

// parseXColor parses an X11 color spec into 0xRRGGBB. Supports the two forms
// terminals emit: "rgb:h/h/h" (1-4 hex digits per channel, scaled to 8-bit)
// and "#RGB" / "#RRGGBB" / "#RRRGGGBBB" / "#RRRRGGGGBBBB".
//
//nolint:gocognit // two flat prefix-keyed parse branches (rgb: and #hex)
func parseXColor(spec string) (int32, bool) {
	switch {
	case strings.HasPrefix(spec, "rgb:"):
		comps := strings.Split(spec[4:], "/")
		if len(comps) != 3 {
			return 0, false
		}
		var out int32
		for _, cstr := range comps {
			v, ok := scaleHexTo8(cstr)
			if !ok {
				return 0, false
			}
			out = out<<8 | int32(v)
		}
		return out, true
	case strings.HasPrefix(spec, "#"):
		// X11 "#" form: each channel's digits are the HIGH-order bits of a
		// 16-bit value (left-justified), NOT proportionally scaled. #f -> 0xf000
		// -> 0xf0; #fff and #f000 also -> 0xf0. (Contrast rgb:, which scales.)
		h := spec[1:]
		if h == "" || len(h) > 12 || len(h)%3 != 0 {
			return 0, false
		}
		n := len(h) / 3
		var out int32
		for c := range 3 {
			v, ok := leftJustifyHexTo8(h[c*n : c*n+n])
			if !ok {
				return 0, false
			}
			out = out<<8 | int32(v)
		}
		return out, true
	}
	return 0, false
}

// leftJustifyHexTo8 parses a 1-4 digit hex component the X11 "#" way: the value
// is placed in the high bits of a 16-bit field, and the top 8 bits are taken.
func leftJustifyHexTo8(h string) (uint8, bool) {
	if len(h) < 1 || len(h) > 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return 0, false
	}
	v16 := v << (16 - 4*uint(len(h)))
	return uint8((v16 >> 8) & 0xff), true
}

// scaleHexTo8 parses a 1-4 digit hex component and scales it to 8-bit: an
// n-digit value V represents V/(16^n - 1) of full scale.
func scaleHexTo8(h string) (uint8, bool) {
	if len(h) < 1 || len(h) > 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return 0, false
	}
	maxv := uint64(1)<<(4*len(h)) - 1
	scaled := (v*255 + maxv/2) / maxv
	return uint8(scaled), true // #nosec G115 -- scaled <= 255
}

// handleOscColor handles OSC 10/11/12 default-color set and query. A "?" spec
// queries the slot; a non-"?" spec is stored in dynColors so a later query (and
// the OSC 11x reset) round-trips it. A set is NOT propagated to the client
// renderer, which this VT does not drive. Answering the query from the Theme keeps apps
// that probe the background for light/dark detection (or block waiting for a
// reply) from stalling or guessing the wrong theme.
func (s *Screen) handleOscColor(id int, data string) {
	// One or more specs; each advances to the next dynamic-color slot (xterm:
	// OSC 10 with N specs sets colors 10, 11, …). "?" queries the slot's color.
	for i, spec := range strings.Split(data, ";") {
		slot := id + i
		if slot > 19 {
			break
		}
		if spec == "?" {
			r, g, b := rgbChannels(s.dynColor(slot))
			// xterm reports 16-bit-per-channel; duplicate each 8-bit value.
			s.response = fmt.Appendf(s.response, "\x1b]%d;rgb:%02x%02x/%02x%02x/%02x%02x\x1b\\",
				slot, r, r, g, g, b, b)
			continue
		}
		rgb, ok := parseXColor(spec)
		if !ok {
			continue
		}
		if s.dynColors == nil {
			s.dynColors = make(map[int]int32)
		}
		s.dynColors[slot] = rgb
	}
}

// dynColor returns the current OSC 10-19 color for a slot, falling back to the
// configured theme default when no override is set.
func (s *Screen) dynColor(slot int) int32 {
	if c, ok := s.dynColors[slot]; ok {
		return c
	}
	switch slot {
	case 11, 14, 16, 17: // background, mouse-bg, Tektronix-bg, highlight-bg
		return s.theme.Background
	case 12: // text cursor color
		return s.theme.Cursor
	default: // 10 fg, 13 mouse-fg, 15/18 Tek, 19 highlight-fg
		return s.theme.Foreground
	}
}

// handleOsc8 sets or clears the pen's hyperlink from an OSC 8 payload (the
// bytes after "8;").
//
// Format: params;URI — params may contain id=... separated by ':'. An empty URI
// closes the current hyperlink.
//
// A payload with no second semicolon is malformed and ignored, keeping the
// pen's link, as ghostty does, so one corrupt byte cannot end a link mid-label.
func (s *Screen) handleOsc8(data string) {
	// Split on first ';' to separate params from URI.
	_, uri, ok := strings.Cut(data, ";")
	if !ok {
		return
	}
	// Empty URI closes the hyperlink; non-empty sets it.
	s.hyperlink = uri
}
