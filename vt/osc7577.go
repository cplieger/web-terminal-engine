package vt

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// OSC 7577 limits, from the Program Resume Protocol rev 0.5
// (https://www.superlogical.com/rex/docs/build/program-resume), whose floors
// are 2048 bytes for the whole sequence and 64 argv elements.
const (
	// programResumeMaxBody is the longest body the parser verifies: the OSC
	// buffer holds maxOSCLen bytes, "7577;" included, and drops a longer
	// sequence unread, which the spec treats as a cut report.
	programResumeMaxBody = maxOSCLen - len("7577;")
	programResumeMaxArgs = 256
	// programResumeMaxCommand caps the decoded bytes of argv and cwd together
	// at the largest report body, an upper bound on what a report carries.
	programResumeMaxCommand = programResumeMaxBody
	// programResumeMaxQueued bounds the OSC payload bytes a Screen queues
	// between takes: a full OSC buffer carried into a Write plus a Write of
	// maxOSCLen bytes, so a caller taking after each such Write loses no body.
	programResumeMaxQueued = 2 * maxOSCLen
	programResumeMACLen    = 64
)

// ProgramResumeWindow is how far a report's time may sit from the terminal's
// clock, the Program Resume Protocol's SHOULD value for time. A report time
// kept for the per-pid ordering rule can be dropped once it is older than
// this, since it orders no report ParseProgramResume still lets through.
const ProgramResumeWindow = 60 * time.Second

// ProgramResumeVerdict is what the Program Resume Protocol makes of one report.
type ProgramResumeVerdict uint8

// The verdicts, as the spec defines them.
const (
	// ProgramResumeIgnored: the report has no effect at all. It failed the
	// mac or time check, so its sender is unknown.
	ProgramResumeIgnored ProgramResumeVerdict = iota
	// ProgramResumeRejected: the report passed the mac and time checks and
	// is refused; the terminal removes the records of its PID, if any.
	ProgramResumeRejected
	// ProgramResumeAccepted: the report stores or clears its PID's record.
	ProgramResumeAccepted
)

// ProgramResumeReport is one OSC 7577 report as ParseProgramResume reads it.
type ProgramResumeReport struct {
	// Reason names the rule an ignored or rejected report broke, in fixed
	// text that never quotes the report; "" when accepted.
	Reason string
	// Cwd is the decoded working directory; "" when absent or not accepted.
	Cwd string
	// Argv is the decoded resume command; nil for a clear or when not
	// accepted.
	Argv []string
	// Time is the report's time in Unix seconds; 0 when ignored.
	Time int64
	// PID is the owning process; 0 when ignored, or when a rejected report
	// has no usable pid.
	PID int
	// Clear is set on an accepted clear report.
	Clear bool
}

// ParseProgramResume verifies and reads one OSC 7577 report body (the bytes
// after "7577;"), in the spec's order: the mac against token, then time
// against now, then the strict grammar. An empty token verifies nothing, so
// every report is ignored. The token never appears in the result.
func ParseProgramResume(body, token string, now time.Time) (ProgramResumeReport, ProgramResumeVerdict) {
	signed, reason := verifyProgramResumeMAC(body, token)
	if reason != "" {
		return ProgramResumeReport{Reason: reason}, ProgramResumeIgnored
	}
	t, reason := programResumeTime(signed, now)
	if reason != "" {
		return ProgramResumeReport{Reason: reason}, ProgramResumeIgnored
	}
	var f programResumeFields
	for pair := range strings.SplitSeq(signed, ":") {
		f.add(pair)
	}
	rep := f.report()
	rep.Time = t
	if rep.Reason != "" {
		return rep, ProgramResumeRejected
	}
	return rep, ProgramResumeAccepted
}

// verifyProgramResumeMAC returns the signed part of body, everything before
// its final ":mac=", or the reason the report is ignored.
func verifyProgramResumeMAC(body, token string) (signed, reason string) {
	switch {
	case token == "":
		return "", "no token to verify against"
	case body == "?":
		return "", "reserved query body"
	case len(body) > programResumeMaxBody:
		return "", "report too long to verify"
	}
	i := strings.LastIndex(body, ":mac=")
	if i < 1 {
		return "", "mac missing or not last"
	}
	signed, mac := body[:i], body[i+len(":mac="):]
	if len(mac) != programResumeMACLen || !isLowerHex(mac) {
		return "", "mac missing or not last"
	}
	h := sha256.New()
	h.Write([]byte(signed))
	h.Write([]byte{':'})
	h.Write([]byte(token))
	want := hex.EncodeToString(h.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(mac)) != 1 {
		return "", "mac mismatch"
	}
	return signed, ""
}

// programResumeTime reads the first time pair of the signed part and checks
// it against now, or returns the reason the report is ignored.
func programResumeTime(signed string, now time.Time) (unix int64, reason string) {
	for pair := range strings.SplitSeq(signed, ":") {
		key, value, _ := strings.Cut(pair, "=")
		if key != "time" {
			continue
		}
		t, ok := parseProgramResumeNumber(value, math.MaxInt64)
		if !ok {
			return 0, "time malformed or too large"
		}
		n, window := now.Unix(), int64(ProgramResumeWindow/time.Second)
		if t < n-window || t > n+window {
			return 0, "time outside the window"
		}
		return t, ""
	}
	return 0, "time missing"
}

// parseProgramResumeNumber reads [1-9][0-9]* up to limit.
func parseProgramResumeNumber(v string, limit int64) (int64, bool) {
	if v == "" || v[0] == '0' || !isAllDigits(v) {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n > limit {
		return 0, false
	}
	return n, true
}

// programResumeFields gathers one report's pairs; reason holds the first rule
// a pair broke.
type programResumeFields struct {
	seen                  map[string]bool
	reason                string
	pid, argv, cwd, clear string
	need                  string
	pids                  int
	hasArgv, hasCwd       bool
	hasClear, hasNeed     bool
}

func (f *programResumeFields) fail(reason string) {
	if f.reason == "" {
		f.reason = reason
	}
}

// add records one key=value pair of the signed part.
func (f *programResumeFields) add(pair string) {
	key, value, ok := strings.Cut(pair, "=")
	if !ok || !isLowerWord(key) || !isProgramValue(value) {
		f.fail("malformed pair")
		return
	}
	if f.seen[key] {
		f.fail("repeated key")
	}
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	f.seen[key] = true
	switch key {
	case "pid":
		f.pid = value
		f.pids++
	case "argv":
		f.argv, f.hasArgv = value, true
	case "cwd":
		f.cwd, f.hasCwd = value, true
	case "clear":
		f.clear, f.hasClear = value, true
	case "need":
		f.need, f.hasNeed = value, true
	case "mac":
		f.fail("repeated key") // the final mac is the second one
	}
}

// report applies the key rules to the gathered pairs.
func (f *programResumeFields) report() ProgramResumeReport {
	rep := ProgramResumeReport{PID: f.owner()}
	switch {
	case f.hasArgv == f.hasClear:
		f.fail("not exactly one of argv and clear")
	case f.hasClear && f.clear != "1":
		f.fail("clear value not 1")
	}
	if f.hasNeed && !programResumeImplements(f.need) {
		f.fail("needs an unimplemented key")
	}
	argv, cwd := f.command()
	if f.reason != "" {
		rep.Reason = f.reason
		return rep
	}
	rep.Argv, rep.Cwd, rep.Clear = argv, cwd, f.hasClear
	return rep
}

// owner returns the report's pid, or 0 when it has no usable one: missing,
// malformed, past int32, or named twice.
func (f *programResumeFields) owner() int {
	switch f.pids {
	case 0:
		f.fail("pid missing")
	case 1:
		if pid, ok := parseProgramResumeNumber(f.pid, math.MaxInt32); ok {
			return int(pid)
		}
		f.fail("pid malformed or too large")
	}
	return 0
}

// command decodes argv and cwd once every earlier rule passed and checks
// them: a command against ValidProgramResumeCommand, a clear's cwd alone.
func (f *programResumeFields) command() (argv []string, cwd string) {
	if f.reason == "" && f.hasArgv {
		argv, f.reason = decodeProgramResumeArgv(f.argv)
	}
	if f.reason == "" && f.hasCwd {
		var ok bool
		// A present but empty cwd would pass below as an absent one.
		if cwd, ok = decodeProgramResumeBase64(f.cwd); !ok || cwd == "" {
			f.fail("cwd not base64 of a path")
		}
	}
	switch {
	case f.reason != "":
	case f.hasArgv && !ValidProgramResumeCommand(argv, cwd):
		f.fail("argv or cwd breaks the command rules")
	case f.hasClear && !validProgramResumeCwd(cwd):
		f.fail("cwd not an absolute path")
	}
	return argv, cwd
}

// programResumeImplements reports whether need is [a-z]+(,[a-z]+)* naming
// only keys this parser implements.
func programResumeImplements(need string) bool {
	for key := range strings.SplitSeq(need, ",") {
		switch key {
		case "pid", "time", "mac", "argv", "cwd", "clear", "need":
		default:
			return false
		}
	}
	return true
}

// decodeProgramResumeArgv decodes a comma-joined argv value, or returns the
// reason it is rejected.
func decodeProgramResumeArgv(v string) (argv []string, reason string) {
	n := strings.Count(v, ",") + 1
	if n > programResumeMaxArgs {
		return nil, "argv has too many elements"
	}
	argv = make([]string, 0, n)
	for el := range strings.SplitSeq(v, ",") {
		text, ok := decodeProgramResumeBase64(el)
		if !ok {
			return nil, "argv element not base64"
		}
		argv = append(argv, text)
	}
	return argv, ""
}

// decodeProgramResumeBase64 decodes standard base64, unpadded when it holds
// no "=" and correctly padded otherwise. The value set excludes the CR and LF
// the decoder would skip.
func decodeProgramResumeBase64(v string) (string, bool) {
	enc := base64.RawStdEncoding
	if strings.Contains(v, "=") {
		enc = base64.StdEncoding
	}
	b, err := enc.DecodeString(v)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// ValidProgramResumeCommand reports whether argv and cwd form a command an
// OSC 7577 record can hold: 1 to 256 elements and at most 4091 bytes in all,
// each valid UTF-8 with no C0, DEL or C1 control; a first element that is an
// absolute path, or a bare name that is not empty, holds no "/" and does not
// start with "-"; and a cwd that is "" (absent) or an absolute path.
func ValidProgramResumeCommand(argv []string, cwd string) bool {
	if len(argv) == 0 || len(argv) > programResumeMaxArgs || !validProgramResumeCwd(cwd) {
		return false
	}
	size := len(cwd)
	for _, a := range argv {
		size += len(a)
		if !isProgramResumeText(a) {
			return false
		}
	}
	first := argv[0]
	switch {
	case size > programResumeMaxCommand, first == "", first[0] == '-':
		return false
	case strings.Contains(first, "/"):
		return first[0] == '/'
	}
	return true
}

func validProgramResumeCwd(cwd string) bool {
	return cwd == "" || cwd[0] == '/' && isProgramResumeText(cwd)
}

// isProgramResumeText reports whether s is UTF-8 with no U+0000-001F, U+007F
// or U+0080-009F.
func isProgramResumeText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}

func isLowerWord(v string) bool {
	if v == "" {
		return false
	}
	for i := range len(v) {
		if v[i] < 'a' || v[i] > 'z' {
			return false
		}
	}
	return true
}

func isLowerHex(v string) bool {
	for i := range len(v) {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// handleOsc7577 queues one report body for TakeProgramResumeReports when the
// screen was built WithProgramResume(true), dropping the oldest bodies once
// the queue passes programResumeMaxQueued bytes.
func (s *Screen) handleOsc7577(data string, end byte) {
	if !s.programResume {
		return
	}
	if end == 0x1b {
		// The spec ignores a report cut short, so one ended by ESC waits for
		// the byte that makes the ESC an ST.
		s.resumeHeld = &data
		return
	}
	s.queueResumeReport(data)
}

// settleResumeReport settles the report held on an ESC with the byte after
// it: only "\\" completes ST, and any other byte ends the report unread.
func (s *Screen) settleResumeReport(b byte) {
	if s.resumeHeld != nil {
		s.confirmResumeReport(b)
	}
}

func (s *Screen) confirmResumeReport(b byte) {
	held := *s.resumeHeld
	s.resumeHeld = nil
	if b == '\\' {
		s.queueResumeReport(held)
	}
}

func (s *Screen) queueResumeReport(data string) {
	s.resumeReports = append(s.resumeReports, data)
	s.resumeQueued += osc7577Payload(data)
	for s.resumeQueued > programResumeMaxQueued {
		s.resumeQueued -= osc7577Payload(s.resumeReports[0])
		s.resumeReports = s.resumeReports[1:]
	}
}

// osc7577Payload is the OSC buffer bytes body took, so an empty body still
// counts against the queue bound.
func osc7577Payload(body string) int { return len("7577;") + len(body) }

// WithProgramResume makes the screen queue each OSC 7577 report body for
// TakeProgramResumeReports. Off by default: the screen holds no token, so it
// only carries the bodies to the caller that verifies them.
func WithProgramResume(on bool) Option {
	return func(s *Screen) { s.programResume = on }
}

// TakeProgramResumeReports returns the OSC 7577 report bodies queued since the
// last take, oldest first, and clears the queue. A caller that takes after
// every Write of at most 4096 bytes gets every body; with longer gaps the
// oldest bodies are dropped. No escape sequence, RIS included, removes a
// queued body.
func (s *Screen) TakeProgramResumeReports() []string {
	r := s.resumeReports
	s.resumeReports, s.resumeQueued = nil, 0
	return r
}
