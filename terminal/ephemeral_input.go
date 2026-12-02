package terminal

import "time"

const (
	// maxEphemeralInputBytes caps one ephemeral payload. An SGR-1006 mouse report
	// is at most ~19 bytes, so 64 leaves headroom for a longer report form while
	// staying too small to carry a payload that is not one report.
	maxEphemeralInputBytes = 64

	// ephemeralBurst/ephemeralRefill bound this UNCOUNTED write path, which the
	// reliable path's outbox and ack ledger do not reach. 2 ms (500/s) clears a
	// touch fling at the web client's 8000 px/s cap over 8 px rows: 1000 wheel
	// reports a second, at least four per payload. Payloads are capped, so the
	// bound stays 32 KB/s.
	ephemeralBurst  = 240.0
	ephemeralRefill = 2 * time.Millisecond
)

// takeEphemeralToken spends one token from the socket's ephemeral-input bucket,
// reporting false when it is empty. Called only from the socket's read loop
// (control messages are serialized per socket), so the state needs no lock. The
// bucket starts full: ephemeralLast's zero value dates the last refill to the
// epoch, so the first call tops it up to the burst.
func (st *clientState) takeEphemeralToken() bool {
	now := time.Now()
	if !st.ephemeralLast.IsZero() {
		st.ephemeralTokens += now.Sub(st.ephemeralLast).Seconds() / ephemeralRefill.Seconds()
	} else {
		st.ephemeralTokens = ephemeralBurst
	}
	if st.ephemeralTokens > ephemeralBurst {
		st.ephemeralTokens = ephemeralBurst
	}
	st.ephemeralLast = now
	if st.ephemeralTokens < 1 {
		return false
	}
	st.ephemeralTokens--
	return true
}

// ephemeralInputControl writes an `ephemeralInput` payload to the PTY as
// BEST-EFFORT input: uncounted, never retransmitted, not recoverable, since a
// mouse report describes a screen a resume has since repainted.
//
// It MUST NOT go through ApplyInput: a counted byte here pushes the received
// count past the client's bytesSent, whose clamp empties the outbox and acks
// keystrokes the server never received. That also skips the ledger's owner
// check, so the fence is asserted here too.
func (h *Handler) ephemeralInputControl(state *clientState, c *controlMsg) {
	if state.fenced.Load() {
		return
	}
	if c.Data == "" || len(c.Data) > maxEphemeralInputBytes {
		h.cfg.logger.Debug("terminal: ephemeral input payload out of range", "bytes", len(c.Data))
		return
	}
	if !state.takeEphemeralToken() {
		h.cfg.logger.Warn("terminal: ephemeral input throttled")
		return
	}
	if !h.started.Load() {
		// Dropped, not queued as input is: a mouse report describes a screen that
		// does not exist before the process starts.
		h.cfg.logger.Debug("terminal: ephemeral input before process start; dropping")
		return
	}
	if _, err := h.ptmx.WriteString(c.Data); err != nil {
		h.cfg.logger.Debug("terminal: ephemeral pty write", "error", err)
		return
	}
	if h.registry.Claim(state) {
		h.resizeToOwner("size owner sent mouse input")
	}
	h.markDirty()
}
