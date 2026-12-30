package terminal

import (
	"bytes"
	"os"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// carriesAShell names the programs that take every key for themselves although a shell's
// prompt can be behind them: those that carry another machine's, user's or container's
// terminal, those that show a terminal kept elsewhere and hand its queries on, and the
// shells that read keys as an editor does. The names are comm's, which the kernel cuts at
// 15 bytes.
var carriesAShell = map[string]bool{
	"ssh": true, "autossh": true, "sshpass": true, "dbclient": true, "mosh-client": true, "et": true, "telnet": true, "tsh": true, "session-manager": true, "adb": true,
	"sudo": true, "run0": true, "systemd-run": true, "systemd-nspawn": true, "machinectl": true,
	"docker": true, "podman": true, "nerdctl": true, "ctr": true, "crictl": true, "kubectl": true, "k3s": true, "oc": true, "lxc": true, "lxc-attach": true, "incus": true, "distrobox": true, "virsh": true,
	"tmux: client": true, "tmate: client": true, "screen": true, "dtach": true, "abduco": true,
	"picocom": true, "minicom": true, "tio": true, "cu": true, "socat": true, "nc": true,
	"ksh": true, "ksh93": true, "mksh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true,
}

// plainShell names what BusyBox's shell runs as. Its prompt takes every key too. While it
// runs a script, the program that the script waits for is its child and reads the terminal.
// What it runs beside its prompt does not.
var plainShell = map[string]bool{"sh": true, "ash": true, "hush": true, "busybox": true}

// otherShells names the shells whose prompt leaves Ctrl+C a signal. One of them counts only
// in a terminal that the program in front has opened for it.
var otherShells = map[string]bool{"bash": true, "dash": true, "zsh": true, "fish": true, "csh": true, "tcsh": true, "yash": true}

// maxGroupLooked bounds the processes shellBehind looks at.
const maxGroupLooked = 64

// programReads reports whether the program in front has taken every key for itself, Ctrl+C
// included, as an editor or an agent does before it asks the terminal something. The
// prompts of bash, zsh and fish read single keys too, but leave Ctrl+C a signal, and a
// program such as cat leaves the terminal in line mode. So text that is only shown gets no
// answer that would stand at a prompt (docs/security-model.md). Caller holds h.mu.
func (h *Handler) programReads() bool {
	if h.ptmx == nil || h.ptyClosed {
		return false
	}
	rc, err := h.ptmx.SyscallConn()
	if err != nil {
		return false
	}
	keys := false
	err = rc.Control(func(fd uintptr) {
		t, ctlErr := unix.IoctlGetTermios(int(fd), unix.TCGETS)
		keys = ctlErr == nil && t.Lflag&(unix.ICANON|unix.ECHO) == 0 &&
			(t.Lflag&unix.ISIG == 0 || t.Cc[unix.VINTR] == ctrlG)
	})
	if err != nil || !keys {
		return false
	}
	pgid, err := foregroundPGID(h.ptmx)
	return err == nil && !shellBehind(pgid)
}

// ctrlG is where an editor that keeps signals on moves the interrupt key.
const ctrlG = 7

// shellBehind reports whether a shell's prompt can be behind the program in front. It
// looks at the group's leader and at what the leader started in its group, as a script or
// make does. A process that has started a shell in another terminal carries that one,
// whatever its own name is. One that has no terminal for its input is a helper that an agent
// talks to through a pipe. A leader that cannot be read is a doubt, and the answer is yes.
func shellBehind(pgid int) bool {
	leader, ok := readProcTTY(pgid)
	if !ok {
		return true
	}
	group := []int{pgid}
	for i := 0; i < len(group) && i < maxGroupLooked; i++ {
		pid := group[i]
		started, ok := leader.startedBy(pid)
		comm := readComm(pid)
		if !ok || comm == "" && pid == pgid {
			return true
		}
		prompt := carriesAShell[comm] || plainShell[comm] && !slices.ContainsFunc(started, readsTerminal)
		if prompt && (pid == pgid || readsTerminal(pid)) {
			return true
		}
		group = append(group, started...)
	}
	return len(group) > maxGroupLooked
}

// procTTY is a process's group and the device number of its terminal, 0 for none.
type procTTY struct{ pgid, tty int }

// startedBy is what pid has started in the group at this terminal. It is false when pid has
// started a shell in another terminal, or when nobody can say, as on a kernel without
// CONFIG_PROC_CHILDREN.
func (at procTTY) startedBy(pid int) (group []int, ok bool) {
	children, ok := procChildren(pid)
	if !ok {
		return nil, pid != at.pgid
	}
	for _, child := range children {
		switch of, ok := readProcTTY(child); {
		case !ok:
		case of.pgid == at.pgid:
			group = append(group, child)
		case of.tty != 0 && of.tty != at.tty:
			if comm := readComm(child); otherShells[comm] || plainShell[comm] || carriesAShell[comm] {
				return nil, false
			}
		}
	}
	return group, true
}

// readComm is "" for a process that is gone.
func readComm(pid int) string {
	comm, err := os.ReadFile(procPath(pid, "comm")) // #nosec G304 -- procPath(int, literal)
	if err != nil {
		return ""
	}
	return string(bytes.TrimSpace(comm))
}

// readsTerminal is true in doubt: another user's process does not show its input.
func readsTerminal(pid int) bool {
	in, err := os.Readlink(procPath(pid, "fd/0"))
	return err != nil || in != os.DevNull && !strings.HasPrefix(in, "pipe:") && !strings.HasPrefix(in, "socket:")
}

func readProcTTY(pid int) (procTTY, bool) {
	stat, err := readProcBounded(procPath(pid, "stat"))
	if err != nil {
		return procTTY{}, false
	}
	// The name in brackets can hold anything, a bracket too: state, ppid, pgrp, session and
	// tty_nr follow the last one.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 5 {
		return procTTY{}, false
	}
	pgid, pgidErr := strconv.Atoi(fields[2])
	tty, ttyErr := strconv.Atoi(fields[4])
	return procTTY{pgid: pgid, tty: tty}, pgidErr == nil && ttyErr == nil
}

func procChildren(pid int) (pids []int, ok bool) {
	threads, err := os.ReadDir(procPath(pid, "task"))
	if err != nil {
		return nil, false
	}
	for _, thread := range threads {
		list, err := readProcBounded(procPath(pid, "task/"+thread.Name()+"/children"))
		if err != nil {
			continue // a thread that has ended, or a kernel that has no such file
		}
		ok = true
		for field := range strings.FieldsSeq(string(list)) {
			if child, err := strconv.Atoi(field); err == nil {
				pids = append(pids, child)
			}
		}
	}
	return pids, ok
}
