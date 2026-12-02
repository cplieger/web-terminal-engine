//go:build unix

package terminal

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
)

// TestProgramResume_unmarshalRawText: decoding a ProgramResume directly
// refuses an argv element or cwd holding bytes that are not UTF-8 (RFC 8259
// section 8.1), which encoding/json would read as U+FFFD, and keeps raw UTF-8
// text as written.
func TestProgramResume_unmarshalRawText(t *testing.T) {
	for _, rec := range []string{
		"{\"argv\":[\"prog\",\"a\xffb\"]}",
		"{\"argv\":[\"prog\",\"\xc3\"]}",
		"{\"argv\":[\"prog\",\"\xed\xa0\x80\"]}",
		"{\"argv\":[\"prog\"],\"cwd\":\"/w\xfe\"}",
	} {
		t.Run("refuses "+strconv.Quote(rec), func(t *testing.T) {
			var got ProgramResume
			if err := json.Unmarshal([]byte(rec), &got); !errors.Is(err, errResumeText) {
				t.Errorf("Unmarshal = %+v, %v; want errResumeText", got, err)
			}
		})
	}
	t.Run("accepts raw UTF-8", func(t *testing.T) {
		var got ProgramResume
		if err := json.Unmarshal([]byte("{\"argv\":[\"prog\",\"é\",\"\U0001F600\"],\"cwd\":\"/wé\"}"), &got); err != nil {
			t.Fatalf("Unmarshal = %v, want nil", err)
		}
		if want := []string{"prog", "é", "\U0001F600"}; !slices.Equal(got.Argv, want) || got.Cwd != "/wé" {
			t.Errorf("record = %+v, want argv %q cwd /wé", got, want)
		}
	})
}
