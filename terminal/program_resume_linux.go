//go:build linux

package terminal

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// programResumeSupported: owners are validated through /proc.
const programResumeSupported = true

// procStatMaxBytes bounds a /proc/<pid>/stat read; the line is well under 1 KiB.
const procStatMaxBytes = 4 << 10

// readProcStat reads /proc/<pid>/stat; a var so tests can fail a read.
var readProcStat = func(pid int) ([]byte, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- procfs path built from a numeric pid
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, procStatMaxBytes))
}

// readProcIdentity reads pid's identity, parent and state. Only a missing
// /proc entry or ESRCH proves pid gone; any other read error is procUnknown.
func readProcIdentity(pid int) (id procIdentity, ppid int, st procState) {
	if pid < 1 {
		return procIdentity{}, 0, procGone
	}
	stat, err := readProcStat(pid)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH):
		return procIdentity{}, 0, procGone
	case err != nil:
		return procIdentity{}, 0, procUnknown
	}
	return parseProcIdentity(pid, stat)
}

// parseProcIdentity reads a stat line. Fields are counted right of the last
// ')', since the executable name in field 2 may hold spaces and parentheses:
// f[0] is field 3 (state), f[1] field 4 (ppid), f[19] field 22 (starttime).
// A zombie keeps its identity, since it is unreaped and its pid not reused.
func parseProcIdentity(pid int, stat []byte) (procIdentity, int, procState) {
	_, after, found := bytes.CutLast(stat, []byte(")"))
	f := bytes.Fields(after)
	if !found || len(f) < 20 || len(f[0]) == 0 {
		return procIdentity{}, 0, procUnknown
	}
	st := procRunning
	switch f[0][0] {
	case 'Z':
		st = procZombie
	case 'X', 'x':
		return procIdentity{}, 0, procGone
	}
	ppid, err := strconv.Atoi(string(f[1]))
	if err != nil {
		return procIdentity{}, 0, procUnknown
	}
	start, err := strconv.ParseUint(string(f[19]), 10, 64)
	if err != nil {
		return procIdentity{}, 0, procUnknown
	}
	return procIdentity{pid: pid, start: start}, ppid, st
}
