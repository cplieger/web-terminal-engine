//go:build !linux

package terminal

// headProbe knows nothing off Linux, which has no pidfd, so Close judges an
// exit it had not seen by when it was reaped and how it ended (killedByClose).
type headProbe struct{}

func openHeadProbe(int) *headProbe { return nil }

func (*headProbe) state() headState { return headUnknown }

func (*headProbe) close() {}
