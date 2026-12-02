//go:build !linux

package terminal

// headProbe reports no exit off Linux, which has no pidfd: an exit the
// process monitor has not yet seen when the session closes counts as one
// that followed the close.
type headProbe struct{}

func openHeadProbe(int) *headProbe { return nil }

func (*headProbe) exited() bool { return false }

func (*headProbe) close() {}
