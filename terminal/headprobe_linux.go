//go:build linux

package terminal

import "golang.org/x/sys/unix"

// headProbe watches the session's first process through a pidfd, which
// becomes readable once the process has terminated, reaped or not, and
// never names a later process that reuses the pid.
type headProbe struct{ fd int }

// openHeadProbe opens the probe for pid, the just-started child no one has
// reaped yet; a probe that could not open reports no exit.
func openHeadProbe(pid int) *headProbe {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil
	}
	return &headProbe{fd: fd}
}

// exited reports whether the process has terminated, without waiting. A nil
// probe reports no exit.
func (p *headProbe) exited() bool {
	if p == nil {
		return false
	}
	fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}} // #nosec G115 -- a descriptor fits an int32
	n, err := unix.Poll(fds, 0)
	return err == nil && n > 0 && fds[0].Revents&unix.POLLIN != 0
}

func (p *headProbe) close() {
	if p != nil {
		_ = unix.Close(p.fd)
	}
}
