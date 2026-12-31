package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// saveLog is a WithSessionSetSave store: it records each set it saved, can
// fail, and can hold a save until released.
type saveLog struct {
	gate    atomic.Pointer[chan struct{}]
	calls   chan saveCall
	held    chan SessionSet
	sets    []SessionSet
	mu      sync.Mutex
	fail    atomic.Bool
	ignores bool // a held save ignores its context
}

// saveCall is one save call as it started.
type saveCall struct {
	at  time.Time
	set SessionSet
}

func newSaveLog() *saveLog {
	return &saveLog{calls: make(chan saveCall, 256), held: make(chan SessionSet, 256)}
}

func (l *saveLog) save(ctx context.Context, set SessionSet) error {
	select {
	case l.calls <- saveCall{at: time.Now(), set: set}:
	default:
	}
	if g := l.gate.Load(); g != nil {
		select {
		case l.held <- set:
		default:
		}
		if l.ignores {
			<-*g
		} else {
			select {
			case <-*g:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if l.fail.Load() {
		return errors.New("disk full")
	}
	l.mu.Lock()
	l.sets = append(l.sets, set)
	l.mu.Unlock()
	return nil
}

// hold makes the next saves wait until the returned func is called; each
// save held reports its set to awaitHeld.
func (l *saveLog) hold(t *testing.T) (release func()) {
	t.Helper()
	for len(l.held) > 0 {
		<-l.held
	}
	g := make(chan struct{})
	l.gate.Store(&g)
	var once sync.Once
	release = func() { once.Do(func() { l.gate.Store(nil); close(g) }) }
	t.Cleanup(release)
	return release
}

func (l *saveLog) last() (SessionSet, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.sets) == 0 {
		return SessionSet{}, false
	}
	return l.sets[len(l.sets)-1], true
}

// awaitSaved polls until the last saved set satisfies ok.
func (l *saveLog) awaitSaved(t *testing.T, what string, ok func(SessionSet) bool) SessionSet {
	t.Helper()
	deadline := time.Now().Add(waitPatience)
	for {
		set, saved := l.last()
		if saved && ok(set) {
			return set
		}
		if time.Now().After(deadline) {
			t.Fatalf("no save %s within %v; last %+v", what, waitPatience, set)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitCall waits for a save call of a set satisfying ok to start.
func (l *saveLog) awaitCall(t *testing.T, what string, ok func(SessionSet) bool) saveCall {
	t.Helper()
	deadline := time.After(waitPatience)
	for {
		select {
		case c := <-l.calls:
			if ok(c.set) {
				return c
			}
		case <-deadline:
			t.Fatalf("no save call %s within %v", what, waitPatience)
		}
	}
}

// awaitHeld waits for a save of a set satisfying ok to reach hold's gate.
func (l *saveLog) awaitHeld(t *testing.T, what string, ok func(SessionSet) bool) {
	t.Helper()
	deadline := time.After(waitPatience)
	for {
		select {
		case set := <-l.held:
			if ok(set) {
				return
			}
		case <-deadline:
			t.Fatalf("no save %s held within %v", what, waitPatience)
		}
	}
}

// withoutRecord is whether set holds alias's tab without a record.
func withoutRecord(alias string) func(SessionSet) bool {
	return func(set SessionSet) bool {
		rec, ok := recordOf(set, alias)
		return ok && rec == nil
	}
}

// holdsTab is whether set holds alias's tab.
func holdsTab(alias string) func(SessionSet) bool {
	return func(set SessionSet) bool {
		_, ok := recordOf(set, alias)
		return ok
	}
}

func setSaveRetry(t *testing.T, d time.Duration) {
	t.Helper()
	old := saveRetry
	saveRetry = d
	t.Cleanup(func() { saveRetry = old })
}

func recordOf(set SessionSet, alias string) (*ProgramResume, bool) {
	for _, e := range set.Sessions {
		if e.Alias == alias {
			return e.ProgramResume, true
		}
	}
	return nil, false
}

func holdsArgv(set SessionSet, alias, argv0 string) bool {
	rec, ok := recordOf(set, alias)
	return ok && rec != nil && len(rec.Argv) > 0 && rec.Argv[0] == argv0
}

func savingManager(t *testing.T, l *saveLog) *SessionManager {
	t.Helper()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	t.Cleanup(func() { shutdownManager(t, m) })
	return m
}

// scriptedSession creates a session running script with program resume on.
func scriptedSession(t *testing.T, m *SessionManager, alias, script string) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	info, err := m.CreateWith(CreateSpec{Alias: alias, Build: func(id SessionID) *Handler {
		h := NewHandler([]string{"/bin/sh", "-c", script},
			WithLogger(nil), WithWorkDir(dir), WithProgramResume(true), WithContainment(nil, id))
		shutdownOnCleanup(t, h)
		return h
	}})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	return handlerOf(t, m, info.ID), dir
}

const reportFn = `report() {
body=$(printf 'pid=%s:time=%s:%s' "$$" "$(date +%s)" "$1")
mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | cut -c1-64)
printf '\033]7577;%s:mac=%s\007' "$body" "$mac"
}
`

// TestSessionSetSave_publishesOnlyWhatIsSaved: a record change is visible
// only once a save holding it returned nil; a failed save is retried.
func TestSessionSetSave_publishesOnlyWhatIsSaved(t *testing.T) {
	setSaveRetry(t, 50*time.Millisecond)
	l := newSaveLog()
	m := savingManager(t, l)
	id := reportedSession(t, m, "alias-r", "a")
	h := handlerOf(t, m, id)
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	assertResume(t, h, ProgramResume{Argv: []string{"a"}, Cwd: "/srv"})

	l.fail.Store(true)
	h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), "clear=1"))
	l.awaitCall(t, "after the clear", withoutRecord("alias-r"))
	l.awaitCall(t, "retrying the failed save", withoutRecord("alias-r"))
	assertResume(t, h, ProgramResume{Argv: []string{"a"}, Cwd: "/srv"})
	if rec := listedInfo(t, m, id).ProgramResume; rec == nil {
		t.Fatal("List dropped the record before any save of the clear returned nil")
	}

	release := l.hold(t)
	l.fail.Store(false)
	l.awaitHeld(t, "of the retry that will succeed", withoutRecord("alias-r"))
	assertResume(t, h, ProgramResume{Argv: []string{"a"}, Cwd: "/srv"})
	release()
	l.awaitSaved(t, "without the record", func(s SessionSet) bool {
		rec, ok := recordOf(s, "alias-r")
		return ok && rec == nil
	})
	awaitResume(t, h, "dropped once saved", func(_ ProgramResume, ok bool) bool { return !ok })
}

// TestSessionSetSave_retryWaitsOutChanges: changes made after a failed save
// start no save before the retry delay has passed, and the retry holds them.
func TestSessionSetSave_retryWaitsOutChanges(t *testing.T) {
	setSaveRetry(t, 400*time.Millisecond)
	l := newSaveLog()
	m := savingManager(t, l)
	l.fail.Store(true)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-0"}); err != nil {
		t.Fatal(err)
	}
	failed := l.awaitCall(t, "of the first tab", holdsTab("alias-0"))
	for _, alias := range []string{"alias-1", "alias-2", "alias-3"} {
		if _, err := m.CreateWith(CreateSpec{Alias: alias}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	l.fail.Store(false)
	next := l.awaitCall(t, "after the failure", func(SessionSet) bool { return true })
	if gap := next.at.Sub(failed.at); gap < saveRetry {
		t.Errorf("a save started %v after the failed one, before the %v retry delay", gap, saveRetry)
	}
	l.awaitSaved(t, "holding every tab", func(s SessionSet) bool { return len(s.Sessions) == 4 })
}

// TestSessionSetSave_lastSaveFailureIsNotRetried: a failed last save logs
// that the last save failed, never that it is retrying.
func TestSessionSetSave_lastSaveFailureIsNotRetried(t *testing.T) {
	buf := &lockedBuffer{}
	l := newSaveLog()
	var token atomic.Value
	token.Store("before")
	resume := func(SessionInfo) string { return token.Load().(string) }
	m := NewSessionManager(catFactory, WithManagerLogger(slog.New(slog.NewTextHandler(buf, nil))), WithSessionSetSave(l.save, resume))
	reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	token.Store("at shutdown") // the last set differs from the one saved, so it is written
	l.fail.Store(true)
	if err := m.Shutdown(t.Context()); !errors.Is(err, ErrSaveUnfinished) {
		t.Fatalf("Shutdown = %v, want ErrSaveUnfinished", err)
	}
	logged := buf.String()
	if !strings.Contains(logged, "terminal.list.last_save_failed") || strings.Contains(logged, "terminal.list.save_failed") {
		t.Errorf("log = %q; want the last save's failure, not a retry", logged)
	}
}

// TestSessionSetSave_slowSaveKeepsTheReaderDraining: a save that outlasts
// exitDrainBound delays no output: the program's last output and its clear
// reach the screen and the record, and the last save holds no record.
func TestSessionSetSave_slowSaveKeepsTheReaderDraining(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report 'clear=1'
sleep 0.2
printf 'TAIL-OUTPUT'
exit 0`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	release := l.hold(t)
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l.awaitHeld(t, "of the clear", withoutRecord("alias-r"))
	time.Sleep(exitDrainBound + time.Second)
	awaitExited(t, h)
	if !screenContains(h, "TAIL-OUTPUT") {
		t.Fatal("the output written while the save ran was lost")
	}
	release()
	l.awaitSaved(t, "without the record", func(s SessionSet) bool {
		rec, _ := recordOf(s, "alias-r")
		return rec == nil
	})
}

// TestSessionSetSave_blockedSaveThroughShutdown: a save that never returns
// leaves other sessions' output flowing, and Shutdown still returns inside
// its budget, reporting the unfinished save.
func TestSessionSetSave_blockedSaveThroughShutdown(t *testing.T) {
	l := newSaveLog()
	l.ignores = true
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	release := l.hold(t)
	other := reportedSession(t, m, "alias-other", "b")
	l.awaitHeld(t, "stuck on the second session", holdsTab("alias-other"))
	oh := handlerOf(t, m, other)
	oh.handlePTYData([]byte("STILL-FLOWING"))
	if !screenContains(oh, "STILL-FLOWING") {
		t.Fatal("output stalled behind the stuck save")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err := m.Shutdown(ctx)
	if !errors.Is(err, ErrSaveUnfinished) {
		t.Fatalf("Shutdown = %v, want ErrSaveUnfinished", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("Shutdown took %v past its 3s budget", took)
	}
	release()
}

// TestSessionSetSave_noSaveAfterShutdown: a first process that exits inside
// the grace just before Shutdown makes no save call after Shutdown returns.
func TestSessionSetSave_noSaveAfterShutdown(t *testing.T) {
	setResumeGrace(t, 150*time.Millisecond)
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	h, _ := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
sleep 0.2
exit 0`)
	l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
	awaitExited(t, h)
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	returned := time.Now()
	time.Sleep(3 * programResumeGrace)
	for {
		select {
		case c := <-l.calls:
			if c.at.After(returned) {
				t.Fatalf("a save started %v after Shutdown returned", c.at.Sub(returned))
			}
			continue
		default:
		}
		break
	}
}

// TestSessionSetSave_shutdownWithAReaderStillHeld: a reader that has taken a
// clear but not applied it when the drain bound runs out keeps its tab and
// layout in the last save, without the record it may have cleared.
func TestSessionSetSave_shutdownWithAReaderStillHeld(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report 'clear=1'
exec sleep 60`)
	reportedSession(t, m, "alias-plain", "plain")
	l.awaitSaved(t, "holding prog and plain", func(s SessionSet) bool {
		return holdsArgv(s, "alias-r", "prog") && holdsArgv(s, "alias-plain", "plain")
	})
	held, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hold := func() { once.Do(func() { close(held); <-unblock }) }
	testPTYReadHold.Store(&hold)
	t.Cleanup(func() { testPTYReadHold.Store(nil); close(unblock) })
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(waitPatience):
		t.Fatal("the clear was never read")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); errors.Is(err, ErrSaveUnfinished) {
		t.Fatalf("Shutdown = %v; the last save must finish", err)
	}
	set, _ := l.last()
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	boot, err := ParseSessionSet(data)
	if err != nil {
		t.Fatalf("ParseSessionSet(last save): %v", err)
	}
	rec, kept := recordOf(boot, "alias-r")
	if !kept || rec != nil {
		t.Fatalf("next boot: tab kept=%v record=%+v; want the tab without its record", kept, rec)
	}
	if !holdsArgv(boot, "alias-plain", "plain") {
		t.Errorf("next boot: %+v; want the drained sibling's record kept", boot.Sessions)
	}
	if boot.Layout.Left == nil || boot.Sessions[*boot.Layout.Left].Alias != "alias-r" {
		t.Fatalf("next boot layout = %+v over %+v; want the held tab still shown", boot.Layout, boot.Sessions)
	}
	_ = h
}

// TestSessionSetSave_deleteAnswersOnceSaved: DELETE answers 204 only once a
// set without the session is saved.
func TestSessionSetSave_deleteAnswersOnceSaved(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	id := reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	release := l.hold(t)
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(id), nil)
		req.SetPathValue("id", string(id))
		rec := httptest.NewRecorder()
		m.handleDelete(rec, req)
		done <- rec.Code
	}()
	select {
	case code := <-done:
		t.Fatalf("DELETE answered %d before the save without the session returned", code)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case code := <-done:
		if code != http.StatusNoContent {
			t.Fatalf("DELETE = %d, want 204", code)
		}
	case <-time.After(waitPatience):
		t.Fatal("DELETE never answered")
	}
	if set, _ := l.last(); slices.ContainsFunc(set.Sessions, func(e SessionSetEntry) bool { return e.Alias == "alias-r" }) {
		t.Fatalf("the save before the 204 still holds the deleted tab: %+v", set.Sessions)
	}
}

// TestSessionSetSave_deletedSessionReportsNoRecord: once a DELETE answered
// 204, a handler the host kept reports no record, as the saved set holds none.
func TestSessionSetSave_deletedSessionReportsNoRecord(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	id := reportedSession(t, m, "alias-r", "a")
	h := handlerOf(t, m, id)
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	assertResume(t, h, ProgramResume{Argv: []string{"a"}, Cwd: "/srv"})
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(id), nil)
	req.SetPathValue("id", string(id))
	rec := httptest.NewRecorder()
	m.handleDelete(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s, want 204", rec.Code, rec.Body.String())
	}
	assertNoResume(t, h)
}

// TestSessionSetSave_deleteDuringShutdown: a Shutdown that lands after a
// DELETE removed its session saves the set without it, so the DELETE answers
// 204 rather than waiting for a save the stopped worker never makes.
func TestSessionSetSave_deleteDuringShutdown(t *testing.T) {
	old := saveAckBound
	saveAckBound = 300 * time.Millisecond
	t.Cleanup(func() { saveAckBound = old })
	l := newSaveLog()
	m := savingManager(t, l)
	id := reportedSession(t, m, "alias-r", "a")
	l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
	prev := closeRemovedHook
	t.Cleanup(func() { closeRemovedHook = prev })
	var shutdownDone func()
	closeRemovedHook = func() { shutdownDone = shutdownAcross(t, m) }
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(id), nil)
	req.SetPathValue("id", string(id))
	rec := httptest.NewRecorder()
	m.handleDelete(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s, want 204 once Shutdown saved the set without the session", rec.Code, rec.Body.String())
	}
	shutdownDone()
	if set, _ := l.last(); slices.ContainsFunc(set.Sessions, func(e SessionSetEntry) bool { return e.Alias == "alias-r" }) {
		t.Fatalf("the last save still holds the deleted tab: %+v", set.Sessions)
	}
}

// TestSessionSetSave_deleteUnsaved: while every save fails, DELETE closes the
// session but answers 503 session_close_unsaved after saveAckBound; once the
// store works again a DELETE answers 204.
func TestSessionSetSave_deleteUnsaved(t *testing.T) {
	old := saveAckBound
	saveAckBound = 300 * time.Millisecond
	t.Cleanup(func() { saveAckBound = old })
	setSaveRetry(t, 50*time.Millisecond)
	l := newSaveLog()
	m := savingManager(t, l)
	a := reportedSession(t, m, "alias-a", "a")
	b := reportedSession(t, m, "alias-b", "b")
	l.awaitSaved(t, "holding a and b", func(s SessionSet) bool {
		return holdsArgv(s, "alias-a", "a") && holdsArgv(s, "alias-b", "b")
	})
	del := func(id SessionID) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(id), nil)
		req.SetPathValue("id", string(id))
		rec := httptest.NewRecorder()
		m.handleDelete(rec, req)
		return rec
	}
	l.fail.Store(true)
	rec := del(a)
	var body struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusServiceUnavailable || body.Code != string(codeSessionCloseUnsaved) {
		t.Fatalf("DELETE with a failing store = %d %q, want 503 %q", rec.Code, body.Code, codeSessionCloseUnsaved)
	}
	if slices.ContainsFunc(m.List(), func(i SessionInfo) bool { return i.ID == a }) {
		t.Fatal("the unsaved DELETE left the session live")
	}
	l.fail.Store(false)
	if rec := del(b); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE once the store works = %d, want 204", rec.Code)
	}
	set, _ := l.last()
	if _, ok := recordOf(set, "alias-a"); ok {
		t.Fatalf("the retried save still holds the first deleted tab: %+v", set.Sessions)
	}
}

// TestSessionSetSave_deleteNeverSaved: closing a tab created while every save
// fails answers 503 without claiming the stored set holds it, since no save
// ever did.
func TestSessionSetSave_deleteNeverSaved(t *testing.T) {
	old := saveAckBound
	saveAckBound = 300 * time.Millisecond
	t.Cleanup(func() { saveAckBound = old })
	setSaveRetry(t, 50*time.Millisecond)
	l := newSaveLog()
	l.fail.Store(true)
	m := savingManager(t, l)
	t.Cleanup(func() { l.fail.Store(false) }) // runs before the manager's Shutdown
	id := reportedSession(t, m, "alias-n", "n")
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+string(id), nil)
	req.SetPathValue("id", string(id))
	rec := httptest.NewRecorder()
	m.handleDelete(rec, req)
	var body struct{ Code, Message, Remediation string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusServiceUnavailable || body.Code != string(codeSessionCloseUnsaved) {
		t.Fatalf("DELETE with a failing store = %d %q, want 503 %q", rec.Code, body.Code, codeSessionCloseUnsaved)
	}
	if !strings.Contains(body.Message, "could not be confirmed") {
		t.Errorf("message = %q, want it to say persistence could not be confirmed", body.Message)
	}
	for _, text := range []string{body.Message, body.Remediation} {
		if strings.Contains(text, "still holds") {
			t.Errorf("the 503 claims the stored set holds a tab no save ever held: %q", text)
		}
	}
}

// TestSessionSetSave_duringRestore: a save while RestoreSessionSet runs, and
// after it stopped early, keeps every entry it has not reached at its stored
// position, record included, under the stored layout.
func TestSessionSetSave_duringRestore(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{
			{Alias: "alias-0"},
			{Alias: "alias-1", ProgramResume: &ProgramResume{Argv: []string{"one"}}},
			{Alias: "alias-2", ProgramResume: &ProgramResume{Argv: []string{"two"}}},
		},
		Layout: SessionSetLayout{Left: new(0), Right: new(2), Selected: PaneRight, Handle: 0.5, Open: true},
	}
	ctx, cancel := context.WithCancel(t.Context())
	reached := make(chan struct{})
	plan := func(ctx context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		if i == 1 {
			close(reached)
			<-ctx.Done()
			return CreateSpec{}, false
		}
		return CreateSpec{Alias: e.Alias}, true
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.RestoreSessionSet(ctx, &stored, plan)
		done <- err
	}()
	<-reached
	want := func(s SessionSet) bool {
		return len(s.Sessions) == 3 && s.Sessions[0].Alias == "alias-0" &&
			holdsArgv(s, "alias-1", "one") && holdsArgv(s, "alias-2", "two") &&
			s.Layout.Right != nil && *s.Layout.Right == 2 && s.Layout.Left != nil && *s.Layout.Left == 0
	}
	l.awaitSaved(t, "keeping the unreached entries during the restore", want)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RestoreSessionSet = %v, want context.Canceled", err)
	}
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "keeping the entries and the stored layout after the restore stopped", func(s SessionSet) bool {
		return len(s.Sessions) == 4 && holdsArgv(s, "alias-1", "one") && holdsArgv(s, "alias-2", "two") &&
			s.Sessions[3].Alias == "alias-new" &&
			s.Layout.Left != nil && *s.Layout.Left == 0 && s.Layout.Right != nil && *s.Layout.Right == 2
	})
}

// TestSessionSetSave_everyChangeIsSaved: each record change, and the end of
// a record at its grace, reaches the store without a poll.
func TestSessionSetSave_everyChangeIsSaved(t *testing.T) {
	setResumeGrace(t, 200*time.Millisecond)
	t.Run("applied reports", func(t *testing.T) {
		l := newSaveLog()
		m := savingManager(t, l)
		id := reportedSession(t, m, "alias-r", "a")
		h := handlerOf(t, m, id)
		l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), resumeArgv("b")))
		l.awaitSaved(t, "holding b", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "b") })
		h.handlePTYData(resumeReport(h.resume.token, headPID(h), time.Now().Unix(), "clear=1"))
		l.awaitSaved(t, "after the clear", func(s SessionSet) bool {
			rec, ok := recordOf(s, "alias-r")
			return ok && rec == nil
		})
	})
	t.Run("the first process's exit ends the record", func(t *testing.T) {
		l := newSaveLog()
		m := savingManager(t, l)
		scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
sleep 0.5
exit 3`)
		l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
		l.awaitSaved(t, "once the grace passed", func(s SessionSet) bool {
			rec, ok := recordOf(s, "alias-r")
			return ok && rec == nil
		})
	})
}

// frozen is whether r's session is closed. Unlike beginRead, it leaves the
// reader's in-flight read unsettled, so Shutdown still waits for it.
func frozen(r *resumeRecords) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.frozenAt.IsZero()
}

// TestSessionSetSave_shutdownReadInFlight: a report the reader already read
// when Shutdown starts, but has not yet applied, is in the last save.
func TestSessionSetSave_shutdownReadInFlight(t *testing.T) {
	cases := []struct {
		name   string
		second string
		want   *ProgramResume
	}{
		{"a clear", "clear=1", nil},
		{"a replacement", resumeArgv("next"), &ProgramResume{Argv: []string{"next"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newSaveLog()
			m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
			h, dir := scriptedSession(t, m, "alias-r", reportFn+`report "argv=$(printf prog | base64)"
while [ ! -e go ]; do sleep 0.05; done
report '`+tc.second+`'
exec sleep 60`)
			if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
				t.Fatalf("CreateWith: %v", err)
			}
			l.awaitSaved(t, "holding prog", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "prog") })
			done := make(chan error, 1)
			var armed atomic.Bool
			hold := func() {
				if !armed.CompareAndSwap(true, false) {
					return
				}
				go func() { done <- m.Shutdown(context.Background()) }()
				for deadline := time.Now().Add(waitPatience); !frozen(h.resume) && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
			}
			testPTYReadHold.Store(&hold)
			t.Cleanup(func() { testPTYReadHold.Store(nil) })
			armed.Store(true)
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			case <-time.After(2 * waitPatience):
				t.Fatal("Shutdown never ran: the second report was never read")
			}
			got, _ := l.last()
			want := []SessionSetEntry{{Alias: "alias-r", ProgramResume: tc.want}, {Alias: "alias-plain"}}
			if !slices.EqualFunc(got.Sessions, want, sameSetEntry) {
				t.Fatalf("last save = %+v, want %+v", got.Sessions, want)
			}
		})
	}
}

// TestSessionSetSave_shutdownSavesTheSetAsCaptured: the last save is the set
// CaptureSessionSet took just before, and the manager is shut down.
func TestSessionSetSave_shutdownSavesTheSetAsCaptured(t *testing.T) {
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
	reportedSession(t, m, "alias-r", "prog", "--session", "s-1")
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-plain"}); err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	before := l.awaitSaved(t, "holding both", func(s SessionSet) bool {
		return len(s.Sessions) == 2 && holdsArgv(s, "alias-r", "prog")
	})
	if cap := m.CaptureSessionSet(nil); !sameSessionSet(cap, before) {
		t.Fatalf("CaptureSessionSet = %+v, want the saved %+v", cap, before)
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got, _ := l.last(); !sameSessionSet(got, before) {
		t.Fatalf("last save = %+v, want %+v", got, before)
	}
	if list := m.List(); len(list) != 0 {
		t.Errorf("List after Shutdown = %d sessions, want 0", len(list))
	}
	if _, err := m.CreateWith(CreateSpec{}); err == nil {
		t.Error("CreateWith after Shutdown succeeded, want ErrManagerClosed")
	}
}

// TestSessionSetSave_pendingRestore: a save before the restore starts keeps
// the stored set, and an entry whose create failed stays saved when the
// restore created nothing.
func TestSessionSetSave_pendingRestore(t *testing.T) {
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{
			{Alias: "alias-0", ProgramResume: &ProgramResume{Argv: []string{"zero"}}},
			{Alias: "alias-1"},
		},
		Layout: SessionSetLayout{Left: new(1), Right: new(0), Selected: PaneRight, Handle: 0.4, Open: true},
	}
	whole := func(s SessionSet) bool {
		return len(s.Sessions) == 2 && holdsArgv(s, "alias-0", "zero") && s.Sessions[1].Alias == "alias-1" &&
			s.Layout.Left != nil && *s.Layout.Left == 1 && s.Layout.Right != nil && *s.Layout.Right == 0
	}
	l := newSaveLog()
	m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil), WithPendingRestore(&stored))
	t.Cleanup(func() { shutdownManager(t, m) })
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "the stored entries beside a session opened before the restore", func(s SessionSet) bool {
		return len(s.Sessions) == 3 && holdsArgv(s, "alias-0", "zero") && s.Sessions[2].Alias == "alias-new"
	})
	m.Close(m.List()[0].ID)

	failing := func(SessionID) *Handler { return NewHandler(missingCmd, WithLogger(nil)) }
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Build: failing}, true
	})
	if err != nil || res.Failed != 2 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 2 failed", res, err)
	}
	l.awaitSaved(t, "the stored set after no entry could be created", whole)
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-later"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "the failed entries beside a later session", func(s SessionSet) bool {
		return len(s.Sessions) == 3 && holdsArgv(s, "alias-0", "zero") && s.Sessions[2].Alias == "alias-later"
	})
}

// TestSessionSetSave_shutdownWithNoBudget: a Shutdown whose budget is already
// spent starts no save, so its readers, never waited for, cannot cost the
// saved set its records: the store keeps the set last saved.
func TestSessionSetSave_shutdownWithNoBudget(t *testing.T) {
	for i := range 10 {
		l := newSaveLog()
		m := NewSessionManager(catFactory, WithManagerLogger(nil), WithSessionSetSave(l.save, nil))
		reportedSession(t, m, "alias-r", "a")
		l.awaitSaved(t, "holding a", func(s SessionSet) bool { return holdsArgv(s, "alias-r", "a") })
		for len(l.calls) > 0 {
			<-l.calls
		}
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		err := m.Shutdown(ctx)
		cancel()
		if !errors.Is(err, ErrSaveUnfinished) {
			t.Fatalf("run %d: Shutdown = %v, want ErrSaveUnfinished", i, err)
		}
		time.Sleep(50 * time.Millisecond)
		if n := len(l.calls); n != 0 {
			t.Fatalf("run %d: %d save calls after a Shutdown with no budget, want none", i, n)
		}
		if set, _ := l.last(); !holdsArgv(set, "alias-r", "a") {
			t.Fatalf("run %d: last save %+v, want the record saved before the shutdown", i, set)
		}
	}
}

// TestSessionSetSave_deferredEntry: an entry plan defers is created nowhere
// and stays saved at its place, record included, after the restore and
// beside a later session, while the entries around it are restored.
func TestSessionSetSave_deferredEntry(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{
			{Alias: "alias-0"},
			{Alias: "alias-1", PinnedTitle: "pin", ProgramResume: &ProgramResume{Argv: []string{"one"}}},
			{Alias: "alias-2"},
		},
		Layout: SessionSetLayout{Left: new(0), Right: new(1), Selected: PaneRight, Handle: 0.5, Open: true},
	}
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Alias: e.Alias, Defer: i == 1}, true
	})
	if err != nil || len(res.Restored) != 2 || res.Deferred != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 2 restored and 1 deferred", res, err)
	}
	if n := len(m.List()); n != 2 {
		t.Errorf("%d sessions live, want the 2 that were not deferred", n)
	}
	kept := func(n int) func(SessionSet) bool {
		return func(s SessionSet) bool {
			return len(s.Sessions) == n && s.Sessions[1].Alias == "alias-1" && s.Sessions[1].PinnedTitle == "pin" &&
				holdsArgv(s, "alias-1", "one") && s.Sessions[0].Alias == "alias-0" && s.Sessions[2].Alias == "alias-2"
		}
	}
	l.awaitSaved(t, "keeping the deferred entry in place after the restore", kept(3))
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "keeping the deferred entry beside a later session", kept(4))
	if _, err := m.CreateWith(CreateSpec{Defer: true}); err == nil {
		t.Error("CreateWith(Defer) = nil error, want it refused outside a restore")
	}
}

// TestSessionSetSave_callerLayoutAfterRestore: a restore that keeps its
// progress (a deferred entry) saves the panes the set held when it was
// called, whatever the caller writes through the set's layout afterwards.
func TestSessionSetSave_callerLayoutAfterRestore(t *testing.T) {
	l := newSaveLog()
	m := savingManager(t, l)
	own := processUID()
	stored := SessionSet{
		UID: &own, Version: SessionSetVersion,
		Sessions: []SessionSetEntry{{Alias: "alias-0"}, {Alias: "alias-1"}, {Alias: "alias-2"}},
		Layout:   SessionSetLayout{Left: new(0), Right: new(2), Selected: PaneRight, Handle: 0.5, Open: true},
	}
	res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Alias: e.Alias, Defer: i == 1}, true
	})
	if err != nil || res.Deferred != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want 1 deferred", res, err)
	}
	panes := func(n int) func(SessionSet) bool {
		return func(s SessionSet) bool {
			return len(s.Sessions) == n && s.Layout.Left != nil && *s.Layout.Left == 0 &&
				s.Layout.Right != nil && *s.Layout.Right == 2
		}
	}
	l.awaitSaved(t, "holding the stored panes after the restore", panes(3))
	*stored.Layout.Left, *stored.Layout.Right = 1, 1
	if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
		t.Fatal(err)
	}
	l.awaitSaved(t, "holding the stored panes after the caller rewrote its layout", panes(4))
}

// TestSessionSetSave_restoresOnce: a second RestoreSessionSet is refused
// while the first restore's deferred or unreached entries are saved, so they
// stay in every save.
func TestSessionSetSave_restoresOnce(t *testing.T) {
	own := processUID()
	var stopAfterFirst struct {
		ctx    func() context.Context
		cancel context.CancelFunc
	}
	stopAfterFirst.ctx = func() context.Context {
		ctx, cancel := context.WithCancel(t.Context())
		stopAfterFirst.cancel = cancel
		return ctx
	}
	for _, tc := range []struct {
		name string
		ctx  func() context.Context
		spec func(i int) CreateSpec
		want error
	}{
		{"after a restore that deferred an entry", t.Context, func(i int) CreateSpec { return CreateSpec{Alias: fmt.Sprintf("alias-%d", i), Defer: i == 1} }, nil},
		{"after a restore that stopped after its first entry", stopAfterFirst.ctx, func(i int) CreateSpec {
			stopAfterFirst.cancel()
			return CreateSpec{Alias: fmt.Sprintf("alias-%d", i)}
		}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newSaveLog()
			m := savingManager(t, l)
			stored := SessionSet{
				UID: &own, Version: SessionSetVersion,
				Sessions: []SessionSetEntry{
					{Alias: "alias-0"},
					{Alias: "alias-1", PinnedTitle: "pin", ProgramResume: &ProgramResume{Argv: []string{"one"}}},
				},
			}
			if _, err := m.RestoreSessionSet(tc.ctx(), &stored, func(_ context.Context, i int, _ SessionSetEntry) (CreateSpec, bool) {
				return tc.spec(i), true
			}); !errors.Is(err, tc.want) {
				t.Fatalf("first RestoreSessionSet = %v, want %v", err, tc.want)
			}
			other := SessionSet{UID: &own, Version: SessionSetVersion, Sessions: []SessionSetEntry{{Alias: "other"}}}
			planned := false
			if _, err := m.RestoreSessionSet(t.Context(), &other, func(context.Context, int, SessionSetEntry) (CreateSpec, bool) {
				planned = true
				return CreateSpec{Alias: "other"}, true
			}); !errors.Is(err, ErrRestoreDone) {
				t.Errorf("second RestoreSessionSet = %v, want ErrRestoreDone", err)
			}
			if planned {
				t.Error("the second RestoreSessionSet called its plan")
			}
			if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
				t.Fatal(err)
			}
			l.awaitSaved(t, "keeping the first restore's entry beside a later session", func(s SessionSet) bool {
				return slices.ContainsFunc(s.Sessions, func(e SessionSetEntry) bool { return e.Alias == "alias-new" }) &&
					holdsArgv(s, "alias-1", "one") &&
					!slices.ContainsFunc(s.Sessions, func(e SessionSetEntry) bool { return e.Alias == "other" })
			})
		})
	}
}

// TestSessionSetSave_deferredEntryKeepsItsPane: a deferred entry keeps its
// pane in the saved layout, beside a created entry and when every entry was
// deferred.
func TestSessionSetSave_deferredEntryKeepsItsPane(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred []bool
	}{
		{"beside a created entry", []bool{true, false}},
		{"every entry deferred", []bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newSaveLog()
			m := savingManager(t, l)
			own := processUID()
			stored := SessionSet{
				UID: &own, Version: SessionSetVersion,
				Sessions: []SessionSetEntry{
					{Alias: "alias-0", ProgramResume: &ProgramResume{Argv: []string{"zero"}}},
					{Alias: "alias-1"},
				},
				Layout: SessionSetLayout{Left: new(0), Right: new(1), Selected: PaneRight, Handle: 0.3, Open: true},
			}
			res, err := m.RestoreSessionSet(t.Context(), &stored, func(_ context.Context, i int, e SessionSetEntry) (CreateSpec, bool) {
				return CreateSpec{Alias: e.Alias, Defer: tc.deferred[i]}, true
			})
			if err != nil || res.Deferred == 0 {
				t.Fatalf("RestoreSessionSet = %+v, %v; want a deferred entry", res, err)
			}
			if _, err := m.CreateWith(CreateSpec{Alias: "alias-new"}); err != nil {
				t.Fatal(err)
			}
			l.awaitSaved(t, "keeping the stored two-pane layout over the deferred entry", func(s SessionSet) bool {
				return len(s.Sessions) == 3 && s.Sessions[0].Alias == "alias-0" && holdsArgv(s, "alias-0", "zero") &&
					s.Sessions[1].Alias == "alias-1" && s.Layout.Open && s.Layout.Handle == 0.3 &&
					s.Layout.Left != nil && *s.Layout.Left == 0 && s.Layout.Right != nil && *s.Layout.Right == 1
			})
		})
	}
}
