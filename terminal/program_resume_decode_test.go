//go:build unix

package terminal

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/cplieger/go/jsonx/v2"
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

// TestJSONXNullLeavesStringPointerNil pins the jsonx behaviour the record and
// stored-text decoders rely on to tell a JSON null from "": null leaves a
// *string nil, and a string, the empty one included, sets it.
func TestJSONXNullLeavesStringPointerNil(t *testing.T) {
	for in, want := range map[string]*string{`null`: nil, `""`: new(""), `"a"`: new("a")} {
		t.Run(in, func(t *testing.T) {
			var got *string
			if err := jsonx.Unmarshal([]byte(in), &got, jsonx.Limits{}); err != nil {
				t.Fatalf("jsonx.Unmarshal(%s) = %v, want nil", in, err)
			}
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Errorf("jsonx.Unmarshal(%s) set %v, want %v", in, got, want)
			}
		})
	}
}

// TestProgramResume_unmarshalWire pins which records a direct decode accepts
// and refuses: only an argv element's or the cwd's own text is checked, and
// the rest of the object follows encoding/json.
func TestProgramResume_unmarshalWire(t *testing.T) {
	for _, rec := range []string{
		`{"argv":[true]}`, `{"argv":[{}]}`, `{"argv":[["a"]]}`, `{"argv":["prog"],"cwd":7}`,
		`{"argv":["prog","\udc00\ud800"]}`, `{"argv":["prog","x\ud800"]}`, `{"argv":["prog"],"cwd":"\ud83d"}`,
	} {
		t.Run("refuses "+rec, func(t *testing.T) {
			var got ProgramResume
			if err := json.Unmarshal([]byte(rec), &got); !errors.Is(err, errResumeText) {
				t.Errorf("Unmarshal = %+v, %v; want errResumeText", got, err)
			}
		})
	}
	t.Run("refuses an argv that is not an array", func(t *testing.T) {
		var got ProgramResume
		if err := json.Unmarshal([]byte(`{"argv":"prog"}`), &got); err == nil || errors.Is(err, errResumeText) {
			t.Errorf("Unmarshal = %v, want encoding/json's type error", err)
		}
	})
	expires := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for rec, want := range map[string]ProgramResume{
		`{"argv":null}`:                                   {},
		`{}`:                                              {},
		`{"argv":[]}`:                                     {Argv: []string{}},
		`{"argv":["prog"],"cwd":""}`:                      {Argv: []string{"prog"}},
		`{"argv":["a"],"argv":["b"]}`:                     {Argv: []string{"b"}},
		`{"ARGV":["a"],"Cwd":"/w"}`:                       {Argv: []string{"a"}, Cwd: "/w"},
		"{\"argv\":[\"a\"],\"x\":\"\xff\"}":               {Argv: []string{"a"}},
		"{\"argv\":[\"a\"],\"\xff\":1}":                   {Argv: []string{"a"}},
		`{"argv":["a\u0000b"]}`:                           {Argv: []string{"a\x00b"}},
		`{"argv":[ "a" , "b" ]}`:                          {Argv: []string{"a", "b"}},
		`{"argv":["a"],"expires":"2026-01-02T03:04:05Z"}`: {Argv: []string{"a"}, Expires: expires},
	} {
		t.Run("accepts "+strconv.Quote(rec), func(t *testing.T) {
			var got ProgramResume
			if err := json.Unmarshal([]byte(rec), &got); err != nil {
				t.Fatalf("Unmarshal = %v, want nil", err)
			}
			if (got.Argv == nil) != (want.Argv == nil) || !slices.Equal(got.Argv, want.Argv) || got.Cwd != want.Cwd || !got.Expires.Equal(want.Expires) {
				t.Errorf("record = %#v, want %#v", got, want)
			}
		})
	}
}
