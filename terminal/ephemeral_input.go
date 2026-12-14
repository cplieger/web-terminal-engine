package terminal

import "time"

const (
	// maxEphemeralInputBytes caps one ephemeral payload: one mouse report or a
	// short run of identical wheel reports (an SGR-1006 report is at most ~19
	// bytes).
	maxEphemeralInputBytes = 64

	// ephemeralBurst/ephemeralRefill bound this UNCOUNTED write path, which the
	// reliable path's outbox and ack ledger do not reach, at 500 payloads a
	// second (32 KB/s at maxEphemeralInputBytes). The web client holds a touch
	// scroll's wheel runs to half of it (web/src/touch-gesture.ts, which a change
	// here changes too). No token is reserved for any payload: a client sending
	// more than the other half beside a swipe, such as a fast physical wheel during
	// a held drag, can find the bucket empty, and a refused release then leaves
	// its button down in the program.
	ephemeralBurst  = 240.0
	ephemeralRefill = 2 * time.Millisecond
)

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
	if !state.ephemeral.take(ephemeralBurst, ephemeralRefill) {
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
