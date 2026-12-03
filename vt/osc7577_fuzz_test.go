package vt

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// FuzzParseProgramResume_verdict signs arbitrary pairs with the spec token and
// parses them. A verdict other than ignored needs the right mac; an accepted
// report re-encoded from its decoded fields parses to the same report; and a
// change to any one byte before the mac turns it into an ignored report.
func FuzzParseProgramResume_verdict(f *testing.F) {
	for _, seed := range []string{
		"pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt",
		"pid=74877:time=1795543200:clear=1",
		"pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==",
		"pid=1:time=1795543200:argv=cHJvZw:need=argv,cwd:x=y", "pid=1:time=1795543200:argv=,cHJvZw==",
		"pid=1:time=1795543200:argv=Li9ydW4uc2g=", "time=1795543200:clear=1", "pid=1:time=1795543261:clear=1",
		"pid=1:time=1795543200:mac=00:clear=1", "?", "",
		// The longest body: one unpadded argument that padding would push past the cap.
		"pid=1:time=1795543200:argv=" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte("a"), 2996)),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, signed string) {
		body := signResume(signed, resumeSpecToken)
		rep, verdict := ParseProgramResume(body, resumeSpecToken, resumeSpecNow)
		if strings.Contains(rep.Reason, resumeSpecToken) {
			t.Fatalf("Reason %q quotes the token", rep.Reason)
		}
		if _, raw := ParseProgramResume(signed, resumeSpecToken, resumeSpecNow); raw != ProgramResumeIgnored && !signedWithSpecToken(signed) {
			t.Fatalf("body without the right mac got verdict %d", raw)
		}
		if verdict != ProgramResumeAccepted {
			return
		}
		again, v := ParseProgramResume(encodeResume(rep), resumeSpecToken, resumeSpecNow)
		if v != ProgramResumeAccepted {
			t.Fatalf("re-encoded %+v: verdict %d (%s)", rep, v, again.Reason)
		}
		assertResumeReport(t, again, rep)
		for i := range len(signed) {
			changed := []byte(body)
			changed[i] ^= 0x01
			if _, v := ParseProgramResume(string(changed), resumeSpecToken, resumeSpecNow); v != ProgramResumeIgnored {
				t.Fatalf("byte %d changed: verdict %d, want ignored", i, v)
			}
		}
	})
}

// signedWithSpecToken reports whether body ends in the right mac of what
// precedes it.
func signedWithSpecToken(body string) bool {
	i := strings.LastIndex(body, ":mac=")
	return i >= 1 && signResume(body[:i], resumeSpecToken) == body
}

// encodeResume builds and signs the report rep's fields describe.
func encodeResume(rep ProgramResumeReport) string {
	pairs := fmt.Sprintf("pid=%d:time=%d:", rep.PID, rep.Time)
	if rep.Clear {
		pairs += "clear=1"
	} else {
		els := make([]string, len(rep.Argv))
		for i, a := range rep.Argv {
			els[i] = base64.RawStdEncoding.EncodeToString([]byte(a))
		}
		pairs += "argv=" + strings.Join(els, ",")
	}
	if rep.Cwd != "" {
		pairs += ":cwd=" + base64.RawStdEncoding.EncodeToString([]byte(rep.Cwd))
	}
	return signResume(pairs, resumeSpecToken)
}
