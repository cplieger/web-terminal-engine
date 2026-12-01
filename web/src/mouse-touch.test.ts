// Touch input while the application tracks the mouse. The oracle is what touch
// terminals do with one finger under mouse tracking: Termux's TerminalView sends
// one wheel report per line-height of finger travel at the cell the gesture
// started on (https://github.com/termux/termux-app/blob/master/terminal-view/src/main/java/com/termux/view/TerminalView.java,
// onScroll, doScroll), and xterm.js does the same per cell height
// (src/browser/services/MouseService.ts, _handleTouchScrollAsWheel). A finger
// moving UP reveals later content, the native direction, so it reports wheel
// DOWN (65). Byte grammar: xterm ctlseqs "Mouse Tracking", SGR 1006 and 1016.
// The fling follows the exponential decay model, v(t) = v0 * exp(-t / 325 ms),
// whose coasting distance tends to v0 * 325 ms
// (https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2), launched only
// within Android's 40 ms stopped-pointer time and 50 to 8000 px/s.

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { createModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController, type MouseController, type MouseInputHandler } from "./mouse.js";
import { createScrollController } from "./scroll.js";
import { registerForDispose } from "./test-helpers/engine-fixture.js";

const modes = createModeState();
const ESC = "\x1b";
const CELL_H = 16;
const TAU_MS = 325;
const wheel = (b: 64 | 65, col: number, row: number): string =>
  `${ESC}[<${String(b)};${String(col)};${String(row)}M`;
const press = (col: number, row: number): string => `${ESC}[<0;${String(col)};${String(row)}M`;
const release = (col: number, row: number): string => `${ESC}[<0;${String(col)};${String(row)}m`;

// Animation frames run only when a test calls `frame(ts)`.
let frames = new Map<number, FrameRequestCallback>();
let nextFrame = 1;
function frame(ts: number): void {
  const due = [...frames.values()];
  frames = new Map();
  for (const cb of due) {
    cb(ts);
  }
}
function runFrames(from: number, to: number): void {
  for (let ts = from; ts <= to; ts += 16) {
    frame(ts);
  }
}

beforeEach(() => {
  modes.applySnapshot(POWER_ON_MODES);
  modes.setKnown(true);
  frames = new Map();
  vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => {
    const id = nextFrame++;
    frames.set(id, cb);
    return id;
  });
  vi.stubGlobal("cancelAnimationFrame", (id: number): void => {
    frames.delete(id);
  });
});

function track(mode = 1002, pixels = false): void {
  modes.applySnapshot({
    ...POWER_ON_MODES,
    mouseSGR: !pixels,
    mousePixels: pixels,
    mouseMode: mode,
  });
}

// Detached fixture element: its rect is all-zero, so with an 8x16 cell the
// touch at (16, 200) is cell (3, 13).
function setup(term: HTMLElement = document.createElement("div")): {
  term: HTMLElement;
  sent: string[];
  mouse: MouseController;
} {
  const sent: string[] = [];
  const handler: MouseInputHandler = {
    sendReport: (data) => {
      sent.push(data);
      return true;
    },
    cellSize: () => ({ width: 8, height: CELL_H }),
    termElement: () => term,
  };
  const mouse = registerForDispose(createMouseController({ ...handler, modes }));
  return { term, sent, mouse };
}

interface Pt {
  x: number;
  y: number;
}

const clock = 1000;

function touchEvent(
  type: "touchstart" | "touchmove" | "touchend" | "touchcancel",
  target: HTMLElement,
  down: readonly Pt[],
  changed: readonly Pt[] = down,
  t = clock,
): TouchEvent {
  const mk = (p: Pt, i: number): Touch =>
    new Touch({ identifier: i + 1, target, clientX: p.x, clientY: p.y });
  const touches = down.map(mk);
  const ev = new TouchEvent(type, {
    bubbles: true,
    cancelable: true,
    touches,
    targetTouches: touches,
    changedTouches: changed.map(mk),
  });
  Object.defineProperty(ev, "timeStamp", { value: t });
  target.dispatchEvent(ev);
  return ev;
}

const start = (t: HTMLElement, p: Pt, at = clock): TouchEvent =>
  touchEvent("touchstart", t, [p], [p], at);
const move = (t: HTMLElement, p: Pt, at = clock): TouchEvent =>
  touchEvent("touchmove", t, [p], [p], at);
const end = (t: HTMLElement, p: Pt, at = clock): TouchEvent =>
  touchEvent("touchend", t, [], [p], at);

// Upward finger travel of `rows` rows per step, one step every 16 ms from t0,
// then a lift `liftAfter` ms after the last step. Returns the travel and lift time.
function flick(
  term: HTMLElement,
  t0: number,
  steps: number,
  rowsPerStep: number,
  liftAfter = 4,
): { travel: number; lift: number; y0: number } {
  const y0 = 600;
  start(term, { x: 16, y: y0 }, t0);
  for (let k = 1; k <= steps; k++) {
    move(term, { x: 16, y: y0 - k * rowsPerStep * CELL_H }, t0 + 16 * k);
  }
  const travel = steps * rowsPerStep * CELL_H;
  const lift = t0 + 16 * steps + liftAfter;
  end(term, { x: 16, y: y0 - travel }, lift);
  return { travel, lift, y0 };
}

describe("a one-finger vertical swipe under mouse tracking sends wheel reports", () => {
  for (const mode of [1000, 1002, 1003]) {
    it(`sends one wheel-down report per row of upward travel, at the start cell (mode ${String(mode)})`, () => {
      track(mode);
      const { term, sent } = setup();
      start(term, { x: 16, y: 200 });
      move(term, { x: 16, y: 200 - 3 * CELL_H });
      expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13), wheel(65, 3, 13)]);
    });

    it(`sends wheel-up reports for a downward swipe (mode ${String(mode)})`, () => {
      track(mode);
      const { term, sent } = setup();
      start(term, { x: 16, y: 100 });
      move(term, { x: 16, y: 100 + 2 * CELL_H });
      expect(sent).toEqual([wheel(64, 3, 7), wheel(64, 3, 7)]);
    });
  }

  it("under SGR-pixels reports carry the start pixel", () => {
    track(1002, true);
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 30, y: 200 - 2 * CELL_H });
    expect(sent).toEqual([`${ESC}[<65;17;201M`, `${ESC}[<65;17;201M`]);
  });

  it("keeps the start cell while the finger crosses other cells", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - CELL_H });
    move(term, { x: 40, y: 200 - CELL_H - 4 });
    move(term, { x: 60, y: 200 + CELL_H });
    expect(sent).toEqual([wheel(65, 3, 13), wheel(64, 3, 13), wheel(64, 3, 13)]);
  });

  it("carries a sub-row remainder across moves rather than dropping it", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 190 });
    expect(sent).toEqual([]);
    move(term, { x: 16, y: 200 - CELL_H });
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });

  it("sends every report a fast move covers in one event, never coalesced", () => {
    track(1003);
    const { term, sent } = setup();
    start(term, { x: 16, y: 300 });
    move(term, { x: 16, y: 300 - 7 * CELL_H });
    expect(sent).toEqual(Array<string>(7).fill(wheel(65, 3, 19)));
  });

  it("cancels nothing inside the touch slop and every move past it", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    expect(move(term, { x: 16, y: 195 }).defaultPrevented).toBe(false);
    expect(move(term, { x: 16, y: 190 }).defaultPrevented).toBe(true);
    expect(move(term, { x: 16, y: 194 }).defaultPrevented).toBe(true);
    expect(sent).toEqual([]);
  });

  it("sends no modifier bits", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    const at = { x: 16, y: 200 - CELL_H };
    const touch = new Touch({ identifier: 1, target: term, clientX: at.x, clientY: at.y });
    const init = { bubbles: true, cancelable: true, touches: [touch], changedTouches: [touch] };
    term.dispatchEvent(
      new TouchEvent("touchmove", { ...init, shiftKey: true, altKey: true, ctrlKey: true }),
    );
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });

  it("follows the gesture after the touched node is removed by a repaint", () => {
    track();
    const term = document.createElement("div");
    const span = document.createElement("span");
    term.appendChild(span);
    const { sent } = setup(term);
    start(span, { x: 16, y: 200 });
    move(span, { x: 16, y: 200 - CELL_H });
    term.replaceChildren(document.createElement("span"));
    const detached = move(span, { x: 16, y: 200 - 3 * CELL_H });
    expect(detached.defaultPrevented).toBe(true);
    expect(sent).toEqual(Array<string>(3).fill(wheel(65, 3, 13)));
  });

  it("reports each move once while the touched node is still attached", () => {
    track();
    const term = document.createElement("div");
    const span = document.createElement("span");
    term.appendChild(span);
    const { sent } = setup(term);
    start(span, { x: 16, y: 200 });
    move(span, { x: 16, y: 200 - 2 * CELL_H });
    expect(sent).toHaveLength(2);
  });

  it("releases the swipe when tracking turns off mid-drag", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - CELL_H });
    modes.applySnapshot(POWER_ON_MODES);
    expect(move(term, { x: 16, y: 200 - 3 * CELL_H }).defaultPrevented).toBe(false);
    track();
    move(term, { x: 16, y: 200 - 5 * CELL_H });
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });

  it("sends nothing while the modes are unknown", () => {
    track();
    modes.setKnown(false);
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - 2 * CELL_H });
    expect(sent).toEqual([]);
  });

  it("disarmGesture forgets the swipe in flight", () => {
    track();
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - CELL_H });
    mouse.disarmGesture();
    expect(move(term, { x: 16, y: 200 - 3 * CELL_H }).defaultPrevented).toBe(false);
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });
});

describe("a fling keeps scrolling after the finger lifts", () => {
  it("coasts the decay model's distance, within one row, all at the start cell", () => {
    track();
    const { term, sent } = setup();
    const { travel, lift } = flick(term, 1000, 6, 2);
    const atLift = sent.length;
    expect(atLift).toBe(12);
    runFrames(lift + 16, lift + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    const v0 = travel / (6 * 16); // px/ms over the last 100 ms, start sample included
    const coastRows = sent.length - atLift;
    expect(Math.abs(coastRows - (v0 * TAU_MS) / CELL_H)).toBeLessThanOrEqual(1);
    expect(new Set(sent)).toEqual(new Set([wheel(65, 3, 38)]));
  });

  it("sends the curve's rows frame by frame, not all at once", () => {
    track();
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const first = sent.length - 12;
    expect(first).toBeGreaterThan(0);
    runFrames(lift + 32, lift + 20 * TAU_MS);
    expect(sent.length - 12).toBeGreaterThan(first);
  });

  it("flings downward swipes with wheel-up reports", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 100 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 16, y: 100 + k * 2 * CELL_H }, 1000 + 16 * k);
    }
    end(term, { x: 16, y: 100 + 12 * CELL_H }, 1100);
    runFrames(1116, 1100 + 20 * TAU_MS);
    expect(sent.length).toBeGreaterThan(12);
    expect(new Set(sent)).toEqual(new Set([wheel(64, 3, 7)]));
  });

  it("does not fling when the finger rested 40 ms before lifting", () => {
    track();
    const { term, sent } = setup();
    flick(term, 1000, 6, 2, 41);
    expect(frames.size).toBe(0);
    expect(sent).toHaveLength(12);
  });

  it("does not fling under 50 px/s", () => {
    track();
    const { term, sent } = setup();
    // 16 px over 400 ms is 40 px/s.
    start(term, { x: 16, y: 200 }, 1000);
    for (let k = 1; k <= 20; k++) {
      move(term, { x: 16, y: 200 - 0.8 * k }, 1000 + 20 * k);
    }
    end(term, { x: 16, y: 184 }, 1405);
    expect(frames.size).toBe(0);
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });

  it("caps the launch velocity at 8000 px/s", () => {
    track();
    const { term, sent } = setup();
    // 40 rows in 16 ms is 40 px/ms; the cap coasts 8 px/ms * 325 ms.
    const { lift } = flick(term, 1000, 1, 40);
    runFrames(lift + 16, lift + 20 * TAU_MS);
    expect(Math.abs(sent.length - 40 - (8 * TAU_MS) / CELL_H)).toBeLessThanOrEqual(1);
  });

  it("does not fling a touchcancel", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 16, y: 600 - k * 2 * CELL_H }, 1000 + 16 * k);
    }
    touchEvent("touchcancel", term, [], [{ x: 16, y: 600 - 12 * CELL_H }], 1100);
    expect(frames.size).toBe(0);
    expect(sent).toHaveLength(12);
  });

  const stops: [string, (ctx: { term: HTMLElement; mouse: MouseController }) => void][] = [
    ["a new touch", ({ term }) => start(term, { x: 16, y: 200 })],
    ["tracking turning off", () => modes.applySnapshot(POWER_ON_MODES)],
    ["the modes becoming unknown", () => modes.setKnown(false)],
    ["disarmGesture", ({ mouse }) => mouse.disarmGesture()],
    ["dispose", ({ mouse }) => mouse.dispose()],
    [
      "the page becoming hidden",
      () => {
        vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
        document.dispatchEvent(new Event("visibilitychange"));
      },
    ],
  ];
  for (const [name, stop] of stops) {
    it(`stops at once on ${name}, for good`, () => {
      track();
      const ctx = setup();
      const { lift } = flick(ctx.term, 1000, 6, 2);
      frame(lift + 16);
      const atStop = ctx.sent.length;
      expect(atStop).toBeGreaterThan(12);
      stop(ctx);
      frame(lift + 32);
      vi.restoreAllMocks();
      modes.setKnown(true);
      track();
      runFrames(lift + 48, lift + 20 * TAU_MS);
      expect(ctx.sent).toHaveLength(atStop);
    });
  }
});

// A tap's click is the browser's compatibility mouse events (Touch Events,
// "Interaction with Mouse Events and click"), which the mouse handlers already
// report; e2e/touch-mouse.e2e.test.ts proves the real sequence. The touch
// handlers must add nothing to it.
describe("a tap under mouse tracking is a click", () => {
  it("does not report the tap twice when the browser's compatibility mouse events follow", () => {
    track(1000);
    const { term, sent } = setup();
    term.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    start(term, { x: 16, y: 32 });
    move(term, { x: 18, y: 35 });
    term.dispatchEvent(new PointerEvent("pointerup", { pointerType: "touch", bubbles: true }));
    end(term, { x: 18, y: 35 });
    const mouse = { clientX: 18, clientY: 35, button: 0, bubbles: true, cancelable: true };
    term.dispatchEvent(new MouseEvent("mousedown", { ...mouse, buttons: 1 }));
    term.dispatchEvent(new MouseEvent("mouseup", { ...mouse, buttons: 0 }));
    expect(sent).toEqual([press(3, 3), release(3, 3)]);
    expect(frames.size).toBe(0);
  });
});

describe("gestures that stay the page's", () => {
  it("tracking off: a swipe sends nothing and keeps native scrolling", () => {
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    expect(move(term, { x: 16, y: 100 }).defaultPrevented).toBe(false);
    end(term, { x: 16, y: 100 });
    expect(sent).toEqual([]);
    expect(frames.size).toBe(0);
  });

  it("a two-finger drag under tracking sends nothing and keeps native scrolling", () => {
    track();
    const { term, sent } = setup();
    touchEvent("touchstart", term, [
      { x: 16, y: 200 },
      { x: 80, y: 200 },
    ]);
    const ev = touchEvent("touchmove", term, [
      { x: 16, y: 120 },
      { x: 80, y: 120 },
    ]);
    expect(ev.defaultPrevented).toBe(false);
    expect(sent).toEqual([]);
  });

  it("a second finger releases a claimed swipe for good", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 400 }, 1000);
    move(term, { x: 16, y: 400 - CELL_H }, 1016);
    expect(sent).toHaveLength(1);
    const pts = (dy: number): Pt[] => [
      { x: 16, y: 400 - CELL_H - dy },
      { x: 80, y: 400 - dy },
    ];
    touchEvent("touchstart", term, pts(0), [{ x: 80, y: 400 }], 1020);
    const both = touchEvent("touchmove", term, pts(4 * CELL_H), undefined, 1036);
    expect(both.defaultPrevented).toBe(false);
    touchEvent(
      "touchend",
      term,
      [pts(4 * CELL_H)[0] as Pt],
      [{ x: 80, y: 400 - 4 * CELL_H }],
      1040,
    );
    const alone = move(term, { x: 16, y: 400 - 8 * CELL_H }, 1044);
    expect(alone.defaultPrevented).toBe(false);
    end(term, { x: 16, y: 400 - 8 * CELL_H }, 1048);
    expect(frames.size).toBe(0);
    expect(sent).toHaveLength(1);
  });

  it("a long press under tracking sends nothing (the host's context menu owns it)", () => {
    track(1000);
    const { term, sent } = setup();
    start(term, { x: 16, y: 32 }, 1000);
    move(term, { x: 19, y: 34 }, 1300);
    end(term, { x: 19, y: 34 }, 1600);
    expect(sent).toEqual([]);
    expect(frames.size).toBe(0);
  });

  it("a horizontal swipe under tracking sends no wheel report and is not cancelled", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    expect(move(term, { x: 96, y: 196 }).defaultPrevented).toBe(false);
    expect(move(term, { x: 96, y: 150 }).defaultPrevented).toBe(false);
    end(term, { x: 96, y: 150 });
    expect(sent).toEqual([]);
  });
});

// The scroll controller reads a cancelled touchmove as the page's, so a swipe
// the mouse controller reports never pulls the view off the bottom.
describe("a reported swipe beside the scroll controller", () => {
  let el: HTMLElement;

  afterEach(() => {
    el.remove();
  });

  function scrollable(): HTMLElement {
    el = document.createElement("div");
    el.style.cssText = "position: fixed; top: 0; left: 0; width: 640px; height: 300px";
    let top = 0;
    Object.defineProperty(el, "scrollHeight", { get: () => 1000, configurable: true });
    Object.defineProperty(el, "clientHeight", { get: () => 300, configurable: true });
    Object.defineProperty(el, "scrollTop", {
      get: () => top,
      set: (v: number) => {
        top = v;
      },
      configurable: true,
    });
    el.appendChild(document.createElement("span"));
    document.body.appendChild(el);
    return el;
  }

  function pullDown(target: HTMLElement): void {
    start(target, { x: 16, y: 100 });
    move(target, { x: 16, y: 100 + 3 * CELL_H });
  }

  it("keeps the view following when the swipe is reported", () => {
    track();
    const term = scrollable();
    const scroll = registerForDispose(createScrollController({ scrollEl: term }));
    const { sent } = setup(term);
    term.scrollTop = 700;
    term.dispatchEvent(new Event("scroll"));
    pullDown(term.firstElementChild as HTMLElement);
    expect(sent).toHaveLength(3);
    expect(scroll.isUserScrolledUp()).toBe(false);
  });

  it("keeps the view following when the touched node was removed mid-swipe", () => {
    track();
    const term = scrollable();
    const scroll = registerForDispose(createScrollController({ scrollEl: term }));
    const { sent } = setup(term);
    term.scrollTop = 700;
    term.dispatchEvent(new Event("scroll"));
    const span = term.firstElementChild as HTMLElement;
    start(span, { x: 16, y: 100 });
    term.replaceChildren(document.createElement("span"));
    move(span, { x: 16, y: 100 + 3 * CELL_H });
    expect(sent).toHaveLength(3);
    expect(scroll.isUserScrolledUp()).toBe(false);
  });

  it("lets a pull disengage following when tracking is off", () => {
    const term = scrollable();
    const scroll = registerForDispose(createScrollController({ scrollEl: term }));
    setup(term);
    term.scrollTop = 700;
    term.dispatchEvent(new Event("scroll"));
    pullDown(term.firstElementChild as HTMLElement);
    expect(scroll.isUserScrolledUp()).toBe(true);
  });
});
