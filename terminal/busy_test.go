package terminal

import (
	"errors"
	"testing"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// What is in front of a shell counts by how long it has been there, and a program that reports
// its state by what it says.
func TestBusy(t *testing.T) {
	const npm, agent = 42, 43
	in := func(front int, name string) *statusRaw {
		return &statusRaw{progress: -1, autoProbe: autoTitleProbe{ok: true, pgid: max(front, 7), front: front, procName: name}}
	}
	says := func(front int, name, state string, seq uint64) *statusRaw {
		it := in(front, name)
		it.programSeen, it.programState, it.programSeq = true, state, seq
		return it
	}
	for name, c := range map[string]struct {
		sweeps  []*statusRaw
		running string
		busy    bool
	}{
		"a shell at its prompt":                     {[]*statusRaw{in(0, "")}, "", false},
		"a command that has just begun":             {[]*statusRaw{in(npm, "npm")}, "", false},
		"a command that runs":                       {[]*statusRaw{in(npm, "npm"), in(npm, "npm")}, "npm", true},
		"a pipeline whose first program has ended":  {[]*statusRaw{in(npm, ""), in(npm, "")}, "", true},
		"a command that has ended":                  {[]*statusRaw{in(npm, "npm"), in(npm, "npm"), in(0, "")}, "", false},
		"a moment without an answer":                {[]*statusRaw{in(npm, "npm"), in(npm, "npm"), {progress: -1}}, "npm", true},
		"the session's own agent works":             {[]*statusRaw{says(0, "", vt.ProgramStateWorking, 1)}, "", true},
		"the session's own agent asks in its work":  {[]*statusRaw{says(0, "", vt.ProgramStateBlocked, 1)}, "", true},
		"the session's own agent waits for a turn":  {[]*statusRaw{says(0, "", vt.ProgramStateDone, 1)}, "", false},
		"an agent in a shell waits for a turn":      {[]*statusRaw{says(agent, "agent", vt.ProgramStateIdle, 1), says(agent, "agent", vt.ProgramStateIdle, 1)}, "", false},
		"an agent in a shell works":                 {[]*statusRaw{says(agent, "agent", vt.ProgramStateWorking, 1), says(agent, "agent", vt.ProgramStateWorking, 1)}, "agent", true},
		"a command after an agent that has spoken":  {[]*statusRaw{says(agent, "agent", vt.ProgramStateIdle, 1), says(npm, "npm", vt.ProgramStateIdle, 1), says(npm, "npm", vt.ProgramStateIdle, 1)}, "npm", true},
		"a program that shows how far it is":        {[]*statusRaw{{progress: 1, autoProbe: autoTitleProbe{ok: true, pgid: 7}}}, "", true},
		"something goes on beside an idle program":  {[]*statusRaw{{progress: -1, activity: SessionActivity{State: ActivityWorking, Count: 1}}}, "", true},
		"a session whose program has ended":         {[]*statusRaw{in(npm, "npm"), in(npm, "npm"), {progress: -1, exited: true}}, "", false},
		"a program that names itself in the title":  {[]*statusRaw{func() *statusRaw { it := in(npm, "npm"); it.oscTitle = "build"; return it }(), in(npm, "npm")}, "npm", true},
		"another command in the place of the first": {[]*statusRaw{in(npm, "npm"), in(npm, "npm"), in(agent, "less")}, "npm", true},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, tr := NewSessionManager(catFactory), &session{}, &statusTracker{}
			t.Cleanup(func() { shutdownManager(t, m) })
			for _, it := range c.sweeps {
				it.tr = tr
				if !tr.seenFrontAt.IsZero() {
					tr.seenFrontAt = time.Now().Add(-autoTitleConfirm)
				}
				m.sweepSession(s, it)
			}
			if got := committedOf(tr).cut; got.busy != c.busy || got.running != c.running {
				t.Errorf("busy %t with %q, want %t with %q", got.busy, got.running, c.busy, c.running)
			}
		})
	}
}

// The list says it of a real shell: of the command in front of it, also under a title of its
// own, and not of a job in the background.
func TestBusyInAShell(t *testing.T) {
	if !jobControlWorks(t) {
		t.Skip("/bin/sh does not honour set -m here")
	}
	m := NewSessionManager(func(SessionID) *Handler { return NewHandler([]string{"/bin/sh"}) })
	t.Cleanup(func() { shutdownManager(t, m) })
	info, err := m.Create()
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	h := m.sessions[info].handler
	m.mu.Unlock()
	if err := h.StartEager(); err != nil {
		t.Fatal(err)
	}
	type_ := func(text string) {
		t.Helper()
		if _, err := h.ptmx.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	shows := func(busy bool, running string) {
		t.Helper()
		var got SessionInfo
		for deadline := time.Now().Add(waitPatience); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got = m.List()[0]; got.Busy == busy && got.Running == running {
				return
			}
		}
		t.Fatalf("the list says busy %t with %q, want %t with %q", got.Busy, got.Running, busy, running)
	}
	type_("set -m; printf '\\033]0;mine\\007'; sleep 30\n")
	shows(true, "sleep")
	id := m.List()[0].Terminal
	if _, err := m.CloseIdleTerminal(t.Context(), id); !errors.Is(err, ErrTerminalBusy) || len(m.List()) != 1 {
		t.Fatalf("a close that nobody was asked about answers %v, and %d are left", err, len(m.List()))
	}
	type_("\x03")
	shows(false, "")
	type_("sleep 30 &\n")
	time.Sleep(autoTitleConfirm + 3*statusSweepInterval)
	shows(false, "")

	// What has begun this moment is in no list yet, and a close sees it all the same.
	type_("sleep 31\n")
	for deadline := time.Now().Add(waitPatience); h.probeAutoTitle(true).front == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command never runs")
		}
	}
	if _, err := m.CloseIdleTerminal(t.Context(), id); !errors.Is(err, ErrTerminalBusy) {
		t.Fatalf("a close right after the command has begun answers %v", err)
	}
	type_("\x03")
	for deadline := time.Now().Add(waitPatience); ; time.Sleep(20 * time.Millisecond) {
		if _, err := m.CloseIdleTerminal(t.Context(), id); err == nil {
			break
		} else if !errors.Is(err, ErrTerminalBusy) || time.Now().After(deadline) {
			t.Fatalf("the close of an idle one answers %v", err)
		}
	}
	if left := m.List(); len(left) != 0 {
		t.Errorf("there is still %v", left)
	}
}
