// Unit tests for the store's demand-paging half: the live-tail/browse-cache
// residency split, the solicited-range doctrine, the resume-ack transition
// (bounds, cap flip, replay-jump prediction), the paging floor, and the
// exclusion of disposable cache from persistence and the eviction watermark.
// Tests supply `viewportAbs` directly; the renderer does in production.

import { describe, it, expect } from "vitest";
import {
  LineStore,
  BROWSE_CACHE_CAP,
  COMPATIBILITY_TAIL_CAP,
  PAGE_SIZE,
  PREFETCH_THRESHOLD,
  RESIDENT_TAIL_CAP,
} from "./store.js";
import { ackEpoch } from "./test-helpers/store-epoch.js";
import type { ScreenMessage, ScrollMessage, WireRun } from "./types.js";

function row(text: string): WireRun[] {
  return [{ t: text, f: -1, b: -1, a: 0, uc: -1 }];
}

/** A scroll/history frame of `count` lines starting at `firstIndex`. */
function pageMsg(firstIndex: number, count: number): ScrollMessage {
  return {
    type: "scroll",
    firstIndex,
    lines: Array.from({ length: count }, (_, i) => row(`L${firstIndex + i}`)),
  };
}

function screenMsg(
  base: number,
  height: number,
  opts: Partial<{ altActive: boolean }> = {},
): ScreenMessage {
  const rows: WireRun[][] = new Array<WireRun[]>(height);
  const changed: number[] = [];
  for (let y = 0; y < height; y++) {
    rows[y] = row(`W${base + y}`);
    changed.push(y);
  }
  return {
    type: "screen",
    base,
    rows,
    changed,
    cursor: [0, 0],
    altActive: opts.altActive ?? false,
    scrollbackCleared: false,
  };
}

/** Every retained absolute index, ascending. */
function heldKeys(s: LineStore): number[] {
  const out: number[] = [];
  s.forEachLine((abs) => out.push(abs));
  return out.sort((a, b) => a - b);
}

/** Fill the store with a contiguous live tail `[0, count)` via ordinary scroll. */
function fillTail(s: LineStore, count: number): void {
  s.applyScroll(pageMsg(0, count));
}

/**
 * Apply a solicited history page the way the connection layer does: mark the
 * window solicited, deliver, then release. Anything that skips `noteSolicited`
 * is testing the UNSOLICITED path, which is a different contract.
 */
function fetchPage(s: LineStore, fromAbs: number, count: number, viewportAbs: number): void {
  s.noteSolicited(fromAbs, fromAbs + count);
  s.applyHistoryScroll(pageMsg(fromAbs, count), viewportAbs);
  s.clearSolicited();
}

describe("LineStore paging: capability and the cap flip", () => {
  it("starts at the compatibility cap and only the ack moves it", () => {
    const s = new LineStore();
    // Keep the compatibility cap until the ack confirms paging, or a smaller cap
    // could discard history the server cannot fetch.
    expect(s.tailCap()).toBe(COMPATIBILITY_TAIL_CAP);
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: -1,
      following: true,
    });
    expect(s.tailCap()).toBe(RESIDENT_TAIL_CAP);
  });

  it("an unsupported server leaves the cap alone", () => {
    const s = new LineStore();
    s.applyResumeAck({
      serverEpoch: null,
      committed: 100,
      serverOldest: 0,
      paging: false,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: -1,
      following: true,
    });
    expect(s.tailCap()).toBe(COMPATIBILITY_TAIL_CAP);
    expect(s.browseCacheSize()).toBe(0);
  });

  it("an explicitly supplied cap makes the flip a no-op", () => {
    // A consumer that asked for N lines gets N in both regimes; the flip exists
    // to lower the DEFAULT, not to override a caller.
    const s = new LineStore(300);
    expect(s.tailCap()).toBe(300);
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: -1,
      following: true,
    });
    expect(s.tailCap()).toBe(300);
  });

  it("an explicit cap EQUAL to the engine default is still the consumer's decision", () => {
    // An explicit value equal to the compatibility default still belongs to the caller.
    // Treating that value as omission would silently lower the requested cap.
    const explicit = new LineStore(COMPATIBILITY_TAIL_CAP);
    expect(explicit.tailCap()).toBe(COMPATIBILITY_TAIL_CAP);
    explicit.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: 0,
      following: false,
    });
    expect(explicit.tailCap()).toBe(COMPATIBILITY_TAIL_CAP); // held, not flipped

    const omitted = new LineStore();
    omitted.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: 0,
      following: false,
    });
    expect(omitted.tailCap()).toBe(RESIDENT_TAIL_CAP); // engine's choice, flipped
  });

  it("the flip reclassifies the excess tail as cache instead of evicting it", () => {
    const s = new LineStore();
    const total = RESIDENT_TAIL_CAP + 400;
    // Based at 1000, not 0, so `hasTrimmedHistory` is not vacuously false: with
    // oldest > 0 it reports true the moment the eviction watermark moves.
    s.applyScroll(pageMsg(1000, total));
    expect(heldKeys(s).length).toBe(total);
    expect(s.hasTrimmedHistory()).toBe(false);

    // A reader parked deep in the reclassified band keeps the full cache.
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: 1010,
      following: true,
    });
    expect(s.browseCacheSize()).toBe(400);
    // Nothing was deleted: 400 lines moved classification, they did not vanish.
    expect(heldKeys(s).length).toBe(total);
    // And the reclassification did NOT advance the eviction watermark, which is
    // what would otherwise make the client claim it had trimmed that history
    // (the renderer would draw the "earlier output trimmed" marker over
    // content it is still holding).
    expect(s.hasTrimmedHistory()).toBe(false);
  });

  it("the flip never reclassifies a live window row", () => {
    // Keep live window rows out of the browse cache so the browse budget cannot evict them.
    const s = new LineStore();
    fillTail(s, RESIDENT_TAIL_CAP + 300);
    s.applyScreen(screenMsg(RESIDENT_TAIL_CAP + 300, 24));
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: 5,
      following: false,
    });
    const win = s.getWindow();
    for (let y = 0; y < win.height; y++) {
      expect(s.getLine(win.base + y), `window row ${y} must still be held`).toBeDefined();
    }
  });

  it("a FOLLOWING reader drains the reclassified band to the prefetch floor", () => {
    // Following means the reader is looking at the live tail, so the band is
    // cache nobody is reading: it drains to the small target immediately
    // instead of waiting for a TTL.
    const s = new LineStore();
    fillTail(s, RESIDENT_TAIL_CAP + 900);
    s.applyScreen(screenMsg(RESIDENT_TAIL_CAP + 900, 24));
    const win = s.getWindow();
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: win.base, // following
      following: true,
    });
    // An EXACT value, not an upper bound: `toBeLessThanOrEqual` also passes at 0,
    // which is what the store reports when the flip reclassified nothing at all,
    // so the loose oracle could not tell "drained to the floor" from "never
    // classified anything" — the failure it exists to catch.
    expect(s.browseCacheSize()).toBe(PREFETCH_THRESHOLD);
  });
});

describe("LineStore paging: the replay jump", () => {
  // A case holding a tail SMALLER than the resident target isolates the jump: the
  // cap flip reclassifies nothing, so any cache seen afterwards is the jump's work
  // alone. A case holding more exercises both reclassification steps.
  const HELD = 1000;

  it("reclassifies the stranded band when the server's ring moved past haveThrough", () => {
    const s = new LineStore();
    fillTail(s, HELD); // holds [0, 1000)
    s.applyScreen(screenMsg(HELD, 24)); // a live window to retire
    expect(s.getWindow().height).toBe(24);
    // The socket said it had through 999; the server's oldest is now 2000, so
    // the replay begins there and everything held is an island below the hole.
    s.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 2000,
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: null,
      viewportAbs: 100, // parked in the stranded band
      following: false,
    });
    expect(s.browseCacheSize()).toBe(HELD);
    // The band is reclassified, not evicted. The old screen's 24 rows go: the server no
    // longer has what became of them.
    expect(heldKeys(s).length).toBe(HELD);
    // The jump band RETIRES the window descriptor, because the band includes
    // the old window rows and the incoming batch's own window frame
    // re-establishes it at the new base. While it is retired no window-derived
    // bound may be evaluated, which is why this is asserted and not incidental.
    expect(s.getWindow().height).toBe(0);
  });

  it.each([true, false])(
    "shows no row of the old screen as history, and asks for no line twice (paging %s)",
    (paging) => {
      const s = new LineStore();
      fillTail(s, 10); // [0, 10)
      s.applyScreen(screenMsg(10, 4)); // 10..13, as the program had drawn them
      const resume = (committed: number): number => {
        const sentHaveThrough = s.replayBoundary();
        s.applyResumeAck({
          serverEpoch: null,
          committed,
          serverOldest: 0,
          paging,
          sentHaveThrough,
          sentReplayMax: 5,
          viewportAbs: 0,
          following: true,
        });
        return sentHaveThrough;
      };

      expect(resume(100)).toBe(9);
      expect(heldKeys(s)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
      expect(s.browseCacheSize()).toBe(paging ? 10 : 0);
      s.applyScroll(pageMsg(95, 5)); // the whole replay
      s.applyScreen(screenMsg(100, 4));

      expect(resume(100)).toBe(99);
      expect(s.getWindow().base).toBe(100);
    },
  );

  it("keeps a committed line that came above a gap before the ack", () => {
    // A live frame can reach a new socket before its resume is answered. The server's
    // ring has moved on since, so this is the only copy.
    const s = new LineStore();
    fillTail(s, 10); // [0, 10)
    s.applyScreen(screenMsg(10, 4)); // 10..13, the old screen
    const sentHaveThrough = s.replayBoundary();
    s.applyScroll(pageMsg(12, 1));

    s.applyResumeAck({
      serverEpoch: null,
      committed: 25,
      serverOldest: 20,
      paging: false,
      sentHaveThrough,
      sentReplayMax: null,
      viewportAbs: 0,
      following: true,
    });

    expect(heldKeys(s)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 12]);
  });

  it("keeps a row of the old screen that a page has confirmed", () => {
    const s = new LineStore();
    fillTail(s, 10);
    s.applyScreen(screenMsg(10, 4)); // 10..13
    fetchPage(s, 12, 1, 12);

    s.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 3000,
      paging: true,
      sentHaveThrough: s.replayBoundary(),
      sentReplayMax: null,
      viewportAbs: 12,
      following: false,
    });

    expect(heldKeys(s)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 12]);
  });

  it("drops the old screen of a page that was reloaded", () => {
    const before = new LineStore();
    fillTail(before, 10);
    before.applyScreen(screenMsg(10, 4));
    ackEpoch(before, 7);
    const s = LineStore.fromSnapshot(before.snapshot());
    if (s === null) {
      throw new Error("the fixture wants a snapshot");
    }

    s.applyResumeAck({
      serverEpoch: 7,
      committed: 5000,
      serverOldest: 3000,
      paging: true,
      sentHaveThrough: s.replayBoundary(),
      sentReplayMax: null,
      viewportAbs: 0,
      following: false,
    });

    expect(heldKeys(s)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
  });

  it("claims no line it does not hold when the socket dies before the replay", () => {
    const s = new LineStore();
    fillTail(s, 10);
    s.applyScreen(screenMsg(10, 10)); // 10..19
    const resume = (sentReplayMax: number): void => {
      s.applyResumeAck({
        serverEpoch: null,
        committed: 25,
        serverOldest: 0,
        paging: false,
        sentHaveThrough: s.replayBoundary(),
        sentReplayMax,
        viewportAbs: 0,
        following: true,
      });
    };

    resume(10); // from 15 on, and the socket dies
    expect(s.replayBoundary()).toBe(9);
    resume(20); // a taller screen asks for more
    s.applyScroll(pageMsg(10, 15));
    expect(heldKeys(s)).toEqual(Array.from({ length: 25 }, (_, i) => i));
    expect(s.replayBoundary()).toBe(24);
  });

  it("keeps the rows of the old screen that the replay brings again", () => {
    const s = new LineStore();
    s.applyScreen(screenMsg(10, 8)); // 10..17
    s.applyResumeAck({
      serverEpoch: null,
      committed: 19,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: 9,
      sentReplayMax: 5, // from 14 on
      viewportAbs: 0,
      following: true,
    });
    expect(heldKeys(s)).toEqual([14, 15, 16, 17]);
  });

  it("predicts from the value this socket SENT, not from a moved `highest`", () => {
    // A frame between the resume send and ack can move highest beyond the replay's
    // start. Predict from the sent claim so the stranded band stays protected.
    const s = new LineStore();
    fillTail(s, HELD); // [0,1000): what the socket reported
    s.applyScroll(pageMsg(HELD, 1200)); // frames that landed after the send
    expect(s.highestIndex()).toBe(2199);

    s.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 2000, // above sentHaveThrough+1, but BELOW highest+1
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: null,
      viewportAbs: 100,
      following: false,
    });
    // Predicted start 2000 > the sent base 1000, so the band [0,1000) is
    // stranded. Predicting from `highest` would have computed base 2200 and
    // declared no jump at all.
    expect(s.browseCacheSize()).toBe(HELD);
    // Those frames brought what the server committed, so none of it goes.
    expect(heldKeys(s)).toHaveLength(HELD + 1200);
  });

  it("predicts the jump from the SENT replayMax, and none when the bound covers the gap", () => {
    // The server clamps the replay start to committed - replayMax. The client
    // must predict from the value it SENT: with a server-side-only clamp the
    // stranded band would stay classified as tail, where enforceCap eats it.
    const withMax = new LineStore();
    fillTail(withMax, HELD);
    withMax.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 0, // the server retains everything: no eviction gap
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: 500, // but this socket asked for at most 500 lines
      viewportAbs: 100,
      following: false,
    });
    expect(withMax.browseCacheSize()).toBe(HELD);

    // A gap the bound covers: the replay resumes at haveThrough+1, so there is no
    // hole and nothing is stranded.
    const wide = new LineStore();
    fillTail(wide, HELD);
    wide.applyResumeAck({
      serverEpoch: null,
      committed: 2500,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: 2000,
      viewportAbs: 100,
      following: false,
    });
    expect(wide.browseCacheSize()).toBe(0);
  });

  it("predicts the server's ceiling for a resume that sent no replayMax", () => {
    // The server reads an absent replayMax as MAX_REPLAY_LINES (2000), so 5000
    // committed lines start the replay at 3000, above the 1000 held.
    const s = new LineStore();
    fillTail(s, HELD);
    s.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: null,
      viewportAbs: 100,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(HELD);
  });

  it("runs the budget pass when the JUMP alone reclassified (no flip band)", () => {
    // The two reclassifying steps are independent: a store whose tail is already
    // under the post-flip target moves nothing at the flip, so the jump is the
    // only source of cache. The budget pass is gated on EITHER having moved
    // something — gating it on the flip alone leaves the jump's band unbudgeted,
    // which is the primary population.
    const s = new LineStore();
    // A tail well under RESIDENT_TAIL_CAP: confirmPaging has nothing to move.
    s.applyScroll(pageMsg(0, 900));
    expect(s.browseCacheSize()).toBe(0);
    s.applyResumeAck({
      serverEpoch: null,
      committed: 100_000,
      serverOldest: 90_000, // above what this socket holds: a jump
      paging: true,
      sentHaveThrough: 899,
      sentReplayMax: null,
      viewportAbs: 100_000, // following the live tail, so the small target applies
      following: true,
    });
    // Without the budget pass, all 900 reclassified rows would remain resident.
    expect(s.browseCacheSize()).toBeLessThanOrEqual(PREFETCH_THRESHOLD);
    expect(s.browseCacheSize()).toBeGreaterThan(0);
  });

  it("no jump when the replay will resume exactly where the client left off", () => {
    const s = new LineStore();
    fillTail(s, HELD);
    s.applyScreen(screenMsg(HELD, 24));
    const base = s.getWindow().base;
    s.applyResumeAck({
      serverEpoch: null,
      committed: HELD,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: HELD - 1,
      sentReplayMax: null,
      viewportAbs: 100,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(0);
    // The window descriptor survives: only a real jump retires it.
    expect(s.getWindow().base).toBe(base);
    expect(s.getWindow().height).toBe(24);
  });

  it("an ack with no bounds tail runs the capability read and nothing else", () => {
    // A server too old to carry the bounds tail sends neither value. Inventing
    // zeros would lower the floor and forge a jump.
    const s = new LineStore();
    fillTail(s, 1000);
    s.raisePagingFloor(2000);
    s.applyResumeAck({
      serverEpoch: null,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: 999,
      sentReplayMax: null,
      viewportAbs: 100,
      following: false,
    });
    expect(s.tailCap()).toBe(RESIDENT_TAIL_CAP); // capability read ran
    expect(s.pagingFloorIndex()).toBe(2000); // floor untouched
    expect(s.serverOldestIndex()).toBe(-1); // no bounds recorded
    expect(s.browseCacheSize()).toBe(0); // no jump forged
  });

  it("an epoch change resets the cap along with the content", () => {
    const s = new LineStore();
    fillTail(s, 2000);
    s.applyResumeAck({
      serverEpoch: 1,
      committed: null,
      serverOldest: null,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: -1,
      following: true,
    });
    expect(s.tailCap()).toBe(RESIDENT_TAIL_CAP);

    const foreign = s.applyResumeAck({
      serverEpoch: 2,
      committed: null,
      serverOldest: null,
      paging: false,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: -1,
      following: true,
    });
    expect(foreign).toBe(true);
    // A different server process shares no absolute indices AND no declared
    // capability, so the cap reverts to the compatibility value.
    expect(heldKeys(s).length).toBe(0);
    expect(s.tailCap()).toBe(COMPATIBILITY_TAIL_CAP);
    expect(s.pagingFloorIndex()).toBe(0);
  });
});

describe("LineStore paging: solicited ranges and the browse cache", () => {
  it("stores a solicited page below the watermark that an ordinary scroll would refuse", () => {
    const s = new LineStore(100);
    // Force an eviction so the watermark is above 0.
    s.applyScroll(pageMsg(0, 150));
    expect(s.hasTrimmedHistory()).toBe(true);

    // Unsolicited re-delivery of an evicted range is refused (the guard that
    // stops a late frame from resurrecting trimmed history).
    s.applyScroll(pageMsg(0, 5));
    expect(s.getLine(0)).toBeUndefined();

    // The same range, SOLICITED, is exactly what the reader asked for.
    fetchPage(s, 0, 5, 0);
    expect(s.getLine(0)).toBeDefined();
    expect(s.browseCacheSize()).toBe(5);
  });

  it("clips a reply to the solicited window, routing the rest through ordinary guards", () => {
    // A timed-out larger reply racing a shrunken retry: only the intersection
    // gets solicited treatment, so a stale oversized frame cannot apply content
    // this attempt never asked for.
    const s = new LineStore(100);
    s.applyScroll(pageMsg(0, 150));
    s.noteSolicited(20, 25);
    s.applyHistoryScroll(pageMsg(0, 40), 20);
    s.clearSolicited();
    // Inside the window: stored and classified as cache.
    for (let abs = 20; abs < 25; abs++) {
      expect(s.getLine(abs), `solicited line ${abs}`).toBeDefined();
    }
    expect(s.browseCacheSize()).toBe(5);
    // Outside it: refused by the ordinary below-watermark guard.
    expect(s.getLine(0)).toBeUndefined();
    expect(s.getLine(19)).toBeUndefined();
  });

  it("classifies only the intersection as cache, even when the surplus is storable", () => {
    // The clip is a CLASSIFICATION boundary, not only a storage one. With no
    // watermark to refuse the surplus, an unclipped reply would fold lines this
    // attempt never solicited into the disposable band — where the cache budget
    // may evict them and the live tail loses rows nothing will re-fetch.
    const s = new LineStore();
    fillTail(s, 200); // no eviction, so nothing is refused on staleness
    s.noteSolicited(100, 110);
    s.applyHistoryScroll(pageMsg(90, 30), 100); // spans 90..119
    s.clearSolicited();
    expect(s.browseCacheSize()).toBe(10);
    // Every line is present; they differ only in classification.
    for (let abs = 90; abs < 120; abs++) {
      expect(s.getLine(abs), `line ${abs}`).toBeDefined();
    }
  });

  it("counts DISTINCT cached lines, so overlapping refetches cannot over-evict", () => {
    const s = new LineStore();
    fillTail(s, 200);
    fetchPage(s, 500, 100, 500);
    expect(s.browseCacheSize()).toBe(100);
    // Overlapping refetch: the count must stay the number of distinct cached
    // lines, not accumulate the replies' line counts.
    fetchPage(s, 550, 100, 550);
    expect(s.browseCacheSize()).toBe(150);
    fetchPage(s, 500, 100, 500);
    expect(s.browseCacheSize()).toBe(150);
  });

  it("counts cache in RETAINED lines when a reclassified band spans holes", () => {
    // A second jump can span existing holes. Counting the span as cache would
    // make the tail budget reason about rows the store never held.
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 1)); // a sparse tail: two lines, 99 holes between
    s.applyScroll(pageMsg(100, 1));

    const jumpAck = (sentHaveThrough: number): void => {
      s.applyResumeAck({
        serverEpoch: 7,
        committed: sentHaveThrough + 200,
        serverOldest: sentHaveThrough + 100, // above the sent base: a jump
        paging: true,
        sentHaveThrough,
        sentReplayMax: null,
        viewportAbs: 0,
        following: false,
      });
    };

    jumpAck(100); // reclassifies [0,101): 2 retained lines across 99 holes
    expect(s.browseCacheSize()).toBe(2);

    s.applyScroll(pageMsg(200, 1)); // the batch's tail lands above the hole
    jumpAck(200); // reclassifies [0,201) — recounted against the band above

    expect(s.browseCacheSize()).toBe(3);
    // The count is the whole point: a wrong one makes the store report a live
    // tail it does not have, and the tail budget then evicts against it.
    let retained = 0;
    s.forEachLine(() => {
      retained++;
    });
    expect(retained).toBe(3);
    expect(s.snapshot()).toBeNull(); // every line is cache, so nothing persists
  });

  it("counts rows fetched INTO a band that already covers their indices", () => {
    // Count a fetched row as cache even when its index already lies in the band.
    // Overstating the tail size can evict retained history prematurely.
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 50));
    s.applyScroll(pageMsg(40_000_000, 50));
    s.applyResumeAck({
      serverEpoch: null,
      committed: 60_000_000,
      serverOldest: 50_000_000,
      paging: true,
      sentHaveThrough: 40_000_049,
      sentReplayMax: null,
      viewportAbs: 0,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(100);

    // Ten rows at indices the band already spans but the store never held.
    fetchPage(s, 20_000_000, 10, 0);

    expect(s.browseCacheSize()).toBe(110);
    expect(heldKeys(s).length).toBe(110);
  });

  it("holds the cache to its budget, evicting the edge furthest from the reader", () => {
    const s = new LineStore();
    fillTail(s, 100);
    // Fetch well past the budget in pages, with the reader parked at the TOP of
    // the fetched region, so the far edge is the high end.
    for (let base = 0; base < BROWSE_CACHE_CAP + 1000; base += 500) {
      fetchPage(s, 10000 + base, 500, 10000);
    }
    expect(s.browseCacheSize()).toBeLessThanOrEqual(BROWSE_CACHE_CAP);
    // The reader's own neighbourhood survived.
    expect(s.getLine(10000)).toBeDefined();
  });

  it("evicts the end FARTHER from the reader, whichever end that is", () => {
    // The reader sits inside the cached run, the normal deep-scroll shape (not at
    // its low edge, where a far-edge test of `iv.lo >= viewportAbs` happens to
    // pass). Victims must come from behind the reader, never from the low end it
    // is scrolling toward.
    const s = new LineStore();
    fillTail(s, 100);
    const readerAt = 10_100; // near the LOW edge of what we are about to cache
    for (let base = 0; base < BROWSE_CACHE_CAP + 1000; base += 500) {
      fetchPage(s, 10_000 + base, 500, readerAt);
    }

    // The budget is a budget again: the far end went, so the cache is bounded.
    expect(s.browseCacheSize()).toBeLessThanOrEqual(BROWSE_CACHE_CAP);
    // The reader's own neighbourhood survived, which is the other half of the
    // rule — the exemption spans PREFETCH_THRESHOLD either side.
    expect(s.getLine(readerAt)).toBeDefined();
    // Still inside both the cache and the exemption band ([reader-500, reader+501)).
    expect(s.getLine(readerAt + PREFETCH_THRESHOLD - 100)).toBeDefined();
    expect(s.getLine(10_000)).toBeDefined(); // the cache's low edge, also exempt
    // And what went is the high end, farthest from a reader near the low edge.
    expect(s.getLine(10_000 + BROWSE_CACHE_CAP + 999)).toBeUndefined();
  });

  it("evicts the low end when the reader is near the top of the cache", () => {
    // The mirror case, so the choice is pinned as a COMPARISON rather than a
    // fixed direction: same shape, reader parked near the high edge.
    const s = new LineStore();
    fillTail(s, 100);
    const top = 10_000 + BROWSE_CACHE_CAP + 999;
    for (let base = 0; base < BROWSE_CACHE_CAP + 1000; base += 500) {
      fetchPage(s, 10_000 + base, 500, top);
    }
    expect(s.browseCacheSize()).toBeLessThanOrEqual(BROWSE_CACHE_CAP);
    expect(s.getLine(top)).toBeDefined();
    expect(s.getLine(10_000)).toBeUndefined(); // the far (low) end went
  });

  it("keeps a cache that SPANS the reader rather than blanking rows under it", () => {
    // The viewport exemption, at the one target that reaches it. The resume pass
    // drains to PREFETCH_THRESHOLD, and the exempt band is 2 * PREFETCH_THRESHOLD
    // + 1 wide, so a cache straddling the reader but narrower than the band is
    // ENTIRELY exempt while still over target. Nothing is evictable and the pass
    // stops: a bounded overshoot is the designed trade against blanking the rows
    // the reader is looking at.
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 400));
    s.applyScroll(pageMsg(600, 400)); // the reader's position, 500, is the hole
    s.applyResumeAck({
      serverEpoch: null,
      committed: 5000,
      serverOldest: 4000,
      paging: true,
      sentHaveThrough: 999,
      sentReplayMax: null,
      viewportAbs: 500,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(800);
    expect(s.browseCacheSize()).toBeGreaterThan(PREFETCH_THRESHOLD);
    // Both edges of the reader's neighbourhood survived, which is the point.
    expect(s.getLine(399)).toBeDefined();
    expect(s.getLine(600)).toBeDefined();
  });

  it("a page landing during alt is stored below the frozen base and refused at or above it", () => {
    const s = new LineStore();
    fillTail(s, 200);
    s.applyScreen(screenMsg(200, 10));
    s.applyScreen(screenMsg(200, 10, { altActive: true }));
    fetchPage(s, 190, 20, 190); // spans 190..209, the frozen base is 200
    expect(s.getLine(195)).toBeDefined();
    // At or above the frozen main base would corrupt the window region.
    expect(s.browseCacheSize()).toBeLessThanOrEqual(10);
  });
});

describe("LineStore paging: retained-range geometry is memoized", () => {
  // Gap geometry is memoized by the retained key set. A stale result can hide a
  // real hole or trigger repeated requests for one that has closed.
  const spans = (s: LineStore): [number, number][] =>
    s.retainedRanges().map((iv) => [iv.lo, iv.hi]);

  it("follows an INSERT, a DELETE, a reset and a hydrate", () => {
    const s = new LineStore(60);
    s.applyScroll(pageMsg(0, 50));
    expect(spans(s)).toEqual([[0, 50]]);

    // INSERT (applyLine): a line beyond the tail opens a hole behind it.
    s.applyScroll(pageMsg(100, 1));
    expect(spans(s)).toEqual([
      [0, 50],
      [100, 101],
    ]);

    // DELETE (forget) with NO insert behind it, which is the only shape that
    // isolates this invalidation: an ED3 frame applies its window row afterwards
    // and the insert's invalidation would mask a missing one here.
    s.noteSolicited(200, 210);
    s.applyHistoryScroll(pageMsg(200, 10), 205);
    s.clearSolicited();
    expect(spans(s)).toEqual([
      [0, 50],
      [100, 101],
      [200, 210],
    ]);
    s.dropBrowseCache(-1, false); // deletes the fetched page and inserts nothing
    expect(spans(s)).toEqual([
      [0, 50],
      [100, 101],
    ]);

    // DELETE through the ED3 path too, which does apply a row behind it.
    s.applyScreen({ ...screenMsg(100, 1), scrollbackCleared: true });
    expect(spans(s)).toEqual([[100, 101]]);

    // RESET.
    s.reset();
    expect(spans(s)).toEqual([]);

    // HYDRATE, which writes keys directly rather than through applyLine.
    const src = new LineStore(60);
    src.applyScroll(pageMsg(700, 20));
    ackEpoch(src, 7);
    const snap = src.snapshot();
    expect(snap).not.toBeNull();
    const hydrated = LineStore.fromSnapshot(snap, 60);
    expect(hydrated).not.toBeNull();
    expect(spans(hydrated!)).toEqual([[700, 720]]);
  });

  it("hands out a copy, so a caller cannot corrupt later answers", () => {
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 10));
    const first = s.retainedRanges();
    const iv = first[0];
    expect(iv).toBeDefined();
    iv!.lo = 999; // a caller mutating what it was given
    first.push({ lo: -5, hi: -1 });
    expect(spans(s)).toEqual([[0, 10]]);
  });
});

describe("LineStore paging: the paging floor", () => {
  it("rises monotonically and only on a safe integer", () => {
    const s = new LineStore();
    expect(s.pagingFloorIndex()).toBe(0);
    s.raisePagingFloor(500);
    expect(s.pagingFloorIndex()).toBe(500);
    s.raisePagingFloor(200); // a stale reply cannot lower it
    expect(s.pagingFloorIndex()).toBe(500);
    s.raisePagingFloor(Number.NaN);
    s.raisePagingFloor(Number.POSITIVE_INFINITY);
    expect(s.pagingFloorIndex()).toBe(500);
  });

  it("a server that reports retaining older history reopens the floor", () => {
    // The server is the authority on what survives: if its reported oldest is
    // below the floor, the floor was raised against a ring that has since been
    // re-established (or the client's floor came from a different socket).
    const s = new LineStore();
    s.raisePagingFloor(900);
    s.noteResumeBounds(100);
    expect(s.pagingFloorIndex()).toBe(100);
    expect(s.serverOldestIndex()).toBe(100);
  });

  it("stops offering a frontier the floor has closed", () => {
    const s = new LineStore();
    s.applyScroll(pageMsg(1000, 50)); // holds [1000,1050)
    s.noteResumeBounds(500); // the server has older history
    expect(s.absentEdgesNear(1000, 600).length).toBeGreaterThan(0);
    // The server proved nothing at or below 1000 survives.
    s.raisePagingFloor(1000);
    expect(s.absentEdgesNear(1000, 600)).toEqual([]);
  });

  it("offers an interior hole even when the frontier is closed", () => {
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 20));
    s.applyScroll(pageMsg(100, 20)); // hole at [20,100)
    s.raisePagingFloor(0);
    const edges = s.absentEdgesNear(95, 50);
    expect(edges.map((g) => [g.lo, g.hi])).toEqual([[20, 100]]);
  });

  it("drops an interior hole the floor has swallowed", () => {
    // The floor means the server PROVED nothing at or below it survives, so a
    // hole whose high edge is at the floor is unfetchable: offering it would
    // spend a request per approach on a range that can only come back empty.
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 10));
    s.applyScroll(pageMsg(100, 10)); // hole at [10,100)
    expect(s.absentEdgesNear(50, 100).length).toBe(1);
    s.raisePagingFloor(100);
    expect(s.absentEdgesNear(50, 100)).toEqual([]);
  });

  it("orders candidate edges by nearness to the reader", () => {
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 10)); // [0,10)
    s.applyScroll(pageMsg(50, 10)); // [50,60): hole [10,50)
    s.applyScroll(pageMsg(200, 10)); // [200,210): hole [60,200)
    const edges = s.absentEdgesNear(70, 200);
    expect(edges.length).toBe(2);
    expect(edges[0]?.hi).toBe(50); // nearer high edge first
  });
});

describe("LineStore paging: the two exclusions", () => {
  it("snapshot persists the live tail and excludes cache flush against it", () => {
    // A fetched page can sit with NO numeric gap against the tail, so a
    // contiguity test alone would serialize it. The cache is disposable by
    // construction (recovery is one fetch), and persisting it would also
    // hydrate interior holes into a fresh store.
    const s = new LineStore();
    ackEpoch(s, 7);
    fillTail(s, 100); // tail [0,100)
    s.applyScreen(screenMsg(100, 5));
    fetchPage(s, 0, 40, 0); // reclassifies [0,40) as cache: FLUSH against the tail

    const snap = s.snapshot();
    expect(snap).not.toBeNull();
    expect(snap!.oldest).toBe(40);
    expect(snap!.lines.every(([abs]) => abs >= 40)).toBe(true);
    // And it is one contiguous run, which is what keeps a hydrated store's
    // derived watermark honest.
    const absList = snap!.lines.map(([abs]) => abs);
    expect(absList).toEqual(Array.from({ length: absList.length }, (_, i) => absList[0]! + i));
  });

  it("snapshot returns null when everything held is cache", () => {
    const s = new LineStore();
    ackEpoch(s, 7);
    s.noteSolicited(0, 50);
    s.applyHistoryScroll(pageMsg(0, 50), 0);
    s.clearSolicited();
    expect(s.browseCacheSize()).toBe(50);
    expect(s.snapshot()).toBeNull();
  });

  it("evicting cache does not advance the eviction watermark", () => {
    // The watermark drives the trim marker ("earlier output trimmed"). Cache is
    // refetchable, so dropping it is not a trim and must not claim to be one.
    // Based at 1000 so the watermark branch is REACHABLE: with oldest > 0, one
    // advanced watermark flips hasTrimmedHistory to true.
    const s = new LineStore();
    s.applyScroll(pageMsg(1000, 50));
    expect(s.hasTrimmedHistory()).toBe(false);

    // Overfill the cache so the budget pass has to evict some of it.
    for (let base = 0; base < BROWSE_CACHE_CAP + 1100; base += 500) {
      fetchPage(s, 5000 + base, 500, 5000);
    }
    expect(s.browseCacheSize()).toBeLessThanOrEqual(BROWSE_CACHE_CAP);
    expect(s.hasTrimmedHistory()).toBe(false);

    // And the wholesale TTL drop is not a trim either.
    s.dropBrowseCache(5000, false);
    expect(s.browseCacheSize()).toBe(0);
    expect(s.hasTrimmedHistory()).toBe(false);
  });
});

describe("LineStore paging: dropBrowseCache", () => {
  it("drops the cache and restores the bounds to the live tail", () => {
    const s = new LineStore();
    fillTail(s, 50); // [0,50)
    fetchPage(s, 500, 100, 500);
    expect(s.oldestIndex()).toBe(0);
    expect(s.highestIndex()).toBe(599);
    s.dropBrowseCache(0, false);
    expect(s.browseCacheSize()).toBe(0);
    expect(heldKeys(s)).toEqual(Array.from({ length: 50 }, (_, i) => i));
    expect(s.highestIndex()).toBe(49);
  });

  it("skips a visible page whose reader is parked ON cache", () => {
    // The TTL is an inactivity signal, and a reader staring at a long stack
    // trace is inactive while looking straight at cache content.
    const s = new LineStore();
    fillTail(s, 50);
    fetchPage(s, 500, 100, 500);
    s.dropBrowseCache(550, true);
    expect(s.browseCacheSize()).toBe(100);
  });

  it("drops a HIDDEN page's cache even under the reader's position", () => {
    // Without this condition the skip would retain exactly the deep-scrolled
    // cache the hidden-page TTL exists to free.
    const s = new LineStore();
    fillTail(s, 50);
    fetchPage(s, 500, 100, 500);
    s.dropBrowseCache(550, false);
    expect(s.browseCacheSize()).toBe(0);
  });

  it("is a no-op with no cache at all", () => {
    const s = new LineStore();
    fillTail(s, 50);
    s.dropBrowseCache(10, true);
    expect(heldKeys(s).length).toBe(50);
  });
});

describe("LineStore paging: classification survives every removal path", () => {
  // `browse` classifies rows keyed by the same indices as `lines`, so every
  // removal path (ED3's applyScrollbackCleared, truncateBelowWindow on each
  // soft-keyboard resize) must forget() its entries. The tail cap counts
  // `lines.size - browse.size`, so a stale cache entry stops the cap trimming:
  // a store far over its cap after one of these operations is the corruption.

  /** Every retained index, and how many of them the store calls cache. */
  function census(s: LineStore): { total: number; browse: number; tail: number } {
    let total = 0;
    s.forEachLine(() => {
      total++;
    });
    const browse = s.browseCacheSize();
    return { total, browse, tail: total - browse };
  }

  it("keeps the count honest when ED3 clears history under the cache", () => {
    const s = new LineStore(1000);
    s.applyScroll(pageMsg(0, 500));
    s.applyScreen(screenMsg(500, 10));
    fetchPage(s, 100, 200, 100); // 200 of the retained lines become cache
    expect(s.browseCacheSize()).toBe(200);

    // ED3: the application cleared its scrollback, so everything below the
    // window goes — cache included.
    s.applyScreen({ ...screenMsg(500, 10), scrollbackCleared: true });

    const after = census(s);
    expect(after.browse).toBe(0);
    expect(after.tail).toBe(after.total);
    expect(after.tail).toBeGreaterThanOrEqual(0);
    // And the tail cap still bites afterwards, which an over-counted cache
    // would have prevented.
    s.applyScroll(pageMsg(1000, 2000));
    expect(census(s).total).toBeLessThanOrEqual(Math.max(1000, s.getWindow().height));
  });

  it("keeps the count honest when a resize truncates below the window", () => {
    // The soft-keyboard path: the screen shrinks, so rows stranded above the new
    // window bottom are dropped. If those rows were cache, the count must follow.
    const s = new LineStore(1000);
    s.applyScroll(pageMsg(0, 300));
    s.applyScreen(screenMsg(300, 40)); // tall window: rows 300..339
    fetchPage(s, 320, 20, 320); // classify rows INSIDE the window region as cache
    const before = s.browseCacheSize();
    expect(before).toBeGreaterThan(0);

    s.applyScreen(screenMsg(300, 10)); // keyboard opens: window shrinks to 300..309

    const after = census(s);
    expect(after.tail).toBe(after.total - after.browse);
    expect(after.tail).toBeGreaterThanOrEqual(0);
    // Nothing above the new window bottom survived, cache or not.
    expect(s.getLine(330)).toBeUndefined();
    // The cap still enforces.
    s.applyScroll(pageMsg(2000, 2000));
    expect(census(s).total).toBeLessThanOrEqual(Math.max(1000, s.getWindow().height));
  });

  it("keeps the count honest when the cap evicts and when the TTL drops", () => {
    const s = new LineStore(1000);
    s.applyScroll(pageMsg(0, 900));
    fetchPage(s, 5000, 500, 5000);
    expect(s.browseCacheSize()).toBe(500);

    // Cap eviction (tail victims only) must not touch the cache count.
    s.applyScroll(pageMsg(900, 400));
    expect(s.browseCacheSize()).toBe(500);
    expect(census(s).tail).toBeGreaterThanOrEqual(0);

    s.dropBrowseCache(0, false);
    const after = census(s);
    expect(after.browse).toBe(0);
    expect(after.tail).toBe(after.total);
  });

  it("drops a cache spanning a vast hole without walking the hole", () => {
    // A replay jump can span millions of missing indices. The budgeted operation
    // must visit retained rows so its cost stays independent of the hole width.
    const s = new LineStore();
    s.applyScroll(pageMsg(0, 50));
    s.applyScroll(pageMsg(40_000_000, 50)); // a 40M-index hole between the two runs
    s.applyResumeAck({
      serverEpoch: null,
      committed: 60_000_000,
      serverOldest: 50_000_000, // above what this socket holds: a jump
      paging: true,
      sentHaveThrough: 40_000_049,
      sentReplayMax: null,
      viewportAbs: 0,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(100); // 100 retained lines across a 40M hull

    const started = Date.now();
    s.dropBrowseCache(0, false);
    const elapsed = Date.now() - started;

    expect(s.browseCacheSize()).toBe(0);
    // The ceiling distinguishes work over retained rows from work over the index span.
    expect(elapsed).toBeLessThan(1000);
  });
});

describe("LineStore paging: the budget walk terminates over a hole-spanning band", () => {
  // A cache whose low edge sits above a wide hole: a range-based victim pool
  // re-picks the empty edge forever, an infinite loop on the main thread after an
  // ordinary reconnect. Every victim must be a held row, so each removal shrinks
  // the set. A regression shows as a timed-out (hung) test, not an assertion.
  it("completes a budget pass when the band's edge is all holes", () => {
    const s = new LineStore();
    // Two small runs separated by a wide hole, then a jump ack that reclassifies
    // the whole hull. The low edge of that band is a hole, which is the shape
    // that stalls a walk whose progress depends on deleting a real line.
    s.applyScroll(pageMsg(0, 5));
    s.applyScroll(pageMsg(500_000, 5));
    s.applyResumeAck({
      serverEpoch: null,
      committed: 900_000,
      serverOldest: 800_000, // above what this socket holds: a jump
      paging: true,
      sentHaveThrough: 500_004,
      sentReplayMax: null,
      viewportAbs: 500_000,
      following: false,
    });
    expect(s.browseCacheSize()).toBe(10);

    // Force a pass that must evict: fetch far away with the reader parked at the
    // new page, so the old band is the far interval and its hole-edge is walked.
    for (let base = 0; base < 4000; base += 500) {
      fetchPage(s, 900_000 + base, 500, 900_000 + base);
    }
    // Reaching this line at all is the assertion; the value is a sanity check.
    expect(s.browseCacheSize()).toBeGreaterThan(0);
    expect(s.browseCacheSize()).toBeLessThanOrEqual(BROWSE_CACHE_CAP + PAGE_SIZE);
  });
});

describe("LineStore paging: the supersede frame", () => {
  it("drops every line below `below` and keeps the lines at and above it", () => {
    const s = new LineStore();
    fillTail(s, 300); // [0, 300)
    s.applyScroll(pageMsg(330, 20)); // re-wrapped history at fresh indices

    s.applySupersede(330, true);

    expect(heldKeys(s)).toEqual(Array.from({ length: 20 }, (_, i) => 330 + i));
  });

  it("stops paging at `below`, so the superseded range is never asked for", () => {
    const s = new LineStore();
    fillTail(s, 300);
    s.noteResumeBounds(0);

    s.applySupersede(330, true);

    expect(s.pagingFloorIndex()).toBe(330);
  });

  it("cancels the in-flight request, so its reply cannot bring superseded rows back", () => {
    const s = new LineStore();
    fillTail(s, 300);
    s.noteSolicited(50, 150);

    s.applySupersede(330, true);
    s.applyHistoryScroll(pageMsg(50, 100), 340);

    expect(heldKeys(s)).toEqual([]);
  });

  it("applies the re-wrapped history that follows it, as a tail and as a page", () => {
    // The server commits the re-wrapped rows at and above `below`: the newest as
    // ordinary scroll frames, the older ones only on request.
    const s = new LineStore();
    fillTail(s, 300);

    s.applySupersede(330, true);
    s.applyScroll(pageMsg(400, 30));
    fetchPage(s, 330, 70, 420);

    expect(heldKeys(s)).toEqual(Array.from({ length: 100 }, (_, i) => 330 + i));
  });

  it("refuses a late line from the superseded space, held or not", () => {
    // A frame built before the width change can be written after a resume that
    // already carried the supersede: none of its indices may land.
    const s = new LineStore();
    fillTail(s, 300);
    s.applySupersede(330, true);

    s.applyScroll(pageMsg(300, 30));

    expect(heldKeys(s)).toEqual([]);
  });

  it("ignores a supersede below one already applied", () => {
    const s = new LineStore();
    fillTail(s, 300);
    s.applySupersede(330, true);
    s.applyScroll(pageMsg(330, 20));

    expect(s.applySupersede(310, false)).toBe(false);

    expect(heldKeys(s)).toEqual(Array.from({ length: 20 }, (_, i) => 330 + i));
    expect(s.historyStartIndex()).toBe(330);
  });

  it("records where the history starts, unless the server trimmed it", () => {
    const s = new LineStore();
    expect(s.historyStartIndex()).toBe(0);
    s.applySupersede(330, true);
    expect(s.historyStartIndex()).toBe(330);
    s.applySupersede(400, false);
    expect(s.historyStartIndex()).toBe(-1);
    s.reset();
    expect(s.historyStartIndex()).toBe(0);
    expect(s.applySupersede(100, true)).toBe(true);
  });

  it("carries the history start through a snapshot that holds it", () => {
    const s = new LineStore();
    ackEpoch(s, 7);
    s.applySupersede(330, true);
    s.applyScroll(pageMsg(330, 20));

    const restored = LineStore.fromSnapshot(s.snapshot());
    expect(restored?.historyStartIndex()).toBe(330);
    const tail = LineStore.fromSnapshot(s.snapshot(10));
    expect(tail?.historyStartIndex()).toBe(0);
  });
});

describe("LineStore: an ED3 told by a supersede frame", () => {
  it("keeps the lines that scrolled off after the erase, live and when told again", () => {
    // History through 299, window 300 to 319. The app erases at 300, then ten
    // lines scroll off before the server's next frame, whose window starts at 310.
    const s = new LineStore();
    fillTail(s, 300);
    s.applyScreen(screenMsg(300, 20));

    s.applySupersede(300, true);
    s.applyScreen(screenMsg(310, 20));
    s.applyScroll(pageMsg(300, 10));
    const kept = Array.from({ length: 30 }, (_, i) => 300 + i);
    expect(heldKeys(s)).toEqual(kept);

    // A resume tells of the erase first, the pending live frame repeats it.
    s.applySupersede(300, true);
    s.applyScreen(screenMsg(310, 20));
    expect(heldKeys(s)).toEqual(kept);
    // The history starts there: an erase is no trim, so no marker stands above it.
    expect(s.historyStartIndex()).toBe(s.oldestIndex());
  });

  it("told again, takes back neither the known start nor a page asked for since", () => {
    // A resume told of the erase and brought its lines. By the live frame that
    // repeats it a small server buffer has dropped the first of them.
    const s = new LineStore();
    fillTail(s, 300);
    s.applySupersede(300, true);
    s.applyScroll(pageMsg(300, 10));
    s.applyScroll(pageMsg(400, 10));
    s.noteSolicited(310, 400);

    s.applySupersede(300, false);
    s.applyHistoryScroll(pageMsg(310, 90), 410);

    expect(s.historyStartIndex()).toBe(300);
    expect(heldKeys(s)).toEqual(Array.from({ length: 110 }, (_, i) => 300 + i));
  });
});

describe("LineStore paging: the ED3 (scrollbackCleared) lifecycle", () => {
  /** A screen frame carrying ED3, as the wire decodes it. */
  function ed3(base: number, height: number): ScreenMessage {
    return { ...screenMsg(base, height), scrollbackCleared: true };
  }

  it("cancels the in-flight request window, so the reply cannot resurrect the erased rows", () => {
    // The solicited window is the ONE exemption from the stale-re-send guard, so
    // it is the one path by which erased history can come back. A request in
    // flight when the app erases its scrollback must stop being permission.
    const s = new LineStore();
    fillTail(s, 300);
    s.noteSolicited(50, 150); // a page request covering rows about to be erased

    s.applyScreen(ed3(280, 20));
    expect(heldKeys(s).filter((k) => k < 280)).toEqual([]);

    // The reply arrives after the erase. Without the cancel it applies through
    // the solicited exemption and the erased rows are back on screen.
    s.applyHistoryScroll(pageMsg(50, 100), 290);
    expect(heldKeys(s).filter((k) => k < 280)).toEqual([]);
  });

  it("snaps the paging floor to the cleared bound, so the trigger stops asking", () => {
    const s = new LineStore();
    fillTail(s, 300);
    s.noteResumeBounds(0); // the server still retains from 0
    expect(s.pagingFloorIndex()).toBe(0);
    expect(s.absentEdgesNear(280, PREFETCH_THRESHOLD).length).toBe(0); // nothing absent yet

    s.applyScreen(ed3(280, 20));

    expect(s.pagingFloorIndex()).toBe(280);
    // The frontier below the window is now closed: the app discarded that range,
    // so re-fetching it would put erased output back in front of the user.
    expect(s.absentEdgesNear(280, PREFETCH_THRESHOLD)).toEqual([]);
  });

  it("runs the lifecycle even when no line is held below the cleared bound", () => {
    // The early return covers the LINE DROP only. An in-flight request and a
    // stale floor are not conditional on this client's residency.
    const s = new LineStore();
    s.applyScroll(pageMsg(500, 20));
    s.noteSolicited(100, 200);

    s.applyScreen(ed3(500, 20)); // holds nothing below 500

    expect(s.pagingFloorIndex()).toBe(500);
    s.applyHistoryScroll(pageMsg(100, 100), 505);
    expect(heldKeys(s).filter((k) => k < 500)).toEqual([]);
  });

  it("runs the whole lifecycle on an ALT-active frame", () => {
    // The server attaches ED3 to its next frame with no alt gate, so `clear; vim
    // foo` delivers it on an alt payload. The store must apply it there too: the
    // ring's Clear() keeps `committed`, so erased history ignored here would
    // splice into later output with no gap or trim marker.
    const s = new LineStore();
    fillTail(s, 300);
    s.applyScreen(screenMsg(300, 20));
    s.noteSolicited(50, 150);
    s.applyScreen({ ...screenMsg(300, 20, { altActive: true }), scrollbackCleared: true });

    expect(heldKeys(s).filter((k) => k < 300)).toEqual([]);
    expect(s.pagingFloorIndex()).toBe(300);
    // And the in-flight reply cannot bring them back.
    s.applyHistoryScroll(pageMsg(50, 100), 310);
    expect(heldKeys(s).filter((k) => k < 300)).toEqual([]);
  });

  it("a ROWS-LESS alt frame does not collapse the alt grid", () => {
    // A rows-less frame supplies no grid height. Treating it as geometry would
    // empty the existing alternate grid.
    const s = new LineStore();
    s.applyScreen(screenMsg(0, 24, { altActive: true }));
    expect(s.getAltRows().length).toBe(24);

    s.applyScreen({ ...screenMsg(0, 24, { altActive: true }), changed: [], rows: [] });

    expect(s.getAltRows().length).toBe(24);
  });

  it("refuses an erased index from an UNCORRELATED frame, but not the app's reprint", () => {
    // A page reply after its data timeout arrives uncorrelated, through the scroll
    // path, as TAIL that never leaves. ED3 does not move the trim watermark (the
    // marker would be noise on an app that clears every redraw), so a second
    // watermark records what was erased. It tracks what was dropped, not the
    // cleared bound: an app's reprint after the clear lands at new indices still
    // below the window base, and must apply.
    const s = new LineStore();
    fillTail(s, 400); // holds [0, 400)
    s.applyScreen(screenMsg(700, 4)); // window far above: base 700
    s.applyScreen({ ...screenMsg(700, 4), scrollbackCleared: true });
    expect(heldKeys(s).filter((k) => k < 700)).toEqual([]);

    // The erased rows, re-delivered as ordinary (uncorrelated) history.
    s.applyScroll(pageMsg(100, 50));
    expect(heldKeys(s).filter((k) => k < 400)).toEqual([]);

    // The app's own reprint: new commits, above everything the client held before
    // the clear, still below the window base.
    s.applyScroll(pageMsg(500, 200));
    expect(heldKeys(s).filter((k) => k >= 500 && k < 700).length).toBe(200);
  });

  it("a ROWS-LESS ED3 frame clears history without wiping the live rows", () => {
    // Pre-ack suppression forwards ED3 without rows. Interpreting that frame as a
    // zero-height window could discard the retained live rows.
    const s = new LineStore();
    fillTail(s, 3000);
    s.applyScreen(screenMsg(3000, 24)); // a real window on top of the history
    const before = heldKeys(s).length;
    expect(before).toBeGreaterThan(3000);

    const signal: ScreenMessage = { ...ed3(3000, 24), changed: [], rows: [] };
    s.applyScreen(signal);

    // History below the window is gone (the ED3 did its job) and the live window
    // rows are untouched (the frame carried no geometry to redefine them with).
    expect(heldKeys(s).filter((k) => k < 3000)).toEqual([]);
    expect(heldKeys(s).length).toBe(24);
    expect(s.getWindow().height).toBe(24);
    expect(s.highestIndex()).toBe(3023);
  });
});
