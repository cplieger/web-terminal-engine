import { beforeEach, describe, it, expect, vi } from "vitest";
import * as fc from "fast-check";
import { supersedeFrame } from "./test-helpers/supersede-frame.js";
import { decodeWireBinary } from "./wire-binary.js";

// The decoder warns once per dropped frame, and these properties drop about
// two thousand: forwarding each warning from the browser floods the runner's
// output and has stalled a full run on a loaded host.
beforeEach(() => {
  vi.spyOn(console, "warn").mockImplementation(() => undefined);
});

describe("wire-binary fuzz: random ArrayBuffers", () => {
  it("never throws on arbitrary input; parsed messages have well-typed fields", async () => {
    await fc.assert(
      fc.property(fc.uint8Array({ minLength: 0, maxLength: 512 }), (bytes) => {
        const buf = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
        const msg = decodeWireBinary(buf);
        // Graceful-decode contract: arbitrary bytes decode to either null (a
        // dropped frame) or a well-typed ServerMessage object — never a throw
        // (a throw here fails the run) and never a partially-typed value that
        // would crash the render path downstream. This assertion runs on every
        // input, so requireAssertions holds even for the all-null runs.
        expect(msg === null || typeof msg === "object").toBe(true);
        if (msg === null) {
          return;
        }
        if (msg.type === "screen") {
          expect(Number.isFinite(msg.cursor[0])).toBe(true);
          expect(Number.isFinite(msg.cursor[1])).toBe(true);
          for (const idx of msg.changed) {
            expect(Number.isFinite(idx)).toBe(true);
          }
          for (const row of msg.rows) {
            if (!row) {
              continue;
            }
            for (const run of row) {
              expect(typeof run.t).toBe("string");
              expect(Number.isFinite(run.f)).toBe(true);
              expect(Number.isFinite(run.b)).toBe(true);
              if (run.u !== undefined) {
                expect(typeof run.u).toBe("string");
              }
            }
          }
        } else if (msg.type === "scroll") {
          for (const line of msg.lines) {
            for (const run of line) {
              expect(typeof run.t).toBe("string");
              expect(Number.isFinite(run.f)).toBe(true);
            }
          }
        } else if (msg.type === "resumeAck") {
          expect(Number.isFinite(msg.received)).toBe(true);
        } else if (msg.type === "modes") {
          expect(typeof msg.bracketedPaste).toBe("boolean");
          expect(Number.isFinite(msg.mouseMode)).toBe(true);
        } else if (msg.type === "title") {
          expect(typeof msg.title).toBe("string");
        } else if (msg.type === "supersede") {
          expect(Number.isFinite(msg.below)).toBe(true);
          for (const [o, n] of msg.points) {
            expect(Number.isFinite(o) && Number.isFinite(n)).toBe(true);
          }
        }
      }),
    );
  });
});

function buildScreenFrame(o: {
  base: number;
  cursorRow: number;
  cursorCol: number;
  screenHeight: number;
  changedIdx: number;
  text: string;
}): ArrayBuffer {
  const tb = new TextEncoder().encode(o.text);
  const rowLen = 2 + (2 + tb.length + 4 + 4 + 2 + 4 + 2);
  const buf = new ArrayBuffer(1 + 8 + 8 + 2 + 2 + 2 + 2 + 1 + 1 + 2 + rowLen);
  const dv = new DataView(buf);
  const u8 = new Uint8Array(buf);
  let off = 0;
  dv.setUint8(off, 0);
  off += 1; // MSG_SCREEN
  dv.setBigUint64(off, 0n, true);
  off += 8; // inputAck
  dv.setBigUint64(off, BigInt(o.base), true);
  off += 8; // base
  dv.setUint16(off, o.cursorRow, true);
  off += 2;
  dv.setUint16(off, o.cursorCol, true);
  off += 2;
  dv.setUint16(off, o.screenHeight, true);
  off += 2;
  dv.setUint16(off, 1, true);
  off += 2; // numChanged
  dv.setUint8(off, 0);
  off += 1; // cursorStyle
  dv.setUint8(off, 0);
  off += 1; // cursorFlags
  dv.setUint16(off, o.changedIdx, true);
  off += 2; // changed row index
  dv.setUint16(off, 1, true);
  off += 2; // numRuns
  dv.setUint16(off, tb.length, true);
  off += 2; // tlen
  u8.set(tb, off);
  off += tb.length;
  dv.setInt32(off, -1, true);
  off += 4; // fg
  dv.setInt32(off, -1, true);
  off += 4; // bg
  dv.setUint16(off, 0, true);
  off += 2; // attrs
  dv.setInt32(off, -1, true);
  off += 4; // underline color
  dv.setUint16(off, 0, true); // url len
  return buf;
}

describe("wire-binary fuzz: structured frames and truncation robustness", () => {
  it("decodes structurally-valid screen frames built from fuzzed fields", async () => {
    await fc.assert(
      fc.property(
        fc.record({
          base: fc.nat(1_000_000),
          cursorRow: fc.nat(65535),
          cursorCol: fc.nat(65535),
          screenHeight: fc.integer({ min: 1, max: 200 }),
          text: fc.string({ maxLength: 20 }),
        }),
        (r) => {
          const changedIdx = r.screenHeight - 1;
          const msg = decodeWireBinary(buildScreenFrame({ ...r, changedIdx }));
          expect(msg?.type).toBe("screen");
          if (msg?.type !== "screen") {
            return;
          }
          expect(msg.base).toBe(r.base);
          expect(msg.cursor).toEqual([r.cursorRow, r.cursorCol]);
          expect(msg.changed).toEqual([changedIdx]);
          expect(msg.rows[changedIdx]?.[0]?.t).toBe(r.text);
        },
      ),
    );
  });

  it("decodes structurally-valid supersede frames built from fuzzed fields", async () => {
    await fc.assert(
      fc.property(
        fc.record({
          ack: fc.nat(1_000_000),
          below: fc.nat(Number.MAX_SAFE_INTEGER),
          complete: fc.boolean(),
          // Ascending in both fields, as the server sends them; a step reaches
          // multi-byte uvarints.
          steps: fc.array(fc.tuple(fc.nat(2 ** 40), fc.nat(2 ** 40)), { maxLength: 40 }),
        }),
        (r) => {
          const points: [number, number][] = [];
          let o = 0;
          let n = 0;
          for (const [dOld, dNew] of r.steps) {
            o += dOld;
            n += dNew;
            points.push([o, n]);
          }
          const buf = supersedeFrame(r.below, points, { complete: r.complete, ack: r.ack });
          expect(decodeWireBinary(buf)).toEqual({
            type: "supersede",
            below: r.below,
            complete: r.complete,
            points,
            inputAck: r.ack,
          });
        },
      ),
    );
  });

  it("never throws when a valid frame is truncated at any byte offset", async () => {
    const full = buildScreenFrame({
      base: 12345,
      cursorRow: 2,
      cursorCol: 3,
      screenHeight: 10,
      changedIdx: 5,
      text: "hi \u00e9\u4e16",
    });
    await fc.assert(
      fc.property(fc.nat(full.byteLength), (len) => {
        expect(() => decodeWireBinary(full.slice(0, len))).not.toThrow();
      }),
    );
  });
});
