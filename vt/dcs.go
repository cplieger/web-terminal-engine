package vt

import (
	"fmt"
	"strconv"
)

// dcsHook is called on entry to DcsPassthrough, and routes to the handler.
func (s *Screen) dcsHook(finalByte byte) {
	s.dcsOverflow = false
	switch {
	case s.numInterm == 1 && s.pIntermed[0] == '$' && finalByte == 'q':
		s.dcsFunc = dcsDecrqss
		s.dcsBuf = s.dcsBuf[:0]
	case s.numInterm == 1 && s.pIntermed[0] == '+' && finalByte == 'q':
		s.dcsFunc = dcsXTGetTcap
		s.dcsBuf = s.dcsBuf[:0]
	default:
		s.dcsFunc = dcsIgnored
	}
}

// dcsPut receives data bytes during DcsPassthrough.
func (s *Screen) dcsPut(b byte) {
	switch s.dcsFunc {
	case dcsDecrqss, dcsXTGetTcap:
		if len(s.dcsBuf) < maxDCSLen {
			s.dcsBuf = append(s.dcsBuf, b)
		} else {
			s.dcsOverflow = true
		}
	case dcsNone, dcsIgnored:
	}
}

// dcsUnhook dispatches a DCS on a non-cancel transition out of DcsPassthrough;
// CAN and SUB abort without calling it. Data longer than maxDCSLen is dropped
// unanswered, as its cut prefix is a query the app never sent, such as a
// shorter XTGETTCAP name.
func (s *Screen) dcsUnhook() {
	if !s.dcsOverflow {
		switch s.dcsFunc {
		case dcsDecrqss:
			s.handleDecrqss(s.dcsBuf)
		case dcsXTGetTcap:
			s.handleXTGetTcap(s.dcsBuf)
		case dcsNone, dcsIgnored:
		}
	}
	s.dcsFunc = dcsNone
}

// reportDCS queues a DCS answer, only with AllowScreenReport. At a shell prompt
// its first two bytes, ESC P, are a key that recalls or pastes a line, and its
// last two, ESC \, complete a file name in vi mode, so a few of these answers
// in a row can spell and run a program from the current directory.
func (s *Screen) reportDCS(format string, args ...any) {
	if s.AllowScreenReport {
		s.response = fmt.Appendf(s.response, "\x1bP"+format+"\x1b\\", args...)
	}
}

// handleXTGetTcap answers XTGETTCAP (DCS + q <names> ST), the terminfo/termcap
// capability query. Names are hex-encoded and ';'-separated. We answer the one
// capability an app needs to size its palette — "Co"/"colors" (the number of
// colors) → 256 — and reply "invalid" (DCS 0 + r <name> ST) for everything
// else, so a probing app falls back to its terminfo database. This narrow
// answer is what lets a color-count query resolve to 256; broader terminfo
// modeling is intentionally out of scope.
func (s *Screen) handleXTGetTcap(query []byte) {
	for _, part := range splitSemis(string(query)) {
		name := decodeHexString(part)
		if name == "" {
			// Malformed (non-hex) capability name. XTGETTCAP names are hex
			// per the spec, so echoing the raw bytes back would inject
			// attacker-controlled control runes (CR/LF) into the PTY as
			// input. Skip it.
			continue
		}
		if name == "Co" || name == "colors" {
			// Reply value is the hex encoding of the decimal string "256".
			s.reportDCS("1+r%s=%s", part, encodeHexString("256"))
			continue
		}
		s.reportDCS("0+r%s", part)
	}
}

// splitSemis splits a ';'-separated string, returning nil for empty input.
func splitSemis(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := range len(s) {
		if s[i] == ';' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// decodeHexString decodes a hex-encoded byte string (e.g. "436F" -> "Co"),
// returning "" on malformed input.
func decodeHexString(h string) string {
	if len(h)%2 != 0 {
		return ""
	}
	b := make([]byte, 0, len(h)/2)
	for i := 0; i < len(h); i += 2 {
		v, err := strconv.ParseUint(h[i:i+2], 16, 8)
		if err != nil {
			return ""
		}
		b = append(b, byte(v))
	}
	return string(b)
}

// encodeHexString hex-encodes a string (e.g. "256" -> "323536"), matching the
// XTGETTCAP reply format.
func encodeHexString(s string) string {
	const hexdigits = "0123456789ABCDEF"
	out := make([]byte, 0, len(s)*2)
	for i := range len(s) {
		out = append(out, hexdigits[s[i]>>4], hexdigits[s[i]&0xf])
	}
	return string(out)
}

// handleDecrqss answers a DECRQSS query through reportDCS:
// valid → DCS 1 $ r <data> ST; invalid → DCS 0 $ r ST.
//
//nolint:gocyclo // flat DECRQSS selector dispatch (one status string per selector)
func (s *Screen) handleDecrqss(query []byte) {
	q := string(query)
	switch q {
	case "m": // SGR
		data := sgrParamsString(s.style)
		s.reportDCS("1$r%sm", data)
	case "r": // DECSTBM (scroll region)
		top := s.scrollTop + 1
		bottom := s.scrollBottom + 1
		s.reportDCS("1$r%d;%dr", top, bottom)
	case " q": // DECSCUSR (cursor style)
		s.reportDCS("1$r%d q", s.CursorStyle)
	case "\"q": // DECSCA (character protection) — report current attribute
		ps := 0
		if s.curProtected {
			ps = 1
		}
		s.reportDCS("1$r%d\"q", ps)
	case "\"p": // DECSCL (conformance level) — report the tracked level
		level := s.conformanceLevel
		if level == 0 {
			level = 65
		}
		s.reportDCS("1$r%d;1\"p", level)
	case "s": // DECSLRM (left/right margins) — report the active margins
		s.reportDCS("1$r%d;%ds", s.leftBound()+1, s.rightBound()+1)
	case "t": // DECSLPP (lines per page) — report the tracked value, else the height
		lpp := s.linesPerPage
		if lpp == 0 {
			lpp = s.Height
		}
		s.reportDCS("1$r%dt", lpp)
	case "*|": // DECSNLS (lines per screen) — report the tracked value, else the height
		lps := s.linesPerScreen
		if lps == 0 {
			lps = s.Height
		}
		s.reportDCS("1$r%d*|", lps)
	case "*x": // DECSACE (attribute change extent) — not tracked; report default
		s.reportDCS("1$r0*x")
	case "$}": // DECSASD (active status display) — main display (0)
		s.reportDCS("1$r0$}")
	case "$~": // DECSSDT (status display type) — none (0)
		s.reportDCS("1$r0$~")
	default:
		s.reportDCS("0$r")
	}
}
