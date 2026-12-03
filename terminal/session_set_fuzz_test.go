//go:build unix

package terminal

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

func FuzzParseSessionSet_roundtrip(f *testing.F) {
	f.Add([]byte(`{"version":1,"sessions":[{"alias":"tab_a","pinnedTitle":"fix build","resume":"r"},{"alias":"k3q7m2xa"}],` +
		`"layout":{"left":0,"right":1,"selected":"right","handle":0.5,"open":true}}`))
	f.Add([]byte(`{"version":1,"sessions":[],"layout":{"left":null,"right":null,"selected":"left","handle":0.5,"open":false}}`))
	f.Add([]byte(`{"version":1,"sessions":[],"layout":{"selected":"left","handle":0.5}}{"version":1}`))
	f.Add([]byte(`{"version":1,"sessions":[{"alias":"a","resume":"NaN"}],"layout":{"left":0,"selected":"left","handle":NaN}}`))
	f.Add([]byte("{\"version\":1,\"sessions\":[{\"alias\":\"a\",\"resume\":\"r\xffr\"}],\"layout\":{\"left\":0,\"selected\":\"left\",\"handle\":0.5}}"))
	f.Add([]byte(`{"version":1,"sessions":[{"alias":"a","programResume":{"argv":["prog","-s","<x>"],"cwd":"/w"}},` +
		`{"programResume":null}],"layout":{"left":0,"selected":"left","handle":0.5}}`))
	f.Add([]byte(`{"version":1,"sessions":[{"programResume":{"argv":["./x","\u0007"],"cwd":"w","pid":3}}],` +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`))
	f.Add([]byte(`{"version":1,"uid":0,"sessions":[{"alias":"a","programResume":{"argv":["prog","s"],"cwd":"/w"}}],` +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`))
	f.Add([]byte(`{"version":1,"uid":1000,"sessions":[{"alias":"a","programResume":{"argv":["prog",null]}}],` +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`))
	f.Add([]byte("{\"version\":1,\"uid\":0,\"sessions\":[{\"alias\":\"a\",\"programResume\":{\"argv\":[\"prog\",\"s\xff\"]}}]," +
		`"layout":{"left":0,"selected":"left","handle":0.5}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		set, err := ParseSessionSet(data)
		if err != nil {
			return
		}
		if !json.Valid(data) {
			t.Fatalf("ParseSessionSet accepted %q, which is not one JSON value", data)
		}
		for _, e := range set.Sessions {
			if !utf8.ValidString(e.Alias + e.PinnedTitle + e.Resume) {
				t.Fatalf("ParseSessionSet(%q) kept text that is not valid UTF-8: %+v", data, e)
			}
		}
		again, err := json.Marshal(set)
		if err != nil {
			t.Fatalf("json.Marshal(parsed) = %v", err)
		}
		round, err := ParseSessionSet(again)
		if err != nil {
			t.Fatalf("ParseSessionSet(re-marshalled %s) = %v, want nil", again, err)
		}
		if !sameSessionSet(round, set) {
			t.Fatalf("round trip = %+v, want %+v", round, set)
		}
	})
}
