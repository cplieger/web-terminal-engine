//go:build linux

package terminal

import (
	"fmt"
	"io/fs"
	"maps"
	"syscall"
	"testing"
	"time"
)

// fakeStat is one pid's entry in a fakeProc; err fails its read.
type fakeStat struct {
	err   error
	ppid  int
	start uint64
}

// fakeProc stands in for /proc until the test ends: a pid it does not hold
// reads as gone, and the test changes it between reports.
type fakeProc map[int]fakeStat

func useFakeProc(t *testing.T) fakeProc {
	t.Helper()
	proc := fakeProc{}
	old := readProcStat
	readProcStat = func(pid int) ([]byte, error) {
		st, ok := proc[pid]
		switch {
		case !ok:
			return nil, fs.ErrNotExist
		case st.err != nil:
			return nil, st.err
		}
		return fmt.Appendf(nil, "%d (prog) S %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %d 0 0\n", pid, st.ppid, st.start), nil
	}
	t.Cleanup(func() { readProcStat = old })
	return proc
}

// recordSet is a session's records by the first argv element: the restored
// record's, "" when it has ended, and each owner's by pid.
type recordSet struct {
	owners   map[int]string
	restored string
}

func recordsOf(r *resumeRecords) recordSet {
	r.mu.Lock()
	defer r.mu.Unlock()
	set := recordSet{owners: map[int]string{}}
	if r.restored != nil {
		set.restored = r.restored.rec.Argv[0]
	}
	for pid, o := range r.owners {
		set.owners[pid] = o.rec.Argv[0]
	}
	return set
}

func (s recordSet) equal(o recordSet) bool {
	return s.restored == o.restored && maps.Equal(s.owners, o.owners)
}

// TestProgramResume_ownerIdentity: every report kind takes its effect on the
// record set from what /proc proves about its pid. A rejected report or a
// clear removes the records of its pid, and ends the restored record only
// when the pid is provably the first process or a descendant; a command is
// stored only from an owner that is verified, or gone after it was known.
func TestProgramResume_ownerIdentity(t *testing.T) {
	const head, child = 900100, 900101
	restored := func(t *testing.T, proc fakeProc) *resumeRecords {
		proc[head] = fakeStat{ppid: 1, start: 10}
		r := newTestRecords(t, &ProgramResume{Argv: []string{"restored"}})
		r.started(head)
		return r
	}
	owners := func(t *testing.T, proc fakeProc) *resumeRecords {
		proc[head] = fakeStat{ppid: 1, start: 10}
		proc[child] = fakeStat{ppid: head, start: 20}
		r := newTestRecords(t, nil)
		r.started(head)
		now := time.Now()
		r.apply([]string{
			resumeBody(r.token, head, now.Unix(), resumeArgv("head")),
			resumeBody(r.token, child, now.Unix(), resumeArgv("child")),
		}, now)
		want := recordSet{owners: map[int]string{head: "head", child: "child"}}
		if got := recordsOf(r); !got.equal(want) {
			t.Fatalf("records before the report = %+v, want %+v", got, want)
		}
		return r
	}
	unreadable := fakeStat{err: syscall.EMFILE}
	none := recordSet{owners: map[int]string{}}
	only := func(owners map[int]string) recordSet { return recordSet{owners: owners} }
	standing := recordSet{owners: map[int]string{}, restored: "restored"}

	cases := []struct {
		start    func(*testing.T, fakeProc) *resumeRecords
		identity func(*resumeRecords, fakeProc)
		name     string
		command  recordSet // after a command report
		removal  recordSet // after a clear or a rejected report
		pid      int
	}{
		{
			name: "restored, live first process", start: restored, pid: head,
			identity: func(*resumeRecords, fakeProc) {},
			command:  only(map[int]string{head: "new"}), removal: none,
		},
		{
			name: "restored, gone first process", start: restored, pid: head,
			identity: func(_ *resumeRecords, p fakeProc) { delete(p, head) },
			command:  only(map[int]string{head: "new"}), removal: none,
		},
		{
			name: "restored, unreadable first process", start: restored, pid: head,
			identity: func(_ *resumeRecords, p fakeProc) { p[head] = unreadable },
			command:  none, removal: none,
		},
		{
			name: "restored, first process never readable", pid: head,
			start: func(t *testing.T, p fakeProc) *resumeRecords {
				p[head] = unreadable
				r := newTestRecords(t, &ProgramResume{Argv: []string{"restored"}})
				r.started(head)
				return r
			},
			identity: func(*resumeRecords, fakeProc) {},
			command:  none, removal: none,
		},
		{
			name: "restored, unreadable other pid", start: restored, pid: child,
			identity: func(_ *resumeRecords, p fakeProc) { p[child] = unreadable },
			command:  standing, removal: standing,
		},
		{
			name: "restored, recycled first process pid", start: restored, pid: head,
			identity: func(r *resumeRecords, p fakeProc) {
				r.headExited(time.Now())
				p[head] = fakeStat{ppid: 1, start: 99}
			},
			command: standing, removal: standing,
		},
		{
			name: "owners, live owner", start: owners, pid: child,
			identity: func(*resumeRecords, fakeProc) {},
			command:  only(map[int]string{head: "head", child: "new"}), removal: only(map[int]string{head: "head"}),
		},
		{
			name: "owners, gone owner", start: owners, pid: child,
			identity: func(_ *resumeRecords, p fakeProc) { delete(p, child) },
			command:  only(map[int]string{head: "head", child: "new"}), removal: only(map[int]string{head: "head"}),
		},
		{
			name: "owners, unreadable first process", start: owners, pid: head,
			identity: func(_ *resumeRecords, p fakeProc) { p[head] = unreadable },
			command:  only(map[int]string{child: "child"}), removal: only(map[int]string{child: "child"}),
		},
		{
			name: "owners, unreadable other pid", start: owners, pid: child,
			identity: func(_ *resumeRecords, p fakeProc) { p[child] = unreadable },
			command:  only(map[int]string{head: "head"}), removal: only(map[int]string{head: "head"}),
		},
		{
			name: "owners, recycled owner pid", start: owners, pid: child,
			identity: func(_ *resumeRecords, p fakeProc) { p[child] = fakeStat{ppid: 1, start: 99} },
			command:  only(map[int]string{head: "head"}), removal: only(map[int]string{head: "head"}),
		},
	}
	kinds := []struct {
		want  func(command, removal recordSet) recordSet
		name  string
		pairs string
	}{
		{name: "command", pairs: resumeArgv("new"), want: func(c, _ recordSet) recordSet { return c }},
		{name: "clear", pairs: "clear=1", want: func(_, r recordSet) recordSet { return r }},
		{name: "rejected", pairs: resumeArgv("new") + ":" + resumeCwd("relative"), want: func(_, r recordSet) recordSet { return r }},
		{name: "need rejected", pairs: resumeArgv("new") + ":need=zzz", want: func(_, r recordSet) recordSet { return r }},
		{name: "malformed after the mac", pairs: resumeArgv("new") + ":junk", want: func(_, r recordSet) recordSet { return r }},
	}
	for _, tc := range cases {
		for _, k := range kinds {
			t.Run(tc.name+", "+k.name, func(t *testing.T) {
				proc := useFakeProc(t)
				r := tc.start(t, proc)
				tc.identity(r, proc)
				now := time.Now()
				r.apply([]string{resumeBody(r.token, tc.pid, now.Unix(), k.pairs)}, now)
				want := k.want(tc.command, tc.removal)
				if got := recordsOf(r); !got.equal(want) {
					t.Errorf("records = %+v, want %+v", got, want)
				}
			})
		}
	}
}
