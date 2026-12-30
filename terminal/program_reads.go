package terminal

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// carriesAShell names the programs that take every key for themselves although a shell's
// prompt can be behind them: those that carry another machine's, user's or container's
// terminal, and the shells that read keys as an editor does. The names are comm's, which
// the kernel cuts at 15 bytes.
var carriesAShell = map[string]bool{
	"ssh": true, "mosh-client": true, "et": true, "telnet": true, "session-manager": true,
	"sudo": true, "doas": true, "run0": true, "script": true, "machinectl": true,
	"docker": true, "podman": true, "nerdctl": true, "kubectl": true, "oc": true, "lxc": true, "incus": true, "distrobox": true,
	"picocom": true, "minicom": true, "tio": true, "socat": true, "nc": true,
	"ksh": true, "ksh93": true, "mksh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true,
}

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
	keys, pgid := false, 0
	err = rc.Control(func(fd uintptr) {
		t, ctlErr := unix.IoctlGetTermios(int(fd), unix.TCGETS)
		if ctlErr != nil || t.Lflag&(unix.ICANON|unix.ISIG|unix.ECHO) != 0 {
			return
		}
		pgid, ctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP)
		keys = ctlErr == nil
	})
	if err != nil || !keys {
		return false
	}
	comm, err := os.ReadFile(procPath(pgid, "comm")) // #nosec G304 -- procPath(int, literal)
	return err == nil && !carriesAShell[string(bytes.TrimSpace(comm))]
}
