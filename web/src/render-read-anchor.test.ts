// The reading position must survive content vanishing ABOVE it: at the retention
// cap every new line evicts one from the top of history, so a reader scrolled up
// slides one line further per evicted row unless the viewport follows. Chrome
// and Firefox anchor natively (`overflow-anchor`); WebKit never has, so on an
// iPad the view crawled upward for as long as output streamed, and render.ts
// anchors by hand. offsetTop is declared rather than measured because the
// geometry IS the premise: uniform rows in document order is what the binary
// search in captureReadAnchor relies on.

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { createModeState } from "./modes.js";
import { createRenderer, type Renderer } from "./render.js";
import { createScrollController, type ScrollController } from "./scroll.js";
import {
  appendTerminalElements,
  createEngineFixture,
  registerForDispose,
} from "./test-helpers/engine-fixture.js";
import { installRowGeometry, type RowGeometry } from "./test-helpers/scroll-fixture.js";
import { LineStore } from "./store.js";
import type { ScreenMessage, ScrollMessage, SupersedeMessage, WireRun } from "./types.js";

const ROW_H = 17;
const VIEWPORT_H = 170; // 10 rows visible
const WINDOW_H_SUPERSEDE = 4;

interface FakeCtx {
  font: string;
  measureText: (t: string) => { width: number };
}
HTMLCanvasElement.prototype.getContext = function fakeGetContext(): unknown {
  const ctx: FakeCtx = { font: "", measureText: (t: string) => ({ width: t.length * 8 }) };
  return ctx;
} as typeof HTMLCanvasElement.prototype.getContext;

function row(text: string): WireRun[] {
  return [{ t: text }];
}
function screenMsg(
  base: number,
  rows: WireRun[][],
  changed: number[],
  extra: Partial<ScreenMessage> = {},
): ScreenMessage {
  return {
    type: "screen",
    base,
    rows,
    changed,
    cursor: [0, 0],
    cursorHidden: true,
    cursorStyle: 0,
    cursorBlink: false,
    ...extra,
  };
}
function scrollMsg(firstIndex: number, texts: string[]): ScrollMessage {
  return { type: "scroll", firstIndex, lines: texts.map(row) };
}
/** Wait for the frame render.ts scheduled, not for a duration: real frames tick,
 *  so a fixed sleep races the flush in both directions, and Chromium throttles
 *  rAF outright when the page is not visible. Two deep because the first
 *  callback can run in the frame the flush was queued in. */
const tick = (): Promise<void> =>
  new Promise<void>((resolve) => {
    requestAnimationFrame(() => {
      requestAnimationFrame(() => {
        resolve();
      });
    });
  });

describe("render: the reading position holds when history is evicted above it", () => {
  let outputEl: HTMLDivElement;
  let termWrap: HTMLDivElement;
  let render: Renderer;
  let scroll: ScrollController;
  let scrollTop = 0;
  let offsetTopDescriptor: PropertyDescriptor | undefined;

  beforeEach(() => {
    // offsetTop from DOM order: the geometry the anchor's binary search assumes.
    offsetTopDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetTop");
    Object.defineProperty(HTMLElement.prototype, "offsetTop", {
      configurable: true,
      get(this: HTMLElement): number {
        const parent = this.parentElement;
        if (!parent) {
          return 0;
        }
        return Array.prototype.indexOf.call(parent.children, this) * ROW_H;
      },
    });

    const fx = createEngineFixture();
    termWrap = fx.termWrap;
    outputEl = fx.output;
    render = fx.engine.renderer;
    scroll = fx.engine.scroll;
    scrollTop = 0;
    committed = 0;
    Object.defineProperty(termWrap, "scrollHeight", {
      configurable: true,
      get: () => outputEl.children.length * ROW_H,
    });
    Object.defineProperty(termWrap, "clientHeight", { configurable: true, get: () => VIEWPORT_H });
    Object.defineProperty(termWrap, "scrollTop", {
      configurable: true,
      get: () => scrollTop,
      set: (v: number) => {
        scrollTop = v;
      },
    });

    render.updateFontMetrics();
    // A small retention cap, so eviction is reachable without 5000 rows (cap
    // 60 evicts in batches of 3 — evictionBatch(60)); the mid-buffer readers
    // below keep a margin well past one batch so they are not themselves
    // trimmed, and the batch-band case (the reader INSIDE an evicted batch)
    // has its own test at the end of this file.
    render.bind(new LineStore(60));
  });

  afterEach(() => {
    if (offsetTopDescriptor) {
      Object.defineProperty(HTMLElement.prototype, "offsetTop", offsetTopDescriptor);
    }
  });

  /** Scroll to `top` the way a user does, so follow/hold derives from the event. */
  function userScrollTo(top: number): void {
    termWrap.scrollTop = top;
    termWrap.dispatchEvent(new Event("scroll"));
  }

  const WINDOW_H = 4;
  let committed = 0;

  /** Commit `n` more history lines, the window following along above them. */
  async function commitLines(n: number): Promise<void> {
    for (let i = 0; i < n; i++) {
      render.handleScroll(scrollMsg(committed, [`history ${String(committed)}`]));
      committed++;
    }
    render.handleScreen(
      screenMsg(committed, [row("w0"), row("w1"), row("w2"), row("w3")], [0, 1, 2, WINDOW_H - 1]),
    );
    await tick();
  }

  /** Fill to the store's retention cap so further lines evict from the top. */
  async function fillToCap(): Promise<void> {
    await commitLines(60);
  }

  /** The row element currently at the top of the viewport. */
  function rowAtViewportTop(): HTMLElement {
    const idx = Math.round(termWrap.scrollTop / ROW_H);
    return outputEl.children[idx] as HTMLElement;
  }

  /** Where a row sits ON SCREEN: its offset within the container minus the
   *  scroll offset. This is what the user sees, and it is what must not change
   *  when content above the row appears or disappears. */
  function screenPosOf(el: HTMLElement): number {
    return el.offsetTop - termWrap.scrollTop;
  }

  it("keeps the same line under the reader while history is evicted", async () => {
    await fillToCap();
    const rowsBefore = outputEl.children.length;

    userScrollTo(30 * ROW_H); // parked mid-buffer, reading
    expect(scroll.isUserScrolledUp()).toBe(true);
    const readingAt = termWrap.scrollTop;
    const reading = rowAtViewportTop();
    const wasAt = screenPosOf(reading);
    const text = reading.textContent;

    // More committed lines: at the cap, eviction frees a 3-row batch from the
    // top once the cap is exceeded, so the content above the reader shrinks.
    await commitLines(5);
    expect(outputEl.children.length).toBeLessThan(rowsBefore + 5); // eviction happened
    expect(reading.parentElement).toBe(outputEl); // the reader's row survived

    // THE invariant: the row the user was reading is still in the same place on
    // screen. Without the manual anchor its offsetTop drops by the evicted height
    // while scrollTop stays put, so it slides up out of view.
    expect(screenPosOf(reading)).toBe(wasAt);
    expect(reading.textContent).toBe(text); // and it is still the same line
    expect(termWrap.scrollTop).toBeLessThan(readingAt); // the viewport really moved
    expect(scroll.isUserScrolledUp()).toBe(true); // and did not snap to following
  });

  it("holds across a long stream, not just one flush", async () => {
    await fillToCap();
    userScrollTo(30 * ROW_H);
    const reading = rowAtViewportTop();
    const wasAt = screenPosOf(reading);

    // Twelve separate flushes, the shape of a streaming agent. Drift compounds,
    // so a per-flush error of one row is unmissable by the end.
    for (let i = 0; i < 12; i++) {
      await commitLines(2);
    }

    expect(reading.parentElement).toBe(outputEl);
    expect(screenPosOf(reading)).toBe(wasAt);
    expect(scroll.isUserScrolledUp()).toBe(true);
  });

  it("still pins to the bottom while following", async () => {
    await fillToCap();
    userScrollTo(outputEl.children.length * ROW_H); // at the bottom = following
    expect(scroll.isUserScrolledUp()).toBe(false);

    await commitLines(3);

    // While following, the bottom pin owns the viewport position.
    expect(scroll.isUserScrolledUp()).toBe(false);
    // The bottom is scrollHeight - clientHeight. This fixture stores whatever
    // offset it is handed, so it is one of the few that can tell that apart from
    // the pin writing scrollHeight and leaving the clamp to the container.
    expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
  });

  it("leaves the position alone when nothing above it changed", async () => {
    await fillToCap();
    userScrollTo(30 * ROW_H);
    const before = termWrap.scrollTop;

    // Redraw the live window only: rows change below the reader, none above.
    render.handleScreen(
      screenMsg(committed, [row("x0"), row("x1"), row("x2"), row("x3")], [0, 1, 2, 3]),
    );
    await tick();

    expect(termWrap.scrollTop).toBe(before);
  });

  it("re-anchors on the nearest surviving row when the anchor row is inside an evicted batch", async () => {
    // Batched eviction can remove the ANCHOR ROW itself — a reader parked
    // within a batch of the buffer top loses the anchored element while rows
    // they had not read yet survive below it. Skipping correction on such a
    // mass trim makes the view on Safari jump past up to batch-1 lines of
    // surviving, unread content, so the anchor carries the absolute index and
    // re-resolves to the first surviving row at or after it.
    await fillToCap();
    // After the fill the oldest retained row is abs 6 (two 3-row batches
    // evicted 0..5 during the fill). Park the reader ON abs 8 — inside the
    // NEXT eviction batch (6,7,8).
    const anchorRow = outputEl.querySelector('[data-abs="8"]') as HTMLElement;
    expect(anchorRow).not.toBeNull();
    userScrollTo(anchorRow.offsetTop);
    expect(scroll.isUserScrolledUp()).toBe(true);

    // Three more commits push the store over the cap once: one batch evicts
    // exactly rows 6..8, including the anchor row.
    await commitLines(3);
    expect(outputEl.querySelector('[data-abs="8"]')).toBeNull(); // anchor evicted
    const survivor = outputEl.querySelector('[data-abs="9"]') as HTMLElement;
    expect(survivor).not.toBeNull();

    // The first surviving row after the anchored index now sits exactly where
    // the reader was looking; without re-anchoring, scrollTop stays put and
    // the viewport top lands rows past it (the surviving content jumped by).
    expect(screenPosOf(survivor)).toBe(0);
    expect(scroll.isUserScrolledUp()).toBe(true); // still holding, no snap
  });
});

// The correction measures on-screen DRIFT, not the content-height change, so it
// is idempotent: on a browser with native scroll anchoring (Chrome, Firefox) the
// row is already in the right place by the time this runs, and correcting the
// content delta again would throw the view the other way. This simulates that
// browser by compensating scrollTop the way native anchoring does, and asserts
// the renderer then leaves it alone.
describe("render: manual anchoring does not fight native scroll anchoring", () => {
  let outputEl: HTMLDivElement;
  let termWrap: HTMLDivElement;
  let render: Renderer;
  let scroll: ScrollController;
  let scrollTop = 0;
  let offsetTopDescriptor: PropertyDescriptor | undefined;
  let realRemove: () => void;
  let committed = 0;

  beforeEach(() => {
    offsetTopDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetTop");
    Object.defineProperty(HTMLElement.prototype, "offsetTop", {
      configurable: true,
      get(this: HTMLElement): number {
        const parent = this.parentElement;
        if (!parent) {
          return 0;
        }
        return Array.prototype.indexOf.call(parent.children, this) * ROW_H;
      },
    });
    const fx = createEngineFixture();
    termWrap = fx.termWrap;
    outputEl = fx.output;
    render = fx.engine.renderer;
    scroll = fx.engine.scroll;
    scrollTop = 0;
    committed = 0;
    Object.defineProperty(termWrap, "scrollHeight", {
      configurable: true,
      get: () => outputEl.children.length * ROW_H,
    });
    Object.defineProperty(termWrap, "clientHeight", { configurable: true, get: () => VIEWPORT_H });
    Object.defineProperty(termWrap, "scrollTop", {
      configurable: true,
      get: () => scrollTop,
      set: (v: number) => {
        scrollTop = v;
      },
    });
    // Native scroll anchoring, modelled faithfully: the browser adjusts scrollTop
    // SYNCHRONOUSLY as the content above the anchor is removed, so script never
    // observes the un-compensated state. A MutationObserver cannot stand in for
    // this — its callback is a microtask, so it would run after the flush and both
    // a correct and a double-correcting implementation would look identical.
    realRemove = HTMLElement.prototype.remove;
    HTMLElement.prototype.remove = function patchedRemove(this: HTMLElement): void {
      const wasAbove = this.parentElement === outputEl && this.offsetTop < scrollTop;
      realRemove.call(this);
      if (wasAbove) {
        scrollTop -= ROW_H;
      }
    };

    render.updateFontMetrics();
    render.bind(new LineStore(60));
  });

  afterEach(() => {
    HTMLElement.prototype.remove = realRemove;
    if (offsetTopDescriptor) {
      Object.defineProperty(HTMLElement.prototype, "offsetTop", offsetTopDescriptor);
    }
  });

  it("leaves the position alone when the browser already corrected it", async () => {
    const commitLines = async (n: number): Promise<void> => {
      for (let i = 0; i < n; i++) {
        render.handleScroll(scrollMsg(committed, [`history ${String(committed)}`]));
        committed++;
      }
      render.handleScreen(
        screenMsg(committed, [row("w0"), row("w1"), row("w2"), row("w3")], [0, 1, 2, 3]),
      );
      await tick();
    };
    await commitLines(60);

    termWrap.scrollTop = 30 * ROW_H;
    termWrap.dispatchEvent(new Event("scroll"));
    expect(scroll.isUserScrolledUp()).toBe(true);

    const reading = outputEl.children[30] as HTMLElement;
    const wasAt = reading.offsetTop - termWrap.scrollTop;

    await commitLines(5);

    // Exactly as correct as the Safari case, and by doing nothing rather than by
    // double-correcting: the row is where it was, not 2x the eviction away.
    expect(reading.parentElement).toBe(outputEl);
    expect(reading.offsetTop - termWrap.scrollTop).toBe(wasAt);
  });
});

// A widening re-joins wrapped lines, and the server commits the re-wrapped
// history at fresh indices above everything it sent, superseding the old ones.
// The layout follows xterm.js's reflow: 50 lines, each wrapped into two rows at
// the old width (rows 2k and 2k+1), become one row each at twice the width, at
// new index 104 + k. The points are the start and end of every changed line.
describe.each(["synchronous", "deferred"] as const)(
  "render: a supersede keeps the reader on their line (%s clamp)",
  (reconcile) => {
    const OLD_LINES = 50;
    const OLD_ROWS = 2 * OLD_LINES; // history 0..99, window 100..103
    const BELOW = OLD_ROWS + WINDOW_H_SUPERSEDE; // one past every index sent
    const NEW_BASE = BELOW + OLD_LINES;

    let output: HTMLDivElement;
    let termWrap: HTMLDivElement;
    let render: Renderer;
    let scroll: ScrollController;
    let geom: RowGeometry;
    let frames: FrameRequestCallback[];
    let requests: [number, number][];
    let budget: number;

    function pump(): void {
      for (let n = 0; frames.length > 0 && n < 200; n++) {
        const due = frames;
        frames = [];
        for (const cb of due) {
          cb(performance.now());
        }
      }
    }

    function oldRowText(abs: number): string {
      return `L${String(Math.floor(abs / 2))}${abs % 2 === 0 ? "a" : "b"}`;
    }
    function joinedText(line: number): string {
      return `L${String(line)}aL${String(line)}b`;
    }
    function windowRows(prefix: string): WireRun[][] {
      return Array.from({ length: WINDOW_H_SUPERSEDE }, (_, y) => row(`${prefix}${String(y)}`));
    }
    function widening(): SupersedeMessage {
      const points: [number, number][] = [];
      for (let k = 0; k <= OLD_LINES; k++) {
        points.push([2 * k, BELOW + k]);
      }
      return { type: "supersede", below: BELOW, complete: true, points };
    }
    /** The frames a widening sends: supersede, the repainted window, then the tail. */
    function sendWidening(supersede: SupersedeMessage, tailFromLine: number): void {
      render.handleSupersede(supersede);
      render.handleScreen(
        screenMsg(
          NEW_BASE,
          windowRows("n"),
          Array.from({ length: WINDOW_H_SUPERSEDE }, (_, y) => y),
        ),
      );
      const tail: string[] = [];
      for (let k = tailFromLine; k < OLD_LINES; k++) {
        tail.push(joinedText(k));
      }
      render.handleScroll(scrollMsg(BELOW + tailFromLine, tail));
      pump();
    }
    function rowAt(abs: number): HTMLElement | null {
      return output.querySelector<HTMLElement>(`[data-abs="${String(abs)}"]`);
    }
    function screenPosOf(el: HTMLElement): number {
      return el.offsetTop - termWrap.scrollTop;
    }
    function userScrollTo(top: number): void {
      termWrap.scrollTop = top;
      termWrap.dispatchEvent(new Event("scroll"));
    }

    beforeEach(() => {
      frames = [];
      requests = [];
      budget = 1000;
      vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => {
        frames.push(cb);
        return frames.length;
      });
      vi.stubGlobal("cancelAnimationFrame", (): void => {
        /* the pump drops un-run callbacks with the array */
      });
      ({ output, termWrap } = appendTerminalElements());
      geom = installRowGeometry({
        output,
        termWrap,
        rowHeight: ROW_H,
        clientHeight: VIEWPORT_H,
        reconcile,
      });
      scroll = registerForDispose(createScrollController({ scrollEl: termWrap }));
      render = registerForDispose(
        createRenderer({
          output,
          termWrap,
          scroll,
          modes: createModeState(),
          requestHistory: (fromAbs: number, maxLines: number): boolean => {
            requests.push([fromAbs, maxLines]);
            return true;
          },
          historyBudget: (): number => budget,
        }),
      );
      render.updateFontMetrics();
      const history: string[] = [];
      for (let abs = 0; abs < OLD_ROWS; abs++) {
        history.push(oldRowText(abs));
      }
      render.handleScroll(scrollMsg(0, history));
      render.handleScreen(
        screenMsg(
          OLD_ROWS,
          windowRows("w"),
          Array.from({ length: WINDOW_H_SUPERSEDE }, (_, y) => y),
        ),
      );
      pump();
    });

    afterEach(() => {
      geom.restore();
      termWrap.remove();
      vi.useRealTimers();
      vi.unstubAllGlobals();
    });

    it("holds the line a re-wrap moved while the alternate screen came up", () => {
      vi.useFakeTimers({ toFake: ["Date"] });
      userScrollTo(rowAt(60)!.offsetTop);
      const screen = (altActive: boolean): void => {
        render.handleScreen({
          ...screenMsg(NEW_BASE, windowRows("n"), [0, 1, 2, 3]),
          altActive,
        });
      };
      render.handleSupersede(widening());
      screen(true);
      pump();
      vi.advanceTimersByTime(3_600_000); // an editor stays open for an hour
      screen(false);
      pump();
      render.handleScroll(
        scrollMsg(
          BELOW,
          Array.from({ length: OLD_LINES }, (_, k) => joinedText(k)),
        ),
      );
      pump();

      expect(screenPosOf(rowAt(BELOW + 30)!)).toBe(0);
    });

    it("holds the line when the host puts an alternate screen up and takes it down", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      render.updateFontMetrics(); // arms the line the reader is on
      expect(render.pendingRestoreAbs()).toBe(60);
      for (const altActive of [true, false]) {
        render
          .boundStore()
          .applyScreen({ ...screenMsg(OLD_ROWS, windowRows("w"), [0, 1, 2, 3]), altActive });
        render.rebuild();
        pump();
      }
      expect(screenPosOf(rowAt(60)!)).toBe(0);
    });

    it("holds the line, or the bottom, over a time off the screen", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      render.setShown!(false);
      sendWidening(widening(), 0);
      render.setShown!(true);
      pump();
      expect(screenPosOf(rowAt(BELOW + 30)!)).toBe(0);

      userScrollTo(termWrap.scrollHeight);
      expect(scroll.isUserScrolledUp()).toBe(false);
      render.setShown!(false);
      render.handleSupersede({ type: "supersede", below: BELOW + 40, complete: true, points: [] });
      render.setShown!(true);
      pump();
      expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
    });

    it("answers with the line on its way back, not with the rows drawn so far", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      const store = render.boundStore();
      const view = render.captureViewMemory();
      expect(view).toMatchObject({ abs: 60, following: false });
      render.bind(new LineStore(), { view: null });
      render.bind(store, { view });
      expect(render.captureViewMemory()).toEqual(view);
      pump();
      expect(screenPosOf(rowAt(60)!)).toBe(0);
    });

    it("answers with where the reader went when they scroll before their line is back", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      render.updateFontMetrics(); // arms the line the reader is on
      userScrollTo(rowAt(20)!.offsetTop);
      expect(render.captureViewMemory()).toMatchObject({ abs: 20, following: false });
    });

    it("answers with the bottom once the reader asked for it", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      render.updateFontMetrics();
      scroll.scrollToBottom();
      expect(render.captureViewMemory()).toMatchObject({ following: true });
    });

    it("leaves a reader where they scrolled while their line was still to be fetched", () => {
      const store = render.boundStore();
      userScrollTo(rowAt(60)!.offsetTop);
      render.bind(store, { view: { abs: OLD_ROWS + 500, screenTop: 0, following: false } });
      pump();
      userScrollTo(rowAt(20)!.offsetTop);
      render.updateFontMetrics(); // a socket opens, or a resize settles
      expect(render.pendingRestoreAbs()).toBe(20);
    });

    it("keeps fetching the line when a resize moved the end of the output", () => {
      const store = render.boundStore();
      render.bind(store, { view: { abs: OLD_ROWS + 500, screenTop: 0, following: false } });
      pump();
      termWrap.scrollTop = termWrap.scrollHeight - termWrap.clientHeight; // the browser's clamp
      expect(render.captureViewMemory()).toMatchObject({ abs: OLD_ROWS + 500 });
      render.updateFontMetrics();
      expect(render.pendingRestoreAbs()).toBe(OLD_ROWS + 500);
    });

    it("holds the line over a rebuild off the screen", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      render.updateFontMetrics();
      render.setShown!(false);
      termWrap.scrollTop = 0; // an element without a layout loses its offset
      render.rebuild();
      render.setShown!(true);
      pump();
      expect(screenPosOf(rowAt(60)!)).toBe(0);
    });

    it("holds the line the reader was on at its re-joined row", () => {
      const reading = rowAt(60);
      expect(reading?.textContent).toBe("L30a");
      userScrollTo(reading!.offsetTop);
      expect(scroll.isUserScrolledUp()).toBe(true);

      sendWidening(widening(), 0);

      const rejoined = rowAt(BELOW + 30);
      expect(rejoined?.textContent).toBe(joinedText(30));
      expect(screenPosOf(rejoined!)).toBe(0);
      expect(scroll.isUserScrolledUp()).toBe(true);
    });

    it("ignores a supersede written late from below the one it applied", () => {
      userScrollTo(rowAt(60)!.offsetTop);

      render.handleSupersede(widening());
      sendWidening({ type: "supersede", below: BELOW - 10, complete: false, points: [] }, 0);

      // The stale frame must neither void the translation nor drop a line.
      const rejoined = rowAt(BELOW + 30);
      expect(rejoined?.textContent).toBe(joinedText(30));
      expect(screenPosOf(rejoined!)).toBe(0);
    });

    it("holds a reader on a line's second row at that line's re-joined row", () => {
      const reading = rowAt(61);
      expect(reading?.textContent).toBe("L30b");
      userScrollTo(reading!.offsetTop);

      sendWidening(widening(), 0);

      const rejoined = rowAt(BELOW + 30);
      expect(screenPosOf(rejoined!)).toBe(0);
    });

    it("keeps a following reader at the bottom", () => {
      expect(scroll.isUserScrolledUp()).toBe(false);

      sendWidening(widening(), 0);

      expect(scroll.isUserScrolledUp()).toBe(false);
      expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
      expect(rowAt(NEW_BASE + WINDOW_H_SUPERSEDE - 1)?.textContent).toBe(
        `n${String(WINDOW_H_SUPERSEDE - 1)}`,
      );
    });

    it("does not hold the reader when the supersede carries no points, as on ED3", () => {
      userScrollTo(rowAt(60)!.offsetTop);

      sendWidening({ type: "supersede", below: BELOW, complete: true, points: [] }, 0);

      // Nothing maps the old line into the new space: the offset is left to the
      // clamp, the bottom of the shrunken content, rather than pinned to a row.
      expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
    });

    it("fetches the page centred on a reader the tail did not reach, then holds them there", () => {
      budget = 10;
      userScrollTo(rowAt(40)!.offsetTop); // line 20, new index 124
      expect(scroll.isUserScrolledUp()).toBe(true);

      sendWidening(widening(), 40); // the tail carries lines 40..49 only

      expect(rowAt(BELOW + 20)).toBeNull();
      // Centred on 124 at budget 10: [119, 129), inside the absent [104, 144).
      expect(requests[0]).toEqual([119, 10]);

      render.noteSolicited(119, 129);
      const page: string[] = [];
      for (let k = 15; k < 25; k++) {
        page.push(joinedText(k));
      }
      render.handleHistoryReply(scrollMsg(119, page), null);
      pump();

      const held = rowAt(BELOW + 20);
      expect(held?.textContent).toBe(joinedText(20));
      expect(screenPosOf(held!)).toBe(0);
      expect(scroll.isUserScrolledUp()).toBe(true);
    });

    // A second width change that moved no history line: the history shifts up
    // by one screen height, slope 1, to fresh indices past the first space.
    const SECOND_BELOW = NEW_BASE + WINDOW_H_SUPERSEDE;
    const SECOND_BASE = SECOND_BELOW + OLD_LINES;
    function shift(): SupersedeMessage {
      return {
        type: "supersede",
        below: SECOND_BELOW,
        complete: true,
        points: [
          [BELOW, SECOND_BELOW],
          [NEW_BASE, SECOND_BASE],
        ],
      };
    }
    function sendShift(tailFromLine: number): void {
      render.handleSupersede(shift());
      render.handleScreen(
        screenMsg(
          SECOND_BASE,
          windowRows("s"),
          Array.from({ length: WINDOW_H_SUPERSEDE }, (_, y) => y),
        ),
      );
      const tail: string[] = [];
      for (let k = tailFromLine; k < OLD_LINES; k++) {
        tail.push(joinedText(k));
      }
      render.handleScroll(scrollMsg(SECOND_BELOW + tailFromLine, tail));
    }

    it("follows two supersedes that land before one flush", () => {
      userScrollTo(rowAt(60)!.offsetTop);

      render.handleSupersede(widening());
      sendShift(0);
      pump();

      const held = rowAt(SECOND_BELOW + 30);
      expect(held?.textContent).toBe(joinedText(30));
      expect(screenPosOf(held!)).toBe(0);
    });

    it("carries an armed restore into the next supersede's space", () => {
      userScrollTo(rowAt(40)!.offsetTop); // line 20
      sendWidening(widening(), 40);
      expect(render.pendingRestoreAbs()).toBe(BELOW + 20);

      sendShift(40);
      pump();

      expect(render.pendingRestoreAbs()).toBe(SECOND_BELOW + 20);
    });

    it("drops an armed restore when a supersede without points voids its line", () => {
      userScrollTo(rowAt(40)!.offsetTop);
      sendWidening(widening(), 40);
      expect(render.pendingRestoreAbs()).toBe(BELOW + 20);

      render.handleSupersede({
        type: "supersede",
        below: SECOND_BELOW,
        complete: true,
        points: [],
      });
      pump();

      expect(render.pendingRestoreAbs()).toBeNull();
    });

    it("holds a reader above an erase that is told again beside a widening", () => {
      // The erase ended at 20, and the reader is on a line from after it.
      userScrollTo(rowAt(60)!.offsetTop);

      render.handleSupersede({ type: "supersede", below: 20, complete: true, points: [] });
      sendWidening(widening(), 10);

      const rejoined = rowAt(BELOW + 30);
      expect(rejoined?.textContent).toBe(joinedText(30));
      expect(screenPosOf(rejoined!)).toBe(0);
    });

    it("keeps an armed restore through a pass whose shrink clamps the offset", () => {
      userScrollTo(rowAt(60)!.offsetTop);
      sendWidening(widening(), 31);
      expect(render.pendingRestoreAbs()).toBe(BELOW + 30);
      expect(termWrap.scrollTop).toBeGreaterThan(0);

      // An erase that ends above the reader's line, then a second width change,
      // whose rows are still to come: nothing is left to scroll in this pass.
      render.handleSupersede({
        type: "supersede",
        below: BELOW + 25,
        complete: true,
        points: [],
      });
      render.handleSupersede({
        type: "supersede",
        below: SECOND_BELOW,
        complete: true,
        points: [
          [BELOW + 25, SECOND_BELOW],
          [NEW_BASE, SECOND_BELOW + 25],
        ],
      });
      pump();

      expect(render.pendingRestoreAbs()).toBe(SECOND_BELOW + 5);
    });

    it("joins the erases of a long hidden time, and drops a line below them", () => {
      userScrollTo(rowAt(10)!.offsetTop);

      for (let n = 0; n < 50_000; n++) {
        render.handleSupersede({ type: "supersede", below: 20, complete: true, points: [] });
      }
      sendWidening(widening(), 10);

      expect(render.pendingRestoreAbs()).toBeNull();
      expect(rowAt(NEW_BASE)?.textContent).toBe("n0");
    });

    it("does not move a reader of an erased line to a row of the widening", () => {
      userScrollTo(rowAt(10)!.offsetTop);

      render.handleSupersede({ type: "supersede", below: 20, complete: true, points: [] });
      sendWidening(widening(), 10);

      // The points alone would name line 5's row, which the tail did not bring, and
      // arm a restore that waits for it.
      expect(render.pendingRestoreAbs()).toBeNull();
    });

    it("does not hold the reader when an ED3 lands in the same flush as the supersede", () => {
      userScrollTo(rowAt(60)!.offsetTop);

      render.handleScreen(
        screenMsg(OLD_ROWS, windowRows("w"), [0, 1, 2, WINDOW_H_SUPERSEDE - 1], {
          scrollbackCleared: true,
        }),
      );
      sendWidening(widening(), 0);

      expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
    });
  },
);
