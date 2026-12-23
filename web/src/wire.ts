// Client-to-server framing, pure (no DOM, no socket). v3 (every socket's first
// resume, and v3-mode servers): a binary frame of 0x00 plus valid control JSON is a
// control message; any other frame, a lone 0x00 included, is terminal input, and
// sendInputFrames splits leading NULs into lone frames so input never reads as a
// control. From wire revision 4 on, once a socket upgrades, controls travel as TEXT
// frames and binary frames carry full-alphabet PTY input.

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
