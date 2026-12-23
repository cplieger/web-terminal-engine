// Following uses the prefetch target and holding uses the browse cache cap.
// The renderer supplies following because neither the window base nor cache
// membership identifies the reader's intent.

import { describe, it, expect } from "vitest";
import { BROWSE_CACHE_CAP, LineStore, PREFETCH_THRESHOLD } from "./store.js";
import type { ScreenMessage, ScrollMessage, WireRun } from "./types.js";

function row(text: string): WireRun[] {
  return [{ t: text, f: -1, b: -1, a: 0, uc: -1 }];
}
function screenMsg(base: number, height: number): ScreenMessage {
  const rows: WireRun[][] = [];
  const changed: number[] = [];
  for (let y = 0; y < height; y++) {
    rows.push(row(`w${String(y)}`));
    changed.push(y);
  }
  return {
    type: "screen",
    base,
    rows,
    changed,
    cursor: [0, 0],
    cursorHidden: true,
    cursorStyle: 0,
    cursorBlink: false,
  };
}
function scrollMsg(firstIndex: number, count: number): ScrollMessage {
  const lines: WireRun[][] = [];
  for (let i = 0; i < count; i++) {
    lines.push(row(`line ${String(firstIndex + i)}`));
  }
  return { type: "scroll", firstIndex, lines };
}

/** A store holding `tail` history lines plus a live window above them. */
function withTail(tail: number): LineStore {
  const s = new LineStore();
  s.applyScroll(scrollMsg(0, tail));
  s.applyScreen(screenMsg(tail, 4));
  return s;
}

describe("resume-ack budget pass: containment for a following reader", () => {
  it("drains a replay-jump band to the small target when the reader is at the tail", () => {
    const s = withTail(3000);
    // A FOLLOWING reader is looking at the live window, so its absolute index is
    // the window base — which is exactly what the renderer reports for a
    // following viewport.
    const viewportAbs = 3000;

    // A long-absence attach. sentHaveThrough is the store's HIGHEST index — what
    // the real client sends (getHaveThrough -> render.getHighestIndex) — so it is
    // the window's BOTTOM row, not the last history line. That matters: the jump
    // band is [oldest, sentHaveThrough + 1), so it spans the old window rows the
    // following reader is looking at. A band that stopped below the window would
    // not contain them and the bug would not reproduce.
    s.applyResumeAck({
      serverEpoch: null,
      committed: 10000,
      serverOldest: 6000,
      paging: true,
      sentHaveThrough: 3003,
      sentReplayMax: null,
      viewportAbs,
      following: true,
    });

    // The band is disposable and the reader is not in it, so only a scroll-up
    // buffer stays hot. The bound is not `prefetchThreshold` exactly: the pass
    // exempts every line within `prefetchThreshold` of the viewport and
    // accepts that remainder as stated overshoot, so the ceiling is
    // `2 * prefetchThreshold + 1` (the invariant store.ts asserts statically).
    expect(s.browseCacheSize()).toBeLessThanOrEqual(2 * PREFETCH_THRESHOLD + 1);
    expect(s.browseCacheSize()).toBeLessThan(BROWSE_CACHE_CAP);
  });

  it("keeps the full cache for a reader in history whose anchor row is NOT held", () => {
    // A reader can hold an anchor in a gap. Inferring follow from cache membership
    // would drain the cache behind that reader.
    const s = new LineStore();
    s.applyScroll(scrollMsg(0, 1200));
    s.applyScroll(scrollMsg(1400, 1600));
    s.applyScreen(screenMsg(3000, 4));
    const anchorAbs = 1300;
    expect(s.getLine(anchorAbs)).toBeUndefined(); // the reader's row is not held

    s.applyResumeAck({
      serverEpoch: null,
      committed: 10000,
      serverOldest: 6000,
      paging: true,
      sentHaveThrough: 3003,
      sentReplayMax: null,
      viewportAbs: anchorAbs,
      following: false, // in history, wherever that row went
    });

    expect(s.browseCacheSize()).toBe(BROWSE_CACHE_CAP);
  });

  it("keeps the full cache for a reader parked INSIDE the reclassified band", () => {
    // The other half, so "always take the small target" fails: a deep
    // reader's rows must survive the transition, and the TTL cleans up later.
    const s = withTail(3000);
    const viewportAbs = 1200; // parked in history, inside [0, 3000)

    s.applyResumeAck({
      serverEpoch: null,
      committed: 10000,
      serverOldest: 6000,
      paging: true,
      sentHaveThrough: 3003,
      sentReplayMax: null,
      viewportAbs,
      following: false,
    });

    // The small target also permits overshoot for protected rows. Assert the
    // exact cache cap to distinguish the holding case.
    expect(s.browseCacheSize()).toBe(BROWSE_CACHE_CAP);
  });
});
