// MSG_TITLE decoding, the TypeScript half of the title path: OSC 0 and 2 set the
// window title the engine sends (OSC 1 sets only the icon title), and the decoder
// must yield a TitleMessage with that exact string. Frames come from an encoder
// written from wire-binary.ts's MSG_TITLE layout, not from the decoder.

import { describe, it, expect } from "vitest";
import { decodeWireBinary } from "./wire-binary.js";
import type { TitleMessage } from "./types.js";

// MSG_TITLE frame layout (mirrors wire_binary.go / wire-binary.ts):
//   [1B] msg_type = 4
//   [8B] inputAck        (u64 little-endian)
//   [2B] title_byte_len  (u16 little-endian)
//   [NB] title           (UTF-8)
function encodeTitleMsg(title: string, inputAck = 0): ArrayBuffer {
  const titleBytes = new TextEncoder().encode(title);
  const buf = new ArrayBuffer(1 + 8 + 2 + titleBytes.length);
  const view = new DataView(buf);
  const bytes = new Uint8Array(buf);
  view.setUint8(0, 4); // MSG_TITLE tag
  view.setBigUint64(1, BigInt(inputAck), true); // inputAck (u64 LE)
  view.setUint16(9, titleBytes.length, true); // title byte length (u16 LE)
  bytes.set(titleBytes, 11); // UTF-8 title bytes
  return buf;
}

describe("wire-binary: MSG_TITLE decoding", () => {
  it("decodes a title message", () => {
    const msg = decodeWireBinary(encodeTitleMsg("hello world"));
    expect(msg).not.toBeNull();
    expect(msg!.type).toBe("title");
    expect((msg as TitleMessage).title).toBe("hello world");
  });

  it("decodes an empty title", () => {
    // OSC 2 with an empty string clears the window title — a valid frame.
    const msg = decodeWireBinary(encodeTitleMsg(""));
    expect(msg).not.toBeNull();
    expect((msg as TitleMessage).title).toBe("");
  });

  it("decodes a multi-byte UTF-8 title", () => {
    // Title byte length is counted in UTF-8 bytes, not code points; a CJK title
    // exercises the multi-byte length + TextDecoder path.
    const msg = decodeWireBinary(encodeTitleMsg("日本語タイトル"));
    expect(msg).not.toBeNull();
    expect((msg as TitleMessage).title).toBe("日本語タイトル");
  });

  it("decodes the inputAck field that precedes the title", () => {
    // The 8-byte inputAck (server-confirmed bytesReceived) sits between the tag
    // and the title; a decoder that mis-sizes it would shift the title read.
    const msg = decodeWireBinary(encodeTitleMsg("title", 4096));
    expect(msg).not.toBeNull();
    expect((msg as TitleMessage).title).toBe("title");
    expect((msg as TitleMessage).inputAck).toBe(4096);
  });

  it("returns null for a truncated title frame (graceful drop)", () => {
    // A frame that ends right after the header (tag + inputAck) with the
    // title-length field missing is malformed/truncated. The decoder's contract
    // is to drop such frames (return null), not throw — a mid-frame network
    // split must not crash the decode loop.
    const buf = new ArrayBuffer(9);
    new DataView(buf).setUint8(0, 4); // MSG_TITLE tag, then nothing
    expect(decodeWireBinary(buf)).toBeNull();
  });
});
