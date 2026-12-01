// Oracle: touch terminals under mouse tracking send one wheel report per row of
// finger travel at the start cell (Termux TerminalView onScroll/doScroll,
// https://github.com/termux/termux-app; xterm.js MouseService
// _handleTouchScrollAsWheel); finger up reports wheel down (65). Grammar: xterm
// ctlseqs "Mouse Tracking". Fling: v(t) = v0 * exp(-t / 325 ms), coasting
// v0 * 325 ms (https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2),
// within Android's 40 ms stopped time and 50 to 8000 px/s. Two fingers move the
// history by their midpoint's travel, with the same fling.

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
function setup(
  term: HTMLElement = document.createElement("div"),
  scrollHistory?: (deltaPx: number) => void,
): {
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
  const mouse = registerForDispose(
    createMouseController({
      ...handler,
      modes,
      ...(scrollHistory === undefined ? {} : { scrollHistory }),
    }),
  );
  return { term, sent, mouse };
}

// `id` defaults to the point's index in its list plus one.
interface Pt {
  x: number;
  y: number;
  id?: number;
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
    new Touch({ identifier: p.id ?? i + 1, target, clientX: p.x, clientY: p.y });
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

  it("leaves the swipe to the browser when the move past the slop cannot be cancelled", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    const at = { x: 16, y: 200 - 2 * CELL_H };
    const touch = new Touch({ identifier: 1, target: term, clientX: at.x, clientY: at.y });
    const init = { bubbles: true, cancelable: false, touches: [touch], changedTouches: [touch] };
    term.dispatchEvent(new TouchEvent("touchmove", init));
    expect(move(term, { x: 16, y: 200 - 4 * CELL_H }).defaultPrevented).toBe(false);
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

// Two fingers at (16, y) and (80, y + gap); the midpoint is what moves the history.
function pair(y: number, gap = 20): Pt[] {
  return [
    { x: 16, y },
    { x: 80, y: y + gap },
  ];
}

function historySetup(): {
  term: HTMLElement;
  sent: string[];
  deltas: number[];
  mouse: MouseController;
} {
  const deltas: number[] = [];
  const ctx = setup(document.createElement("div"), (d) => deltas.push(d));
  return { ...ctx, deltas };
}

const sum = (xs: readonly number[]): number => xs.reduce((a, b) => a + b, 0);

describe("a two-finger drag under mouse tracking scrolls the history", () => {
  it("moves the history by the midpoint's travel, cancels every move and reports nothing", () => {
    track();
    const { term, sent, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    const first = touchEvent(
      "touchmove",
      term,
      [
        { x: 16, y: 340 },
        { x: 80, y: 400 },
      ],
      undefined,
      1016,
    );
    const second = touchEvent(
      "touchmove",
      term,
      [
        { x: 16, y: 300 },
        { x: 80, y: 380 },
      ],
      undefined,
      1032,
    );
    expect(first.defaultPrevented).toBe(true);
    expect(second.defaultPrevented).toBe(true);
    // Midpoint 410 -> 370 -> 340: 40 then 30 px up shows later lines.
    expect(deltas).toEqual([40, 30]);
    expect(sent).toEqual([]);
  });

  it("moves toward earlier lines when the fingers move down", () => {
    track(1000);
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(200), undefined, 1000);
    touchEvent("touchmove", term, pair(250), undefined, 1016);
    expect(deltas).toEqual([-50]);
  });

  it("hands over whole pixels and carries the fraction", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    touchEvent("touchmove", term, pair(399.6), undefined, 1016);
    touchEvent("touchmove", term, pair(399.2), undefined, 1032);
    expect(deltas).toEqual([]);
    touchEvent("touchmove", term, pair(398.8), undefined, 1048);
    expect(deltas).toEqual([1]);
  });

  it("a pinch with a still midpoint moves nothing and stays blocked", () => {
    track();
    const { term, sent, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400, 20), undefined, 1000);
    const spread = touchEvent("touchmove", term, pair(380, 60), undefined, 1016);
    expect(spread.defaultPrevented).toBe(true);
    expect(deltas).toEqual([]);
    expect(sent).toEqual([]);
  });

  it("leaves the gesture to the browser when its first move cannot be cancelled", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    const mk = (p: Pt, i: number): Touch =>
      new Touch({ identifier: i + 1, target: term, clientX: p.x, clientY: p.y });
    const touches = pair(360).map(mk);
    term.dispatchEvent(
      new TouchEvent("touchmove", {
        bubbles: true,
        cancelable: false,
        touches,
        targetTouches: touches,
        changedTouches: touches,
      }),
    );
    const later = touchEvent("touchmove", term, pair(300), undefined, 1032);
    expect(later.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
  });

  it("coasts the decay model's distance after a fast lift, within a pixel", () => {
    track();
    const { term, sent, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [], pair(600 - 192), 1100);
    expect(sum(deltas)).toBe(192);
    runFrames(1116, 1100 + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    // 192 px over 96 ms is 2 px/ms, which coasts 2 * 325 px.
    expect(Math.abs(sum(deltas) - 192 - 2 * TAU_MS)).toBeLessThanOrEqual(1);
    expect(deltas.every((d) => d > 0)).toBe(true);
    expect(sent).toEqual([]);
  });

  it("does not coast after the fingers rested before lifting", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    touchEvent("touchmove", term, pair(500), undefined, 1016);
    touchEvent("touchend", term, [], pair(500), 1100);
    expect(frames.size).toBe(0);
    expect(deltas).toEqual([100]);
  });

  it("a new touch stops its coast at once", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [], pair(600 - 192), 1100);
    frame(1116);
    const atStop = sum(deltas);
    expect(atStop).toBeGreaterThan(192);
    start(term, { x: 16, y: 200 }, 1120);
    runFrames(1132, 1100 + 20 * TAU_MS);
    expect(sum(deltas)).toBe(atStop);
  });

  it("ends when one finger lifts: the other finger's moves are the browser's", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    touchEvent("touchmove", term, pair(380), undefined, 1016);
    touchEvent("touchend", term, [{ x: 16, y: 380 }], [{ x: 80, y: 400, id: 2 }], 1100);
    const alone = move(term, { x: 16, y: 300 }, 1116);
    expect(alone.defaultPrevented).toBe(false);
    expect(deltas).toEqual([20]);
  });

  it("tracking off: two fingers move nothing and are not cancelled", () => {
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    const ev = touchEvent("touchmove", term, pair(300), undefined, 1016);
    expect(ev.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
  });

  it("stops when tracking turns off mid-drag", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    touchEvent("touchmove", term, pair(380), undefined, 1016);
    modes.applySnapshot(POWER_ON_MODES);
    const ev = touchEvent("touchmove", term, pair(300), undefined, 1032);
    expect(ev.defaultPrevented).toBe(false);
    expect(deltas).toEqual([20]);
  });
});

// A native fling consumes the touch that stops it (Chromium
// TapSuppressionController, Android ScrollView.onInterceptTouchEvent); a
// cancelled touchend dispatches no compatibility mouse events or click
// (https://w3c.github.io/touch-events/#mouse-events).
describe("a tap that stops a fling is not a click", () => {
  it("cancels the stopping tap's touchend and sends nothing more", () => {
    track();
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    move(term, { x: 18, y: 203 }, lift + 30);
    expect(end(term, { x: 18, y: 203 }, lift + 40).defaultPrevented).toBe(true);
    runFrames(lift + 48, lift + 20 * TAU_MS);
    expect(sent).toHaveLength(atStop);
  });

  it("cancels it after a repaint removed the touched node", () => {
    track();
    const term = document.createElement("div");
    const span = document.createElement("span");
    term.appendChild(span);
    const { sent } = setup(term);
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(span, { x: 16, y: 200 }, lift + 20);
    term.replaceChildren(document.createElement("span"));
    expect(end(span, { x: 16, y: 200 }, lift + 40).defaultPrevented).toBe(true);
    expect(sent.length).toBeGreaterThan(12);
  });

  it("cancels the tap that stops a two-finger coast", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [], pair(600 - 192), 1100);
    frame(1116);
    const atStop = sum(deltas);
    start(term, { x: 16, y: 200 }, 1120);
    expect(end(term, { x: 16, y: 200 }, 1130).defaultPrevented).toBe(true);
    runFrames(1132, 1100 + 20 * TAU_MS);
    expect(sum(deltas)).toBe(atStop);
  });

  it("leaves the next tap a click", () => {
    track();
    const { term } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(term, { x: 16, y: 200 }, lift + 20);
    end(term, { x: 16, y: 200 }, lift + 40);
    start(term, { x: 16, y: 200 }, lift + 200);
    expect(end(term, { x: 16, y: 200 }, lift + 260).defaultPrevented).toBe(false);
  });

  it("leaves the touchend of a fling that ended on its own", () => {
    track();
    const { term } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    runFrames(lift + 16, lift + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    start(term, { x: 16, y: 200 }, lift + 30 * TAU_MS);
    expect(end(term, { x: 16, y: 200 }, lift + 30 * TAU_MS + 50).defaultPrevented).toBe(false);
  });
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
    expect(end(term, { x: 18, y: 35 }).defaultPrevented).toBe(false);
    const mouse = { clientX: 18, clientY: 35, button: 0, bubbles: true, cancelable: true };
    term.dispatchEvent(new MouseEvent("mousedown", { ...mouse, buttons: 1 }));
    term.dispatchEvent(new MouseEvent("mouseup", { ...mouse, buttons: 0 }));
    expect(sent).toEqual([press(3, 3), release(3, 3)]);
    expect(frames.size).toBe(0);
  });
});

describe("the cancelling touch listeners follow mouse tracking", () => {
  const blocking = (spy: { mock: { calls: unknown[][] } }, type: string): number =>
    spy.mock.calls.filter(
      (c) => c[0] === type && (c[2] as AddEventListenerOptions | undefined)?.passive === false,
    ).length;

  it("tracking off: the element holds no non-passive touchmove or touchend listener", () => {
    const term = document.createElement("div");
    const added = vi.spyOn(term, "addEventListener");
    setup(term);
    // Mouse mode 1000 without SGR encoding: the program asks for reports this
    // controller never sends, so tracking stays off.
    modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000 });
    expect(blocking(added, "touchmove")).toBe(0);
    expect(blocking(added, "touchend")).toBe(0);
  });

  it("tracking turning on adds them before the next touch, and that swipe is claimed", () => {
    const term = document.createElement("div");
    const added = vi.spyOn(term, "addEventListener");
    const { sent } = setup(term);
    track();
    expect(blocking(added, "touchmove")).toBe(1);
    expect(blocking(added, "touchend")).toBe(1);
    start(term, { x: 16, y: 200 });
    expect(move(term, { x: 16, y: 200 - 2 * CELL_H }).defaultPrevented).toBe(true);
    expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13)]);
  });

  it("tracking turning off removes them, and a mode change that keeps tracking adds none twice", () => {
    track();
    const term = document.createElement("div");
    const added = vi.spyOn(term, "addEventListener");
    const removed = vi.spyOn(term, "removeEventListener");
    setup(term);
    track(1003);
    expect(blocking(added, "touchmove")).toBe(1);
    modes.applySnapshot(POWER_ON_MODES);
    expect(removed.mock.calls.map((c) => c[0])).toEqual(["touchmove", "touchend"]);
    modes.applySnapshot(POWER_ON_MODES);
    expect(removed).toHaveBeenCalledTimes(2);
  });
});

// TouchEvent.touches lists every touch on the surface
// (https://w3c.github.io/touch-events/#dom-touchevent-touches).
describe("a finger resting outside the terminal is not part of its gesture", () => {
  it("one finger on it is a swipe", () => {
    track();
    const { term, sent } = setup();
    const bar = document.createElement("div");
    const thumb = new Touch({ identifier: 9, target: bar, clientX: 300, clientY: 900 });
    const at = (y: number): Touch =>
      new Touch({ identifier: 1, target: term, clientX: 16, clientY: y });
    const fire = (type: "touchstart" | "touchmove", y: number): TouchEvent => {
      const ev = new TouchEvent(type, {
        bubbles: true,
        cancelable: true,
        touches: [thumb, at(y)],
        targetTouches: [at(y)],
        changedTouches: [at(y)],
      });
      term.dispatchEvent(ev);
      return ev;
    };
    fire("touchstart", 200);
    expect(fire("touchmove", 200 - 2 * CELL_H).defaultPrevented).toBe(true);
    expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13)]);
  });

  it("two fingers on it are a history drag", () => {
    track();
    const { term, sent, deltas } = historySetup();
    const bar = document.createElement("div");
    const thumb = new Touch({ identifier: 9, target: bar, clientX: 300, clientY: 900 });
    const fire = (type: "touchstart" | "touchmove", y: number): TouchEvent => {
      const own = pair(y).map(
        (p, i) => new Touch({ identifier: i + 1, target: term, clientX: p.x, clientY: p.y }),
      );
      const ev = new TouchEvent(type, {
        bubbles: true,
        cancelable: true,
        touches: [thumb, ...own],
        targetTouches: own,
        changedTouches: own,
      });
      term.dispatchEvent(ev);
      return ev;
    };
    fire("touchstart", 400);
    expect(fire("touchmove", 360).defaultPrevented).toBe(true);
    expect(deltas).toEqual([40]);
    expect(sent).toEqual([]);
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

  it("a two-finger drag under tracking with no history scroller sends nothing and stays native", () => {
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
    touchEvent("touchstart", term, pts(0), [{ x: 80, y: 400, id: 2 }], 1020);
    const both = touchEvent("touchmove", term, pts(4 * CELL_H), undefined, 1036);
    expect(both.defaultPrevented).toBe(false);
    touchEvent(
      "touchend",
      term,
      [pts(4 * CELL_H)[0] as Pt],
      [{ x: 80, y: 400 - 4 * CELL_H, id: 2 }],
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

  it("a two-finger drag moves off the bottom, holds, and follows again on returning", () => {
    track();
    const term = scrollable();
    const scroll = registerForDispose(createScrollController({ scrollEl: term }));
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
        scrollHistory: (d) => {
          scroll.scrollBy(d);
        },
      }),
    );
    term.scrollTop = 700;
    term.dispatchEvent(new Event("scroll"));
    const span = term.firstElementChild as HTMLElement;
    touchEvent("touchstart", span, pair(100), undefined, 1000);
    touchEvent("touchmove", span, pair(200), undefined, 1016);
    expect(term.scrollTop).toBe(600);
    expect(scroll.isUserScrolledUp()).toBe(true);
    touchEvent("touchmove", span, pair(100), undefined, 1032);
    expect(term.scrollTop).toBe(700);
    expect(scroll.isUserScrolledUp()).toBe(false);
    touchEvent("touchend", span, [], pair(100), 1200);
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
