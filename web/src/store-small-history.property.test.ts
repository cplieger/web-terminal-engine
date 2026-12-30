// A page over a server that keeps little: what a resume leaves on the page when lines were
// lost on the way, when a connection dies in the middle of the replay, and after a reload.

import { describe, expect, it } from "vitest";
import * as fc from "fast-check";
import { replayStart } from "./replay.js";
import { LineStore, RESIDENT_TAIL_CAP } from "./store.js";
import type { ScreenMessage, WireRun } from "./types.js";

const HEIGHT = 4;
const CHUNK = 100;
const row = (text: string): WireRun[] => [{ t: text, f: -1, b: -1, a: 0, uc: -1 }];
const line = (abs: number): string => `line ${String(abs)}`;

/** A session: `committed` lines have scrolled off, and the last `ring` of them are kept. */
class Session {
  committed = 0;
  constructor(
    readonly ring: number,
    readonly paging: boolean,
  ) {}
  get oldest(): number {
    return Math.max(0, this.committed - this.ring);
  }
  screen(): ScreenMessage {
    const rows = Array.from({ length: HEIGHT }, (_, y) => row(`drawn ${String(y)}`));
    return {
      type: "screen",
      base: this.committed,
      rows,
      changed: rows.map((_, y) => y),
      cursor: [0, 0],
      cursorHidden: true,
      cursorStyle: 0,
      cursorBlink: false,
    };
  }
  /** Answers a resume with the acknowledgement, the screen and `chunks` parts of the replay. */
  resume(page: LineStore, chunks: number): void {
    const haveThrough = page.replayBoundary();
    page.applyResumeAck({
      serverEpoch: 7,
      committed: this.committed,
      serverOldest: this.oldest,
      paging: this.paging,
      sentHaveThrough: haveThrough,
      sentReplayMax: page.tailCap(),
      viewportAbs: page.highestIndex(),
      following: true,
    });
    page.applyScreen(this.screen());
    const from = replayStart(this.committed, this.oldest, haveThrough, page.tailCap());
    for (let at = from, n = 0; at < this.committed && n < chunks; at += CHUNK, n++) {
      this.send(page, at, Math.min(CHUNK, this.committed - at));
    }
  }
  send(page: LineStore, firstIndex: number, count: number): void {
    const lines = Array.from({ length: count }, (_, i) => row(line(firstIndex + i)));
    page.applyScroll({ type: "scroll", firstIndex, lines });
  }
}

const held = (page: LineStore, from: number, to: number): number => {
  let n = 0;
  for (let abs = from; abs < to; abs++) {
    n += page.getLine(abs)?.[0]?.t === line(abs) ? 1 : 0;
  }
  return n;
};

describe("a page over a server that keeps little", () => {
  it("keeps the lines that the server no longer has", () => {
    const session = new Session(100, true);
    const page = new LineStore();
    session.committed = 900;
    session.resume(page, Infinity);
    session.send(page, 0, 800); // what it saw go by before the ring lost it
    expect(held(page, 0, 900)).toBe(900);
    session.committed = 5000;
    session.resume(page, Infinity);
    expect(held(page, 0, 900)).toBe(900);
    expect(held(page, 4900, 5000)).toBe(100);
    expect(page.browseCacheSize()).toBe(0);
  });

  it("shows every line after a reload when the replay had broken off", () => {
    const session = new Session(2000, false);
    const page = new LineStore();
    session.committed = 1000;
    session.resume(page, Infinity);
    session.committed = 3000;
    session.resume(page, 3);
    const restored = LineStore.fromSnapshot(structuredClone(page.snapshot()));
    expect(restored?.replayBoundary()).toBe(-1);
    session.resume(restored!, Infinity);
    expect(held(restored!, 1000, 3000)).toBe(2000);
  });

  it("holds what the server still has after any mix of output, lost connections and reloads", async () => {
    const step = fc.oneof(
      fc.record({ do: fc.constant("output" as const), n: fc.integer({ min: 1, max: 4000 }) }),
      fc.record({ do: fc.constant("live" as const), n: fc.integer({ min: 1, max: 300 }) }),
      fc.record({ do: fc.constant("broken" as const), n: fc.integer({ min: 0, max: 12 }) }),
      fc.record({ do: fc.constant("reload" as const), n: fc.integer({ min: 4, max: 400 }) }),
      fc.record({ do: fc.constant("resume" as const), n: fc.constant(0) }),
    );
    await fc.assert(
      fc.property(
        fc.constantFrom(50, 300, 2000, 100_000),
        fc.boolean(),
        fc.array(step, { minLength: 1, maxLength: 12 }),
        (ring, paging, steps) => {
          const session = new Session(ring, paging);
          let page = new LineStore();
          session.resume(page, Infinity);
          let connected = true;
          for (const s of [...steps, { do: "resume" as const, n: 0 }]) {
            switch (s.do) {
              case "output":
                connected = false;
                session.committed += s.n;
                break;
              case "live":
                if (connected) {
                  session.committed += s.n;
                  session.send(page, session.committed - s.n, s.n);
                  page.applyScreen(session.screen());
                }
                break;
              case "broken":
                connected = false;
                session.resume(page, s.n);
                break;
              case "reload":
                connected = false;
                page = LineStore.fromSnapshot(structuredClone(page.snapshot(s.n))) ?? page;
                break;
              case "resume": {
                connected = true;
                session.resume(page, Infinity);
                // The cap is trimmed in batches, so the last tenth of it is slack.
                const from = Math.max(session.oldest, session.committed - RESIDENT_TAIL_CAP * 0.9);
                for (let abs = from; abs < session.committed; abs++) {
                  // A server with paging hands out what a reload left behind.
                  if (held(page, abs, abs + 1) === 0) {
                    const offered = page.absentEdgesNear(abs, 0);
                    expect(offered.some((gap) => paging && gap.lo <= abs && abs < gap.hi)).toBe(
                      true,
                    );
                  }
                }
                break;
              }
            }
          }
        },
      ),
      { numRuns: 300 },
    );
  });
});
