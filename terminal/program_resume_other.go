//go:build !linux

package terminal

// programResumeSupported: without /proc no owner can be validated, so
// WithProgramResume sets no token and the session holds no record.
const programResumeSupported = false

func readProcIdentity(int) (procIdentity, int, bool) { return procIdentity{}, 0, false }

func procAlive(procIdentity) bool { return false }
