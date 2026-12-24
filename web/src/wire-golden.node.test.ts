// Cross-language wire contract: the TS decoder must decode the bytes the Go
// encoder produced (../../wire-golden/*.bin, from terminal/wire_golden_test.go) to
// the expected messages. Regenerate them (UPDATE_GOLDEN=1 go test ./terminal/)
// only for an intentional wire change, and update both halves together.
import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { decodeWireBinary } from "./wire-binary.js";
import { POWER_ON_MODES } from "./modes.js";
import { translateSuperseded } from "./supersede.js";

const goldenDir = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "wire-golden");

function load(name: string): ArrayBuffer {
  const buf = readFileSync(join(goldenDir, `${name}.bin`));
  // Return an exact-length ArrayBuffer slice (Node Buffers can share a pool).
  return buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength);
}

describe("wire golden frames (Go encoder ↔ TS decoder contract)", () => {
  it("decodes the screen frame", () => {
    const m = decodeWireBinary(load("screen"));
    expect(m?.type).toBe("screen");
    if (m?.type !== "screen") {
      return;
    }
    expect(m.base).toBe(100);
    expect(m.cursor).toEqual([1, 2]);
    expect(m.changed).toEqual([0, 2]);
    expect(m.rows[0]?.[0]?.t).toBe("ab");
    expect(m.rows[2]?.[0]?.t).toBe("cd");
    expect(m.cursorStyle).toBe(2);
    expect(m.cursorBlink).toBe(true);
  });

  it("decodes the scroll frame", () => {
    const m = decodeWireBinary(load("scroll"));
    expect(m?.type).toBe("scroll");
    if (m?.type !== "scroll") {
      return;
    }
    expect(m.firstIndex).toBe(50);
    expect(m.lines.length).toBe(2);
    expect(m.lines[0]?.[0]?.t).toBe("h0");
    expect(m.lines[1]?.[0]?.t).toBe("h1");
  });

  it("decodes combining marks beside the text, by cell of their run", () => {
    const m = decodeWireBinary(load("scroll-marks"));
    if (m?.type !== "scroll") {
      throw new Error(`decoded as ${String(m?.type)}`);
    }
    expect(m.lines.map((runs) => runs.map((r) => [r.t, r.m]))).toEqual([
      [
        ["a", undefined],
        ["fex", { 1: "\u0302\u0301" }],
      ],
      [["か\uFFFF\u26A0", { 0: "\u3099", 2: "\uFE0F" }]],
    ]);
  });

  it("skips marks for a row the frame does not hold, and reads the next", () => {
    const frame = new Uint8Array(load("scroll-marks"));
    const first = frame.length - (8 + 4) - 2 * (8 + 3);
    frame[first] = 9; // the first entry's row
    const m = decodeWireBinary(frame.buffer);
    expect(m?.type === "scroll" && m.lines.map((runs) => runs.map((r) => r.m))).toEqual([
      [undefined, undefined],
      [{ 0: "\u3099", 2: "\uFE0F" }],
    ]);
  });

  it("decodes the resumeAck frame", () => {
    const m = decodeWireBinary(load("resumeack"));
    expect(m?.type).toBe("resumeAck");
    if (m?.type !== "resumeAck") {
      return;
    }
    expect(m.received).toBe(7);
    expect(m.serverEpoch).toBe(1234567890);
    expect(m.committed).toBe(200);
    expect(m.oldestIndex).toBe(10);
    expect(m.serverWireVersion).toBe(5);
    expect(m.ledgerLost).toBe(false);
    expect(m.historyPaging).toBe(false); // neither bit set
  });

  it("decodes the ledger-lost resumeAck frame", () => {
    const m = decodeWireBinary(load("resumeack-ledgerlost"));
    expect(m?.type).toBe("resumeAck");
    if (m?.type !== "resumeAck") {
      return;
    }
    expect(m.received).toBe(7);
    expect(m.serverWireVersion).toBe(5);
    expect(m.ledgerLost).toBe(true);
    expect(m.historyPaging).toBe(false); // bit1 clear while bit0 is set
  });

  it("decodes the history-paging resumeAck frame", () => {
    // A paging-only ack must enable paging independently of the other capability bits.
    const m = decodeWireBinary(load("resumeack-historypaging"));
    expect(m?.type).toBe("resumeAck");
    if (m?.type !== "resumeAck") {
      return;
    }
    expect(m.serverWireVersion).toBe(5);
    expect(m.historyPaging).toBe(true);
    // Read SEPARATELY from bit0, which is the reason both fixtures exist.
    expect(m.ledgerLost).toBe(false);
  });

  it("decodes the server-focus resumeAck frame", () => {
    // ackFlags bit2. Read SEPARATELY from the other three, which is why there is
    // one single-bit fixture per bit: a shifted bit switches one capability off
    // with nothing else to show it.
    const m = decodeWireBinary(load("resumeack-serverfocus"));
    expect(m?.type).toBe("resumeAck");
    if (m?.type !== "resumeAck") {
      return;
    }
    expect(m.serverWireVersion).toBe(5);
    expect(m.serverFocus).toBe(true);
    expect(m.ledgerLost).toBe(false);
    expect(m.historyPaging).toBe(false);
    expect(m.ephemeralInput).toBe(false);
  });

  it("decodes the ephemeral-input resumeAck frame", () => {
    // ackFlags bit3, the capability that keeps mouse reports out of the reliable
    // outbox. A client that mis-reads it silently loses every report post-latch.
    const m = decodeWireBinary(load("resumeack-ephemeralinput"));
    expect(m?.type).toBe("resumeAck");
    if (m?.type !== "resumeAck") {
      return;
    }
    expect(m.serverWireVersion).toBe(5);
    expect(m.ephemeralInput).toBe(true);
    expect(m.ledgerLost).toBe(false);
    expect(m.historyPaging).toBe(false);
    expect(m.serverFocus).toBe(false);
  });

  it("decodes the ackOnly frame", () => {
    const m = decodeWireBinary(load("ackonly"));
    expect(m?.type).toBe("ackOnly");
    if (m?.type !== "ackOnly") {
      return;
    }
    expect(m.inputAck).toBe(42);
  });

  it("decodes the clipboard frame", () => {
    const m = decodeWireBinary(load("clipboard"));
    expect(m?.type).toBe("clipboard");
    if (m?.type !== "clipboard") {
      return;
    }
    expect(m.text).toBe("copy me");
  });

  it("decodes a 10 KiB OSC 52 copy whole", () => {
    const m = decodeWireBinary(load("clipboard-10k"));
    expect(m?.type).toBe("clipboard");
    if (m?.type !== "clipboard") {
      return;
    }
    const want = "0123456789abcdef\u2713\n".repeat(512);
    expect(new TextEncoder().encode(m.text).length).toBe(10_240);
    expect(m.text).toBe(want);
  });

  it("decodes an OSC 52 copy past a 2-byte length whole", () => {
    const m = decodeWireBinary(load("clipboard-long"));
    expect(m?.type).toBe("clipboard");
    if (m?.type !== "clipboard") {
      return;
    }
    const want = "0123456789abcdef\u2713\n".repeat(3277);
    expect(new TextEncoder().encode(m.text).length).toBe(65_540);
    expect(m.text).toBe(want);
  });

  it("decodes the clipboardRefused frame", () => {
    const m = decodeWireBinary(load("clipboard-refused"));
    expect(m).toEqual({ type: "clipboardRefused", inputAck: 0 });
  });

  it("decodes the modes frame", () => {
    const m = decodeWireBinary(load("modes"));
    expect(m?.type).toBe("modes");
    if (m?.type !== "modes") {
      return;
    }
    expect(m.bracketedPaste).toBe(true);
    expect(m.applicationCursor).toBe(false);
    expect(m.mouseSGR).toBe(true);
    expect(m.reverseVideo).toBe(true);
    expect(m.mouseMode).toBe(1002);
    expect(m.keyboardFlags).toBe(1);
  });

  it("assumes the modes a fresh server screen announces", () => {
    const m = decodeWireBinary(load("modes-power-on"));
    expect(m?.type).toBe("modes");
    if (m?.type !== "modes") {
      return;
    }
    const { type: _type, inputAck: _ack, ...announced } = m;
    expect(announced).toEqual(POWER_ON_MODES);
  });

  it("decodes the title frame", () => {
    const m = decodeWireBinary(load("title"));
    expect(m?.type).toBe("title");
    if (m?.type !== "title") {
      return;
    }
    expect(m.title).toBe("hello world");
  });

  it("decodes the grid frame", () => {
    expect(decodeWireBinary(load("grid"))).toEqual({
      type: "grid",
      cols: 132,
      rows: 43,
      inputAck: 0,
    });
  });

  it("decodes the supersede frame", () => {
    expect(decodeWireBinary(load("supersede"))).toEqual({
      type: "supersede",
      below: 1000,
      complete: true,
      points: [
        [100, 1000],
        [104, 1002],
        [404, 1202],
      ],
      inputAck: 3,
    });
  });

  it("translates every line start of a long history's supersede frame", () => {
    // supersede-long.json's lines, each ceil(n / cols) rows as autowrap lays
    // them out, written from index 0 at oldCols and widened to newCols; the Go
    // side (TestHistoryRelayoutTranslatesEveryLineOfALongHistory) checks the same.
    const spec = JSON.parse(readFileSync(join(goldenDir, "supersede-long.json"), "utf8")) as {
      lengths: number[];
      oldCols: number;
      newCols: number;
    };
    const m = decodeWireBinary(load("supersede-long"));
    if (m?.type !== "supersede") {
      throw new Error(`decoded ${String(m?.type)}, want supersede`);
    }
    let oldAt = 0;
    let newAt = m.below;
    const wrong: string[] = [];
    spec.lengths.forEach((n, i) => {
      const got = translateSuperseded(m.below, m.points, oldAt);
      if (got !== newAt) {
        wrong.push(`line ${String(i)}: ${String(oldAt)} -> ${String(got)}, want ${String(newAt)}`);
      }
      oldAt += Math.ceil(n / spec.oldCols);
      newAt += Math.ceil(n / spec.newCols);
    });
    expect(wrong.slice(0, 5)).toEqual([]);
    expect(m.complete).toBe(true);
  });

  it("treats the pong frame as a no-op (decodes to null)", () => {
    expect(decodeWireBinary(load("pong"))).toBeNull();
  });
});
