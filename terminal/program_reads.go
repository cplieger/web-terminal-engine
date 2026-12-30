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
// terminal, those that put a terminal of their own around a shell, and the shells that
// read keys as an editor does. The names are comm's, which the kernel cuts at 15 bytes.
var carriesAShell = map[string]bool{
	"ssh": true, "autossh": true, "sshpass": true, "dbclient": true, "mosh-client": true, "et": true, "telnet": true, "session-manager": true, "adb": true,
	"sudo": true, "su": true, "runuser": true, "doas": true, "run0": true, "systemd-run": true, "machinectl": true,
	"docker": true, "podman": true, "nerdctl": true, "ctr": true, "crictl": true, "kubectl": true, "oc": true, "lxc": true, "incus": true, "distrobox": true, "virsh": true,
	"script": true, "screen": true, "dtach": true, "abduco": true, "expect": true, "unbuffer": true, "asciinema": true, "rlwrap": true,
	"picocom": true, "minicom": true, "tio": true, "cu": true, "socat": true, "nc": true,
	"ksh": true, "ksh93": true, "mksh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true,
}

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
		keys = ctlErr == nil && t.Lflag&(unix.ICANON|unix.ISIG|unix.ECHO) == 0
	})
	if err != nil || !keys {
		return false
	}
	pgid, err := foregroundPGID(h.ptmx)
	return err == nil && !shellBehind(pgid)
}

// shellBehind reports whether one of carriesAShell is in front: the group's leader, or a
// program that the leader started in its group, as a script or make does. One that has no
// terminal for its input is a helper that an agent talks to through a pipe. A leader that
// cannot be read is a doubt, and the answer is yes.
func shellBehind(pgid int) bool {
	group := []int{pgid}
	for i := 0; i < len(group); i++ {
		pid := group[i]
		comm, err := os.ReadFile(procPath(pid, "comm")) // #nosec G304 -- procPath(int, literal)
		if pid == pgid && err != nil || len(group) > maxGroupLooked {
			return true
		}
		if carriesAShell[string(bytes.TrimSpace(comm))] && (pid == pgid || !inputIsNoTerminal(pid)) {
			return true
		}
		group = append(group, childrenInGroup(pid, pgid)...)
	}
	return false
}

func inputIsNoTerminal(pid int) bool {
	in, err := os.Readlink(procPath(pid, "fd/0"))
	return err == nil && (in == os.DevNull || strings.HasPrefix(in, "pipe:") || strings.HasPrefix(in, "socket:"))
}

// childrenInGroup is empty on a kernel without CONFIG_PROC_CHILDREN.
func childrenInGroup(pid, pgid int) []int {
	threads, err := os.ReadDir(procPath(pid, "task"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, thread := range threads {
		list, err := readProcBounded(procPath(pid, "task/"+thread.Name()+"/children"), 4<<10)
		if err != nil {
			continue
		}
		for field := range strings.FieldsSeq(string(list)) {
			if child, err := strconv.Atoi(field); err == nil {
				pids = append(pids, child)
			}
		}
	}
	return slices.DeleteFunc(pids, func(child int) bool {
		of, err := unix.Getpgid(child)
		return err != nil || of != pgid
	})
}
