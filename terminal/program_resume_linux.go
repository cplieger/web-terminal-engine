//go:build linux

package terminal

import (
	"bytes"
	"strconv"
)

// programResumeSupported: owners are validated through /proc.
const programResumeSupported = true

// procStatMaxBytes bounds a /proc/<pid>/stat read; the line is well under 1 KiB.
const procStatMaxBytes = 4 << 10

// readProcIdentity reads pid's identity and parent from /proc/<pid>/stat; ok
// is false when pid is gone or a zombie.
func readProcIdentity(pid int) (id procIdentity, ppid int, ok bool) {
	if pid < 1 {
		return procIdentity{}, 0, false
	}
	stat, ok := readProcBounded("/proc/"+strconv.Itoa(pid)+"/stat", procStatMaxBytes)
	if !ok {
		return procIdentity{}, 0, false
	}
	return parseProcIdentity(pid, stat)
}

// procAlive reports whether id still runs: same pid and start time, and not
// a zombie.
func procAlive(id procIdentity) bool {
	got, _, ok := readProcIdentity(id.pid)
	return ok && got == id
}

// parseProcIdentity reads a stat line. Fields are counted right of the last
// ')', since the executable name in field 2 may hold spaces and parentheses:
// f[0] is field 3 (state), f[1] field 4 (ppid), f[19] field 22 (starttime).
func parseProcIdentity(pid int, stat []byte) (procIdentity, int, bool) {
	_, after, found := bytes.CutLast(stat, []byte(")"))
	f := bytes.Fields(after)
	if !found || len(f) < 20 || len(f[0]) == 0 {
		return procIdentity{}, 0, false
	}
	switch f[0][0] {
	case 'Z', 'X', 'x':
		return procIdentity{}, 0, false
	}
	ppid, err := strconv.Atoi(string(f[1]))
	if err != nil {
		return procIdentity{}, 0, false
	}
	start, err := strconv.ParseUint(string(f[19]), 10, 64)
	if err != nil {
		return procIdentity{}, 0, false
	}
	return procIdentity{pid: pid, start: start}, ppid, true
}
