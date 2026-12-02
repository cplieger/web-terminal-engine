//go:build unix

package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const chimeDECPS = "\x1b[3;5;13,~\x1b[3;5;17,~\x1b[3;13;20,~"

var chimeNotes = []soundNoteJSON{{3, 5, 13}, {3, 5, 17}, {3, 13, 20}}

// take drains q the way the stream writer does, without a connection.
func (q *subQueue) take() ([]statusEvent, bool) {
	var evs []statusEvent
	for {
		ev, ok, open := q.next()
		if !ok {
			return evs, open
		}
		evs = append(evs, ev)
	}
}

// gatedFlushWriter is a ResponseWriter whose Flush reports on flushing and
// waits on release until free is set, so a test controls a slow client. The
// test's cleanup closes closed, which frees a writer still inside Flush.
type gatedFlushWriter struct {
	header   http.Header
	flushing chan struct{}
	release  chan struct{}
	closed   chan struct{}
	body     bytes.Buffer
	free     atomic.Bool
}

func newGatedFlushWriter(t *testing.T) *gatedFlushWriter {
	w := &gatedFlushWriter{header: http.Header{}, flushing: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	t.Cleanup(func() { close(w.closed) })
	return w
}

func (w *gatedFlushWriter) Header() http.Header         { return w.header }
func (w *gatedFlushWriter) Write(b []byte) (int, error) { return w.body.Write(b) }
func (w *gatedFlushWriter) WriteHeader(int)             {}
func (w *gatedFlushWriter) Flush() {
	if w.free.Load() {
		return
	}
	select {
	case w.flushing <- struct{}{}:
	case <-w.closed:
		return
	}
	select {
	case <-w.release:
	case <-w.closed:
	}
}

// startWriteQueued runs writeQueued on w and returns the channel its result
// arrives on.
func startWriteQueued(ctx context.Context, w *gatedFlushWriter, q *subQueue) <-chan bool {
	done := make(chan bool, 1)
	go func() { done <- writeQueued(ctx, w, http.NewResponseController(w), q) }()
	return done
}

// awaitFlush waits for the writer to enter Flush, failing if it returns first
// or does neither within five seconds.
func (w *gatedFlushWriter) awaitFlush(t *testing.T, done <-chan bool) {
	t.Helper()
	select {
	case <-w.flushing:
	case open := <-done:
		t.Fatalf("the writer returned %v before the flush", open)
	case <-time.After(5 * time.Second):
		t.Fatal("the writer never flushed")
	}
}

// releaseFlush lets the Flush awaitFlush saw return.
func (w *gatedFlushWriter) releaseFlush(t *testing.T) {
	t.Helper()
	select {
	case w.release <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("no flush waited for release")
	}
}

// soundServer is a manager with its background sweep stopped, so each test
// sweeps by hand, and the API mounted on a test server.
func soundServer(t *testing.T) (*SessionManager, *httptest.Server) {
	t.Helper()
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	m.stopSweep()
	mux := http.NewServeMux()
	m.MountAPI(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return m, srv
}

// sweepAndBroadcast runs one sweep and fans its events out, returning them.
func sweepAndBroadcast(m *SessionManager) []statusEvent {
	evs := m.diffStatuses()
	for i := range evs {
		m.broadcast(&evs[i])
	}
	return evs
}

func soundEventFor(evs []statusEvent, id SessionID) (statusEvent, bool) {
	for _, ev := range evs {
		if ev.ID == id {
			return ev, true
		}
	}
	return statusEvent{}, false
}

func soundSession(t *testing.T, m *SessionManager) (SessionID, *Handler) {
	t.Helper()
	id, err := m.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	h := handlerOf(t, m, id)
	_ = m.diffStatuses() // the session's first event, so later sweeps emit only changes
	return id, h
}

func assertNoSoundKeys(t *testing.T, source string, obj map[string]any) {
	t.Helper()
	if obj == nil {
		t.Fatalf("%s does not name the session", source)
	}
	for _, k := range []string{"sound", "soundSeq"} {
		if _, ok := obj[k]; ok {
			t.Errorf("%s carries %q: %v", source, k, obj)
		}
	}
}

func TestStatusSound_oneEventCarriesTheNotes(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)

	h.handlePTYData([]byte(chimeDECPS))
	ev, ok := soundEventFor(m.diffStatuses(), id)
	if !ok {
		t.Fatal("the sweep after a DECPS write emitted no event for the session")
	}
	if !slices.Equal(ev.Sound, chimeNotes) || ev.SoundSeq != 1 || !ev.soundOnly {
		t.Fatalf("event sound = %v seq %d soundOnly %v, want %v seq 1 soundOnly", ev.Sound, ev.SoundSeq, ev.soundOnly, chimeNotes)
	}
	if evs := m.diffStatuses(); len(evs) != 0 {
		t.Errorf("a quiet sweep after the sound emitted %d events, want 0", len(evs))
	}

	h.handlePTYData([]byte("\x1b]9;4;1;50\x07"))
	ev, ok = soundEventFor(m.diffStatuses(), id)
	if !ok {
		t.Fatal("a progress change emitted no event")
	}
	if ev.Sound != nil || ev.SoundSeq != 0 || ev.soundOnly {
		t.Errorf("a status-only change carries sound %v seq %d soundOnly %v, want none", ev.Sound, ev.SoundSeq, ev.soundOnly)
	}

	h.handlePTYData([]byte("\x1b]9;4;1;60\x07\x1b[2;4;1,~"))
	ev, _ = soundEventFor(m.diffStatuses(), id)
	if len(ev.Sound) != 1 || ev.SoundSeq != 2 || ev.soundOnly {
		t.Errorf("a sound beside a status change = %v seq %d soundOnly %v, want one note, seq 2, not sound-only", ev.Sound, ev.SoundSeq, ev.soundOnly)
	}
}

func TestStatusSound_twoWritesBetweenSweepsArriveAsOneEvent(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)

	h.handlePTYData([]byte("\x1b[3;5;13,~"))
	h.handlePTYData([]byte("\x1b[3;5;17,~\x1b[3;13;20,~"))
	evs := m.diffStatuses()
	if len(evs) != 1 {
		t.Fatalf("the sweep emitted %d events, want 1", len(evs))
	}
	if ev := evs[0]; ev.ID != id || !slices.Equal(ev.Sound, chimeNotes) || ev.SoundSeq != 1 {
		t.Errorf("event = %s %v seq %d, want %s %v seq 1", ev.ID, ev.Sound, ev.SoundSeq, id, chimeNotes)
	}
}

func TestStatusSound_jsonKeys(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)
	h.handlePTYData([]byte("\x1b[3;5;13,~"))
	ev, _ := soundEventFor(m.diffStatuses(), id)
	b, err := json.Marshal(&ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := string(obj["soundSeq"]); got != "1" {
		t.Errorf("soundSeq = %s, want 1", got)
	}
	var notes []map[string]any
	if err := json.Unmarshal(obj["sound"], &notes); err != nil {
		t.Fatalf("sound = %s: %v", obj["sound"], err)
	}
	want := []map[string]any{{"volume": float64(3), "duration": float64(5), "note": float64(13)}}
	if !reflect.DeepEqual(notes, want) {
		t.Errorf("sound = %s, want %v", obj["sound"], want)
	}
	if _, ok := obj["soundOnly"]; ok {
		t.Error("the unexported soundOnly marker reached the wire")
	}
}

func TestStatusSound_removedEventCarriesNone(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)
	h.handlePTYData([]byte(chimeDECPS))
	if !m.Close(id) {
		t.Fatal("Close = false")
	}
	ev, ok := soundEventFor(m.diffStatuses(), id)
	if !ok || !ev.Removed {
		t.Fatalf("event after Close = %+v, want a Removed event", ev)
	}
	if ev.Sound != nil || ev.SoundSeq != 0 {
		t.Errorf("the Removed event carries sound %v seq %d, want none", ev.Sound, ev.SoundSeq)
	}
}

func TestStatusSound_everySubscriberGetsTheEventOnce(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)
	a, okA := m.subscribe()
	b, okB := m.subscribe()
	if !okA || !okB {
		t.Fatal("subscribe refused below the cap")
	}
	h.handlePTYData([]byte(chimeDECPS))
	sweepAndBroadcast(m)
	sweepAndBroadcast(m)
	for name, q := range map[string]*subQueue{"a": a, "b": b} {
		evs, _ := q.take()
		if len(evs) != 1 || evs[0].ID != id || !slices.Equal(evs[0].Sound, chimeNotes) {
			t.Errorf("subscriber %s received %+v, want one event carrying the chime", name, evs)
		}
	}
}

func TestStatusSound_noReplayToLaterReaders(t *testing.T) {
	t.Run("a sync after the sweep and a list read", func(t *testing.T) {
		m, srv := soundServer(t)
		id, h := soundSession(t, m)
		q, _ := m.subscribe()
		h.handlePTYData([]byte(chimeDECPS))
		sweepAndBroadcast(m)
		if evs, _ := q.take(); len(evs) != 1 || evs[0].Sound == nil {
			t.Fatalf("the connected subscriber received %+v, want the sound", evs)
		}
		m.unsubscribe(q)
		assertNoSoundKeys(t, "GET /api/sessions", polledWire(t, srv, id))
		assertNoSoundKeys(t, "a reconnect's initial sync", syncedWire(t, srv, m, id))
		assertNoSoundKeys(t, "a new subscriber's initial sync", syncedWire(t, srv, m, id))
	})
	t.Run("a sweep with no subscriber", func(t *testing.T) {
		m, srv := soundServer(t)
		id, h := soundSession(t, m)
		h.handlePTYData([]byte(chimeDECPS))
		sweepAndBroadcast(m)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+SessionEventsPath, http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET events: %v", err)
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		assertNoSoundKeys(t, "the initial sync", nextData(t, sc, id))
		h.handlePTYData([]byte("\x1b]9;4;1;50\x07"))
		sweepAndBroadcast(m)
		assertNoSoundKeys(t, "the next live event", nextData(t, sc, id))
	})
}

func TestStatusSound_encodedNotesOwnTheirBatch(t *testing.T) {
	m, _ := soundServer(t)
	id, h := soundSession(t, m)
	h.handlePTYData([]byte(chimeDECPS))
	ev, _ := soundEventFor(m.diffStatuses(), id)
	h.handlePTYData([]byte("\x1b[7;9;1;2;3,~"))
	b, err := json.Marshal(&ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Sound []soundNoteJSON `json:"sound"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !slices.Equal(got.Sound, chimeNotes) {
		t.Errorf("batch A encoded after a batch B write = %v, want %v", got.Sound, chimeNotes)
	}
}

func TestStatusSound_restoredSessionCarriesNone(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	m.stopSweep()
	id := reportedSession(t, m, "alias-r", "prog", "--session", "s-1")
	h := handlerOf(t, m, id)
	h.handlePTYData([]byte("hello\r\n" + chimeDECPS))
	set := m.CaptureSessionSet(nil)
	snap, ok := h.Text(0)
	if !ok || len(set.Sessions) != 1 || set.Sessions[0].ProgramResume == nil {
		t.Fatalf("capture = %+v (text ok %v), want one session with its record", set, ok)
	}

	m2, srv := soundServer(t)
	res, err := m2.RestoreSessionSet(t.Context(), &set, func(_ context.Context, _ int, e SessionSetEntry) (CreateSpec, bool) {
		return CreateSpec{Alias: e.Alias, Build: resumeFactory(t, WithRestoredProgram(*e.ProgramResume))}, true
	})
	if err != nil || len(res.Restored) != 1 {
		t.Fatalf("RestoreSessionSet = %+v, %v; want one restored", res, err)
	}
	rid := res.Restored[0].Info.ID
	handlerOf(t, m2, rid).handlePTYData([]byte(strings.ReplaceAll(snap.Text, "\n", "\r\n")))
	assertNoSoundKeys(t, "the restored session's initial sync", syncedWire(t, srv, m2, rid))
	ev, ok := soundEventFor(m2.diffStatuses(), rid)
	if !ok {
		t.Fatal("the restored session's first sweep emitted no event")
	}
	if ev.Sound != nil || ev.SoundSeq != 0 {
		t.Errorf("the restored session's first sweep carries sound %v seq %d, want none", ev.Sound, ev.SoundSeq)
	}
}

func TestStatusSound_backpressure(t *testing.T) {
	t.Run("sound-only events are shed before a subscriber is dropped", func(t *testing.T) {
		m, _ := soundServer(t)
		fast, _ := m.subscribe()
		slow, _ := m.subscribe()
		heard := 0
		for i := range 100 {
			ev := statusEvent{ID: "s", Status: StatusIdle, Sound: chimeNotes, SoundSeq: uint64(i + 1), soundOnly: true}
			m.broadcast(&ev)
			evs, _ := fast.take()
			heard += len(evs)
		}
		removed := statusEvent{ID: "s", Status: StatusExited, Removed: true, ProgressValue: progressAbsent}
		m.broadcast(&removed)
		if evs, _ := fast.take(); len(evs) != 1 || !evs[0].Removed {
			t.Errorf("the fast subscriber's last take = %+v, want the removal", evs)
		}
		if heard != 100 {
			t.Errorf("the fast subscriber heard %d sounds, want 100", heard)
		}
		m.subsMu.Lock()
		_, present := m.subs[slow]
		m.subsMu.Unlock()
		if !present {
			t.Fatal("sound-only traffic dropped the constrained subscriber")
		}
		evs, open := slow.take()
		if !open || len(evs) > subscriberBuffer || len(evs) == 0 || !evs[len(evs)-1].Removed {
			t.Fatalf("the constrained subscriber holds %d events (open %v), want at most %d ending with the removal", len(evs), open, subscriberBuffer)
		}
		for i := 1; i < len(evs)-1; i++ {
			if evs[i].SoundSeq <= evs[i-1].SoundSeq {
				t.Fatalf("event %d has soundSeq %d after %d, want the order kept", i, evs[i].SoundSeq, evs[i-1].SoundSeq)
			}
		}
	})
	t.Run("the stream writer leaves unsent sounds sheddable", func(t *testing.T) {
		m, _ := soundServer(t)
		q, _ := m.subscribe()
		for i := range subscriberBuffer {
			ev := statusEvent{ID: "s", Status: StatusIdle, Sound: chimeNotes, SoundSeq: uint64(i + 1), soundOnly: true}
			m.broadcast(&ev)
		}
		w := newGatedFlushWriter(t)
		done := startWriteQueued(t.Context(), w, q)
		w.awaitFlush(t, done)
		ord := statusEvent{ID: "s", Status: StatusWorking}
		for range subscriberBuffer {
			m.broadcast(&ord)
		}
		w.releaseFlush(t)
		w.awaitFlush(t, done)
		removed := statusEvent{ID: "s", Status: StatusExited, Removed: true, ProgressValue: progressAbsent}
		m.broadcast(&removed)
		m.subsMu.Lock()
		_, present := m.subs[q]
		m.subsMu.Unlock()
		w.free.Store(true)
		w.releaseFlush(t)
		var open bool
		select {
		case open = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the writer never drained the queue")
		}
		if !present || !open {
			t.Fatalf("a removal offered while the writer flushed dropped the subscriber (present %v, open %v)", present, open)
		}
		frames := strings.Split(strings.TrimSpace(w.body.String()), "\n\n")
		var last statusEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frames[len(frames)-1], "data: ")), &last); err != nil || !last.Removed {
			t.Fatalf("the connection's last frame = %q (%v), want the removal", frames[len(frames)-1], err)
		}
	})
	t.Run("a cancelled request stops the writer before its next event", func(t *testing.T) {
		m, _ := soundServer(t)
		q, _ := m.subscribe()
		for i := range subscriberBuffer {
			ev := statusEvent{ID: "s", Status: StatusIdle, Sound: chimeNotes, SoundSeq: uint64(i + 1), soundOnly: true}
			m.broadcast(&ev)
		}
		ctx, cancel := context.WithCancel(t.Context())
		w := newGatedFlushWriter(t)
		done := startWriteQueued(ctx, w, q)
		w.awaitFlush(t, done)
		cancel()
		w.releaseFlush(t)
		select {
		case open := <-done:
			if open {
				t.Error("writeQueued after cancellation = true, want false")
			}
		case <-w.flushing:
			t.Fatal("the writer flushed a second event after its request was cancelled")
		case <-time.After(5 * time.Second):
			t.Fatal("the writer never returned after its request was cancelled")
		}
		if n := strings.Count(w.body.String(), "data: "); n != 1 {
			t.Errorf("the writer wrote %d frames, want the one in flight at the cancel", n)
		}
	})
	t.Run("ordinary events still drop a subscriber that does not drain", func(t *testing.T) {
		m, _ := soundServer(t)
		q, _ := m.subscribe()
		ev := statusEvent{ID: "s", Status: StatusIdle}
		for range subscriberBuffer + 1 {
			m.broadcast(&ev)
		}
		m.subsMu.Lock()
		_, present := m.subs[q]
		m.subsMu.Unlock()
		if present {
			t.Fatal("65 ordinary events left the subscriber connected, want it dropped")
		}
	})
	t.Run("a full queue offered a sound-only event keeps its own", func(t *testing.T) {
		m, _ := soundServer(t)
		q, _ := m.subscribe()
		ev := statusEvent{ID: "s", Status: StatusIdle}
		for range subscriberBuffer {
			m.broadcast(&ev)
		}
		snd := statusEvent{ID: "s", Status: StatusIdle, Sound: chimeNotes, SoundSeq: 1, soundOnly: true}
		m.broadcast(&snd)
		evs, open := q.take()
		if !open || len(evs) != subscriberBuffer || slices.ContainsFunc(evs, func(e statusEvent) bool { return e.soundOnly }) {
			t.Errorf("take = %d events (open %v), want the %d ordinary ones and no sound", len(evs), open, subscriberBuffer)
		}
	})
}

func TestStatusSound_streamDeliversTheSound(t *testing.T) {
	m, srv := soundServer(t)
	id, h := soundSession(t, m)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+SessionEventsPath, http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	assertNoSoundKeys(t, "the initial sync", nextData(t, sc, id))
	h.handlePTYData([]byte(chimeDECPS))
	sweepAndBroadcast(m)
	obj := nextData(t, sc, id)
	if obj["soundSeq"] != float64(1) {
		t.Errorf("live soundSeq = %v, want 1", obj["soundSeq"])
	}
	notes, _ := obj["sound"].([]any)
	if len(notes) != 3 {
		t.Errorf("live sound = %v, want three notes", obj["sound"])
	}
}
