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
	ephemeralBurst  = 240
	ephemeralRefill = 2 * time.Millisecond
)

// ephemeralInputControl writes an `ephemeralInput` payload to the PTY as
// BEST-EFFORT input: uncounted, never retransmitted, not recoverable, since a
// mouse report describes a screen a resume has since repainted.
//
// It MUST NOT go through ApplyInput: a counted byte here pushes the received
// count past the client's bytesSent, whose clamp empties the outbox and acks
// keystrokes the server never received.
func (h *Handler) ephemeralInputControl(state *clientState, c *controlMsg) {
	if c.Data == "" || len(c.Data) > maxEphemeralInputBytes {
		h.cfg.logger.Debug("terminal.ephemeral_input.out_of_range", "bytes", len(c.Data))
		return
	}
	if !state.ephemeral.Take(time.Now()) {
		h.cfg.logger.Warn("terminal.ephemeral_input.throttled", "detail", "A page sends more reports of the mouse than are taken in this time.")
		return
	}
	if !h.started.Load() {
		// Dropped, not queued as input is: a mouse report describes a screen that
		// does not exist before the process starts.
		h.cfg.logger.Debug("terminal.ephemeral_input.too_early", "detail", "A report of the mouse or the focus was dropped, since the program had not started.")
		return
	}
	if h.registry.input.busy() {
		h.cfg.logger.Debug("terminal.ephemeral_input.not_read", "detail", "A report of the mouse or the focus was dropped, since the program reads no input.")
		return
	}
	if applied, err := h.registry.ApplyUncounted(state, []byte(c.Data)); err != nil || !applied {
		h.cfg.logger.Debug("terminal.ephemeral_input.not_taken", "displaced", err == nil)
		return
	}
	if h.registry.Claim(state) {
		h.resizeToOwner("size owner sent mouse input")
	}
	h.markDirty()
}
