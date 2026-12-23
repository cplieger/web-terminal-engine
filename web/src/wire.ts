// Client-to-server framing (no DOM, no socket). Each socket starts in v3 framing
// and stays there until it negotiates a v4 upgrade. In v3, a binary frame of 0x00
// plus a JSON control body carries a control, and sendInputFrames splits leading
// NULs so PTY input cannot be read as a control. After the upgrade, text frames
// carry controls and binary frames carry all PTY input bytes.

/** Type tag prefix for control messages. */
export const CONTROL_FRAME_PREFIX = 0x00;

/**
 * controlFrame encodes msg, a JSON-serializable control message, as the v3 control
 * frame: 0x00, then msg as UTF-8 JSON, in a fresh ArrayBuffer ready for a binary
 * WebSocket.send. An undefined msg encodes to a lone 0x00, which v3 reads as input.
 */
export function controlFrame(msg: unknown): Uint8Array<ArrayBuffer> {
  const body = new TextEncoder().encode(JSON.stringify(msg));
  const frame = new Uint8Array(new ArrayBuffer(body.length + 1));
  frame[0] = CONTROL_FRAME_PREFIX;
  frame.set(body, 1);
  return frame;
}
