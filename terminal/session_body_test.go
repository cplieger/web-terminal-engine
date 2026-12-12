//go:build unix

package terminal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSessionBodiesRefuseWhatTheyCannotRepresent sends every session route that
// reads a body the same malformed variants of its own valid body. Each must be
// a 400 session_body_invalid with the class's fixed message.
func TestSessionBodiesRefuseWhatTheyCannotRepresent(t *testing.T) {
	m := seenManager(t)
	id, _ := seenSession(t, m)
	_ = m.diffStatuses()
	mux := http.NewServeMux()
	MountSessionRoutes(mux, SessionHandlers{WS: m.WebSocketHandler(), REST: m.RESTHandler(), Events: m.EventsHandler()})
	sid := string(id)

	routes := []struct {
		name, path, valid string
		// text holds the same body with a raw invalid byte, an escaped lone
		// surrogate and an escaped noncharacter, each where a string sits.
		text  [3]string
		limit int
	}{
		{"title", "/" + sid + "/title", `{"title":"shell"}`, texts(`{"title":"a`, `b"}`), 4096},
		{"pinned title", "/" + sid + "/pinned-title", `{"title":"shell"}`, texts(`{"title":"a`, `b"}`), 4096},
		{"order", "/order", `{"order":["` + sid + `"]}`, texts(`{"order":["`+sid, `"]}`), 64 * 1024},
		{
			"layout", "/layout", `{"left":"` + sid + `","right":null,"selected":"left","handle":0.5,"open":false}`,
			texts(`{"left":"`+sid+`","right":null,"selected":"le`, `ft","handle":0.5,"open":false}`), 1024,
		},
		{"seen", "/" + sid + "/seen", `{"seq":0}`, texts(`{"se`, `q":0}`), 256},
	}
	const textRefusal = "body holds invalid UTF-8, a lone surrogate or a noncharacter"
	put := func(path, body string) (int, map[string]string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, SessionsPath+path, strings.NewReader(body)))
		var env map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return rec.Code, env
	}
	for _, rt := range routes {
		if status, _ := put(rt.path, rt.valid); status != http.StatusNoContent {
			t.Fatalf("%s: valid body %s = %d, want 204", rt.name, rt.valid, status)
		}
		first := rt.valid[1:]
		if i := strings.Index(first, ","); i >= 0 {
			first = first[:i]
		} else {
			first = strings.TrimSuffix(first, "}")
		}
		open := strings.TrimSuffix(rt.valid, "}")
		for _, tc := range []struct{ variant, body, want string }{
			{"an unknown member", open + `,"extra":1}`, "body has an unknown member"},
			{"a repeated member", open + "," + first + "}", "body repeats a member"},
			{"invalid UTF-8", rt.text[0], textRefusal},
			{"a lone surrogate", rt.text[1], textRefusal},
			{"a noncharacter", rt.text[2], textRefusal},
			{"a second value", rt.valid + rt.valid, "unexpected data after the body"},
			{"trailing garbage", rt.valid + " tail", "unexpected data after the body"},
			{"an empty body", "", "empty body"},
			{"a null body", "null", "empty body"},
			{"an oversized body", rt.valid + strings.Repeat(" ", rt.limit), "body too large"},
		} {
			status, env := put(rt.path, tc.body)
			if status != http.StatusBadRequest || env["code"] != string(codeSessionBodyInvalid) || env["message"] != tc.want {
				t.Errorf("%s with %s: %d %v, want 400 %s %q", rt.name, tc.variant, status, env, codeSessionBodyInvalid, tc.want)
			}
		}
	}
}

// texts puts a raw 0xFF byte, an escaped lone surrogate and an escaped
// noncharacter between before and after.
func texts(before, after string) [3]string {
	return [3]string{before + "\xff" + after, before + `\ud800` + after, before + `\ufdd0` + after}
}
