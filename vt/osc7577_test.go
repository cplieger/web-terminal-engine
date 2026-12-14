package vt

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// OSC 7577 (Program Resume Protocol rev 0.5) conformance tests:
// https://www.superlogical.com/rex/docs/build/program-resume

// The spec's example token and the time its example reports carry.
const resumeSpecToken = "dummy-token-replace-me"

var resumeSpecNow = time.Unix(1795543200, 0)

// signResume appends the mac of signed under token, as a reporting program
// computes it.
func signResume(signed, token string) string {
	sum := sha256.Sum256([]byte(signed + ":" + token))
	return signed + ":mac=" + hex.EncodeToString(sum[:])
}

func TestParseProgramResumeSpecExamples(t *testing.T) {
	cases := []struct {
		name string
		body string
		want ProgramResumeReport
	}{
		{
			"session file",
			"pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt:mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b", // gitleaks:allow
			ProgramResumeReport{PID: 74877, Time: 1795543200, Argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"}},
		},
		{
			"clear",
			"pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93", // gitleaks:allow
			ProgramResumeReport{PID: 74877, Time: 1795543200, Clear: true},
		},
		{
			"working directory",
			"pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==:mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1", // gitleaks:allow
			ProgramResumeReport{PID: 74877, Time: 1795543200, Argv: []string{"lazygit"}, Cwd: "/home/user/src/project"},
		},
		{
			"wrapper",
			"pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94:mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65", // gitleaks:allow
			ProgramResumeReport{PID: 90412, Time: 1795543200, Argv: []string{"resume-wrap", "ssh", "devbox"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			signed, _, _ := strings.Cut(c.body, ":mac=")
			if got := signResume(signed, resumeSpecToken); got != c.body {
				t.Fatalf("signResume = %q, want the spec's %q", got, c.body)
			}
			got, verdict := ParseProgramResume(c.body, resumeSpecToken, resumeSpecNow)
			if verdict != ProgramResumeAccepted {
				t.Fatalf("verdict = %d (%s), want accepted", verdict, got.Reason)
			}
			assertResumeReport(t, got, c.want)
		})
	}
}

func assertResumeReport(t *testing.T, got, want ProgramResumeReport) {
	t.Helper()
	if !slices.Equal(got.Argv, want.Argv) || got.Cwd != want.Cwd || got.PID != want.PID ||
		got.Time != want.Time || got.Clear != want.Clear {
		t.Errorf("report = %+v, want %+v", got, want)
	}
}

// TestParseProgramResumeVerdicts covers the spec's invalid-report table, then
// the grammar and limit rules around it. T is resumeSpecNow; M is the right
// mac of the pairs before it.
func TestParseProgramResumeVerdicts(t *testing.T) {
	now := strconv.FormatInt(resumeSpecNow.Unix(), 10)
	signed := func(pairs string) string { return signResume(pairs, resumeSpecToken) }
	macOf := func(pairs string) string { return strings.TrimPrefix(signed(pairs), pairs+":mac=") }
	argvOf := func(n int) string {
		els := make([]string, n)
		for i := range els {
			els[i] = b64("a")
		}
		els[0] = b64("prog")
		return strings.Join(els, ",")
	}
	cases := []struct {
		name    string
		body    string
		verdict ProgramResumeVerdict
		pid     int
	}{
		// The spec's table.
		{"mac does not match", "pid=74877:time=" + now + ":argv=bnZpbQ==:mac=" + strings.Repeat("0", 64), ProgramResumeIgnored, 0},
		{"no mac", "pid=74877:time=" + now + ":argv=bnZpbQ==", ProgramResumeIgnored, 0},
		{"mac not last", "mac=" + macOf("pid=74877:time="+now+":argv=bnZpbQ==") + ":pid=74877:time=" + now + ":argv=bnZpbQ==", ProgramResumeIgnored, 0},
		{"time too far", signed("pid=74877:time=1000000000:argv=bnZpbQ=="), ProgramResumeIgnored, 0},
		{"no time", signed("pid=74877:argv=bnZpbQ=="), ProgramResumeIgnored, 0},
		{"relative first element", signed("pid=74877:time=" + now + ":argv=Li9ydW4uc2g="), ProgramResumeRejected, 74877},
		{"argv and clear", signed("pid=74877:time=" + now + ":argv=bnZpbQ==:clear=1"), ProgramResumeRejected, 74877},
		{"relative cwd", signed("pid=74877:time=" + now + ":argv=bnZpbQ==:cwd=cHJvamVjdA=="), ProgramResumeRejected, 74877},
		{"unimplemented need", signed("pid=74877:time=" + now + ":argv=bnZpbQ==:need=later"), ProgramResumeRejected, 74877},
		// Time.
		{"time 60s behind", signed("pid=7:time=" + strconv.FormatInt(resumeSpecNow.Unix()-60, 10) + ":clear=1"), ProgramResumeAccepted, 7},
		{"time 60s ahead", signed("pid=7:time=" + strconv.FormatInt(resumeSpecNow.Unix()+60, 10) + ":clear=1"), ProgramResumeAccepted, 7},
		{"time 61s behind", signed("pid=7:time=" + strconv.FormatInt(resumeSpecNow.Unix()-61, 10) + ":clear=1"), ProgramResumeIgnored, 0},
		{"time 61s ahead", signed("pid=7:time=" + strconv.FormatInt(resumeSpecNow.Unix()+61, 10) + ":clear=1"), ProgramResumeIgnored, 0},
		{"time past int64", signed("pid=7:time=9223372036854775808:clear=1"), ProgramResumeIgnored, 0},
		{"time with a leading zero", signed("pid=7:time=0" + now + ":clear=1"), ProgramResumeIgnored, 0},
		// The mac and the body.
		{"query body", "?", ProgramResumeIgnored, 0},
		{"uppercase mac", "pid=7:time=" + now + ":clear=1:mac=" + strings.ToUpper(macOf("pid=7:time="+now+":clear=1")), ProgramResumeIgnored, 0},
		{"short mac", "pid=7:time=" + now + ":clear=1:mac=abc", ProgramResumeIgnored, 0},
		{"nothing before the mac", signed(""), ProgramResumeIgnored, 0},
		{"another token", signResume("pid=7:time="+now+":clear=1", "another-token-of-22-chars"), ProgramResumeIgnored, 0},
		{"over the body cap", signed("pid=7:time=" + now + ":clear=1:x=" + strings.Repeat("a", programResumeMaxBody)), ProgramResumeIgnored, 0},
		// Grammar.
		{"repeated key", signed("pid=7:time=" + now + ":clear=1:clear=1"), ProgramResumeRejected, 7},
		{"repeated time", signed("pid=7:time=" + now + ":time=" + now + ":clear=1"), ProgramResumeRejected, 7},
		{"repeated unknown key", signed("pid=7:time=" + now + ":clear=1:x=1:x=2"), ProgramResumeRejected, 7},
		{"mac before the last", signed("pid=7:time=" + now + ":mac=" + strings.Repeat("a", 64) + ":clear=1"), ProgramResumeRejected, 7},
		{"repeated pid has no owner", signed("pid=7:pid=8:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"malformed pid after a valid one", signed("pid=7:pid=bad!:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"malformed pid before a valid one", signed("pid=bad!:pid=7:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"bare pid after a valid one", signed("pid=7:time=" + now + ":clear=1:pid"), ProgramResumeRejected, 7},
		{"bare pid before a valid one", signed("pid:pid=7:time=" + now + ":clear=1"), ProgramResumeRejected, 7},
		{"pair without =", signed("pid=7:time=" + now + ":clear=1:flag"), ProgramResumeRejected, 7},
		{"empty pair", signed("pid=7::time=" + now + ":clear=1"), ProgramResumeRejected, 7},
		{"uppercase key", signed("pid=7:time=" + now + ":clear=1:Key=1"), ProgramResumeRejected, 7},
		{"value outside its set", signed("pid=7:time=" + now + ":clear=1:x=a;b"), ProgramResumeRejected, 7},
		{"unknown key skipped", signed("pid=7:time=" + now + ":clear=1:later=ok,x"), ProgramResumeAccepted, 7},
		{"need of known keys", signed("pid=7:time=" + now + ":argv=" + b64("prog") + ":need=argv,cwd"), ProgramResumeAccepted, 7},
		{"need malformed", signed("pid=7:time=" + now + ":clear=1:need=argv,"), ProgramResumeRejected, 7},
		{"pid missing", signed("time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"pid zero", signed("pid=0:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"negative pid", signed("pid=-1:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"pid with a plus sign", signed("pid=+7:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"pid with a leading zero", signed("pid=07:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"pid past int32", signed("pid=2147483648:time=" + now + ":clear=1"), ProgramResumeRejected, 0},
		{"pid at int32 max", signed("pid=2147483647:time=" + now + ":clear=1"), ProgramResumeAccepted, 2147483647},
		{"neither argv nor clear", signed("pid=7:time=" + now), ProgramResumeRejected, 7},
		{"clear not 1", signed("pid=7:time=" + now + ":clear=2"), ProgramResumeRejected, 7},
		// argv and cwd.
		{"empty argv", signed("pid=7:time=" + now + ":argv="), ProgramResumeRejected, 7},
		{"empty later element", signed("pid=7:time=" + now + ":argv=" + b64("prog") + ",,"), ProgramResumeAccepted, 7},
		{"unpadded element", signed("pid=7:time=" + now + ":argv=bnZpbQ"), ProgramResumeAccepted, 7},
		{"short padding", signed("pid=7:time=" + now + ":argv=bnZpbQ="), ProgramResumeRejected, 7},
		{"extra padding", signed("pid=7:time=" + now + ":argv=bnZpbQ==="), ProgramResumeRejected, 7},
		{"padding inside", signed("pid=7:time=" + now + ":argv=bn=ZpbQ"), ProgramResumeRejected, 7},
		{"not base64", signed("pid=7:time=" + now + ":argv=b"), ProgramResumeRejected, 7},
		{"control character", signed("pid=7:time=" + now + ":argv=" + b64("prog") + "," + b64("a\nb")), ProgramResumeRejected, 7},
		{"C1 control", signed("pid=7:time=" + now + ":argv=" + b64("prog") + "," + b64("a\u0085b")), ProgramResumeRejected, 7},
		{"invalid UTF-8", signed("pid=7:time=" + now + ":argv=" + b64("prog") + "," + b64("\xff")), ProgramResumeRejected, 7},
		{"option as first element", signed("pid=7:time=" + now + ":argv=" + b64("-x")), ProgramResumeRejected, 7},
		{"lone dash", signed("pid=7:time=" + now + ":argv=" + b64("-")), ProgramResumeRejected, 7},
		{"path without a root", signed("pid=7:time=" + now + ":argv=" + b64("bin/x")), ProgramResumeRejected, 7},
		{"absolute path", signed("pid=7:time=" + now + ":argv=" + b64("/usr/bin/x")), ProgramResumeAccepted, 7},
		{"256 elements", signed("pid=7:time=" + now + ":argv=" + argvOf(256)), ProgramResumeAccepted, 7},
		{"257 elements", signed("pid=7:time=" + now + ":argv=" + argvOf(257)), ProgramResumeRejected, 7},
		{"empty cwd", signed("pid=7:time=" + now + ":argv=" + b64("prog") + ":cwd="), ProgramResumeRejected, 7},
		{"cwd with a control", signed("pid=7:time=" + now + ":argv=" + b64("prog") + ":cwd=" + b64("/a\tb")), ProgramResumeRejected, 7},
		// A file name may hold any of these, so a tab title's rule does not apply.
		{"bidi override in an element", signed("pid=7:time=" + now + ":argv=" + b64("prog") + "," + b64("a\u202eb")), ProgramResumeAccepted, 7},
		{"line separator in an element", signed("pid=7:time=" + now + ":argv=" + b64("prog") + "," + b64("a\u2028b")), ProgramResumeAccepted, 7},
		{"bidi isolate in cwd", signed("pid=7:time=" + now + ":argv=" + b64("prog") + ":cwd=" + b64("/a\u2066b")), ProgramResumeAccepted, 7},
		{"relative cwd on a clear", signed("pid=7:time=" + now + ":clear=1:cwd=" + b64("x")), ProgramResumeRejected, 7},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, verdict := ParseProgramResume(c.body, resumeSpecToken, resumeSpecNow)
			if verdict != c.verdict {
				t.Fatalf("verdict = %d (%q), want %d", verdict, got.Reason, c.verdict)
			}
			if got.PID != c.pid {
				t.Errorf("PID = %d, want %d", got.PID, c.pid)
			}
			if (got.Reason == "") != (verdict == ProgramResumeAccepted) {
				t.Errorf("Reason = %q with verdict %d", got.Reason, verdict)
			}
			if verdict != ProgramResumeAccepted && (got.Argv != nil || got.Cwd != "" || got.Clear) {
				t.Errorf("a report not accepted carries a command: %+v", got)
			}
			if verdict == ProgramResumeIgnored && got.Time != 0 {
				t.Errorf("Time = %d on an ignored report", got.Time)
			}
		})
	}
}

func TestParseProgramResumeEmptyTokenVerifiesNothing(t *testing.T) {
	body := signResume("pid=7:time="+strconv.FormatInt(resumeSpecNow.Unix(), 10)+":clear=1", "")
	if _, verdict := ParseProgramResume(body, "", resumeSpecNow); verdict != ProgramResumeIgnored {
		t.Errorf("verdict = %d with an empty token, want ignored", verdict)
	}
}

func TestValidProgramResumeCommand(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		cwd  string
		want bool
	}{
		{"bare name", []string{"prog", "-v", ""}, "", true},
		{"absolute path and cwd", []string{"/bin/prog"}, "/home/u", true},
		{"no elements", nil, "", false},
		{"empty first element", []string{""}, "", false},
		{"option first", []string{"-v"}, "", false},
		{"relative path", []string{"./prog"}, "", false},
		{"relative cwd", []string{"prog"}, "home", false},
		{"control in an element", []string{"prog", "a\x1bb"}, "", false},
		{"DEL in cwd", []string{"prog"}, "/a\x7f", false},
		{"bidi override in an element", []string{"/bin/prog", "a\u202eb"}, "/a\u2028b", true},
		{"too many elements", slices.Repeat([]string{"prog"}, programResumeMaxArgs+1), "", false},
		{"too many bytes", []string{"prog", strings.Repeat("a", programResumeMaxCommand)}, "", false},
		{"bytes at the cap", []string{"prog", strings.Repeat("a", programResumeMaxCommand-len("prog")-1)}, "/", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ValidProgramResumeCommand(c.argv, c.cwd); got != c.want {
				t.Errorf("ValidProgramResumeCommand(%q, %q) = %v, want %v", c.argv, c.cwd, got, c.want)
			}
		})
	}
}

func TestOSC7577ScreenQueue(t *testing.T) {
	const body = "pid=7:time=1:clear=1:mac=00"
	t.Run("terminators", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		s.Write([]byte("\x1b]7577;" + body + "\x1b\\\x1b]7577;" + body + "x\a"))
		if got := s.TakeProgramResumeReports(); !slices.Equal(got, []string{body, body + "x"}) {
			t.Errorf("TakeProgramResumeReports() = %q", got)
		}
		if got := s.TakeProgramResumeReports(); got != nil {
			t.Errorf("second take = %q, want nil", got)
		}
	})
	t.Run("a terminator split across writes", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		s.Write([]byte("\x1b]7577;" + body + "\x1b"))
		if got := s.TakeProgramResumeReports(); got != nil {
			t.Fatalf("TakeProgramResumeReports() = %q before the \\ of ST arrived", got)
		}
		s.Write([]byte("\\"))
		if got := s.TakeProgramResumeReports(); !slices.Equal(got, []string{body}) {
			t.Errorf("TakeProgramResumeReports() = %q after the \\ of ST", got)
		}
	})
	t.Run("ESC then another byte cuts the report", func(t *testing.T) {
		for _, after := range []string{"[2C", "]2;t\a", "\x18", "c"} {
			s := New(24, 80, WithProgramResume(true))
			s.Write([]byte("\x1b]7577;" + body + "\x1b" + after))
			if got := s.TakeProgramResumeReports(); got != nil {
				t.Errorf("ESC then %q queued %q", after, got)
			}
		}
		s := New(24, 80, WithProgramResume(true))
		s.Write([]byte("\x1b]7577;" + body + "\x1b]2;t\a"))
		if s.Title != "t" {
			t.Errorf("Title = %q, want the OSC 2 that cut the report to apply", s.Title)
		}
	})
	t.Run("option off", func(t *testing.T) {
		s := New(24, 80)
		s.Write([]byte("\x1b]7577;" + body + "\a"))
		if got := s.TakeProgramResumeReports(); got != nil {
			t.Errorf("TakeProgramResumeReports() = %q without the option", got)
		}
	})
	t.Run("over the OSC buffer", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		long := strings.Repeat("a", maxOSCLen-len("7577;")+1)
		s.Write([]byte("\x1b]7577;" + long + "\a"))
		if got := s.TakeProgramResumeReports(); got != nil {
			t.Errorf("a sequence past the buffer queued %d bodies", len(got))
		}
		s.Write([]byte("\x1b]7577;" + long[1:] + "\a"))
		if got := s.TakeProgramResumeReports(); len(got) != 1 || got[0] != long[1:] {
			t.Errorf("a sequence that fills the buffer queued %d bodies", len(got))
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		s.Write([]byte("\x1b]7577;" + body + "\x18\x1b]7577;" + body + "\x1a"))
		if got := s.TakeProgramResumeReports(); got != nil {
			t.Errorf("a CAN or SUB aborted sequence queued %q", got)
		}
	})
	t.Run("RIS keeps the queue", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		s.Write([]byte("\x1b]7577;" + body + "\a\x1bc\x1b[?1049h\x1b[2J\x1b[!p"))
		if got := s.TakeProgramResumeReports(); !slices.Equal(got, []string{body}) {
			t.Errorf("TakeProgramResumeReports() = %q after RIS, DECSTR and an alt-screen switch", got)
		}
	})
	t.Run("queue cap drops the oldest", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		body := strings.Repeat("a", 994) // a 1000-byte payload with its index
		for i := range 10 {
			s.Write(fmt.Appendf(nil, "\x1b]7577;%d%s\a", i, body))
		}
		got := s.TakeProgramResumeReports()
		if len(got) != 8 || got[0] != "2"+body || got[7] != "9"+body {
			t.Errorf("queued %d bodies, want the last 8 of 10 within %d bytes", len(got), 2*maxOSCLen)
		}
	})
	t.Run("queue cap counts empty bodies", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		s.Write(bytes.Repeat([]byte("\x1b]7577;\a"), 2*maxOSCLen))
		if got := s.TakeProgramResumeReports(); len(got) != 2*maxOSCLen/len("7577;") {
			t.Errorf("queued %d empty bodies, want %d", len(got), 2*maxOSCLen/len("7577;"))
		}
	})
	t.Run("a full write after a carried buffer keeps every body", func(t *testing.T) {
		s := New(24, 80, WithProgramResume(true))
		long := strings.Repeat("a", maxOSCLen-len("7577;"))
		s.Write([]byte("\x1b]7577;" + long))
		write := []byte("\a")
		var want []string
		for i := 0; len(write)+len(fmt.Sprintf("\x1b]7577;%d\a", i)) <= maxOSCLen; i++ {
			write = fmt.Appendf(write, "\x1b]7577;%d\a", i)
			want = append(want, strconv.Itoa(i))
		}
		s.Write(write)
		got := s.TakeProgramResumeReports()
		if len(got) != len(want)+1 || got[0] != long || !slices.Equal(got[1:], want) {
			t.Errorf("queued %d bodies, want all %d", len(got), len(want)+1)
		}
	})
}
