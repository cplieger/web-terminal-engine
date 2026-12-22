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
		// text holds the same body with a raw invalid byte and an escaped lone
		// surrogate, each where a string sits.
		text  [2]string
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
	const textRefusal = "body holds invalid UTF-8 or a lone surrogate"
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
			{"a second value", rt.valid + rt.valid, "unexpected data after the body"},
			{"trailing garbage", rt.valid + " tail", "unexpected data after the body"},
			{"malformed JSON", "{", "invalid body"},
			{"nesting deeper than 64 levels", strings.Repeat("[", 65) + strings.Repeat("]", 65), "invalid body"},
			{"an empty body", "", "empty body"},
			{"a null body", "null", "empty body"},
			{"an oversized body", rt.valid + strings.Repeat(" ", rt.limit), "body too large"},
		} {
			status, env := put(rt.path, tc.body)
			if status != http.StatusBadRequest || env["code"] != "session_body_invalid" || env["message"] != tc.want {
				t.Errorf("%s with %s: %d %v, want 400 session_body_invalid %q", rt.name, tc.variant, status, env, tc.want)
			}
		}
	}
}

// texts puts a raw 0xFF byte and an escaped lone surrogate between before and
// after.
func texts(before, after string) [2]string {
	return [2]string{before + "\xff" + after, before + `\ud800` + after}
}

// TestSessionTitlesKeepNoncharacters: a noncharacter is Unicode text, so both
// title routes store it, raw or escaped, as sent.
func TestSessionTitlesKeepNoncharacters(t *testing.T) {
	m := seenManager(t)
	id, _ := seenSession(t, m)
	mux := http.NewServeMux()
	MountSessionRoutes(mux, SessionHandlers{WS: m.WebSocketHandler(), REST: m.RESTHandler(), Events: m.EventsHandler()})
	put := func(route, body string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, SessionsPath+"/"+string(id)+route, strings.NewReader(body)))
		return rec.Code
	}
	if got := put("/pinned-title", `{"title":"a\ufdd0b`+"\uffff"+`c"}`); got != http.StatusNoContent {
		t.Fatalf("pinned title with escaped noncharacters = %d, want 204", got)
	}
	if got, want := listedInfo(t, m, id).PinnedTitle, "a\ufdd0b\uffffc"; got != want {
		t.Errorf("PinnedTitle = %q, want %q", got, want)
	}
	if got := put("/pinned-title", "{\"title\":\"x\U0001FFFEy\"}"); got != http.StatusNoContent {
		t.Fatalf("pinned title with a raw plane-1 noncharacter = %d, want 204", got)
	}
	if got, want := listedInfo(t, m, id).PinnedTitle, "x\U0001FFFEy"; got != want {
		t.Errorf("PinnedTitle = %q, want %q", got, want)
	}
	if got := put("/title", `{"title":"t\ufffe"}`); got != http.StatusNoContent {
		t.Errorf("title with an escaped noncharacter = %d, want 204", got)
	}
}
