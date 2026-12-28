// The fetch trigger's geometry: which absent edges the store offers a reader, in
// what order, and the paging floor and in-flight window that decide what is still
// worth asking for. An offered edge the server cannot serve wastes repeated
// requests; a withheld one is history the reader never reaches. The frontier below
// the lowest held index is a policy pseudo-gap, so its three preconditions are
// pinned both ways.

import { describe, it, expect } from "vitest";
import { LineStore } from "./store.js";
import type { ScreenMessage, ScrollMessage, WireRun } from "./types.js";

function row(text: string): WireRun[] {
  return [{ t: text, f: -1, b: -1, a: 0, uc: -1 }];
}

function scrollMsg(firstIndex: number, count: number): ScrollMessage {
  const lines: WireRun[][] = [];
  for (let i = 0; i < count; i++) {
    lines.push(row(`L${firstIndex + i}`));
  }
  return { type: "scroll", firstIndex, lines };
}

function heldCount(s: LineStore): number {
  let n = 0;
  s.forEachLine(() => n++);
  return n;
}

describe("LineStore.absentEdgesNear: the bottom frontier", () => {
  it("offers the frontier when the server still retains history below the tail", () => {
    const s = new LineStore();
    s.applyScroll(scrollMsg(100, 10));
    s.noteResumeBounds(0);

    expect(s.absentEdgesNear(100, 500)).toEqual([{ lo: 0, hi: 100 }]);
  });

  it("withholds the frontier once the server's oldest reaches what the tail holds", () => {
    // The server retains nothing older than index 100 and the store holds 100:
    // there is no longer anything below to ask for.
    const s = new LineStore();
    s.applyScroll(scrollMsg(100, 10));
    s.noteResumeBounds(100);

    expect(s.absentEdgesNear(100, 500)).toEqual([]);
  });

  it("withholds the frontier while the store still holds index 0", () => {
    const s = new LineStore();
    s.applyScroll(scrollMsg(0, 10));

    expect(s.absentEdgesNear(0, 500)).toEqual([]);
  });
});

describe("LineStore.absentEdgesNear: the gap under a new screen", () => {
  const HEIGHT = 40;
  function screenMsg(base: number): ScreenMessage {
    const rows = Array.from({ length: HEIGHT }, (_, y) => row(`S${base + y}`));
    return { type: "screen", base, rows, changed: rows.map((_, y) => y), cursor: [0, 0] };
  }
  // A page that held every line up to 5000 and gets the screen 300 lines further.
  function behind(): LineStore {
    const s = new LineStore();
    s.applyScroll(scrollMsg(4000, 1000));
    s.noteResumeBounds(0);
    s.applyScreen(screenMsg(5000));
    s.applyScreen(screenMsg(5300));
    return s;
  }

  it("asks for nothing while the lines above the screen are on their way", () => {
    const s = behind();
    expect(s.absentEdgesNear(5300, 300)).toEqual([]);

    s.applyScroll(scrollMsg(5000, 50));
    s.applyScroll(scrollMsg(5050, 50));
    expect(s.absentEdgesNear(5300, 300)).toEqual([]);

    s.applyScroll(scrollMsg(5100, 200));
    expect(s.retainedRanges()).toEqual([{ lo: 4000, hi: 5340 }]);
  });

  it("asks for nothing when output moves the screen before all of them are there", () => {
    const s = behind();
    s.applyScroll(scrollMsg(5000, 50));
    s.applyScreen(screenMsg(5320)); // rows of the screen before stay under it
    expect(s.absentEdgesNear(5320, 300)).toEqual([]);
  });

  it("asks for nothing while a page just opened gets its replay", () => {
    const s = new LineStore();
    s.applyResumeAck({
      serverEpoch: 7,
      committed: 1530,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: -1,
      sentReplayMax: null,
      viewportAbs: 0,
      following: true,
    });
    s.applyScreen(screenMsg(1530));
    expect(s.absentEdgesNear(1530, 300)).toEqual([]);
    s.applyScroll(scrollMsg(0, 50));
    expect(s.absentEdgesNear(1530, 300)).toEqual([]);
    s.applyScroll(scrollMsg(50, 1480));
    expect(s.retainedRanges()).toHaveLength(1);
    // What the page's own cap dropped is still at the server.
    expect(s.absentEdgesNear(s.oldestIndex(), 10)).toEqual([{ lo: 0, hi: s.oldestIndex() }]);
  });

  it("offers what the server left out once it sent the lines after it", () => {
    const s = behind();
    s.applyScroll(scrollMsg(5200, 100));
    expect(s.absentEdgesNear(5300, 300)).toEqual([{ lo: 5040, hi: 5200 }]);
  });
});

describe("LineStore.absentEdgesNear: the nearness band", () => {
  /** Two retained runs with one interior hole, and no frontier on offer. */
  function twoRuns(): LineStore {
    const s = new LineStore();
    s.applyScroll(scrollMsg(1000, 10));
    s.applyScroll(scrollMsg(3000, 10));
    s.noteResumeBounds(1000); // nothing older survives: frontier closed
    return s;
  }

  it("leaves out a hole the reader is nowhere near", () => {
    expect(twoRuns().absentEdgesNear(5000, 500)).toEqual([]);
  });

  it("leaves out a hole the reader is far BELOW", () => {
    // The band is two-sided: a reader deep under the hole is no more about to
    // scroll into it than one far above, and fetching for them costs a round
    // trip per scroll event.
    expect(twoRuns().absentEdgesNear(100, 500)).toEqual([]);
  });

  it("includes a hole whose low edge is exactly one threshold away", () => {
    expect(twoRuns().absentEdgesNear(510, 500)).toEqual([{ lo: 1010, hi: 3000 }]);
  });

  it("includes a hole whose high edge is exactly one threshold away", () => {
    expect(twoRuns().absentEdgesNear(3500, 500)).toEqual([{ lo: 1010, hi: 3000 }]);
  });
});

describe("LineStore.absentEdgesNear: ordering by nearness to the reader", () => {
  /** Three retained runs, so two interior holes, and no frontier on offer. */
  function threeRuns(): LineStore {
    const s = new LineStore();
    s.applyScroll(scrollMsg(1000, 10));
    s.applyScroll(scrollMsg(3000, 10));
    s.applyScroll(scrollMsg(5000, 10));
    s.noteResumeBounds(1000);
    return s;
  }

  it("puts the upper hole first for a reader below it", () => {
    // Edges are ranked by distance to the hole's HIGH edge — the side the reader
    // scrolls into. From 4900 that is the upper hole, which is the SECOND in
    // index order, so an unsorted answer reads backwards.
    expect(threeRuns().absentEdgesNear(4900, 5000)).toEqual([
      { lo: 3010, hi: 5000 },
      { lo: 1010, hi: 3000 },
    ]);
  });

  it("puts the lower hole first for a reader just above it", () => {
    expect(threeRuns().absentEdgesNear(1200, 5000)).toEqual([
      { lo: 1010, hi: 3000 },
      { lo: 3010, hi: 5000 },
    ]);
  });
});

describe("LineStore: the paging floor", () => {
  it("does not fall when the server reports an oldest above it", () => {
    // Within one epoch a ring's oldest only rises, so a report ABOVE the floor
    // is ordinary progress and tells the floor nothing. Only a report BELOW it
    // is the repair path for a floor raised by a mis-correlated clamp.
    const s = new LineStore();
    s.raisePagingFloor(500);
    s.noteResumeBounds(800);

    expect(s.pagingFloorIndex()).toBe(500);
  });

  it("ignores an invalid server oldest, the floor repair included", () => {
    const s = new LineStore();
    s.noteResumeBounds(-1);
    s.noteResumeBounds(1.5);

    expect(s.serverOldestIndex()).toBe(-1);
    expect(s.pagingFloorIndex()).toBe(0);
  });

  it("accepts a server oldest of exactly 0", () => {
    const s = new LineStore();
    s.noteResumeBounds(0);

    expect(s.serverOldestIndex()).toBe(0);
  });
});

describe("LineStore: the in-flight request window", () => {
  it("does not record an empty window, so a reply correlated against it is dropped", () => {
    // Every concession the bulk path makes is paid for by a request the client
    // currently has out. An empty window is not a request, so the reply carries
    // no permission and is refused whole rather than downgraded.
    const s = new LineStore();
    s.noteSolicited(10, 10);
    s.applyHistoryScroll(scrollMsg(10, 2), 10);

    expect(heldCount(s)).toBe(0);
    expect(s.oldestIndex()).toBe(-1);
  });

  it("does not record a window with a non-finite edge", () => {
    const s = new LineStore();
    s.noteSolicited(Number.NaN, 5);
    s.applyHistoryScroll(scrollMsg(0, 2), 0);

    expect(heldCount(s)).toBe(0);
  });

  it("retracts the window on release, so a late reply is dropped whole", () => {
    const s = new LineStore();
    s.noteSolicited(0, 3);
    s.clearSolicited();
    s.applyHistoryScroll(scrollMsg(0, 3), 0);

    expect(heldCount(s)).toBe(0);
    expect(s.browseCacheSize()).toBe(0);
  });

  it("stores a reply's surplus as TAIL, keeping only the intersection disposable", () => {
    // The clip is a classification boundary, not a storage one. A surplus line
    // nothing refuses has to land — it is real content — but as tail, because
    // the cache budget may evict what it classifies and this reader never asked
    // for those rows.
    const s = new LineStore();
    s.noteSolicited(5, 7);
    s.applyHistoryScroll(scrollMsg(3, 4), 5); // spans 3..6
    s.clearSolicited();

    expect(heldCount(s)).toBe(4);
    expect(s.browseCacheSize()).toBe(2);
  });
});
