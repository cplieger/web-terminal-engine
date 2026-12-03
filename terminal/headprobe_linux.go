//go:build linux

package terminal

import "golang.org/x/sys/unix"

// headProbe watches the session's first process through a pidfd, which
// becomes readable once the process has terminated, reaped or not, and
// never names a later process that reuses the pid.
type headProbe struct{ fd int }

// openHeadProbe opens the probe for pid, the just-started child no one has
// reaped yet; nil when it could not open.
func openHeadProbe(pid int) *headProbe {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil
	}
	return &headProbe{fd: fd}
}

// state reports whether the process has terminated, without waiting. A nil
// probe or a failed poll knows neither.
func (p *headProbe) state() headState {
	if p == nil {
		return headUnknown
	}
	fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}} // #nosec G115 -- a descriptor fits an int32
	n, err := unix.Poll(fds, 0)
	switch {
	case err != nil:
		return headUnknown
	case n > 0 && fds[0].Revents&unix.POLLIN != 0:
		return headGone
	}
	return headRunning
}

func (p *headProbe) close() {
	if p != nil {
		_ = unix.Close(p.fd)
	}
}
