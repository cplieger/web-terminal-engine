//go:build linux

package terminal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// OSC 7577 records through the manager and the session set.

// resumeFactory builds sessions running sleep with program resume on, plus
// opts.
func resumeFactory(t *testing.T, opts ...Option) func(SessionID) *Handler {
	t.Helper()
	return func(id SessionID) *Handler {
		base := []Option{WithLogger(nil), WithWorkDir("/"), WithProgramResume(true), WithContainment(nil, id)}
		h := NewHandler([]string{"/bin/sh", "-c", "exec sleep 60"}, append(base, opts...)...)
		shutdownOnCleanup(t, h)
		return h
	}
}

// reportedSession creates a session whose first process reports argv.
func reportedSession(t *testing.T, m *SessionManager, alias string, argv ...string) SessionID {
	t.Helper()
	info, err := m.CreateWith(CreateSpec{Alias: alias, Build: resumeFactory(t)})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	h := handlerOf(t, m, info.ID)
	h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv(argv...)+":"+resumeCwd("/srv")))
	return info.ID
}

func TestCaptureSessionSet_carriesTheRecord(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	id := reportedSession(t, m, "alias-r", "prog", "--session", "s-1")
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	h := handlerOf(t, m, id)

	info := listedInfo(t, m, id)
	if r := info.ProgramResume; r == nil || !slices.Equal(r.Argv, []string{"prog", "--session", "s-1"}) || r.Cwd != "/srv" || r.PID != headPID(h) {
		t.Fatalf("SessionInfo.ProgramResume = %+v, want the reported record owned by the first process", r)
	}
	info.ProgramResume.Argv[0] = "changed"
	if again := listedInfo(t, m, id).ProgramResume; again.Argv[0] != "prog" {
		t.Error("SessionInfo.ProgramResume aliases the session's own record")
	}

	set := m.CaptureSessionSet(nil)
	want := []SessionSetEntry{
		{Alias: "alias-r", ProgramResume: &ProgramResume{Argv: []string{"prog", "--session", "s-1"}, Cwd: "/srv"}},
		{Alias: "alias-plain"},
	}
	if !slices.EqualFunc(set.Sessions, want, sameSetEntry) {
		t.Fatalf("Sessions = %+v, want %+v (the record with its PID dropped, no tokens)", set.Sessions, want)
	}
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(data), `"programResume":{"cwd":"/srv","argv":["prog","--session","s-1"]}`) {
		t.Errorf("stored set %s lacks the record", data)
	}
	got, err := ParseSessionSet(data)
	if err != nil {
		t.Fatalf("ParseSessionSet(captured) = %v", err)
	}
	if !sameSessionSet(got, set) {
		t.Errorf("parsed %+v, want the captured %+v", got, set)
	}
}

// TestSessionInfo_recordStaysOffTheWire: the REST list and the status stream
// carry no record.
func TestSessionInfo_recordStaysOffTheWire(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	id := reportedSession(t, m, "alias-r", "prog", "secret-argument")
	srv := httptest.NewServer(m.RESTHandler())
	t.Cleanup(srv.Close)
	events := httptest.NewServer(m.EventsHandler())
	t.Cleanup(events.Close)

	_, _, body := doRequest(t, http.MethodGet, srv.URL+"/api/sessions")
	if !strings.Contains(body, string(id)) || strings.Contains(body, "secret-argument") || strings.Contains(body, "programResume") {
		t.Errorf("GET /api/sessions = %s, want the session without its record", body)
	}

	ctx, cancel := context.WithTimeout(t.Context(), waitPatience)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, events.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") && strings.Contains(line, string(id)) {
			if strings.Contains(line, "secret-argument") || strings.Contains(line, "programResume") {
				t.Errorf("status stream line %s carries the record", line)
			}
			return
		}
	}
	t.Fatalf("the status stream never named the session (scan err: %v)", sc.Err())
}

func TestParseSessionSet_recordRules(t *testing.T) {
	set := func(rec string) string {
		return `{"version":1,"uid":` + strconv.Itoa(processUID()) + `,"sessions":[{"alias":"a","programResume":` + rec + `}],` +
			`"layout":{"left":0,"selected":"left","handle":0.5,"open":false}}`
	}
	many := `["prog"` + strings.Repeat(`,"a"`, 256) + `]`
	t.Run("accepts", func(t *testing.T) {
		for _, rec := range []string{`{"argv":["prog","-x",""],"cwd":"/w"}`, `{"argv":["/bin/prog"]}`, `null`, `{"argv":["prog"],"pid":7}`} {
			got, err := ParseSessionSet([]byte(set(rec)))
			if err != nil {
				t.Errorf("ParseSessionSet(%s) = %v, want nil", rec, err)
				continue
			}
			if r := got.Sessions[0].ProgramResume; r != nil && r.PID != 0 {
				t.Errorf("a stored pid was read: %+v", r)
			}
		}
	})
	for _, rec := range []string{
		`{"argv":[]}`, `{"argv":null}`, `{}`, `{"argv":[""]}`, `{"argv":["./run.sh"]}`, `{"argv":["-x"]}`,
		`{"argv":["prog","a\u0007b"]}`, `{"argv":["prog","a\u009bb"]}`, `{"argv":["prog"],"cwd":"project"}`,
		`{"argv":["prog"],"cwd":"/a\nb"}`, `{"argv":` + many + `}`,
		`{"argv":["prog","` + strings.Repeat("a", 4096) + `"]}`,
	} {
		name := rec
		if len(name) > 40 {
			name = name[:40]
		}
		t.Run("refuses "+name, func(t *testing.T) {
			if _, err := ParseSessionSet([]byte(set(rec))); !errors.Is(err, ErrInvalidSessionSet) {
				t.Errorf("ParseSessionSet = %v, want an ErrInvalidSessionSet refusal", err)
			}
		})
	}
}

// TestCaptureSessionSet_fitsRecords: at the session cap, records of
// characters JSON escapes marshal past the byte limit; tokens go first, then
// whole records from the end until the set fits, and no more.
func TestCaptureSessionSet_fitsRecords(t *testing.T) {
	list := make([]SessionInfo, MaxSessionSetSessions)
	rec := ProgramResume{Argv: []string{"prog", strings.Repeat("<", 4000)}, PID: 9, uid: processUID()}
	for i := range list {
		list[i] = SessionInfo{ID: SessionID(fmt.Sprintf("id-%03d", i)), Alias: fmt.Sprintf("alias-%03d", i), ProgramResume: &rec}
	}
	set := captureSessionSet(list, make([]bool, len(list)), PaneLayout{Left: new(list[0].ID), Selected: PaneLeft, Handle: 0.5},
		func(SessionInfo) string { return "token" })

	data, err := json.Marshal(set)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(data) > MaxSessionSetBytes {
		t.Fatalf("captured set marshals to %d bytes, want at most %d", len(data), MaxSessionSetBytes)
	}
	if _, err := ParseSessionSet(data); err != nil {
		t.Errorf("ParseSessionSet(captured) = %v, want nil", err)
	}
	kept := 0
	for kept < len(set.Sessions) && set.Sessions[kept].ProgramResume != nil {
		kept++
	}
	for i, e := range set.Sessions {
		if e.Resume != "" {
			t.Fatalf("entry %d kept its token while records were dropped", i)
		}
		if i >= kept && e.ProgramResume != nil {
			t.Fatalf("entry %d kept a record after entry %d lost one, want records dropped from the end", i, kept)
		}
		if e.ProgramResume != nil && e.ProgramResume.PID != 0 {
			t.Fatalf("entry %d stores pid %d", i, e.ProgramResume.PID)
		}
	}
	if kept == 0 || kept == len(set.Sessions) {
		t.Fatalf("kept %d of %d records, want some kept and some dropped", kept, len(set.Sessions))
	}
	stored := rec
	stored.PID = 0
	set.Sessions[kept].ProgramResume = &stored
	if more, _ := json.Marshal(set); len(more) <= MaxSessionSetBytes {
		t.Errorf("keeping record %d still fits (%d bytes), want only as many dropped as needed", kept, len(more))
	}
}

// TestRestoreSessionSet_resumesTheRecord: the plan receives the stored record
// and a session built with it lists it at once, before any report.
func TestRestoreSessionSet_resumesTheRecord(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	stored := ProgramResume{Argv: []string{"prog", "--session", "s-1"}, Cwd: "/srv"}
	set := SessionSet{
		UID:      ownUID(),
		Version:  SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "alias-r", ProgramResume: &stored}, {Alias: "alias-plain"}},
		Layout:   SessionSetLayout{Left: new(0), Selected: PaneLeft, Handle: 0.5},
	}
	var seen []*ProgramResume
	res, err := m.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		seen = append(seen, e.ProgramResume)
		var opts []Option
		if e.ProgramResume != nil {
			opts = append(opts, WithRestoredProgram(*e.ProgramResume))
		}
		return CreateSpec{Alias: e.Alias, Build: resumeFactory(t, opts...)}, true
	})
	if err != nil || len(res.Restored) != 2 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want both restored", res, err)
	}
	if len(seen) != 2 || seen[0] == nil || !slices.Equal(seen[0].Argv, stored.Argv) || seen[1] != nil {
		t.Fatalf("plan saw records %+v, want the stored one then none", seen)
	}
	for _, info := range []SessionInfo{res.Restored[0].Info, listedInfo(t, m, res.Restored[0].Info.ID)} {
		r := info.ProgramResume
		if r == nil || !slices.Equal(r.Argv, stored.Argv) || r.Cwd != stored.Cwd || r.PID != headPID(handlerOf(t, m, info.ID)) {
			t.Errorf("restored session's record = %+v, want the stored one owned by its first process", r)
		}
	}
	if r := listedInfo(t, m, res.Restored[1].Info.ID).ProgramResume; r != nil {
		t.Errorf("a session restored without a record holds %+v", r)
	}
	again := m.CaptureSessionSet(nil)
	if r := again.Sessions[0].ProgramResume; r == nil || !slices.Equal(r.Argv, stored.Argv) {
		t.Errorf("a capture before any report lost the restored record: %+v", again.Sessions[0])
	}
}
