//go:build linux

package terminal

import (
	"context"
	"strings"
	"testing"
)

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
