package terminal

// The automatic session title is effectiveTitle's last rung. Like tmux, it is
// the foreground group leader's name when that is not the session's root
// process, else the root's cwd basename, else the command's basename. A
// pipeline whose leader exited (`sleep 1 | grep x`) rests at the cwd: finding
// another member would scan all of procfs every sweep.

import "path/filepath"

// autoTitleProbe is one sweep's worth of automatic-title inputs, gathered by
// probeAutoTitle outside every lock. The manager folds it into the confirmation
// window (see confirmAutoTitle) rather than using it directly, because a
// foreground process that lives 30ms must not flash into a tab label.
type autoTitleProbe struct {
	// err says why a probe with ok false learned nothing. It leads the struct
	// for govet fieldalignment.
	err error
	// procName is the foreground process-group leader's name, or "" when the
	// session's own shell is in the foreground, when the leader is gone, or when
	// its /proc entry could not be read. Non-empty means "something is running".
	procName string
	// cwdBase is the root process's cwd basename, so it tracks the shell's cd;
	// "" when unreadable or skipped because a foreground process outranks it.
	cwdBase string
	// pgid is the foreground process group, the session's own program included.
	// The confirmation window restarts whenever it changes. Zero when unknown.
	pgid int
	// front is pgid when it is not that of the session's own program, else 0.
	front int
	// ok false means no information this sweep, which holds the last confirmed
	// title; nothing running is ok true with an empty procName.
	ok bool
}

// commandBase is the automatic title's last rung: the basename of the configured
// command. Always available and immutable, so the manager seeds every session
// with it at Create time and a List served before the first sweep still names
// the session.
func (h *Handler) commandBase() string {
	if len(h.command) == 0 {
		return ""
	}
	return sanitizeTitle(filepath.Base(h.command[0]), procNameMaxRunes)
}

// procNameMaxRunes bounds an automatic title. A basename longer than this is
// not a tab label anyone reads, and the bound keeps a hostile argv out of every
// SSE frame at full length.
const procNameMaxRunes = 64

// probeAutoTitle gathers this sweep's automatic-title inputs, holding h.mu only
// to snapshot the pty and root pid, so a slow procfs stalls only the sweep.
// Only the status sweep may take a title from it: confirmAutoTitle's single
// writer is what keeps List and the SSE snapshot in agreement.
// A titled session, whose program named itself, is asked only what is in front.
func (h *Handler) probeAutoTitle(titled bool) autoTitleProbe {
	h.mu.Lock()
	ptmx := h.ptmx
	var rootPID int
	if h.cmd != nil && h.cmd.Process != nil {
		rootPID = h.cmd.Process.Pid
	}
	h.mu.Unlock()
	if ptmx == nil || rootPID <= 0 {
		return autoTitleProbe{} // not started: no information, hold what we have
	}
	p := probeForeground(ptmx, rootPID, titled)
	if p.err == nil {
		return p
	}
	h.mu.Lock()
	warned := h.autoTitleWarned
	h.autoTitleWarned = true
	h.mu.Unlock()
	// One debug line per session tells "this host cannot" from a broken build.
	if !warned {
		h.cfg.logger.Debug("terminal: automatic session title unavailable, using the command name",
			"error", p.err)
	}
	return p
}
