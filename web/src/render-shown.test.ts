// A terminal that is not on the screen: its store keeps taking lines, its page is
// left alone, and it is right again when it is shown.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRenderer, type Renderer } from "./render.js";
import { createModeState } from "./modes.js";
import { createScrollController, type ScrollController } from "./scroll.js";
import { appendTerminalElements, registerForDispose } from "./test-helpers/engine-fixture.js";
import { LineStore } from "./store.js";
import type { ScreenMessage, WireRun } from "./types.js";

const ROWS = 4;
const row = (t: string): WireRun[] => [{ t, f: -1, b: -1, a: 0, uc: -1 }];

describe("render: setShown", () => {
  let output: HTMLDivElement;
  let termWrap: HTMLDivElement;
  let render: Renderer & { setShown(shown: boolean): void };
  let scroll: ScrollController;
  let frames: Map<number, FrameRequestCallback>;
  let changes: MutationObserver;
  let asked: number;

  function runFrame(): void {
    const due = [...frames.values()];
    frames.clear();
    for (const cb of due) {
      cb(performance.now());
    }
  }
  function pump(): void {
    while (frames.size > 0) {
      runFrame();
    }
  }
  function screen(base: number, blink = false): void {
    render.handleScreen({
      type: "screen",
      base,
      cursor: [ROWS - 1, 2],
      changed: Array.from({ length: ROWS }, (_, y) => y),
      rows: Array.from({ length: ROWS }, (_, y) => row(`line ${String(base + y)}`)),
      cursorStyle: 0,
      cursorHidden: false,
      cursorBlink: blink,
    });
  }
  /** New output: `n` lines scroll off and the window moves on to `base`. */
  function print(first: number, base: number): void {
    screen(base);
    render.handleScroll({
      type: "scroll",
      firstIndex: first,
      lines: Array.from({ length: base - first }, (_, i) => row(`line ${String(first + i)}`)),
    });
  }
  function shownText(): string[] {
    return [...output.querySelectorAll(".term-row")].map((el) => el.textContent);
  }

  beforeEach(() => {
    frames = new Map();
    asked = 0;
    let id = 0;
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => {
      frames.set(++id, cb);
      return id;
    });
    vi.stubGlobal("cancelAnimationFrame", (n: number): void => {
      frames.delete(n);
    });
    ({ output, termWrap } = appendTerminalElements());
    scroll = registerForDispose(createScrollController({ scrollEl: termWrap }));
    render = registerForDispose(
      createRenderer({
        output,
        termWrap,
        scroll,
        modes: createModeState(),
        requestHistory: () => {
          asked++;
          return true;
        },
      }),
    );
    screen(0);
    pump();
    changes = new MutationObserver(() => undefined);
    changes.observe(termWrap, {
      subtree: true,
      childList: true,
      attributes: true,
      characterData: true,
    });
  });

  afterEach(() => {
    changes.disconnect();
    termWrap.remove();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("changes nothing on the page while it is not shown, and keeps every line", () => {
    screen(1); // a frame is on its way when the panel closes
    render.setShown(false);
    for (let base = 2; base < 50; base++) {
      print(base - 1, base);
      runFrame();
    }

    expect(changes.takeRecords()).toEqual([]);
    expect(frames.size).toBe(0);
    expect(render.getHighestIndex()).toBe(49 + ROWS - 1);
  });

  it("draws what changed when it is shown again", () => {
    render.setShown(false);
    print(0, 700);
    render.setShown(true);

    runFrame(); // the live screen comes with the first frame, history behind it
    expect(shownText().slice(-ROWS)).toEqual(["line 700", "line 701", "line 702", "line 703"]);
    pump();
    expect(shownText()).toEqual(Array.from({ length: 700 + ROWS }, (_, i) => `line ${String(i)}`));
    expect(render.pendingRowCount()).toBe(0);
  });

  it("does not blink the cursor of a terminal nobody sees", () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    screen(0, true);
    pump();
    vi.advanceTimersByTime(5_000);
    changes.takeRecords();

    render.setShown(false);
    changes.takeRecords(); // the caret goes solid once
    vi.advanceTimersByTime(5_000);
    expect(changes.takeRecords()).toEqual([]);

    render.setShown(true);
    pump();
    changes.takeRecords();
    vi.advanceTimersByTime(5_000);
    expect(changes.takeRecords().length).toBeGreaterThan(0);
  });

  it("draws the store that was bound to it meanwhile", () => {
    const other = new LineStore();
    other.applyScroll({ type: "scroll", firstIndex: 0, lines: ["x0", "x1"].map(row) });
    render.setShown(false);
    render.bind(other, { view: null });
    runFrame();
    expect(shownText()).toEqual([]);

    render.setShown(true);
    pump();
    expect(shownText()).toEqual(["x0", "x1"]);
  });

  it("keeps the reader's line, however long nobody looks and wherever the offset went", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    print(0, 400);
    pump();
    termWrap.style.cssText = "height: 100px; overflow-y: scroll; line-height: 17px;";
    const reading = output.querySelector<HTMLElement>('[data-abs="200"]')!;
    for (const top of [termWrap.scrollHeight, reading.offsetTop]) {
      termWrap.scrollTop = top;
      termWrap.dispatchEvent(new Event("scroll"));
    }
    pump();
    const at = reading.offsetTop - termWrap.scrollTop;

    render.setShown(false);
    termWrap.style.display = "none";
    print(400, 450);
    render.handleScrollPosition();
    expect(render.pendingRestoreAbs()).toBe(200);
    vi.advanceTimersByTime(3_600_000);
    expect(render.pendingRestoreAbs()).toBe(200);
    termWrap.style.display = "";
    termWrap.scrollTop = 0;
    render.setShown(true);
    pump();

    expect(render.pendingRestoreAbs()).toBeNull();
    expect(Math.round(reading.offsetTop - termWrap.scrollTop)).toBe(Math.round(at));
  });

  it("measures nothing until it is shown: neither fonts nor its size", () => {
    termWrap.style.cssText =
      "width: 800px; height: 400px; font: 14px monospace; line-height: 17px;";
    render.updateFontMetrics();
    const size = render.computeSize();
    const cell = render.cellSize();
    expect(cell.width).toBeGreaterThan(0);

    render.setShown(false);
    termWrap.style.display = "none";
    render.updateFontMetrics();
    expect(render.computeSize()).toEqual(size);
    expect(render.cellSize()).toEqual(cell);

    termWrap.style.display = "";
    termWrap.style.fontSize = "28px";
    termWrap.style.lineHeight = "34px";
    render.setShown(true);
    expect(render.cellSize().width).toBeGreaterThan(cell.width);
    expect(render.cellSize().height).toBe(34);
  });

  it("has no size to announce before it was ever on the screen", () => {
    const fresh = appendTerminalElements();
    const r = registerForDispose(
      createRenderer({
        ...fresh,
        scroll: registerForDispose(createScrollController({ scrollEl: fresh.termWrap })),
        modes: createModeState(),
      }),
    );
    r.setShown(false);
    fresh.termWrap.style.display = "none";
    expect(r.computeSize()).toEqual({ cols: 0, rows: 0 });
    fresh.termWrap.style.cssText = "width: 800px; height: 400px;";
    r.setShown(true);
    expect(r.computeSize().cols).toBeGreaterThan(20);
    fresh.termWrap.remove();
  });

  /** 400 lines in a box that scrolls, the reader on line 200 at the top. */
  function reading(): HTMLElement {
    print(0, 400);
    pump();
    termWrap.style.cssText = "height: 100px; overflow-y: scroll; line-height: 17px;";
    const line = output.querySelector<HTMLElement>('[data-abs="200"]')!;
    for (const top of [termWrap.scrollHeight, line.offsetTop]) {
      termWrap.scrollTop = top;
      termWrap.dispatchEvent(new Event("scroll"));
    }
    pump();
    return line;
  }
  /** The panel closes, and its element is out of the layout. */
  function close(): void {
    render.setShown(false);
    termWrap.style.display = "none";
  }
  /** The panel is back, its offset lost. */
  function open(): void {
    termWrap.style.display = "";
    termWrap.scrollTop = 0;
    termWrap.dispatchEvent(new Event("scroll"));
    render.setShown(true);
    pump();
  }
  function atTop(abs: number): boolean {
    const line = output.querySelector<HTMLElement>(`[data-abs="${String(abs)}"]`);
    return line !== null && Math.abs(line.offsetTop - termWrap.scrollTop) < 1;
  }

  /** The other tab: lines 100 to 399 on the page, its saved line 5 not there yet. */
  function waiting(): LineStore {
    reading();
    const other = new LineStore();
    render.bind(other, { view: { abs: 5, screenTop: 0, following: false } });
    lines(100, 300);
    pump();
    return other;
  }
  function lines(firstIndex: number, count: number): void {
    render.handleScroll({
      type: "scroll",
      firstIndex,
      lines: Array.from({ length: count }, (_, i) => row(`other ${String(firstIndex + i)}`)),
    });
  }
  function scrollTo(abs: number): void {
    termWrap.scrollTop = output.querySelector<HTMLElement>(
      `[data-abs="${String(abs)}"]`,
    )!.offsetTop;
    termWrap.dispatchEvent(new Event("scroll"));
  }
  const altFrame = (altActive: boolean): ScreenMessage => ({
    type: "screen",
    base: 400,
    cursor: [0, 0],
    changed: [0],
    rows: [row(altActive ? "vim" : "$ ")],
    cursorStyle: 0,
    cursorHidden: false,
    altActive,
  });
  const resume = {
    committed: 400,
    serverOldest: 0,
    paging: false,
    sentHaveThrough: 399,
    sentReplayMax: null,
    serverEpoch: 1,
  };

  it("is at the bottom again for a reader who was", () => {
    reading();
    termWrap.scrollTop = termWrap.scrollHeight;
    termWrap.dispatchEvent(new Event("scroll"));
    pump();
    close();
    print(400, 450);
    open();
    expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
  });

  it("is at the bottom when that was asked for meanwhile", () => {
    reading();
    close();
    scroll.scrollToBottom(); // the person types into another tab's prompt
    open();
    expect(scroll.isUserScrolledUp()).toBe(false);
    expect(termWrap.scrollTop).toBe(termWrap.scrollHeight - termWrap.clientHeight);
  });

  it.each([1_000, 3_600_000])(
    "is where the reader went after a line that never came, closed %i ms later",
    (ms) => {
      vi.useFakeTimers({ toFake: ["Date"] });
      waiting();
      scrollTo(250);
      vi.advanceTimersByTime(ms);
      close();
      open();
      expect(atTop(250)).toBe(true);
    },
  );

  it("holds a line that came in time, though the panel closed before it was drawn", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    waiting();
    vi.advanceTimersByTime(29_000);
    lines(0, 100);
    vi.advanceTimersByTime(2_000);
    close();
    open();
    expect(atTop(5)).toBe(true);
  });

  it("knows no place in a history that was cleared while it was away", () => {
    reading();
    close();
    render.resetScrollback();
    expect(render.captureViewMemory()).toBeNull();
  });

  it("answers the place of the tab that leaves while it is away", () => {
    reading();
    close();
    expect(render.captureViewMemory()).toMatchObject({ abs: 200, following: false });
    // A re-wrap no pass has seen moves the line.
    render.handleSupersede({
      type: "supersede",
      below: 404,
      complete: true,
      points: [
        [0, 404],
        [404, 808],
      ],
    });
    expect(render.captureViewMemory()).toMatchObject({ abs: 604, following: false });
    scroll.scrollToBottom();
    expect(render.captureViewMemory()).toMatchObject({ following: true });
  });

  it("answers the bottom for a reader who was there, though the element lost its offset", () => {
    reading();
    termWrap.scrollTop = termWrap.scrollHeight;
    termWrap.dispatchEvent(new Event("scroll"));
    close();
    termWrap.dispatchEvent(new Event("scroll"));
    expect(render.captureViewMemory()).toMatchObject({ following: true });
  });

  it("keeps the wait for a line over a resume between an alternate screen and its draw", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    waiting();
    vi.advanceTimersByTime(29_000);
    render.handleScreen(altFrame(true));
    vi.advanceTimersByTime(2_000);
    render.applyResumeTransition(resume);
    expect(render.pendingRestoreAbs()).toBe(5);
  });

  it("keeps the wait over an alternate screen the host wrote into the store itself", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const other = waiting();
    vi.advanceTimersByTime(29_000);
    other.applyScreen(altFrame(true));
    render.rebuild();
    vi.advanceTimersByTime(2_000);
    render.applyResumeTransition(resume); // before the draw
    expect(render.pendingRestoreAbs()).toBe(5);
    pump();
    vi.advanceTimersByTime(3_600_000);
    render.applyResumeTransition(resume); // and after it
    expect(render.pendingRestoreAbs()).toBe(5);
  });

  it("holds the reader's line when the host puts an alternate screen up and takes it down", () => {
    reading();
    render.updateFontMetrics(); // arms the line the reader is on
    expect(render.pendingRestoreAbs()).toBe(200);
    render.boundStore().applyScreen(altFrame(true));
    render.rebuild();
    pump();
    render.boundStore().applyScreen(altFrame(false));
    render.rebuild();
    pump();
    expect(atTop(200)).toBe(true);
  });

  it("waits half a minute for a line once the main screen is back", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    waiting();
    render.noteResumeBounds(0);
    render.boundStore().applyResumeAck({
      ...resume,
      paging: true,
      viewportAbs: 5,
      following: false,
    }); // line 5 can still be asked for
    render.handleScreen(altFrame(true));
    pump();
    vi.advanceTimersByTime(3_600_000);
    render.handleScreen(altFrame(false));
    vi.advanceTimersByTime(10_000); // the page is busy; the time runs from the draw
    pump();
    vi.advanceTimersByTime(29_000);
    expect(render.pendingRestoreAbs()).toBe(5);
    vi.advanceTimersByTime(2_000);
    expect(render.pendingRestoreAbs()).toBeNull();
  });

  it("leaves a reader who went elsewhere there, though an alternate screen came and went", () => {
    waiting();
    scrollTo(250);
    render.handleScreen(altFrame(true));
    render.handleScreen(altFrame(false));
    lines(0, 100);
    pump();
    expect(atTop(250)).toBe(true);
  });

  it("gives up a line the reader had left when the alternate screen is drawn", () => {
    waiting();
    scrollTo(250);
    render.handleScreen(altFrame(true));
    pump();
    expect(render.pendingRestoreAbs()).toBeNull();
  });

  it("holds the line of a view bound while it was away, whatever the old store dropped", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    reading();
    close();
    render.handleSupersede({ type: "supersede", below: 404, complete: true, points: [] });
    const other = new LineStore();
    other.applyScroll({
      type: "scroll",
      firstIndex: 0,
      lines: Array.from({ length: 500 }, (_, i) => row(`other ${String(i)}`)),
    });
    render.bind(other, { view: { abs: 100, screenTop: 0, following: false } });
    vi.advanceTimersByTime(3_600_000);
    expect(render.pendingRestoreAbs()).toBe(100);
    open();
    expect(atTop(100)).toBe(true);
  });

  it("holds the line through the alternate screen", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    reading();
    close();
    const alt = (on: boolean): void => {
      render.handleScreen({
        type: "screen",
        base: 400,
        cursor: [0, 0],
        changed: [0, 1, 2, 3],
        rows: ["a", "b", "c", "d"].map(row),
        cursorStyle: 0,
        cursorHidden: false,
        altActive: on,
      });
    };
    alt(true);
    open();
    expect(shownText()).toEqual(["a", "b", "c", "d"]);
    vi.advanceTimersByTime(3_600_000);
    alt(false);
    pump();
    expect(atTop(200)).toBe(true);
  });

  it("draws the history of a store whose alternate screen ended before the first pass", () => {
    const other = new LineStore();
    other.applyScroll({ type: "scroll", firstIndex: 0, lines: ["x0", "x1"].map(row) });
    other.drainChanges(); // an old line: nothing but the alternate screen's end queues it
    const frame = (altActive: boolean): void => {
      render.handleScreen({
        type: "screen",
        base: 2,
        cursor: [0, 0],
        changed: [0],
        rows: [row(altActive ? "vim" : "$ ")],
        cursorStyle: 0,
        cursorHidden: false,
        altActive,
      });
    };
    render.bind(other, { view: null });
    frame(true);
    render.rebuild();
    frame(false);
    pump();
    expect(shownText()).toEqual(["x0", "x1", "$ "]);
  });

  it("forgets the line when the server was restarted meanwhile", () => {
    reading();
    const ack = {
      committed: 0,
      serverOldest: 0,
      paging: false,
      sentHaveThrough: 399,
      sentReplayMax: null,
    };
    render.applyResumeTransition({ ...ack, serverEpoch: 1 });
    pump();
    close();
    expect(render.pendingRestoreAbs()).toBe(200);
    render.applyResumeTransition({ ...ack, serverEpoch: 2 });
    expect(render.pendingRestoreAbs()).toBeNull();
  });

  it("asks for no history while nobody reads, and does when somebody is back", () => {
    reading();
    render.noteResumeBounds(0);
    render.boundStore().raisePagingFloor(0);
    render.boundStore().applyResumeAck({
      serverEpoch: null,
      committed: 400,
      serverOldest: 0,
      paging: true,
      sentHaveThrough: 399,
      sentReplayMax: null,
      viewportAbs: 200,
      following: false,
    });
    render.handleScreen({
      type: "screen",
      base: 5_000,
      cursor: [0, 0],
      changed: [0, 1, 2, 3],
      rows: ["a", "b", "c", "d"].map(row),
      cursorStyle: 0,
      cursorHidden: false,
    });
    render.handleScroll({
      type: "scroll",
      firstIndex: 4_990,
      lines: Array.from({ length: 10 }, (_, i) => row(`line ${4_990 + i}`)),
    });
    termWrap.scrollTop = output.querySelector<HTMLElement>('[data-abs="399"]')!.offsetTop;
    termWrap.dispatchEvent(new Event("scroll"));
    close();
    asked = 0;
    render.handleScrollPosition();
    render.maybeFetchHistory();
    expect(asked).toBe(0);
    open();
    expect(asked).toBeGreaterThan(0);
  });
});
