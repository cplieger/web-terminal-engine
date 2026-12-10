// Oracle: touch terminals under mouse tracking send one wheel report per row of
// finger travel at the start cell (Termux TerminalView onScroll/doScroll,
// https://github.com/termux/termux-app; xterm.js MouseService
// _handleTouchScrollAsWheel); finger up reports wheel down (65). Grammar: xterm
// ctlseqs "Mouse Tracking". Fling: v(t) = v0 * exp(-t / 325 ms), coasting
// v0 * 325 ms (https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2),
// within Android's 40 ms stopped time and 50 to 8000 px/s. Two fingers move the
// history by their midpoint's travel, with the same fling.

import { describe, it, expect, beforeEach, afterEach, onTestFinished, vi } from "vitest";
import { createModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController, type MouseInputHandler } from "./mouse.js";
import { createScrollController } from "./scroll.js";
import { dropRetired } from "./touch-arbiter.js";
import { disposeAllFixtures } from "./test-helpers/dispose-registry.js";
import { createEngineFixture, registerForDispose } from "./test-helpers/engine-fixture.js";

type MouseController = ReturnType<typeof createMouseController>;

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
// performance.now() as the controller reads it at dispatch: each synthetic
// event and frame is handled at its own timestamp unless a test says otherwise.
let now = 0;
function frame(ts: number): void {
  now = ts;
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
  vi.spyOn(performance, "now").mockImplementation(() => now);
});

// A controller disposed under a finger or inside its taps' window leaves its
// gesture with the document's arbiter, which outlives the test and would
// decide the next test's taps. The setup file's own disposal runs after this
// hook, so the controllers are disposed here first.
afterEach(() => {
  disposeAllFixtures();
  dropRetired(document);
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
  scrollHistory?: (deltaPx: number) => number,
): {
  term: HTMLElement;
  sent: string[];
  payloads: string[];
  mouse: MouseController;
} {
  const sent: string[] = [];
  const payloads: string[] = [];
  const handler: MouseInputHandler = {
    sendReport: (data) => {
      payloads.push(data);
      sent.push(data);
      return true;
    },
    sendReportBatch: (data) => {
      payloads.push(data);
      sent.push(...splitReports(data));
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
  return { term, sent, payloads, mouse };
}

// The client's payload allowance replayed over cumulative payload counts: a
// bucket of 120 refilled at a quarter of one a millisecond and never above 120,
// so a burst after idle is held to the bucket too.
function bucketHolds(samples: readonly { readonly t: number; readonly n: number }[]): boolean {
  let tokens = 120;
  let at = samples[0]?.t ?? 0;
  let sent = 0;
  for (const { t, n } of samples) {
    tokens = Math.min(120, tokens + (t - at) * 0.25) - (n - sent);
    at = t;
    sent = n;
    if (tokens < -1e-9) {
      return false;
    }
  }
  return true;
}

// One payload may carry a run of reports; each SGR report ends in M or m.
function splitReports(data: string): string[] {
  return data.match(new RegExp(`${ESC}\\[<[\\d;]+[Mm]`, "g")) ?? [data];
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
  now = t;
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
    const ev = new TouchEvent("touchmove", {
      ...init,
      shiftKey: true,
      altKey: true,
      ctrlKey: true,
    });
    Object.defineProperty(ev, "timeStamp", { value: clock });
    term.dispatchEvent(ev);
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

  it("sends nothing and cancels nothing while the modes are unknown", () => {
    track();
    modes.setKnown(false);
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    expect(move(term, { x: 16, y: 200 - 2 * CELL_H }).defaultPrevented).toBe(false);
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

  it("does not fling when the finger rested, then drifted 1 px as it lifted", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 16, y: 600 - k * 2 * CELL_H }, 1000 + 16 * k);
    }
    end(term, { x: 16, y: 600 - 12 * CELL_H - 1 }, 1096 + 41);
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
  payloads: string[];
  deltas: number[];
  mouse: MouseController;
} {
  const deltas: number[] = [];
  const ctx = setup(document.createElement("div"), (d) => {
    deltas.push(d);
    return 1e6;
  });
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
        { x: 16, y: 360 },
        { x: 80, y: 380 },
      ],
      undefined,
      1016,
    );
    const second = touchEvent(
      "touchmove",
      term,
      [
        { x: 16, y: 330 },
        { x: 80, y: 350 },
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
    touchEvent("touchmove", term, pair(390), undefined, 1016);
    touchEvent("touchmove", term, pair(389.6), undefined, 1032);
    touchEvent("touchmove", term, pair(389.2), undefined, 1048);
    expect(deltas).toEqual([10]);
    touchEvent("touchmove", term, pair(388.8), undefined, 1064);
    expect(deltas).toEqual([10, 1]);
  });

  it("a pinch with a still midpoint moves nothing and stays the host's", () => {
    track();
    const { term, sent, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400, 20), undefined, 1000);
    const spread = touchEvent("touchmove", term, pair(380, 60), undefined, 1016);
    const more = touchEvent("touchmove", term, pair(360, 100), undefined, 1032);
    expect(spread.defaultPrevented).toBe(false);
    expect(more.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
    expect(sent).toEqual([]);
  });

  it("a pinch that holds one finger still moves nothing and stays the host's", () => {
    track();
    const { term, sent, deltas } = historySetup();
    const at = (by: number): Pt[] => [
      { x: 16, y: 400 },
      { x: 80, y: 420 + by },
    ];
    touchEvent("touchstart", term, at(0), undefined, 1000);
    const moves = [20, 40, 60, 80, 100].map((by, k) =>
      touchEvent("touchmove", term, at(by), undefined, 1016 + 16 * k),
    );
    touchEvent("touchend", term, [], at(100), 1100);
    expect(moves.map((m) => m.defaultPrevented)).toEqual([false, false, false, false, false]);
    expect(deltas).toEqual([]);
    expect(frames.size).toBe(0);
    expect(sent).toEqual([]);
  });

  it("a rotation moves nothing and stays the host's", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400, 0), undefined, 1000);
    const twist = touchEvent(
      "touchmove",
      term,
      [
        { x: 16, y: 380 },
        { x: 80, y: 420 },
      ],
      undefined,
      1016,
    );
    expect(twist.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
  });

  it("takes the drag once a finger that rested for the first move follows", () => {
    track();
    const { term, sent, deltas } = historySetup();
    const at = (ay: number, by: number): Pt[] => [
      { x: 16, y: 400 + ay },
      { x: 80, y: 420 + by },
    ];
    touchEvent("touchstart", term, at(0, 0), undefined, 1000);
    const lead = touchEvent("touchmove", term, at(-8, 0), undefined, 1016);
    const both = touchEvent("touchmove", term, at(-16, -8), undefined, 1032);
    expect(lead.defaultPrevented).toBe(false);
    expect(both.defaultPrevented).toBe(true);
    // Midpoint 410 -> 398.
    expect(deltas).toEqual([12]);
    expect(sent).toEqual([]);
  });

  it("does not release the drag when the resting finger jitters the other way", () => {
    track();
    const { term, deltas } = historySetup();
    const at = (ay: number, by: number): Pt[] => [
      { x: 16, y: 400 + ay },
      { x: 80, y: 420 + by },
    ];
    touchEvent("touchstart", term, at(0, 0), undefined, 1000);
    const jitter = touchEvent("touchmove", term, at(-8, 0.2), undefined, 1016);
    const both = touchEvent("touchmove", term, at(-20, -16), undefined, 1032);
    expect(jitter.defaultPrevented).toBe(false);
    expect(both.defaultPrevented).toBe(true);
    expect(deltas).toEqual([18]);
  });

  it("releases for good once both fingers passed the slop moving apart", () => {
    track();
    const { term, deltas } = historySetup();
    const at = (ay: number, by: number): Pt[] => [
      { x: 16, y: 400 + ay },
      { x: 80, y: 420 + by },
    ];
    touchEvent("touchstart", term, at(0, 0), undefined, 1000);
    const apart = touchEvent("touchmove", term, at(-10, 10), undefined, 1016);
    const later = touchEvent("touchmove", term, at(-30, -20), undefined, 1032);
    expect(apart.defaultPrevented).toBe(false);
    expect(later.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
  });

  it("waits for the slop before taking two fingers", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    expect(touchEvent("touchmove", term, pair(395), undefined, 1016).defaultPrevented).toBe(false);
    expect(touchEvent("touchmove", term, pair(390), undefined, 1032).defaultPrevented).toBe(true);
    expect(deltas).toEqual([10]);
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

  it("does not coast after the fingers rested, then drifted 1 px as they lifted", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    touchEvent("touchmove", term, pair(500), undefined, 1016);
    touchEvent("touchend", term, [], pair(499), 1100);
    expect(frames.size).toBe(0);
    expect(deltas).toEqual([100, 1]);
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

  it("launches no coast under a finger still resting after a fast drag", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [{ x: 80, y: 428, id: 2 }], [{ x: 16, y: 408 }], 1104);
    runFrames(1120, 1100 + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    expect(sum(deltas)).toBe(192);
    touchEvent("touchend", term, [], [{ x: 80, y: 428, id: 2 }], 1100 + 21 * TAU_MS);
    expect(frames.size).toBe(0);
    expect(sum(deltas)).toBe(192);
  });

  it("coasts from the second finger's lift when it follows the first at once", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [{ x: 80, y: 428, id: 2 }], [{ x: 16, y: 408 }], 1104);
    expect(frames.size).toBe(0);
    touchEvent("touchend", term, [], [{ x: 80, y: 428, id: 2 }], 1112);
    runFrames(1128, 1112 + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    expect(sum(deltas)).toBeGreaterThan(192);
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

  it("tracking off: the element holds no non-passive touchmove listener, and hears every lift", () => {
    const term = document.createElement("div");
    const added = vi.spyOn(term, "addEventListener");
    setup(term);
    // Mouse mode 1000 without SGR encoding: the program asks for reports this
    // controller never sends, so tracking stays off.
    modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000 });
    expect(blocking(added, "touchmove")).toBe(0);
    expect(blocking(added, "touchend")).toBe(1);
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
    expect(removed.mock.calls.map((c) => c[0])).toEqual(["touchmove"]);
    modes.applySnapshot(POWER_ON_MODES);
    expect(removed).toHaveBeenCalledTimes(1);
  });
});

describe("tracking turning off mid-touch", () => {
  it("keeps the touch path's listeners on a row node across a mode change until the finger lifts", () => {
    track();
    const term = document.createElement("div");
    const span = document.createElement("span");
    term.append(span);
    const added = vi.spyOn(span, "addEventListener");
    const removed = vi.spyOn(span, "removeEventListener");
    setup(term);
    touchEvent("touchstart", span, [{ x: 16, y: 200 }]);
    expect(added.mock.calls.map((c) => c[0])).toEqual(["touchmove", "touchend", "touchcancel"]);
    modes.applySnapshot(POWER_ON_MODES);
    expect(removed).not.toHaveBeenCalled();
    term.replaceChildren();
    touchEvent("touchend", span, [], [{ x: 16, y: 200 }]);
    expect(removed.mock.calls.map((c) => c[0])).toEqual(["touchmove", "touchend", "touchcancel"]);
  });

  it("a finger down across it, moved past the slop and lifted unheard, gets no click where it lifted", () => {
    track();
    const { term } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    modes.applySnapshot(POWER_ON_MODES);
    const m = touchEvent("touchmove", term, [{ x: 16, y: 183 }], undefined, 1016);
    expect(m.defaultPrevented).toBe(false);
    for (const type of ["mousedown", "mouseup"] as const) {
      mouseAt(type, term, 16, 183, 1100);
    }
    expect(mouseAt("click", term, 16, 183, 1101).defaultPrevented).toBe(true);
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
        scrollHistory: (d) => scroll.scrollBy(d),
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

const mkTouch = (id: number, target: EventTarget, x: number, y: number): Touch =>
  new Touch({ identifier: id, target, clientX: x, clientY: y });

function fire(
  type: "touchstart" | "touchmove" | "touchend",
  target: HTMLElement,
  touches: Touch[],
  changed: Touch[],
  t: number,
  cancelable = true,
): TouchEvent {
  const ev = new TouchEvent(type, {
    bubbles: true,
    cancelable,
    touches,
    targetTouches: touches,
    changedTouches: changed,
  });
  Object.defineProperty(ev, "timeStamp", { value: t });
  now = t;
  target.dispatchEvent(ev);
  return ev;
}

// A mouse event at `t` on the touch clock; "touch" marks it the browser's
// compatibility event for a touch, as InputDeviceCapabilities.firesTouchEvents does.
// "unknown" leaves `sourceCapabilities` out, as Safari and Firefox do.
function mouseAt(
  type: "mousedown" | "mouseup" | "click",
  target: HTMLElement,
  x: number,
  y: number,
  t: number,
  source: "touch" | "physical" | "unknown" = "touch",
): MouseEvent {
  const ev = new MouseEvent(type, {
    clientX: x,
    clientY: y,
    button: 0,
    buttons: type === "mousedown" ? 1 : 0,
    detail: 1,
    bubbles: true,
    cancelable: true,
    composed: true,
  });
  Object.defineProperty(ev, "timeStamp", { value: t });
  now = t;
  if (source !== "unknown") {
    Object.defineProperty(ev, "sourceCapabilities", {
      value: { firesTouchEvents: source === "touch" },
    });
  }
  target.dispatchEvent(ev);
  return ev;
}

// A trackpad or mouse click as the browser fires it: each mouse event after its pointer event.
function physicalClick(target: HTMLElement, x: number, y: number, t: number): void {
  const pointer = (type: string) =>
    target.dispatchEvent(
      new PointerEvent(type, { pointerType: "mouse", clientX: x, clientY: y, bubbles: true }),
    );
  pointer("pointerdown");
  mouseAt("mousedown", target, x, y, t, "unknown");
  pointer("pointerup");
  mouseAt("mouseup", target, x, y, t + 1, "unknown");
}

function panFlick(term: HTMLElement): number {
  touchEvent("touchstart", term, pair(600), undefined, 1000);
  for (let k = 1; k <= 6; k++) {
    touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
  }
  touchEvent("touchend", term, [], pair(600 - 192), 1100);
  return 1100;
}

describe("an unusable cell measurement starts no swipe", () => {
  for (const height of [Number.NaN, Number.POSITIVE_INFINITY, 0, 1e-6]) {
    it(`a row height of ${String(height)} sends nothing and cancels nothing`, () => {
      track();
      const term = document.createElement("div");
      const sent: string[] = [];
      const warn = vi.spyOn(console, "warn").mockImplementation(() => undefined);
      registerForDispose(
        createMouseController({
          modes,
          sendReport: (d) => sent.push(d) > 0,
          sendReportBatch: (d) => sent.push(d) > 0,
          cellSize: () => ({ width: 8, height }),
          termElement: () => term,
        }),
      );
      start(term, { x: 16, y: 200 });
      expect(move(term, { x: 16, y: 100 }).defaultPrevented).toBe(false);
      end(term, { x: 16, y: 100 });
      expect(sent).toEqual([]);
      expect(warn).toHaveBeenCalledTimes(1);
      warn.mockRestore();
    });
  }
});

describe("touch-wheel reports and the server's payload cap", () => {
  it("sends a fast move's reports in order, in as few payloads of at most 64 bytes as fit", () => {
    track();
    const { term, sent, payloads } = setup();
    start(term, { x: 16, y: 600 });
    move(term, { x: 16, y: 600 - 20 * CELL_H });
    const report = wheel(65, 3, 38);
    expect(sent).toEqual(Array<string>(20).fill(report));
    expect(payloads.every((p) => p.length <= 64)).toBe(true);
    expect(payloads).toHaveLength(Math.ceil(20 / Math.floor(64 / report.length)));
  });

  it("drops a hover still waiting for its frame (mode 1003)", () => {
    track(1003);
    const { term, sent } = setup();
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - CELL_H });
    frame(5000);
    expect(sent).toEqual([wheel(65, 3, 13)]);
  });
});

describe("the row arithmetic follows the finger's signed travel", () => {
  it("a jitter across a row boundary sends nothing more, and a full row back sends one", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 184 });
    move(term, { x: 16, y: 185 });
    move(term, { x: 16, y: 184 });
    move(term, { x: 16, y: 185 });
    expect(sent).toEqual([wheel(65, 3, 13)]);
    move(term, { x: 16, y: 201 });
    expect(sent).toEqual([wheel(65, 3, 13), wheel(64, 3, 13)]);
  });

  it("counts the lift's own travel and coasts from where the finger left", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    move(term, { x: 16, y: 184 }, 1016);
    end(term, { x: 16, y: 152 }, 1020);
    expect(sent).toHaveLength(3);
    runFrames(1036, 1020 + 20 * TAU_MS);
    // The velocity is the moves' alone, 16 px over 16 ms: 1 px/ms coasts 325 px,
    // and the coast ends within half a row of that.
    expect(sent.length).toBeGreaterThanOrEqual(Math.floor((48 + TAU_MS - CELL_H / 2) / CELL_H));
    expect(sent.length).toBeLessThanOrEqual(Math.floor((48 + TAU_MS) / CELL_H));
  });

  it("counts a two-finger lift's own travel", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(400), undefined, 1000);
    touchEvent("touchmove", term, pair(380), undefined, 1016);
    touchEvent("touchend", term, [], pair(360), 1020);
    expect(deltas).toEqual([20, 20]);
    expect(frames.size).toBe(1);
  });
});

describe("a long press is never a swipe", () => {
  it("a press held 400 ms before it moves past the slop sends nothing and cancels nothing", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    const moves = [
      move(term, { x: 16, y: 192 }, 1560),
      move(term, { x: 16, y: 190 }, 1576),
      move(term, { x: 16, y: 150 }, 1590),
    ];
    end(term, { x: 16, y: 150 }, 1600);
    expect(moves.map((m) => m.defaultPrevented)).toEqual([false, false, false]);
    expect(sent).toEqual([]);
    expect(frames.size).toBe(0);
  });

  it("a swipe taken before the timeout keeps reporting after it", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    move(term, { x: 16, y: 200 - CELL_H }, 1100);
    expect(move(term, { x: 16, y: 200 - 2 * CELL_H }, 1600).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(2);
  });
});

describe("each finger's own path and identity last until its own end", () => {
  it("a repaint of one finger's node keeps that finger's moves and lift in the gesture", () => {
    track();
    const term = document.createElement("div");
    const spanA = document.createElement("span");
    const spanB = document.createElement("span");
    term.append(spanA, spanB);
    const deltas: number[] = [];
    setup(term, (d) => {
      deltas.push(d);
      return 1e6;
    });
    const a = (y: number): Touch => mkTouch(1, spanA, 16, y);
    const b = (y: number): Touch => mkTouch(2, spanB, 80, y);
    fire("touchstart", spanA, [a(400)], [a(400)], 1000);
    fire("touchstart", spanB, [a(400), b(400)], [b(400)], 1004);
    fire("touchmove", spanB, [a(380), b(380)], [a(380), b(380)], 1016);
    spanA.replaceWith(document.createElement("span"));
    const alone = fire("touchmove", spanA, [a(360), b(360)], [a(360), b(360)], 1032);
    expect(alone.defaultPrevented).toBe(true);
    expect(deltas).toEqual([20, 20]);
    fire("touchend", spanA, [b(360)], [a(360)], 1200);
    const left = fire("touchmove", spanB, [b(300)], [b(300)], 1216);
    expect(left.defaultPrevented).toBe(false);
    expect(deltas).toEqual([20, 20]);
  });

  it("an identifier reused outside the terminal is not the finger whose lift it missed", () => {
    const { term, sent } = setup();
    fire("touchstart", term, [mkTouch(1, term, 16, 200)], [mkTouch(1, term, 16, 200)], 1000);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], 1050);
    track();
    const bar = document.createElement("div");
    const thumb = mkTouch(1, bar, 300, 900);
    const own = (y: number): Touch => mkTouch(2, term, 16, y);
    fire("touchstart", term, [thumb, own(200)], [own(200)], 2000);
    const ev = fire(
      "touchmove",
      term,
      [thumb, own(200 - 2 * CELL_H)],
      [own(200 - 2 * CELL_H)],
      2016,
    );
    expect(ev.defaultPrevented).toBe(true);
    expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13)]);
  });
});

describe("a coast the history cannot follow ends, and the next tap is a click", () => {
  it("skips the coast when the last step moved nothing", () => {
    track(1000);
    const { term, sent } = setup(document.createElement("div"), () => 0);
    panFlick(term);
    expect(frames.size).toBe(0);
    start(term, { x: 16, y: 32 }, 1200);
    expect(end(term, { x: 16, y: 32 }, 1250).defaultPrevented).toBe(false);
    mouseAt("mousedown", term, 16, 32, 1255);
    mouseAt("mouseup", term, 16, 32, 1256);
    expect(sent).toEqual([press(3, 3), release(3, 3)]);
  });

  it("ends at the first frame the history does not move", () => {
    track();
    let room = 300;
    const { term } = setup(document.createElement("div"), (d) => {
      room = Math.max(0, room - d);
      return room;
    });
    const lift = panFlick(term);
    runFrames(lift + 16, lift + 4 * TAU_MS);
    expect(frames.size).toBe(0);
    start(term, { x: 16, y: 32 }, lift + 4 * TAU_MS + 10);
    expect(end(term, { x: 16, y: 32 }, lift + 4 * TAU_MS + 50).defaultPrevented).toBe(false);
  });
});

describe("a fling's stopping touch stays no click", () => {
  it("when its touchend cannot be cancelled, its mouse events are not reported and the next tap's are", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    mouseAt("mousedown", term, 16, 200, lift + 45);
    mouseAt("mouseup", term, 16, 200, lift + 46);
    expect(sent).toHaveLength(atStop);
    start(term, { x: 16, y: 200 }, lift + 300);
    expect(end(term, { x: 16, y: 200 }, lift + 340).defaultPrevented).toBe(false);
    mouseAt("mousedown", term, 16, 200, lift + 345);
    mouseAt("mouseup", term, 16, 200, lift + 346);
    expect(sent.slice(atStop)).toEqual([press(3, 13), release(3, 13)]);
  });

  it("when its touchend cannot be cancelled, a mouse click elsewhere is still reported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    mouseAt("mousedown", term, 200, 40, lift + 60);
    mouseAt("mouseup", term, 200, 40, lift + 61);
    expect(sent.slice(atStop)).toEqual([press(26, 3), release(26, 3)]);
  });
});

describe("whether the latest touch was the terminal's", () => {
  it("a swipe it reported is claimed until the next touch starts", () => {
    track();
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    move(term, { x: 16, y: 200 - 2 * CELL_H }, 1016);
    end(term, { x: 16, y: 200 - 2 * CELL_H }, 1200);
    expect(mouse.touchClaimed()).toBe(true);
    start(term, { x: 16, y: 200 }, 1300);
    expect(mouse.touchClaimed()).toBe(false);
  });

  it("a tap, a horizontal swipe and any touch with tracking off are not claimed", () => {
    track();
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    end(term, { x: 16, y: 200 }, 1050);
    expect(mouse.touchClaimed()).toBe(false);
    start(term, { x: 16, y: 200 }, 1100);
    move(term, { x: 80, y: 200 }, 1116);
    end(term, { x: 80, y: 200 }, 1150);
    expect(mouse.touchClaimed()).toBe(false);
    modes.applySnapshot(POWER_ON_MODES);
    start(term, { x: 16, y: 200 }, 1200);
    move(term, { x: 16, y: 100 }, 1216);
    end(term, { x: 16, y: 100 }, 1250);
    expect(mouse.touchClaimed()).toBe(false);
  });

  it("a tap that stops a fling is claimed", () => {
    track();
    const { term, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(term, { x: 16, y: 200 }, lift + 20);
    end(term, { x: 16, y: 200 }, lift + 40);
    expect(mouse.touchClaimed()).toBe(true);
  });
});

// An identifier is unique only while its touch is down, and a browser may
// give every first finger the same one
// (https://w3c.github.io/touch-events/#dom-touch-identifier).
describe("a touch that reuses the identifier of a lift the terminal never heard", () => {
  function rows(): { term: HTMLElement; rowA: HTMLElement; rowB: HTMLElement } {
    const term = document.createElement("div");
    const rowA = document.createElement("span");
    const rowB = document.createElement("span");
    term.append(rowA, rowB);
    return { term, rowA, rowB };
  }

  it("a tap at the shell, then tracking turning on: a swipe on the same row sends its reports", () => {
    const { term, rowA } = rows();
    const { sent } = setup(term);
    start(rowA, { x: 16, y: 200 }, 1000);
    end(rowA, { x: 16, y: 200 }, 1050);
    track();
    start(rowA, { x: 16, y: 200 }, 2000);
    expect(move(rowA, { x: 16, y: 200 - 2 * CELL_H }, 2016).defaultPrevented).toBe(true);
    expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13)]);
  });

  it("a tap at the shell, then tracking turning on: a swipe on another row sends its reports", () => {
    const { term, rowA, rowB } = rows();
    const { sent } = setup(term);
    start(rowA, { x: 16, y: 200 }, 1000);
    end(rowA, { x: 16, y: 200 }, 1050);
    track();
    start(rowB, { x: 16, y: 200 }, 2000);
    expect(move(rowB, { x: 16, y: 200 - 2 * CELL_H }, 2016).defaultPrevented).toBe(true);
    expect(sent).toEqual([wheel(65, 3, 13), wheel(65, 3, 13)]);
  });

  it("a swipe whose tracking turned off before its lift leaves the next tap unclaimed", () => {
    track();
    const { term, rowA } = rows();
    const { mouse } = setup(term);
    start(rowA, { x: 16, y: 200 }, 1000);
    move(rowA, { x: 16, y: 200 - 2 * CELL_H }, 1016);
    modes.applySnapshot(POWER_ON_MODES);
    end(rowA, { x: 16, y: 200 - 2 * CELL_H }, 1050);
    start(rowA, { x: 16, y: 200 }, 2000);
    end(rowA, { x: 16, y: 200 }, 2050);
    expect(mouse.touchClaimed()).toBe(false);
  });
});

describe("a fling's stopping touch held across a session switch", () => {
  it("its cancelable touchend is still cancelled", () => {
    track();
    const { term, sent, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    mouse.disarmGesture();
    expect(end(term, { x: 16, y: 200 }, lift + 40).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(atStop);
  });

  it("its uncancelable touchend's mouse events reach neither session", () => {
    track(1000);
    const { term, sent, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    mouse.disarmGesture();
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    mouseAt("mousedown", term, 16, 200, lift + 45);
    mouseAt("mouseup", term, 16, 200, lift + 46);
    expect(sent).toHaveLength(atStop);
  });

  it("a physical click at the stopping point is still reported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    mouseAt("mousedown", term, 16, 200, lift + 45, "physical");
    mouseAt("mouseup", term, 16, 200, lift + 46, "physical");
    expect(sent.slice(atStop)).toEqual([press(3, 13), release(3, 13)]);
  });
});

describe("an embedder without a batch callback", () => {
  it("leaves a one-finger swipe to the browser and gets no report through sendReport", () => {
    track();
    const term = document.createElement("div");
    const calls: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (data) => calls.push(data) > 0,
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 600 });
    const m = move(term, { x: 16, y: 600 - 20 * CELL_H });
    end(term, { x: 16, y: 600 - 20 * CELL_H });
    runFrames(clock + 16, clock + 16 * 40);
    expect([calls, m.defaultPrevented]).toEqual([[], false]);
  });
});

describe("a hover waiting for its frame", () => {
  const hover = `${ESC}[<35;11;3M`;
  const queue = (term: HTMLElement): void => {
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
  };
  const changes: [string, boolean, () => void][] = [
    ["tracking turning off", false, () => modes.applySnapshot(POWER_ON_MODES)],
    ["mode 1003 becoming 1000", false, () => track(1000)],
    ["SGR-pixels becoming SGR", true, () => track(1003, false)],
  ];
  for (const [name, pixels, change] of changes) {
    it(`is not sent after ${name} before its frame`, () => {
      track(1003, pixels);
      const { term, sent } = setup();
      queue(term);
      change();
      frame(5000);
      expect(sent).toEqual([]);
    });
  }

  it("dropped for a touch-wheel report, is sent when the mouse moves in its cell again", () => {
    track(1003);
    const { term, sent } = setup();
    queue(term);
    start(term, { x: 16, y: 200 });
    move(term, { x: 16, y: 200 - CELL_H });
    queue(term);
    frame(5000);
    expect(sent).toEqual([wheel(65, 3, 13), hover]);
  });
});

describe("a fling outlives no mode it was built for", () => {
  const flips: [string, boolean, () => void][] = [
    [
      "tracking turns off and back on",
      false,
      () => {
        modes.applySnapshot(POWER_ON_MODES);
        track();
      },
    ],
    [
      "the modes become unknown and known again",
      false,
      () => {
        modes.setKnown(false);
        modes.setKnown(true);
      },
    ],
    ["SGR-pixels becomes SGR", true, () => track(1002, false)],
  ];
  for (const [name, pixels, flip] of flips) {
    it(`sends nothing more once ${name} before its next frame`, () => {
      track(1002, pixels);
      const { term, sent } = setup();
      const { lift } = flick(term, 1000, 6, 2);
      const atLift = sent.length;
      flip();
      runFrames(lift + 16, lift + 20 * TAU_MS);
      expect(sent).toHaveLength(atLift);
      expect(frames.size).toBe(0);
    });
  }
});

describe("the touch that stops a fling stays no click whatever happens while it is down", () => {
  it("tracking turning off and back on: its cancelable touchend is still cancelled", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    modes.applySnapshot(POWER_ON_MODES);
    track(1000);
    expect(end(term, { x: 16, y: 200 }, lift + 40).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(atStop);
  });

  it("tracking turning off and back on: its uncancelable touchend's mouse events are not reported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    modes.applySnapshot(POWER_ON_MODES);
    track(1000);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    mouseAt("mousedown", term, 16, 200, lift + 45);
    mouseAt("mouseup", term, 16, 200, lift + 46);
    expect(sent).toHaveLength(atStop);
  });

  it("a second tap starting before its mouse events arrive leaves them unreported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    start(term, { x: 200, y: 40 }, lift + 42);
    mouseAt("mousedown", term, 16, 200, lift + 45);
    mouseAt("mouseup", term, 16, 200, lift + 46);
    expect(sent).toHaveLength(atStop);
  });
});

describe("the browser taking a touch the terminal claimed", () => {
  it("a swipe stops reporting at an uncancelable move and launches no fling", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    expect(sent).toHaveLength(2);
    const at = mkTouch(1, term, 16, 600 - 6 * CELL_H);
    fire("touchmove", term, [at], [at], 1032, false);
    end(term, { x: 16, y: 600 - 6 * CELL_H }, 1036);
    runFrames(1052, 1036 + 20 * TAU_MS);
    expect(sent).toHaveLength(2);
    expect(frames.size).toBe(0);
  });

  it("the last finger of a two-finger drag taken after the first lifts launches no coast", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, pair(600), undefined, 1000);
    for (let k = 1; k <= 6; k++) {
      touchEvent("touchmove", term, pair(600 - 32 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [{ x: 80, y: 428, id: 2 }], [{ x: 16, y: 408 }], 1100);
    const b = mkTouch(2, term, 80, 427);
    fire("touchmove", term, [b], [b], 1104, false);
    touchEvent("touchend", term, [], [{ x: 80, y: 427, id: 2 }], 1110);
    runFrames(1126, 1110 + 20 * TAU_MS);
    expect(frames.size).toBe(0);
    expect(sum(deltas)).toBe(192);
  });
});

describe("two fingers that twist or pinch stay the host's", () => {
  it("a 30 degree twist whose midpoint moves down 10 px moves nothing and is not cancelled", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent(
      "touchstart",
      term,
      [
        { x: 100, y: 100 },
        { x: 100, y: 180 },
      ],
      undefined,
      1000,
    );
    const twist = touchEvent(
      "touchmove",
      term,
      [
        { x: 120, y: 115.4 },
        { x: 80, y: 184.6 },
      ],
      undefined,
      1016,
    );
    expect(twist.defaultPrevented).toBe(false);
    expect(deltas).toEqual([]);
  });

  it("side-by-side fingers moving down 1 px and 20 px, then 9 px and 40 px, move nothing", () => {
    track();
    const { term, deltas } = historySetup();
    const at = (ay: number, by: number): Pt[] => [
      { x: 0, y: 100 + ay },
      { x: 100, y: 100 + by },
    ];
    touchEvent("touchstart", term, at(0, 0), undefined, 1000);
    const lag = touchEvent("touchmove", term, at(1, 20), undefined, 1016);
    const turn = touchEvent("touchmove", term, at(9, 40), undefined, 1032);
    expect([lag.defaultPrevented, turn.defaultPrevented]).toEqual([false, false]);
    expect(deltas).toEqual([]);
  });

  it("a claimed drag that turns into a twist stops there and coasts nothing", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent(
      "touchstart",
      term,
      [
        { x: 100, y: 200 },
        { x: 140, y: 200 },
      ],
      undefined,
      1000,
    );
    const drag = touchEvent(
      "touchmove",
      term,
      [
        { x: 100, y: 170 },
        { x: 140, y: 170 },
      ],
      undefined,
      1016,
    );
    expect(drag.defaultPrevented).toBe(true);
    // The pair turned 30 degrees about its midpoint (120, 165).
    const cos = 20 * Math.cos(Math.PI / 6);
    const twisted: Pt[] = [
      { x: 120 - cos, y: 155 },
      { x: 120 + cos, y: 175 },
    ];
    const twist = touchEvent("touchmove", term, twisted, undefined, 1032);
    touchEvent("touchend", term, [], twisted, 1036);
    expect(twist.defaultPrevented).toBe(false);
    expect(deltas).toEqual([30]);
    expect(frames.size).toBe(0);
  });
});

describe("a two-finger drag on distinct nodes", () => {
  function spans(): {
    term: HTMLElement;
    spanA: HTMLElement;
    spanB: HTMLElement;
    deltas: number[];
  } {
    const term = document.createElement("div");
    const spanA = document.createElement("span");
    const spanB = document.createElement("span");
    term.append(spanA, spanB);
    const deltas: number[] = [];
    setup(term, (d) => {
      deltas.push(d);
      return 1e6;
    });
    return { term, spanA, spanB, deltas };
  }

  it("started by one touchstart listing both keeps the repainted finger's moves and lift", () => {
    track();
    const { spanA, spanB, deltas } = spans();
    const a = (y: number): Touch => mkTouch(1, spanA, 16, y);
    const b = (y: number): Touch => mkTouch(2, spanB, 80, y);
    fire("touchstart", spanA, [a(400), b(400)], [a(400), b(400)], 1000);
    fire("touchmove", spanA, [a(380), b(380)], [a(380), b(380)], 1016);
    spanB.replaceWith(document.createElement("span"));
    const moved = fire("touchmove", spanB, [a(360), b(360)], [a(360), b(360)], 1032);
    expect(moved.defaultPrevented).toBe(true);
    expect(deltas).toEqual([20, 20]);
    fire("touchend", spanB, [a(360)], [b(360)], 1200);
    const left = fire("touchmove", spanA, [a(300)], [a(300)], 1216);
    expect(left.defaultPrevented).toBe(false);
    expect(deltas).toEqual([20, 20]);
  });

  function panOnSpans(): { spanA: HTMLElement; spanB: HTMLElement; deltas: number[] } {
    const ctx = spans();
    const { spanA, spanB } = ctx;
    const a = (y: number): Touch => mkTouch(1, spanA, 16, y);
    const b = (y: number): Touch => mkTouch(2, spanB, 80, y);
    fire("touchstart", spanA, [a(600)], [a(600)], 1000);
    fire("touchstart", spanB, [a(600), b(600)], [b(600)], 1000);
    for (let k = 1; k <= 6; k++) {
      const y = 600 - 32 * k;
      fire("touchmove", spanA, [a(y), b(y)], [a(y), b(y)], 1000 + 16 * k);
    }
    return ctx;
  }

  it("ending on each finger's own node, both lifted, settles at both endpoints", () => {
    track();
    const { spanA, spanB, deltas } = panOnSpans();
    fire("touchend", spanA, [], [mkTouch(1, spanA, 16, 400)], 1100);
    fire("touchend", spanB, [], [mkTouch(2, spanB, 80, 400)], 1100);
    expect(sum(deltas)).toBe(200);
    expect(frames.size).toBe(1);
  });

  it("ending on each finger's own node, the second still down at the first end, settles at both endpoints", () => {
    track();
    const { spanA, spanB, deltas } = panOnSpans();
    fire("touchend", spanA, [mkTouch(2, spanB, 80, 408)], [mkTouch(1, spanA, 16, 400)], 1100);
    expect(sum(deltas)).toBe(196);
    fire("touchend", spanB, [], [mkTouch(2, spanB, 80, 404)], 1104);
    expect(sum(deltas)).toBe(198);
    expect(frames.size).toBe(1);
  });

  it("both lifting at once on their own nodes, neither in the first end's touches, keeps the final travel and coast", () => {
    track();
    const { spanA, spanB, deltas } = panOnSpans();
    // The first end lists only A and no current touches: B lifted in the same
    // instant on its own node, its end still to come. B's last-seen Y (408)
    // must not stand in for its real endpoint (376), which a stale compare
    // would read as a 27 degree twist and release, losing the final travel.
    const beforeEnds = sum(deltas);
    fire("touchend", spanA, [], [mkTouch(1, spanA, 16, 376)], 1100);
    expect(sum(deltas)).toBe(beforeEnds);
    fire("touchend", spanB, [], [mkTouch(2, spanB, 80, 376)], 1104);
    // Midpoint 600 -> 376 is 224 px up, applied in full; the quick lift coasts.
    expect(sum(deltas)).toBe(224);
    expect(frames.size).toBe(1);
  });
});

describe("a fling's velocity is the finger's last vertical motion", () => {
  it("a swipe that held still, then moved 1 px sideways before lifting, sends its rows and no fling", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 568 }, 1016);
    move(term, { x: 17, y: 568 }, 1080);
    end(term, { x: 17, y: 568 }, 1084);
    runFrames(1100, 1084 + 20 * TAU_MS);
    expect(sent).toEqual([wheel(65, 3, 38), wheel(65, 3, 38)]);
    expect(frames.size).toBe(0);
  });

  it("a swipe that lifts two rows back down sends their wheel-up reports at the lift and no fling", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 568 }, 1016);
    end(term, { x: 16, y: 600 }, 1020);
    runFrames(1036, 1020 + 20 * TAU_MS);
    const up = wheel(65, 3, 38);
    const down = wheel(64, 3, 38);
    expect(sent).toEqual([up, up, down, down]);
    expect(frames.size).toBe(0);
  });
});

describe("a two-finger drag that reaches the end of the history", () => {
  it("arms no coast, and a tap at once after is a click", () => {
    track(1000);
    let room = 165;
    const { term, sent } = setup(document.createElement("div"), (d) => {
      room = Math.max(0, room - d);
      return room;
    });
    const lift = panFlick(term);
    expect(frames.size).toBe(0);
    start(term, { x: 16, y: 32 }, lift + 10);
    expect(end(term, { x: 16, y: 32 }, lift + 20).defaultPrevented).toBe(false);
    mouseAt("mousedown", term, 16, 32, lift + 25);
    mouseAt("mouseup", term, 16, 32, lift + 26);
    expect(sent).toEqual([press(3, 3), release(3, 3)]);
  });
});

describe("a fast swipe at 1 px rows", () => {
  it("sends every row and coast report at its start cell, within the client's payload allowance", () => {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    const log: { t: number; payloads: number }[] = [];
    let payloads = 0;
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => sent.push(d) > 0,
        sendReportBatch: (d) => {
          payloads++;
          sent.push(...splitReports(d));
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 1000 }, 1000);
    // 800 px in 100 ms: the 8 px/ms launch cap, which coasts 8 * 325 px.
    for (let k = 1; k <= 10; k++) {
      move(term, { x: 16, y: 1000 - 80 * k }, 1000 + 10 * k);
      log.push({ t: 1000 + 10 * k, payloads });
    }
    end(term, { x: 16, y: 200 }, 1104);
    for (let ts = 1120; ts <= 1104 + 20 * TAU_MS; ts += 16) {
      frame(ts);
      log.push({ t: ts, payloads });
    }
    expect(frames.size).toBe(0);
    expect(Math.abs(sent.length - (800 + 8 * TAU_MS))).toBeLessThanOrEqual(1);
    expect(new Set(sent)).toEqual(new Set([wheel(65, 3, 1001)]));
    // Half the server's ephemeral budget: a burst of 120, then 0.25 a millisecond.
    expect(bucketHolds(log.map(({ t, payloads: n }) => ({ t, n })))).toBe(true);
  });
});

describe("a hover waiting for its frame beside a fling", () => {
  it("is dropped by the fling's next reports, never sent after them", () => {
    track(1003);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    const atLift = sent.length;
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
    frame(lift + 16);
    expect(sent.length).toBeGreaterThan(atLift);
    expect(sent.slice(atLift).every((s) => s.startsWith(`${ESC}[<65;`))).toBe(true);
  });
});

describe("a claimed two-finger drag that turns into a twist", () => {
  // Side by side 80 px apart; a 30 degree pivot about the first finger keeps the spread.
  const side = (ya: number, yb = ya): Pt[] => [
    { x: 100, y: ya },
    { x: 180, y: yb },
  ];
  const pivot: Pt[] = [
    { x: 100, y: 100 },
    { x: 100 + 80 * Math.cos(Math.PI / 6), y: 100 + 80 * Math.sin(Math.PI / 6) },
  ];

  it("with one finger back at its start, stops at that move and coasts nothing", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, side(100), undefined, 1000);
    expect(touchEvent("touchmove", term, side(116), undefined, 1016).defaultPrevented).toBe(true);
    const twist = touchEvent("touchmove", term, pivot, undefined, 1032);
    touchEvent("touchend", term, [], pivot, 1036);
    expect(twist.defaultPrevented).toBe(false);
    expect(deltas).toEqual([-16]);
    expect(frames.size).toBe(0);
  });

  it("first seen at the lift, settles nothing and coasts nothing", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, side(100), undefined, 1000);
    touchEvent("touchmove", term, side(116), undefined, 1016);
    touchEvent("touchend", term, [], pivot, 1020);
    expect(deltas).toEqual([-16]);
    expect(frames.size).toBe(0);
  });

  it("is still a drag when both fingers come back through their start together", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, side(100), undefined, 1000);
    touchEvent("touchmove", term, side(116), undefined, 1016);
    const back = touchEvent("touchmove", term, side(100), undefined, 1032);
    const past = touchEvent("touchmove", term, side(90), undefined, 1048);
    expect([back.defaultPrevented, past.defaultPrevented]).toEqual([true, true]);
    expect(deltas).toEqual([-16, 16, 10]);
  });
});

describe("a fling-stopping touch beside a session switch and a link", () => {
  function linked(): {
    term: HTMLElement;
    link: HTMLElement;
    sent: string[];
    mouse: MouseController;
    opened: string[];
  } {
    const term = document.createElement("div");
    const link = document.createElement("a");
    link.className = "term-link";
    term.append(link);
    // A child listener that keeps the touch's end to itself.
    link.addEventListener("touchend", (e) => {
      e.stopPropagation();
    });
    const opened: string[] = [];
    // The host's link handler, as web-terminal-ui's pane registers it.
    term.addEventListener("click", (e) => {
      if ((e.target as HTMLElement).closest(".term-link") !== null) {
        opened.push("open");
      }
    });
    const ctx = setup(term);
    return { ...ctx, link, opened };
  }

  it("its cancelable end on a child that stops propagation is still cancelled", () => {
    track(1000);
    const { term, link, sent, mouse } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(link, { x: 16, y: 200 }, lift + 20);
    mouse.disarmGesture();
    expect(end(link, { x: 16, y: 200 }, lift + 40).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(atStop);
  });

  it("its uncancelable end's press, release and click reach neither the incoming session nor the link", () => {
    track(1000);
    const { term, link, sent, mouse, opened } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(link, { x: 16, y: 200 }, lift + 20);
    mouse.disarmGesture();
    track(1000);
    fire("touchend", link, [], [mkTouch(1, link, 16, 200)], lift + 40, false);
    mouseAt("mousedown", link, 16, 200, lift + 45, "unknown");
    mouseAt("mouseup", link, 16, 200, lift + 46, "unknown");
    const click = mouseAt("click", link, 16, 200, lift + 47, "unknown");
    expect(sent).toHaveLength(atStop);
    expect([click.defaultPrevented, opened]).toEqual([true, []]);
  });

  it("whose end is never heard, still sends no press and opens no link", () => {
    track(1000);
    const { term, link, sent, opened } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(link, { x: 16, y: 200 }, lift + 20);
    mouseAt("mousedown", link, 16, 200, lift + 45);
    mouseAt("mouseup", link, 16, 200, lift + 46);
    mouseAt("click", link, 16, 200, lift + 47);
    expect([sent.length, opened]).toEqual([atStop, []]);
  });

  it("leaves the next tap's click on the link to the host", () => {
    track(1000);
    const { term, link, opened } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(link, { x: 16, y: 200 }, lift + 20);
    end(link, { x: 16, y: 200 }, lift + 40);
    start(link, { x: 16, y: 200 }, lift + 300);
    fire("touchend", link, [], [mkTouch(1, link, 16, 200)], lift + 340, false);
    mouseAt("click", link, 16, 200, lift + 350);
    expect(opened).toEqual(["open"]);
  });
});

describe("a touch down when the terminal switches session", () => {
  it("that stopped a pixel-mode fling sends nothing to a cell-mode session when it moves", () => {
    track(1002, true);
    const { term, sent, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 300 }, lift + 20);
    mouse.disarmGesture();
    track(1002, false);
    move(term, { x: 16, y: 300 - 2 * CELL_H }, lift + 36);
    expect(end(term, { x: 16, y: 300 - 2 * CELL_H }, lift + 40).defaultPrevented).toBe(true);
    runFrames(lift + 56, lift + 20 * TAU_MS);
    expect(sent).toHaveLength(atStop);
  });

  it("as a plain tap, does not click the incoming session", () => {
    track(1000);
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    mouse.disarmGesture();
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], 1040, false);
    mouseAt("mousedown", term, 16, 200, 1045, "unknown");
    mouseAt("mouseup", term, 16, 200, 1046, "unknown");
    expect(sent).toEqual([]);
  });

  it("as a plain tap with a cancelable end, has that end cancelled", () => {
    track(1000);
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    mouse.disarmGesture();
    expect(end(term, { x: 16, y: 200 }, 1040).defaultPrevented).toBe(true);
  });
});

describe("two fingers that stop a fling", () => {
  // Fling on the wheel; then A at (16, 300) and B at (16 + 40, 300).
  const a = (y: number, x = 16): Pt => ({ x, y, id: 1 });
  const b = (y: number, x = 56): Pt => ({ x, y, id: 2 });

  function flung(): { term: HTMLElement; sent: string[]; atStop: number; t: number } {
    track();
    const ctx = historySetup();
    const { lift } = flick(ctx.term, 1000, 6, 2);
    frame(lift + 16);
    return { term: ctx.term, sent: ctx.sent, atStop: ctx.sent.length, t: lift + 20 };
  }

  for (const order of ["together", "staggered"] as const) {
    it(`arriving ${order}: a spread of the second finger is the host's pinch`, () => {
      const { term, sent, atStop, t } = flung();
      if (order === "together") {
        touchEvent("touchstart", term, [a(300), b(300)], undefined, t);
      } else {
        touchEvent("touchstart", term, [a(300)], [a(300)], t);
        touchEvent("touchstart", term, [a(300), b(300)], [b(300)], t + 8);
      }
      const spread = touchEvent("touchmove", term, [a(300), b(300, 96)], [b(300, 96)], t + 24);
      expect(spread.defaultPrevented).toBe(false);
      expect(sent).toHaveLength(atStop);
    });

    it(`arriving ${order}: the first finger moving a row with the second down sends no wheel report`, () => {
      const { term, sent, atStop, t } = flung();
      if (order === "together") {
        touchEvent("touchstart", term, [a(300), b(300)], undefined, t);
      } else {
        touchEvent("touchstart", term, [a(300)], [a(300)], t);
        touchEvent("touchstart", term, [a(300), b(300)], [b(300)], t + 8);
      }
      touchEvent("touchmove", term, [a(300 - CELL_H), b(300)], [a(300 - CELL_H)], t + 24);
      touchEvent("touchmove", term, [a(300 - 3 * CELL_H), b(300)], [a(300 - 3 * CELL_H)], t + 40);
      expect(sent).toHaveLength(atStop);
    });

    it(`arriving ${order}: lifting the first finger launches nothing under the second`, () => {
      const { term, sent, atStop, t } = flung();
      if (order === "together") {
        touchEvent("touchstart", term, [a(300), b(300)], undefined, t);
      } else {
        touchEvent("touchstart", term, [a(300)], [a(300)], t);
        touchEvent("touchstart", term, [a(300), b(300)], [b(300)], t + 8);
      }
      touchEvent("touchmove", term, [a(300 - 4 * CELL_H), b(300)], [a(300 - 4 * CELL_H)], t + 24);
      touchEvent("touchend", term, [b(300)], [a(300 - 4 * CELL_H)], t + 28);
      runFrames(t + 44, t + 20 * TAU_MS);
      expect(sent).toHaveLength(atStop);
      expect(frames.size).toBe(0);
    });
  }
});

describe("the payload allowance runs on the clock of dispatch", () => {
  function onePx(): {
    term: HTMLElement;
    sent: string[];
    log: { now: number; payloads: number }[];
    dropBatch: () => void;
  } {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    const log: { now: number; payloads: number }[] = [];
    let payloads = 0;
    const note = () => {
      payloads++;
      log.push({ now, payloads });
    };
    const handler: MouseInputHandler = {
      sendReport: (d) => {
        note();
        return sent.push(d) > 0;
      },
      sendReportBatch: (d) => {
        note();
        sent.push(...splitReports(d));
        return true;
      },
      cellSize: () => ({ width: 8, height: 1 }),
      termElement: () => term,
    };
    const opts = { ...handler, modes };
    registerForDispose(createMouseController(opts));
    return {
      term,
      sent,
      log,
      dropBatch: () => {
        delete opts.sendReportBatch;
      },
    };
  }
  // Half the server's ephemeral bucket, clocked apart from the controller: a
  // burst of 120 payloads, then a quarter of one a millisecond.
  const withinAllowance = (log: readonly { now: number; payloads: number }[]): boolean =>
    bucketHolds(log.map(({ now: t, payloads: n }) => ({ t, n })));

  it("a delayed move and the frame at once after it share one burst", () => {
    const { term, sent, log } = onePx();
    start(term, { x: 16, y: 2000 }, 1000);
    // Delivered late: stamped 1016, handled with the clock still at 1000.
    const late = new Touch({ identifier: 1, target: term, clientX: 16, clientY: 1000 });
    const ev = new TouchEvent("touchmove", {
      bubbles: true,
      cancelable: true,
      touches: [late],
      changedTouches: [late],
    });
    Object.defineProperty(ev, "timeStamp", { value: 1016 });
    now = 1000;
    term.dispatchEvent(ev);
    // The next frame's stamp is 480 ms later, but it runs at once.
    const due = [...frames.values()];
    frames = new Map();
    for (const cb of due) {
      cb(1496);
    }
    expect(withinAllowance(log)).toBe(true);
    expect(log.at(-1)?.payloads).toBe(120);
    expect(sent.length).toBeLessThan(1000);
  });

  it("a batch sender removed after touchdown sends the swipe nowhere, and nothing through sendReport", () => {
    const { term, sent, log, dropBatch } = onePx();
    start(term, { x: 16, y: 2000 }, 1000);
    dropBatch();
    move(term, { x: 16, y: 1000 }, 1016);
    runFrames(1032, 1032 + 16 * 40);
    expect([sent, log]).toEqual([[], []]);
  });

  it("a reversal before the next token keeps its order: every row up, then every row down", () => {
    const { term, sent } = onePx();
    now = 1000;
    start(term, { x: 16, y: 3000 }, 1000);
    const at = (y: number, t: number) => {
      const p = new Touch({ identifier: 1, target: term, clientX: 16, clientY: y });
      const ev = new TouchEvent("touchmove", {
        bubbles: true,
        cancelable: true,
        touches: [p],
        changedTouches: [p],
      });
      Object.defineProperty(ev, "timeStamp", { value: t });
      term.dispatchEvent(ev);
    };
    at(2200, 1010);
    at(2520, 1020);
    const lift = new Touch({ identifier: 1, target: term, clientX: 16, clientY: 2520 });
    const ev = new TouchEvent("touchend", {
      bubbles: true,
      cancelable: true,
      touches: [],
      changedTouches: [lift],
    });
    Object.defineProperty(ev, "timeStamp", { value: 1100 });
    term.dispatchEvent(ev);
    expect(sent).toHaveLength(480);
    runFrames(1116, 1116 + 16 * 60);
    expect(sent).toEqual([
      ...Array<string>(800).fill(wheel(65, 3, 3001)),
      ...Array<string>(320).fill(wheel(64, 3, 3001)),
    ]);
    expect(frames.size).toBe(0);
  });
});

describe("a batch sender that changes inside a step", () => {
  it("removing itself in its first call gets that one payload, and nothing more goes out", () => {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    const log: { now: number; payloads: number }[] = [];
    let payloads = 0;
    const note = (): void => {
      payloads++;
      log.push({ now, payloads });
    };
    const opts: MouseInputHandler & { modes: typeof modes } = {
      modes,
      sendReport: (d) => {
        note();
        return sent.push(d) > 0;
      },
      sendReportBatch: (d) => {
        note();
        sent.push(...splitReports(d));
        delete opts.sendReportBatch;
        return true;
      },
      cellSize: () => ({ width: 8, height: 1 }),
      termElement: () => term,
    };
    registerForDispose(createMouseController(opts));
    start(term, { x: 16, y: 2000 }, 1000);
    // 480 rows due: 120 four-report payloads were charged for them.
    move(term, { x: 16, y: 1520 }, 1016);
    runFrames(1032, 1032 + 16 * 200);
    expect([payloads, sent]).toEqual([1, Array<string>(4).fill(wheel(65, 3, 2001))]);
    expect(log).toHaveLength(1);
  });
});

describe("a swipe that owes more rows than the server can take", () => {
  it("alternating 200 px moves ten times a second leave the later moves to the browser and send what was taken, in order", () => {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => sent.push(d) > 0,
        sendReportBatch: (d) => sent.push(...splitReports(d)) > 0,
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 1000 }, 1000);
    const prevented: boolean[] = [];
    for (let k = 1; k <= 100; k++) {
      const t = 1000 + 100 * k;
      runFrames(t - 84, t - 4);
      prevented.push(move(term, { x: 16, y: k % 2 === 1 ? 800 : 1000 }, t).defaultPrevented);
    }
    expect(prevented[0]).toBe(true);
    expect(prevented.at(-1)).toBe(false);
    end(term, { x: 16, y: 1000 }, 11_004);
    runFrames(11_020, 11_020 + 16 * 2000);
    expect(frames.size).toBe(0);
    const runs: { report: string; n: number }[] = [];
    for (const r of sent) {
      const last = runs.at(-1);
      if (last?.report === r) {
        last.n++;
      } else {
        runs.push({ report: r, n: 1 });
      }
    }
    expect(runs.length).toBeGreaterThan(2);
    runs.forEach((r, i) => {
      expect(r.report).toBe(wheel(i % 2 === 0 ? 65 : 64, 3, 1001));
    });
    expect(runs.slice(0, -1).every((r) => r.n === 200)).toBe(true);
  });
});

describe("a host callback that ends the gesture mid-step", () => {
  it("turning tracking off in the first payload of a 20-row move gets no more payloads", () => {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          sent.push(d);
          modes.applySnapshot(POWER_ON_MODES);
          return true;
        },
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 600 });
    move(term, { x: 16, y: 600 - 20 * CELL_H });
    expect(sent).toHaveLength(1);
  });

  it("switching session in the first batch of a 20-row move gets no more payloads", () => {
    track();
    const term = document.createElement("div");
    const payloads: string[] = [];
    let mouse: MouseController | null = null;
    mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          payloads.push(d);
          mouse?.disarmGesture();
          return true;
        },
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 600 });
    move(term, { x: 16, y: 600 - 20 * CELL_H });
    expect(payloads).toHaveLength(1);
  });

  it("disposing the controller in the first batch of a move with steps owed leaves no frame", () => {
    track();
    const term = document.createElement("div");
    const payloads: string[] = [];
    let mouse: MouseController | null = null;
    mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          payloads.push(d);
          mouse?.dispose();
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 2000 });
    move(term, { x: 16, y: 0 });
    expect(payloads).toHaveLength(1);
    expect(frames.size).toBe(0);
  });
});

describe("a two-finger drag whose fingers lift one after the other", () => {
  it("with the second finger already at its last point, settles there and coasts", () => {
    track();
    const { term, deltas } = historySetup();
    const two = (ya: number, yb = ya): Pt[] => [
      { x: 16, y: ya, id: 1 },
      { x: 80, y: yb, id: 2 },
    ];
    touchEvent("touchstart", term, two(600), undefined, 1000);
    for (let k = 1; k <= 4; k++) {
      touchEvent("touchmove", term, two(600 - 55 * k), undefined, 1000 + 16 * k);
    }
    touchEvent("touchend", term, [{ x: 80, y: 360, id: 2 }], [{ x: 16, y: 360, id: 1 }], 1068);
    touchEvent("touchend", term, [], [{ x: 80, y: 360, id: 2 }], 1070);
    expect(sum(deltas)).toBe(240);
    expect(frames.size).toBe(1);
  });

  it("after the first finger rested half a second, still coasts from a fast pair", () => {
    track();
    const { term, deltas } = historySetup();
    touchEvent("touchstart", term, [{ x: 16, y: 600 }], undefined, 1000);
    const two = (y: number): Pt[] => [
      { x: 16, y, id: 1 },
      { x: 80, y, id: 2 },
    ];
    touchEvent("touchstart", term, two(600), [{ x: 80, y: 600, id: 2 }], 1500);
    touchEvent("touchmove", term, two(568), undefined, 1516);
    touchEvent("touchend", term, [], two(568), 1518);
    expect(sum(deltas)).toBe(32);
    expect(frames.size).toBe(1);
  });
});

describe("a hover and the modes it was built for", () => {
  const hoverAt = (term: HTMLElement): void => {
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
  };

  it("is not sent after mode 1003 turns off and on again before its frame", () => {
    track(1003);
    const { term, sent } = setup();
    hoverAt(term);
    modes.applySnapshot(POWER_ON_MODES);
    track(1003);
    frame(5000);
    expect(sent).toEqual([]);
  });

  it("delivered to one session, is sent again to the next session at the same cell", () => {
    track(1003);
    const { term, sent, mouse } = setup();
    hoverAt(term);
    frame(5000);
    mouse.disarmGesture();
    hoverAt(term);
    frame(5016);
    expect(sent).toEqual([`${ESC}[<35;11;3M`, `${ESC}[<35;11;3M`]);
  });

  it("made while the modes are unknown is never sent", () => {
    track(1003);
    modes.setKnown(false);
    const { term, sent } = setup();
    hoverAt(term);
    modes.setKnown(true);
    frame(5000);
    expect(sent).toEqual([]);
  });
});

describe("a stopping touch's compatibility events and other presses at its point", () => {
  it("are told from a trackpad click between the lift and them", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    physicalClick(term, 200, 40, lift + 50);
    mouseAt("mousedown", term, 16, 200, lift + 60, "unknown");
    mouseAt("mouseup", term, 16, 200, lift + 61, "unknown");
    expect(sent.slice(atStop)).toEqual([press(26, 3), release(26, 3)]);
  });

  it("when the browser sent none for the stopping touch, do not take the next tap's at the same point", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    start(term, { x: 18, y: 202 }, lift + 200);
    fire("touchend", term, [], [mkTouch(1, term, 18, 202)], lift + 240, false);
    mouseAt("mousedown", term, 18, 202, lift + 245);
    mouseAt("mouseup", term, 18, 202, lift + 246);
    expect(sent.slice(atStop)).toEqual([press(3, 13), release(3, 13)]);
  });
});

describe("a page hidden during a touch", () => {
  const hide = (): void => {
    vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
  };

  it("just before a fast lift, coasts nothing once it is shown again", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    for (let k = 1; k <= 4; k++) {
      move(term, { x: 16, y: 600 - 2 * k * CELL_H }, 1000 + 16 * k);
    }
    const atHide = sent.length;
    hide();
    end(term, { x: 16, y: 600 - 8 * CELL_H }, 1068);
    vi.restoreAllMocks();
    runFrames(1084, 1068 + 20 * TAU_MS);
    expect(sent).toHaveLength(atHide);
    expect(frames.size).toBe(0);
  });

  it("whose lift is never heard, lets go of the touched row and takes the next swipe", () => {
    track();
    const term = document.createElement("div");
    const span = document.createElement("span");
    term.append(span);
    const removed = vi.spyOn(span, "removeEventListener");
    const { sent } = setup(term);
    start(span, { x: 16, y: 600 }, 1000);
    move(span, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    hide();
    expect(removed.mock.calls.map((c) => c[0])).toEqual(["touchmove", "touchend", "touchcancel"]);
    vi.restoreAllMocks();
    start(term, { x: 16, y: 600 }, 3000);
    move(term, { x: 16, y: 600 - CELL_H }, 3016);
    expect(sent).toEqual(Array<string>(3).fill(wheel(65, 3, 38)));
  });
});

describe("a terminal in a same-origin iframe, controlled from the parent", () => {
  // `originAfter`: how much later than this page's the iframe's time origin is.
  async function framed(originAfter?: number): Promise<{
    win: Window & typeof globalThis;
    term: HTMLElement;
    span: HTMLElement;
    sent: string[];
  }> {
    const iframe = document.createElement("iframe");
    document.body.append(iframe);
    onTestFinished(() => {
      iframe.remove();
    });
    await new Promise((r) => setTimeout(r, 0));
    const win = iframe.contentWindow as Window & typeof globalThis;
    if (originAfter !== undefined) {
      Object.defineProperty(win.performance, "timeOrigin", {
        value: performance.timeOrigin + originAfter,
      });
    }
    const term = win.document.createElement("div");
    const span = win.document.createElement("span");
    term.append(span);
    win.document.body.append(term);
    const { sent } = setup(term);
    return { win, term, span, sent };
  }
  const childTouch = (
    win: Window & typeof globalThis,
    type: "touchstart" | "touchmove" | "touchend",
    target: HTMLElement,
    y: number,
    t: number,
  ): TouchEvent => {
    const p = new win.Touch({ identifier: 1, target, clientX: 16, clientY: y });
    const ev = new win.TouchEvent(type, {
      bubbles: true,
      cancelable: true,
      touches: type === "touchend" ? [] : [p],
      changedTouches: [p],
    });
    Object.defineProperty(ev, "timeStamp", { value: t });
    now = t;
    target.dispatchEvent(ev);
    return ev;
  };

  it("takes a swipe on a row", async () => {
    track();
    const { win, span, sent } = await framed();
    childTouch(win, "touchstart", span, 600, 1000);
    expect(childTouch(win, "touchmove", span, 600 - 2 * CELL_H, 1016).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(2);
  });

  it("follows a lift on a row the program repainted away", async () => {
    track();
    const { win, term, span, sent } = await framed();
    childTouch(win, "touchstart", span, 600, 1000);
    childTouch(win, "touchmove", span, 600 - 2 * CELL_H, 1016);
    term.replaceChildren(win.document.createElement("span"));
    childTouch(win, "touchmove", span, 600 - 6 * CELL_H, 1032);
    childTouch(win, "touchend", span, 600 - 6 * CELL_H, 1034);
    expect(sent).toHaveLength(6);
    expect(frames.size).toBe(1);
  });

  it("coasts a fling over frames on its own clock, though its touches carry the iframe's", async () => {
    track();
    const { win, span, sent } = await framed(5000);
    childTouch(win, "touchstart", span, 600, 1000);
    for (let k = 1; k <= 4; k++) {
      childTouch(win, "touchmove", span, 600 - 2 * k * CELL_H, 1000 + 16 * k);
    }
    childTouch(win, "touchend", span, 600 - 8 * CELL_H, 1068);
    const atLift = sent.length;
    frame(6068 + 16);
    const first = sent.length - atLift;
    runFrames(6068 + 32, 6068 + 20 * TAU_MS);
    expect(first).toBeLessThan(sent.length - atLift);
    expect(first).toBeGreaterThan(0);
  });
});

describe("a tap with tracking off, then a session switch", () => {
  // The host's link handler sits on a wrapper around the terminal, as a page's would.
  function linked(): {
    term: HTMLElement;
    row: HTMLElement;
    link: HTMLElement;
    mouse: MouseController;
    opened: () => number;
  } {
    const wrap = document.createElement("div");
    const term = document.createElement("div");
    const row = document.createElement("span");
    const link = document.createElement("a");
    link.className = "term-link";
    term.append(row, link);
    wrap.append(term);
    let opened = 0;
    wrap.addEventListener("click", (e) => {
      if (e.target === link && !e.defaultPrevented) {
        opened++;
      }
    });
    const { mouse } = setup(term);
    return { term, row, link, mouse, opened: () => opened };
  }
  const tap = (target: HTMLElement, link: HTMLElement, t: number): MouseEvent[] => {
    start(target, { x: 16, y: 200 }, t);
    end(target, { x: 16, y: 200 }, t + 40);
    return (["mousedown", "mouseup", "click"] as const).map((type) =>
      mouseAt(type, link, 16, 200, t + 41),
    );
  };

  it("leaves the next tap's click on a link at the same point to the host", () => {
    const { link, mouse, opened } = linked();
    tap(link, link, 1000);
    mouse.disarmGesture();
    const trio = tap(link, link, 1200);
    expect(trio.map((e) => e.defaultPrevented)).toEqual([false, false, false]);
    expect(opened()).toBe(2);
  });

  it("whose row was repainted away before its lift, leaves a tap there after its window to the host", () => {
    const { term, row, link, mouse, opened } = linked();
    start(row, { x: 16, y: 200 }, 1000);
    term.replaceChildren(link);
    end(row, { x: 16, y: 200 }, 1040);
    mouse.disarmGesture();
    const trio = tap(link, link, 2100);
    expect(trio.map((e) => e.defaultPrevented)).toEqual([false, false, false]);
    expect(opened()).toBe(1);
  });
});

describe("a pen on a browser without sourceCapabilities", () => {
  const penTap = (term: HTMLElement, x: number, y: number, t: number): MouseEvent => {
    const pen = (type: string): void => {
      term.dispatchEvent(
        new PointerEvent(type, { pointerType: "pen", clientX: x, clientY: y, bubbles: true }),
      );
    };
    pen("pointerdown");
    mouseAt("mousedown", term, x, y, t, "unknown");
    pen("pointerup");
    mouseAt("mouseup", term, x, y, t + 1, "unknown");
    return mouseAt("click", term, x, y, t + 2, "unknown");
  };

  it("that sends no touch events, taps beside a stopping touch's open guard and is reported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    const click = penTap(term, 18, 202, lift + 200);
    expect(sent.slice(atStop)).toEqual([press(3, 13), release(3, 13)]);
    expect(click.defaultPrevented).toBe(false);
  });

  it("that sends no touch events, stops a touch fling with its press", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    penTap(term, 200, 40, lift + 20);
    const atPress = sent.length;
    runFrames(lift + 32, lift + 20 * TAU_MS);
    expect(sent.slice(atPress - 2)).toEqual([press(26, 3), release(26, 3)]);
  });

  it("whose tap stops a fling reaches the program as no press and its click is stopped", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    const pen = (type: string): void => {
      term.dispatchEvent(
        new PointerEvent(type, { pointerType: "pen", clientX: 16, clientY: 200, bubbles: true }),
      );
    };
    pen("pointerdown");
    start(term, { x: 16, y: 200 }, lift + 20);
    pen("pointerup");
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 60, false);
    mouseAt("mousedown", term, 16, 200, lift + 61, "unknown");
    mouseAt("mouseup", term, 16, 200, lift + 62, "unknown");
    const click = mouseAt("click", term, 16, 200, lift + 63, "unknown");
    expect(sent.slice(atStop)).toEqual([]);
    expect(click.defaultPrevented).toBe(true);
  });
});

describe("a touch's compatibility events belong to the touch, across a session switch", () => {
  // A host link handler on a wrapper, and a link that keeps its mouseup to itself.
  function linked(): {
    term: HTMLElement;
    link: HTMLElement;
    sent: string[];
    mouse: MouseController;
    opened: () => number;
  } {
    const wrap = document.createElement("div");
    const term = document.createElement("div");
    const link = document.createElement("a");
    link.className = "term-link";
    term.append(link);
    wrap.append(term);
    link.addEventListener("mouseup", (e) => {
      e.stopPropagation();
    });
    let opened = 0;
    wrap.addEventListener("click", (e) => {
      if (e.target === link && !e.defaultPrevented) {
        opened++;
      }
    });
    const { sent, mouse } = setup(term);
    return { term, link, sent, mouse, opened: () => opened };
  }
  const trio = (target: HTMLElement, x: number, y: number, t: number): MouseEvent[] =>
    (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, target, x, y, t + i, "unknown"),
    );

  it("a tap lifted just before the switch sends neither session its press, release or click", () => {
    track(1000);
    const { link, sent, mouse, opened } = linked();
    start(link, { x: 16, y: 200 }, 1000);
    end(link, { x: 16, y: 200 }, 1040);
    mouse.disarmGesture();
    track(1000);
    const [, , click] = trio(link, 16, 200, 1045);
    expect([sent, click?.defaultPrevented, opened()]).toEqual([[], true, 0]);
  });

  it("a stopping touch's click is stopped even when a child kept its mouseup to itself", () => {
    track(1000);
    const { term, link, sent, opened } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(link, { x: 16, y: 200 }, lift + 20);
    fire("touchend", link, [], [mkTouch(1, link, 16, 200)], lift + 40, false);
    const [, , click] = trio(link, 16, 200, lift + 45);
    expect([sent.length, click?.defaultPrevented, opened()]).toEqual([atStop, true, 0]);
  });

  it("a fresh tap ending far from a stopping touch leaves the stopper's late press and release unreported", () => {
    track(1000);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = sent.length;
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    start(term, { x: 200, y: 40 }, lift + 42);
    end(term, { x: 200, y: 40 }, lift + 80);
    mouseAt("mousedown", term, 16, 200, lift + 90);
    mouseAt("mouseup", term, 16, 200, lift + 91);
    expect(sent).toHaveLength(atStop);
  });

  it("a fresh tap at a stopping touch's point, tracking off, keeps its own click on the link", () => {
    track(1000);
    const { term, link, opened } = linked();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(link, { x: 16, y: 200 }, lift + 20);
    fire("touchend", link, [], [mkTouch(1, link, 16, 200)], lift + 40, false);
    modes.applySnapshot(POWER_ON_MODES);
    start(link, { x: 16, y: 200 }, lift + 200);
    end(link, { x: 16, y: 200 }, lift + 240);
    mouseAt("mousedown", link, 16, 200, lift + 245);
    mouseAt("mouseup", term, 16, 200, lift + 246);
    const click = mouseAt("click", link, 16, 200, lift + 247);
    expect([click.defaultPrevented, opened()]).toEqual([false, 1]);
  });

  it("a finger down at the switch is the terminal's at its pointerup and its touchend", () => {
    track(1000);
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    mouse.disarmGesture();
    const up = new PointerEvent("pointerup", { pointerType: "touch", clientX: 16, clientY: 200 });
    expect(mouse.touchOwned(up)).toBe(true);
    const lift = fire("touchend", term, [], [mkTouch(1, term, 16, 200)], 1040, false);
    expect(mouse.touchOwned(lift)).toBe(true);
  });

  it("an ordinary tap is not the terminal's at its pointerup or its touchend", () => {
    track(1000);
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    const up = new PointerEvent("pointerup", { pointerType: "touch", clientX: 16, clientY: 200 });
    expect(mouse.touchOwned(up)).toBe(false);
    const lift = fire("touchend", term, [], [mkTouch(1, term, 16, 200)], 1040, false);
    expect(mouse.touchOwned(lift)).toBe(false);
  });

  it("a stopping touch held still past a long press is the terminal's at its uncancelable touchend", () => {
    track(1000);
    const { term, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(term, { x: 16, y: 200 }, lift + 20);
    const ev = fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 620, false);
    expect(mouse.touchOwned(ev)).toBe(true);
  });
});

describe("a swipe outlives no change to what its reports describe", () => {
  // The renderer's grid and cell, which a rotation, zoom or font change moves.
  function geometrySetup(): {
    term: HTMLElement;
    sent: string[];
    cell: { width: number; height: number };
    grid: { cols: number; rows: number };
  } {
    const term = document.createElement("div");
    const sent: string[] = [];
    const cell = { width: 8, height: CELL_H };
    const grid = { cols: 80, rows: 40 };
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => {
          sent.push(d);
          return true;
        },
        sendReportBatch: (d) => {
          sent.push(...splitReports(d));
          return true;
        },
        cellSize: () => ({ ...cell }),
        gridSize: () => ({ ...grid }),
        termElement: () => term,
      }),
    );
    return { term, sent, cell, grid };
  }

  // A fast six-step flick at column 75 (x 596 over 8 px cells), lifted at 1100.
  function flickAtColumn75(term: HTMLElement): void {
    start(term, { x: 596, y: 600 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 596, y: 600 - 32 * k }, 1000 + 16 * k);
    }
    end(term, { x: 596, y: 600 - 192 }, 1100);
  }

  it("a change from mode 1002 to 1003 inside the first payload of a 20-row move sends no more", () => {
    track(1002);
    const term = document.createElement("div");
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          sent.push(d);
          if (sent.length === 1) {
            track(1003);
          }
          return true;
        },
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 600 });
    move(term, { x: 16, y: 600 - 20 * CELL_H });
    expect(sent).toHaveLength(1);
  });

  it("a change from mode 1002 to 1003 before the next frame ends the fling", () => {
    track(1002);
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    const atLift = sent.length;
    track(1003);
    runFrames(lift + 16, lift + 20 * TAU_MS);
    expect(sent).toHaveLength(atLift);
    expect(frames.size).toBe(0);
  });

  it("a grid that narrows from 80 to 40 columns ends a fling launched at column 75", () => {
    track();
    const g = geometrySetup();
    flickAtColumn75(g.term);
    frame(1116);
    const before = g.sent.length;
    expect(before).toBeGreaterThan(12);
    expect(new Set(g.sent)).toEqual(new Set([wheel(65, 75, 40)]));
    g.grid.cols = 40;
    runFrames(1132, 1100 + 20 * TAU_MS);
    expect(g.sent).toHaveLength(before);
    expect(frames.size).toBe(0);
  });

  it("a row height that doubles mid-drag sends nothing more for that finger", () => {
    track();
    const g = geometrySetup();
    start(g.term, { x: 16, y: 600 }, 1000);
    move(g.term, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    expect(g.sent).toHaveLength(2);
    g.cell.height = 2 * CELL_H;
    move(g.term, { x: 16, y: 600 - 6 * CELL_H }, 1032);
    end(g.term, { x: 16, y: 600 - 6 * CELL_H }, 1036);
    runFrames(1052, 1036 + 20 * TAU_MS);
    expect(g.sent).toHaveLength(2);
    expect(frames.size).toBe(0);
  });

  it("a grid and cell read again unchanged keep the fling going", () => {
    track();
    const g = geometrySetup();
    flickAtColumn75(g.term);
    frame(1116);
    const before = g.sent.length;
    g.grid.cols = 80;
    g.cell.height = CELL_H;
    runFrames(1132, 1100 + 20 * TAU_MS);
    expect(g.sent.length).toBeGreaterThan(before);
  });
});

describe("the page hiding or its window losing focus", () => {
  const hover = `${ESC}[<35;11;3M`;
  const hoverAt = (term: HTMLElement): void => {
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
  };
  // Returns the visibility spy, so a test shows the page again without
  // restoring the clock spy.
  const hide = (): { mockRestore(): void } => {
    const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    return vis;
  };

  it("a hover queued before the page hides is not sent at its frame", () => {
    track(1003);
    const { term, sent } = setup();
    hoverAt(term);
    hide();
    frame(5000);
    expect(sent).toEqual([]);
  });

  it("a hover delivered before the page hides is sent again in the same cell once it shows", () => {
    track(1003);
    const { term, sent } = setup();
    hoverAt(term);
    frame(5000);
    hide().mockRestore();
    hoverAt(term);
    frame(5016);
    expect(sent).toEqual([hover, hover]);
  });

  it("a fling stops when its window loses focus", () => {
    track();
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atBlur = sent.length;
    window.dispatchEvent(new FocusEvent("blur"));
    runFrames(lift + 32, lift + 20 * TAU_MS);
    expect(sent).toHaveLength(atBlur);
    expect(frames.size).toBe(0);
  });

  it("a fling stops at pagehide", () => {
    track();
    const { term, sent } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const atHide = sent.length;
    window.dispatchEvent(new PageTransitionEvent("pagehide", { persisted: true }));
    runFrames(lift + 32, lift + 20 * TAU_MS);
    expect(sent).toHaveLength(atHide);
    expect(frames.size).toBe(0);
  });

  it("a fresh finger beside one held down across a hide is no swipe", () => {
    track();
    const { term, sent } = setup();
    touchEvent("touchstart", term, [{ x: 16, y: 600, id: 1 }], undefined, 1000);
    hide().mockRestore();
    const both = (y: number): Pt[] => [
      { x: 16, y: 600, id: 1 },
      { x: 200, y, id: 2 },
    ];
    touchEvent("touchstart", term, both(600), [{ x: 200, y: 600, id: 2 }], 3000);
    touchEvent("touchmove", term, both(600 - 3 * CELL_H), undefined, 3016);
    expect(sent).toEqual([]);
  });
});

describe("a tap with tracking off keeps its click", () => {
  // Down at (16, 200), `between` while it is down, then its pointerup, its
  // uncancelable touchend and the browser's press, release and click.
  function tap(between: () => void): { owned: boolean; prevented: boolean[] } {
    track(0);
    const { term, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    between();
    const up = new PointerEvent("pointerup", { pointerType: "touch", clientX: 16, clientY: 200 });
    const owned = mouse.touchOwned(up);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], 1040, false);
    const prevented = (["mousedown", "mouseup", "click"] as const).map(
      (type, i) => mouseAt(type, term, 16, 200, 1041 + i, "unknown").defaultPrevented,
    );
    return { owned, prevented };
  }
  const kept = { owned: false, prevented: [false, false, false] };

  it("across a reconnect that makes the modes unknown, then known again", () => {
    expect(
      tap(() => {
        modes.setKnown(false);
        modes.setKnown(true);
      }),
    ).toEqual(kept);
  });

  it("across its window losing focus", () => {
    expect(
      tap(() => {
        window.dispatchEvent(new FocusEvent("blur"));
      }),
    ).toEqual(kept);
  });

  it("across the page hiding and showing again", () => {
    expect(
      tap(() => {
        const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
        document.dispatchEvent(new Event("visibilitychange"));
        vis.mockRestore();
      }),
    ).toEqual(kept);
  });
});

describe("a host callback that switches session inside a report", () => {
  function reentrant(): { term: HTMLElement; sent: string[] } {
    const term = document.createElement("div");
    const sent: string[] = [];
    let mouse: MouseController | null = null;
    mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => {
          sent.push(d);
          if (sent.length === 1) {
            mouse?.disarmGesture();
          }
          return true;
        },
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    return { term, sent };
  }

  it("inside a hover's report, leaves the next session's first hover in that cell reported", () => {
    track(1003);
    const { term, sent } = reentrant();
    const hoverAt = (): void => {
      term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
    };
    hoverAt();
    frame(5000);
    hoverAt();
    frame(5016);
    expect(sent).toEqual([`${ESC}[<35;11;3M`, `${ESC}[<35;11;3M`]);
  });

  it("inside a press's report, sends the next session no release", () => {
    track(1000);
    const { term, sent } = reentrant();
    physicalClick(term, 16, 200, 1000);
    expect(sent).toEqual([press(3, 13)]);
  });
});

describe("a tap's compatibility events after the page replaced the terminal under it", () => {
  // Two terminals on their own wrappers in the page, each with a link the host opens on click.
  function pair(): {
    a: { wrap: HTMLElement; term: HTMLElement; mouse: MouseController };
    b: { term: HTMLElement; sent: string[]; link: HTMLElement; opened: () => number };
  } {
    const mk = (): { wrap: HTMLElement; term: HTMLElement } => {
      const wrap = document.createElement("div");
      const term = document.createElement("div");
      term.style.height = "400px";
      wrap.append(term);
      document.body.append(wrap);
      onTestFinished(() => {
        wrap.remove();
      });
      return { wrap, term };
    };
    const b = mk();
    const link = document.createElement("a");
    link.className = "term-link";
    b.term.append(link);
    let opened = 0;
    b.wrap.addEventListener("click", (e) => {
      if (e.target === link && !e.defaultPrevented) {
        opened++;
      }
    });
    const bCtl = setup(b.term);
    b.wrap.style.display = "none";
    const a = mk();
    const aCtl = setup(a.term);
    return {
      a: { ...a, mouse: aCtl.mouse },
      b: { term: b.term, sent: bCtl.sent, link, opened: () => opened },
    };
  }
  const trio = (target: HTMLElement, t: number): MouseEvent[] =>
    (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, target, 16, 200, t + i, "touch"),
    );

  it("hidden in the tap's end and another terminal shown there, reports nothing to that terminal and opens none of its links", () => {
    track(1000);
    const { a, b } = pair();
    a.term.addEventListener("touchend", () => {
      a.wrap.style.display = "none";
      (b.term.parentElement as HTMLElement).style.display = "";
      a.mouse.disarmGesture();
    });
    start(a.term, { x: 16, y: 200 }, 1000);
    end(a.term, { x: 16, y: 200 }, 1040);
    const [, , click] = trio(b.link, 1045);
    expect([b.sent, click?.defaultPrevented, b.opened()]).toEqual([[], true, 0]);
  });

  it("disposed in the tap's end and another terminal shown there, reports nothing to that terminal and opens none of its links", () => {
    track(1000);
    const { a, b } = pair();
    a.term.addEventListener("touchend", () => {
      a.mouse.dispose();
      a.wrap.remove();
      (b.term.parentElement as HTMLElement).style.display = "";
    });
    start(a.term, { x: 16, y: 200 }, 1000);
    end(a.term, { x: 16, y: 200 }, 1040);
    const [, , click] = trio(b.link, 1045);
    expect([b.sent, click?.defaultPrevented, b.opened()]).toEqual([[], true, 0]);
  });

  it("a later tap on the shown terminal, past the window, is its own again", () => {
    track(1000);
    const { a, b } = pair();
    a.term.addEventListener("touchend", () => {
      a.mouse.dispose();
      a.wrap.remove();
      (b.term.parentElement as HTMLElement).style.display = "";
    });
    const t0 = 1000;
    start(a.term, { x: 16, y: 200 }, t0);
    end(a.term, { x: 16, y: 200 }, t0 + 40);
    start(b.link, { x: 16, y: 200 }, t0 + 2000);
    end(b.link, { x: 16, y: 200 }, t0 + 2040);
    const [, , click] = trio(b.link, t0 + 2045);
    expect([click?.defaultPrevented, b.opened()]).toEqual([false, 1]);
  });
});

describe("a stopping touch's press whose child dispatches its own release", () => {
  it("reports no press, so no button is left down", () => {
    track(1000);
    const term = document.createElement("div");
    const kid = document.createElement("span");
    term.append(kid);
    kid.addEventListener("mousedown", () => {
      mouseAt("mouseup", kid, 16, 200, 2000, "physical");
    });
    const { sent } = setup(term);
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    start(term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
    const atStop = sent.length;
    mouseAt("mousedown", kid, 16, 200, lift + 45, "touch");
    expect(sent.slice(atStop)).toEqual([]);
  });
});

describe("a tap whose end the terminal missed", () => {
  it("lets go of its row once its compatibility events show it lifted", () => {
    track(1000);
    const term = document.createElement("div");
    const row = document.createElement("span");
    term.append(row);
    const removed = vi.spyOn(row, "removeEventListener");
    setup(term);
    start(row, { x: 16, y: 200 }, 1000);
    term.replaceChildren();
    for (const type of ["mousedown", "mouseup", "click"] as const) {
      mouseAt(type, term, 16, 200, 1100, "touch");
    }
    const touchTypes = removed.mock.calls.map((c) => c[0]).filter((t) => t.startsWith("touch"));
    expect(touchTypes).toEqual(["touchmove", "touchend", "touchcancel"]);
  });
});

describe("a swipe the terminal took", () => {
  it("is the terminal's at its touchend, so a host opens no menu for it", () => {
    track();
    const { term, mouse } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 591 }, 1100);
    const lift = fire("touchend", term, [], [mkTouch(1, term, 16, 591)], 1600);
    expect(mouse.touchOwned(lift)).toBe(true);
  });

  it("is the terminal's at its pointerup", () => {
    track();
    const { term, mouse } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 591 }, 1100);
    // The browser fires a touch's pointerup before its touchend.
    const up = new PointerEvent("pointerup", { pointerType: "touch", clientX: 16, clientY: 591 });
    Object.defineProperty(up, "timeStamp", { value: 1600 });
    expect(mouse.touchOwned(up)).toBe(true);
    end(term, { x: 16, y: 591 }, 1600);
  });
});

describe("a fling the page stops being able to show", () => {
  const stopsWith = (cause: (mouse: MouseController, term: HTMLElement) => void): number => {
    track();
    const { term, sent, mouse } = setup();
    const { lift } = flick(term, 1000, 6, 2);
    frame(lift + 16);
    const at = sent.length;
    cause(mouse, term);
    runFrames(lift + 32, lift + 20 * TAU_MS);
    return sent.length - at + frames.size;
  };

  it("stops when the host says another control took the terminal's focus", () => {
    expect(stopsWith((m) => m.interruptGesture())).toBe(0);
  });

  it("stops when the page freezes", () => {
    expect(stopsWith(() => document.dispatchEvent(new Event("freeze")))).toBe(0);
  });

  it("stops when the page is shown again from the back-forward cache", () => {
    expect(
      stopsWith(() =>
        window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true })),
      ),
    ).toBe(0);
  });

  it("keeps going on a pageshow that is no restore", () => {
    expect(
      stopsWith(() =>
        window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: false })),
      ),
    ).toBeGreaterThan(0);
  });
});

describe("a drag whose touch pointer another control captures", () => {
  it("sends nothing more after the capture moves away", () => {
    track();
    const { term, sent } = setup();
    const ptr = (type: string): void => {
      term.dispatchEvent(
        new PointerEvent(type, { pointerType: "touch", pointerId: 7, bubbles: true }),
      );
    };
    ptr("pointerdown");
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    const at = sent.length;
    ptr("lostpointercapture");
    move(term, { x: 16, y: 600 - 6 * CELL_H }, 1032);
    expect(sent).toHaveLength(at);
  });

  it("keeps its fling when the capture ends at its own pointerup", () => {
    track();
    const { term, sent } = setup();
    start(term, { x: 16, y: 600 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 16, y: 600 - 32 * k }, 1000 + 16 * k);
    }
    const ptr = (type: string): void => {
      term.dispatchEvent(
        new PointerEvent(type, { pointerType: "touch", pointerId: 7, bubbles: true }),
      );
    };
    ptr("pointerdown");
    ptr("pointerup");
    end(term, { x: 16, y: 408 }, 1100);
    ptr("lostpointercapture");
    const at = sent.length;
    runFrames(1116, 1200);
    expect(sent.length).toBeGreaterThan(at);
  });
});

describe("a controller given only the four mode readers", () => {
  it("drops a hover queued before the page hides", () => {
    track(1003);
    const term = document.createElement("div");
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes: {
          getMouseMode: () => modes.getMouseMode(),
          isMouseSGR: () => modes.isMouseSGR(),
          isMousePixels: () => modes.isMousePixels(),
          isKnown: () => modes.isKnown(),
        },
        sendReport: (d) => sent.push(d) > 0,
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 80, clientY: 40, bubbles: true }));
    const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    vis.mockRestore();
    frame(5000);
    expect(sent).toEqual([]);
  });
});

describe("a grid that changes and changes back between two frames", () => {
  it("ends a fling launched under the first grid", () => {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    const renderer = createEngineFixture().engine.renderer;
    renderer.handleGrid({ type: "grid", cols: 80, rows: 40 });
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => sent.push(d) > 0,
        sendReportBatch: (d) => sent.push(...splitReports(d)) > 0,
        cellSize: () => ({ width: 8, height: CELL_H }),
        gridSize: () => renderer.gridSize(),
        layoutRevision: () => renderer.layoutRevision?.() ?? 0,
        termElement: () => term,
      }),
    );
    start(term, { x: 596, y: 600 }, 1000);
    for (let k = 1; k <= 6; k++) {
      move(term, { x: 596, y: 600 - 32 * k }, 1000 + 16 * k);
    }
    end(term, { x: 596, y: 408 }, 1100);
    frame(1116);
    const before = sent.length;
    renderer.handleGrid({ type: "grid", cols: 40, rows: 40 });
    renderer.handleGrid({ type: "grid", cols: 80, rows: 40 });
    runFrames(1132, 1100 + 20 * TAU_MS);
    expect(sent).toHaveLength(before);
  });
});

describe("a pressed button and the program that saw the press", () => {
  it("a program that stops and starts tracking between press and release gets no release", () => {
    track(1002);
    const { term, sent } = setup();
    mouseAt("mousedown", term, 16, 200, 1000, "physical");
    modes.applySnapshot(POWER_ON_MODES);
    track(1002);
    mouseAt("mouseup", term, 16, 200, 1010, "physical");
    expect(sent).toEqual([press(3, 13)]);
  });

  it("a release whose report switches session and presses the button again keeps that new press", () => {
    track(1002);
    const term = document.createElement("div");
    const sent: string[] = [];
    let mouse: MouseController | null = null;
    mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => {
          sent.push(d);
          if (d === release(3, 13)) {
            mouse?.disarmGesture();
            mouseAt("mousedown", term, 16, 300, 1020, "physical");
          }
          return true;
        },
        sendReportBatch: () => true,
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
      }),
    );
    mouseAt("mousedown", term, 16, 200, 1000, "physical");
    mouseAt("mouseup", term, 16, 200, 1010, "physical");
    mouseAt("mouseup", term, 16, 300, 1030, "physical");
    expect(sent).toEqual([press(3, 13), release(3, 13), press(3, 19), release(3, 19)]);
  });
});

describe("a host callback inside a fling's payload", () => {
  it("that wheels a physical mouse there sends no more of that frame's payloads", () => {
    track();
    const term = document.createElement("div");
    const payloads: string[] = [];
    let armed = false;
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          payloads.push(d);
          if (armed) {
            armed = false;
            term.dispatchEvent(
              new WheelEvent("wheel", { deltaY: 10, clientX: 16, clientY: 200, bubbles: true }),
            );
          }
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    const { lift } = flick(term, 1000, 6, 2);
    const atLift = payloads.length;
    armed = true;
    frame(lift + 16);
    runFrames(lift + 32, lift + 20 * TAU_MS);
    expect(payloads.length - atLift).toBe(1);
  });
});

describe("a host callback inside the last frame of a drain", () => {
  const interrupts: Record<string, (term: HTMLElement, mouse: MouseController) => void> = {
    "wheels a physical mouse there": (term) => {
      term.dispatchEvent(
        new WheelEvent("wheel", { deltaY: -10, clientX: 16, clientY: 200, bubbles: true }),
      );
    },
    "says another control took the terminal's focus": (_term, mouse) => {
      mouse.interruptGesture();
    },
    "blurs the window": () => {
      window.dispatchEvent(new FocusEvent("blur"));
    },
  };

  it.each(Object.keys(interrupts))("that %s sends no more of that frame's payloads", (name) => {
    track();
    const term = document.createElement("div");
    const payloads: string[] = [];
    let armed = false;
    const mouse: MouseController = registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          payloads.push(d);
          if (armed) {
            armed = false;
            interrupts[name]?.(term, mouse);
          }
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    // 1400 rows at four reports a payload: 120 payloads with the move, 120 with
    // the still lift 500 ms on, and the last 110 in the frame 480 ms after it.
    start(term, { x: 16, y: 3000 }, 1000);
    move(term, { x: 16, y: 1600 }, 1016);
    end(term, { x: 16, y: 1600 }, 1516);
    expect(payloads).toHaveLength(240);
    armed = true;
    frame(1996);
    runFrames(2012, 2012 + 16 * 40);
    expect(payloads).toHaveLength(241);
  });
});

describe("a payload sender that throws", () => {
  it("leaves a later swipe on the same terminal the reports a fresh terminal sends", () => {
    track();
    let armed = false;
    const terminal = (): { term: HTMLElement; payloads: string[] } => {
      const term = document.createElement("div");
      const payloads: string[] = [];
      registerForDispose(
        createMouseController({
          modes,
          sendReport: () => true,
          sendReportBatch: (d) => {
            if (armed) {
              armed = false;
              throw new Error("sender failed");
            }
            payloads.push(d);
            return true;
          },
          cellSize: () => ({ width: 8, height: 1 }),
          termElement: () => term,
        }),
      );
      return { term, payloads };
    };
    const { term, payloads } = terminal();
    // As above: 240 payloads by the lift, the rest in the frame 480 ms after it,
    // whose first payload throws out to the frame's caller.
    start(term, { x: 16, y: 3000 }, 1000);
    move(term, { x: 16, y: 1600 }, 1016);
    end(term, { x: 16, y: 1600 }, 1516);
    expect(payloads).toHaveLength(240);
    armed = true;
    expect(() => {
      frame(1996);
    }).toThrow("sender failed");
    runFrames(2012, 2012 + 16 * 40);
    const before = payloads.length;
    start(term, { x: 16, y: 600 }, 5000);
    move(term, { x: 16, y: 560 }, 5016);
    end(term, { x: 16, y: 560 }, 5520);
    const fresh = terminal();
    start(fresh.term, { x: 16, y: 600 }, 9000);
    move(fresh.term, { x: 16, y: 560 }, 9016);
    end(fresh.term, { x: 16, y: 560 }, 9520);
    expect(fresh.payloads.length).toBeGreaterThan(0);
    expect(payloads.slice(before)).toEqual(fresh.payloads);
  });
});

describe("a payload sender that stalls", () => {
  const allowed = (times: readonly number[]): boolean =>
    bucketHolds(times.map((t, i) => ({ t, n: i + 1 })));

  it("480 ms in its first payload sends no payload the allowance has not refilled for", () => {
    track();
    const term = document.createElement("div");
    const times: number[] = [];
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          times.push(now);
          sent.push(...splitReports(d));
          if (times.length === 1) {
            now += 480;
          }
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 3000 }, 1000);
    move(term, { x: 16, y: 1800 }, 1016);
    runFrames(1512, 1512 + 16 * 400);
    expect(allowed(times)).toBe(true);
    expect(sent).toEqual(Array<string>(1200).fill(wheel(65, 3, 3001)));
  });
});

describe("the payload allowance meters a payload when it leaves", () => {
  const allowed = (times: readonly number[]): boolean =>
    bucketHolds(times.map((t, i) => ({ t, n: i + 1 })));

  it("context reads that take 9 ms before each payload still let a fling's rows out until it ends", () => {
    track();
    const term = document.createElement("div");
    let stall = false;
    let rows = 0;
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          rows += splitReports(d).length;
          return true;
        },
        cellSize: () => {
          if (stall) {
            now += 9;
          }
          return { width: 8, height: 1 };
        },
        termElement: () => term,
      }),
    );
    const { lift } = flick(term, 1000, 6, 2);
    const atLift = rows;
    stall = true;
    for (let k = 1; frames.size > 0 && k <= 2000; k++) {
      frame(lift + 16 * k);
    }
    expect(frames.size).toBe(0);
    expect(rows).toBeGreaterThan(atLift);
  });

  it("a burst that leaves 8 ms after its charge refills nothing for the step right after it", () => {
    track();
    const term = document.createElement("div");
    const times: number[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: () => {
          if (times.length === 0) {
            now += 8;
          }
          times.push(now);
          return true;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    start(term, { x: 16, y: 3000 }, 1000);
    // 1200 rows: 120 payloads charged at 1016, all leaving at 1024.
    move(term, { x: 16, y: 1800 }, 1016);
    frame(1024);
    runFrames(1040, 1040 + 16 * 400);
    expect(times).toHaveLength(300);
    expect(allowed(times)).toBe(true);
  });

  // A controller at 1 px rows whose batch sender runs `inside` on its first call.
  function sending(inside: (term: HTMLElement, mouse: MouseController) => boolean = () => true): {
    term: HTMLElement;
    times: number[];
    sent: string[];
  } {
    track();
    const term = document.createElement("div");
    const times: number[] = [];
    const sent: string[] = [];
    const mouse: MouseController = registerForDispose(
      createMouseController({
        modes,
        sendReport: () => true,
        sendReportBatch: (d) => {
          const first = times.length === 0;
          if (!first || inside(term, mouse)) {
            times.push(now);
            sent.push(...splitReports(d));
            return true;
          }
          return false;
        },
        cellSize: () => ({ width: 8, height: 1 }),
        termElement: () => term,
      }),
    );
    return { term, times, sent };
  }

  it("a sender interrupted in its first payload leaves the payloads it never sent to the next swipe", () => {
    const { term, times } = sending((_term, mouse) => {
      mouse.interruptGesture();
      return true;
    });
    start(term, { x: 16, y: 3000 }, 1000);
    // 1200 rows: 120 payloads charged at 1016, one of them sent.
    move(term, { x: 16, y: 1800 }, 1016);
    expect(times).toHaveLength(1);
    end(term, { x: 16, y: 1800 }, 1020);
    start(term, { x: 16, y: 3000 }, 1030);
    // 119 payloads left and 7.5 refilled since: the whole burst again.
    move(term, { x: 16, y: 1800 }, 1046);
    expect(times).toHaveLength(121);
    expect(allowed(times)).toBe(true);
  });

  it("payloads a sender refuses are neither charged nor sent again", () => {
    let refuse = true;
    const { term, sent } = sending(() => !refuse);
    start(term, { x: 16, y: 3000 }, 1000);
    // 480 rows: 120 payloads, every one refused.
    move(term, { x: 16, y: 2520 }, 1016);
    refuse = false;
    // 480 more 16 ms on: the whole burst, carrying only these rows.
    move(term, { x: 16, y: 2040 }, 1032);
    expect(sent).toEqual(Array<string>(480).fill(wheel(65, 3, 3001)));
  });

  it("a move a sender dispatches 8 ms into a burst waits behind it, within the allowance", () => {
    const { term, times, sent } = sending((t) => {
      move(t, { x: 16, y: 1700 }, 1024);
      return true;
    });
    start(term, { x: 16, y: 3000 }, 1000);
    // 1200 rows: 120 payloads charged at 1016, the first leaving then, the rest at 1024.
    move(term, { x: 16, y: 1800 }, 1016);
    runFrames(1040, 1040 + 16 * 400);
    expect(allowed(times)).toBe(true);
    expect(sent).toEqual(Array<string>(1300).fill(wheel(65, 3, 3001)));
  });

  it("a reversal a sender dispatches with the allowance to spare goes out after the rows before it", () => {
    const { term, sent } = sending((t) => {
      move(t, { x: 16, y: 2880 }, 1017);
      return true;
    });
    start(term, { x: 16, y: 3000 }, 1000);
    // 160 rows: 40 payloads, then 40 rows back while the first leaves.
    move(term, { x: 16, y: 2840 }, 1016);
    runFrames(1032, 1032 + 16 * 10);
    expect(sent).toEqual([
      ...Array<string>(160).fill(wheel(65, 3, 3001)),
      ...Array<string>(40).fill(wheel(64, 3, 3001)),
    ]);
  });

  function gone(): {
    term: HTMLElement;
    sent: string[];
    remove: () => void;
    restore: () => void;
  } {
    track();
    const term = document.createElement("div");
    const sent: string[] = [];
    const batch = (d: string): boolean => sent.push(...splitReports(d)) > 0;
    const opts: MouseInputHandler & { modes: typeof modes } = {
      modes,
      sendReport: () => true,
      sendReportBatch: batch,
      cellSize: () => ({ width: 8, height: 1 }),
      termElement: () => term,
    };
    registerForDispose(createMouseController(opts));
    return {
      term,
      sent,
      remove: () => {
        delete opts.sendReportBatch;
      },
      restore: () => {
        opts.sendReportBatch = batch;
      },
    };
  }

  it("a batch sender gone for two frames and a reversal mid-drag sends every row, in order, once back", () => {
    const { term, sent, remove, restore } = gone();
    start(term, { x: 16, y: 3000 }, 1000);
    move(term, { x: 16, y: 1800 }, 1016);
    remove();
    frame(1032);
    frame(1048);
    move(term, { x: 16, y: 2000 }, 1056);
    restore();
    runFrames(1072, 1072 + 16 * 400);
    expect(sent).toEqual([
      ...Array<string>(1200).fill(wheel(65, 3, 3001)),
      ...Array<string>(200).fill(wheel(64, 3, 3001)),
    ]);
  });

  it("a batch sender gone while a still lift's rows drain drops them and wants no more frames", () => {
    const { term, sent, remove } = gone();
    start(term, { x: 16, y: 3000 }, 1000);
    move(term, { x: 16, y: 1600 }, 1016);
    end(term, { x: 16, y: 1600 }, 1516);
    remove();
    frame(1532);
    expect([sent.length, frames.size]).toEqual([960, 0]);
  });
});

// A tap at (16, 200) under tracking, `between` after its end, then the
// browser's press, release and click on the terminal.
describe("a tap whose input is interrupted before its mouse events", () => {
  function tap(between: (term: HTMLElement, mouse: MouseController) => void): {
    sent: string[];
    clickStopped: boolean;
  } {
    track(1000);
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    end(term, { x: 16, y: 200 }, 1040);
    between(term, mouse);
    mouseAt("mousedown", term, 16, 200, 1050);
    mouseAt("mouseup", term, 16, 200, 1051);
    const click = mouseAt("click", term, 16, 200, 1052);
    return { sent, clickStopped: click.defaultPrevented };
  }
  const reported = { sent: [press(3, 13), release(3, 13)], clickStopped: false };

  it("by its window losing focus, reports the press and release and keeps the click", () => {
    expect(
      tap(() => {
        window.dispatchEvent(new FocusEvent("blur"));
      }),
    ).toEqual(reported);
  });

  it("by the host saying another control took the terminal's focus, reports the press and release and keeps the click", () => {
    expect(
      tap((_term, mouse) => {
        mouse.interruptGesture();
      }),
    ).toEqual(reported);
  });

  it("by another control taking its pointer capture, reports the press and release and keeps the click", () => {
    expect(
      tap((term) => {
        for (const type of ["pointerdown", "lostpointercapture"]) {
          term.dispatchEvent(
            new PointerEvent(type, { pointerType: "touch", pointerId: 7, bubbles: true }),
          );
        }
      }),
    ).toEqual(reported);
  });

  it("by the page hiding, reports nothing and stops the click", () => {
    expect(
      tap(() => {
        const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
        document.dispatchEvent(new Event("visibilitychange"));
        vis.mockRestore();
      }),
    ).toEqual({ sent: [], clickStopped: true });
  });
});

describe("a terminal inside a shadow root", () => {
  function mount(mode: ShadowRootMode): { term: HTMLElement; sent: string[] } {
    const host = document.createElement("div");
    document.body.append(host);
    onTestFinished(() => {
      host.remove();
    });
    const root = host.attachShadow({ mode });
    const term = document.createElement("div");
    term.style.height = "400px";
    root.append(term);
    return { term, sent: setup(term).sent };
  }

  it.each(["open", "closed"] as const)(
    "%s: a tap that stops a fling, its end uncancelable, reports no press and its click is stopped",
    (mode) => {
      track(1000);
      const { term, sent } = mount(mode);
      const { lift } = flick(term, 1000, 6, 2);
      frame(lift + 16);
      const atStop = sent.length;
      start(term, { x: 16, y: 200 }, lift + 20);
      fire("touchend", term, [], [mkTouch(1, term, 16, 200)], lift + 40, false);
      mouseAt("mousedown", term, 16, 200, lift + 45);
      mouseAt("mouseup", term, 16, 200, lift + 46);
      const click = mouseAt("click", term, 16, 200, lift + 47);
      expect([sent.length - atStop, click.defaultPrevented]).toEqual([0, true]);
    },
  );

  it.each(["open", "closed"] as const)(
    "%s: a plain tap reports its press and release and keeps its click",
    (mode) => {
      track(1000);
      const { term, sent } = mount(mode);
      start(term, { x: 16, y: 200 }, 1000);
      end(term, { x: 16, y: 200 }, 1040);
      mouseAt("mousedown", term, 16, 200, 1045);
      mouseAt("mouseup", term, 16, 200, 1046);
      const click = mouseAt("click", term, 16, 200, 1047);
      expect([sent.length, click.defaultPrevented]).toEqual([2, false]);
    },
  );
});

describe("a document's terminals and their touches' mouse events", () => {
  // Two terminals shown side by side in the page, each with a link at (16, 200).
  function two(): {
    a: { term: HTMLElement; row: HTMLElement; sent: string[]; mouse: MouseController };
    b: { term: HTMLElement; link: HTMLElement; sent: string[]; opened: () => number };
  } {
    const mk = (): HTMLElement => {
      const term = document.createElement("div");
      term.style.height = "400px";
      document.body.append(term);
      onTestFinished(() => {
        term.remove();
      });
      return term;
    };
    const aTerm = mk();
    const row = document.createElement("span");
    aTerm.append(row);
    const bTerm = mk();
    const link = document.createElement("a");
    bTerm.append(link);
    let opened = 0;
    bTerm.addEventListener("click", (e) => {
      if (e.target === link && !e.defaultPrevented) {
        opened++;
      }
    });
    const a = setup(aTerm);
    const b = setup(bTerm);
    return {
      a: { term: aTerm, row, sent: a.sent, mouse: a.mouse },
      b: { term: bTerm, link, sent: b.sent, opened: () => opened },
    };
  }
  const trio = (target: HTMLElement, x: number, y: number, t: number): MouseEvent[] =>
    (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, target, x, y, t + i, "touch"),
    );

  it("a finger down when its terminal is disposed owns its mouse events from its lift, however late", () => {
    track(1000);
    const { a, b } = two();
    start(a.term, { x: 16, y: 200 }, 1000);
    a.mouse.dispose();
    fire("touchend", a.term, [], [mkTouch(1, a.term, 16, 200)], 2500, false);
    const [, , click] = trio(b.link, 16, 200, 2505);
    expect([b.sent, click?.defaultPrevented, b.opened()]).toEqual([[], true, 0]);
  });

  it("a disposed terminal's finger cancels its own cancelable end", () => {
    track(1000);
    const { a } = two();
    start(a.term, { x: 16, y: 200 }, 1000);
    a.mouse.dispose();
    expect(end(a.term, { x: 16, y: 200 }, 1040).defaultPrevented).toBe(true);
  });

  it("an element covering a shown terminal does not take the mouse events of a touch the terminal owns", () => {
    track(1000);
    const { a } = two();
    const { lift } = flick(a.term, 1000, 6, 2);
    frame(lift + 16);
    const atStop = a.sent.length;
    start(a.term, { x: 16, y: 200 }, lift + 20);
    fire("touchend", a.term, [], [mkTouch(1, a.term, 16, 200)], lift + 40, false);
    const overlay = document.createElement("div");
    document.body.append(overlay);
    onTestFinished(() => {
      overlay.remove();
    });
    let activated = 0;
    overlay.addEventListener("click", (e) => {
      if (!e.defaultPrevented) {
        activated++;
      }
    });
    const [, , click] = trio(overlay, 16, 200, lift + 45);
    expect([a.sent.length - atStop, click?.defaultPrevented, activated]).toEqual([0, true, 0]);
  });

  it("a finger the terminal owns is followed off a repainted row after its window lost focus", () => {
    track(1000);
    const { a } = two();
    const held = new Set<string>();
    const add = a.row.addEventListener.bind(a.row);
    const remove = a.row.removeEventListener.bind(a.row);
    a.row.addEventListener = (type: string, cb: EventListenerOrEventListenerObject | null) => {
      held.add(type);
      if (cb !== null) {
        add(type, cb);
      }
    };
    a.row.removeEventListener = (type: string, cb: EventListenerOrEventListenerObject | null) => {
      held.delete(type);
      if (cb !== null) {
        remove(type, cb);
      }
    };
    start(a.row, { x: 16, y: 200 }, 1000);
    a.mouse.disarmGesture();
    window.dispatchEvent(new FocusEvent("blur"));
    a.row.remove();
    move(a.row, { x: 16, y: 300 }, 1020);
    fire("touchend", a.row, [], [mkTouch(1, a.row, 16, 300)], 1040, false);
    const [, , click] = trio(a.term, 16, 300, 1045);
    expect([a.sent, click?.defaultPrevented, [...held]]).toEqual([[], true, []]);
  });

  it("a physical click beside a disposed terminal's tap reaches the terminal under it, and the tap's own events stay stopped", () => {
    track(1000);
    const { a, b } = two();
    start(a.term, { x: 16, y: 200 }, 1000);
    fire("touchend", a.term, [], [mkTouch(1, a.term, 16, 200)], 1040, false);
    a.mouse.dispose();
    a.term.remove();
    physicalClick(b.term, 16, 200, 1100);
    const physical = mouseAt("click", b.term, 16, 200, 1102, "unknown");
    const [, , click] = trio(b.link, 16, 200, 1110);
    expect([b.sent.length, physical.defaultPrevented, click?.defaultPrevented]).toEqual([
      2,
      false,
      true,
    ]);
  });

  it("a keyboard activation beside a disposed terminal's tap is no touch's", () => {
    track(1000);
    const { a, b } = two();
    start(a.term, { x: 16, y: 200 }, 1000);
    fire("touchend", a.term, [], [mkTouch(1, a.term, 16, 200)], 1040, false);
    a.mouse.dispose();
    const key = new MouseEvent("click", {
      clientX: 16,
      clientY: 200,
      detail: 0,
      bubbles: true,
      cancelable: true,
    });
    Object.defineProperty(key, "timeStamp", { value: 1050 });
    now = 1050;
    b.link.dispatchEvent(key);
    expect([key.defaultPrevented, b.opened()]).toEqual([false, 1]);
  });

  it("a click that says its pointer was a mouse is no touch's", () => {
    track(1000);
    const { a, b } = two();
    start(a.term, { x: 16, y: 200 }, 1000);
    fire("touchend", a.term, [], [mkTouch(1, a.term, 16, 200)], 1040, false);
    a.mouse.dispose();
    const click = new PointerEvent("click", {
      pointerType: "mouse",
      clientX: 16,
      clientY: 200,
      detail: 1,
      bubbles: true,
      cancelable: true,
    });
    Object.defineProperty(click, "timeStamp", { value: 1050 });
    now = 1050;
    b.link.dispatchEvent(click);
    expect([click.defaultPrevented, b.opened()]).toEqual([false, 1]);
  });
});

describe("each touch and mouse event belongs to the innermost terminal it reached", () => {
  const pin = (el: HTMLElement): void => {
    el.style.cssText = "position: absolute; left: 0; top: 0; width: 400px; height: 400px";
  };

  it.each(["open", "closed"] as const)(
    "%s root shared by two terminals: a tap's events on the terminal shown over it since are stopped",
    (mode) => {
      track(1000);
      const host = document.createElement("div");
      host.style.cssText = "position: fixed; left: 0; top: 0; width: 400px; height: 400px";
      document.body.append(host);
      onTestFinished(() => {
        host.remove();
      });
      const root = host.attachShadow({ mode });
      const aTerm = document.createElement("div");
      const bTerm = document.createElement("div");
      pin(aTerm);
      pin(bTerm);
      bTerm.style.display = "none";
      root.append(aTerm, bTerm);
      const a = setup(aTerm);
      const b = setup(bTerm);
      start(aTerm, { x: 16, y: 200 }, 1000);
      end(aTerm, { x: 16, y: 200 }, 1040);
      bTerm.style.display = "";
      const events = (["mousedown", "mouseup", "click"] as const).map((type, i) =>
        mouseAt(type, bTerm, 16, 200, 1045 + i, "touch"),
      );
      expect([a.sent, b.sent, events.map((e) => e.defaultPrevented)]).toEqual([
        [],
        [],
        [true, true, true],
      ]);
    },
  );

  function nested(): { outer: ReturnType<typeof setup>; inner: ReturnType<typeof setup> } {
    const outerTerm = document.createElement("div");
    const innerTerm = document.createElement("div");
    outerTerm.append(innerTerm);
    document.body.append(outerTerm);
    onTestFinished(() => {
      outerTerm.remove();
    });
    return { outer: setup(outerTerm), inner: setup(innerTerm) };
  }

  it("a swipe on a terminal inside another scrolls only the inner one", () => {
    track();
    const { outer, inner } = nested();
    const { lift } = flick(inner.term, 1000, 3, 1);
    runFrames(lift + 16, lift + 400);
    expect([outer.sent.length, inner.sent.length > 0]).toEqual([0, true]);
  });

  it("a tap on a terminal inside another reports its press and release once, on the inner one", () => {
    track(1000);
    const { outer, inner } = nested();
    start(inner.term, { x: 16, y: 200 }, 1000);
    end(inner.term, { x: 16, y: 200 }, 1040);
    const click = mouseAt("mousedown", inner.term, 16, 200, 1045);
    mouseAt("mouseup", inner.term, 16, 200, 1046);
    expect([outer.sent, inner.sent.length, click.defaultPrevented]).toEqual([[], 2, true]);
  });

  it("a physical click on a terminal inside another reports once, on the inner one", () => {
    track(1000);
    const { outer, inner } = nested();
    physicalClick(inner.term, 16, 200, 1000);
    expect([outer.sent, inner.sent.length]).toEqual([[], 2]);
  });
});

describe("a terminal disposed while the document's terminals are read", () => {
  it("keeps its lifted tap's mouse events off the terminal that disposed it", () => {
    track(1000);
    const mk = (): HTMLElement => {
      const term = document.createElement("div");
      term.style.height = "400px";
      document.body.append(term);
      onTestFinished(() => {
        term.remove();
      });
      return term;
    };
    const a = setup(mk());
    const bTerm = mk();
    const bSent: string[] = [];
    let disposeA = false;
    registerForDispose(
      createMouseController({
        sendReport: (data) => {
          bSent.push(data);
          return true;
        },
        cellSize: () => {
          if (disposeA) {
            disposeA = false;
            a.mouse.dispose();
          }
          return { width: 8, height: CELL_H };
        },
        termElement: () => bTerm,
        modes,
      }),
    );
    start(a.term, { x: 16, y: 200 }, 1000);
    end(a.term, { x: 16, y: 200 }, 1040);
    disposeA = true;
    mouseAt("mousedown", document.body, 300, 300, 1042, "touch");
    const events = (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, bTerm, 16, 200, 1045 + i, "touch"),
    );
    expect([bSent, events.map((e) => e.defaultPrevented)]).toEqual([[], [true, true, true]]);
  });
});

describe("a touch pointer the browser cancels", () => {
  const ptr = (target: EventTarget, type: string): void => {
    target.dispatchEvent(
      new PointerEvent(type, { pointerType: "touch", pointerId: 7, bubbles: true }),
    );
  };

  it("ends the drag, though no touchcancel follows", () => {
    track();
    const { term, sent } = setup();
    ptr(term, "pointerdown");
    start(term, { x: 16, y: 600 }, 1000);
    move(term, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    const at = sent.length;
    ptr(term, "pointercancel");
    move(term, { x: 16, y: 600 - 6 * CELL_H }, 1032);
    runFrames(1048, 1200);
    expect(sent).toHaveLength(at);
  });

  it("is no loss of the drag when its capture node was repainted away", () => {
    track();
    const term = document.createElement("div");
    const row = document.createElement("span");
    term.append(row);
    document.body.append(term);
    onTestFinished(() => {
      term.remove();
    });
    const { sent } = setup(term);
    ptr(row, "pointerdown");
    start(row, { x: 16, y: 600 }, 1000);
    move(row, { x: 16, y: 600 - 2 * CELL_H }, 1016);
    row.remove();
    ptr(document, "lostpointercapture");
    const at = sent.length;
    move(row, { x: 16, y: 600 - 6 * CELL_H }, 1032);
    expect(sent.length).toBeGreaterThan(at);
  });
});

describe("a disposed terminal's finger after its row left the page", () => {
  function two(): {
    a: { term: HTMLElement; row: HTMLElement; mouse: MouseController };
    b: { term: HTMLElement; link: HTMLElement; sent: string[]; opened: () => number };
  } {
    const mk = (): HTMLElement => {
      const term = document.createElement("div");
      term.style.height = "400px";
      document.body.append(term);
      onTestFinished(() => {
        term.remove();
      });
      return term;
    };
    const aTerm = mk();
    const row = document.createElement("span");
    aTerm.append(row);
    const bTerm = mk();
    const link = document.createElement("a");
    bTerm.append(link);
    let opened = 0;
    bTerm.addEventListener("click", (e) => {
      if (e.target === link && !e.defaultPrevented) {
        opened++;
      }
    });
    const a = setup(aTerm);
    const b = setup(bTerm);
    return {
      a: { term: aTerm, row, mouse: a.mouse },
      b: { term: bTerm, link, sent: b.sent, opened: () => opened },
    };
  }
  const tap = (target: HTMLElement, id: number, t: number): MouseEvent[] => {
    const p = mkTouch(id, target, 16, 200);
    fire("touchstart", target, [p], [p], t);
    fire("touchend", target, [], [p], t + 40);
    return (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, target, 16, 200, t + 45 + i, "touch"),
    );
  };

  it("follows the finger's moves and cancel on the removed row", () => {
    track(1000);
    const { a, b } = two();
    const p = mkTouch(1, a.row, 16, 200);
    fire("touchstart", a.row, [p], [p], 1000);
    a.mouse.dispose();
    a.row.remove();
    const away = mkTouch(1, a.row, 300, 300);
    fire("touchmove", a.row, [away], [away], 1100, false);
    a.row.dispatchEvent(
      new TouchEvent("touchcancel", { bubbles: true, touches: [], changedTouches: [away] }),
    );
    const [, , click] = tap(b.link, 2, 1200);
    expect([click?.defaultPrevented, b.opened()]).toEqual([false, 1]);
  });

  it("cancels each cancelable end of two fingers that started on the one removed row", () => {
    track(1000);
    const { a } = two();
    const p1 = mkTouch(1, a.row, 56, 100);
    const p2 = mkTouch(2, a.row, 96, 100);
    fire("touchstart", a.row, [p1], [p1], 1000);
    fire("touchstart", a.row, [p1, p2], [p2], 1004);
    a.row.remove();
    a.mouse.dispose();
    const first = fire("touchend", a.row, [p2], [p1], 1040);
    const second = fire("touchend", a.row, [], [p2], 1044);
    expect([first.defaultPrevented, second.defaultPrevented]).toEqual([true, true]);
  });

  it("is closed by a later lift whose list no longer holds it", () => {
    track(1000);
    const { a, b } = two();
    const p = mkTouch(1, a.row, 16, 200);
    fire("touchstart", a.row, [p], [p], 1000);
    a.mouse.dispose();
    a.row.remove();
    const other = mkTouch(5, document.body, 500, 500);
    fire("touchend", document.body, [], [other], 1100);
    const [, , click] = tap(b.link, 2, 3000);
    expect([click?.defaultPrevented, b.opened()]).toEqual([false, 1]);
  });
});

describe("a touch pointer the browser cancels anywhere on the page", () => {
  const ptr = (target: EventTarget, type: string): void => {
    target.dispatchEvent(
      new PointerEvent(type, { pointerType: "touch", pointerId: 7, bubbles: true }),
    );
  };
  function attached(): {
    term: HTMLElement;
    row: HTMLElement;
    sent: string[];
    mouse: MouseController;
  } {
    const term = document.createElement("div");
    const row = document.createElement("span");
    term.append(row);
    document.body.append(term);
    onTestFinished(() => {
      term.remove();
    });
    return { row, ...setup(term) };
  }

  for (const where of ["on the terminal", "outside the terminal"] as const) {
    it(`ends the drag and lets go of its finger when the cancel lands ${where}`, () => {
      track();
      const { term, row, sent, mouse } = attached();
      ptr(row, "pointerdown");
      start(row, { x: 16, y: 600 }, 1000);
      move(row, { x: 16, y: 600 - 2 * CELL_H }, 1016);
      const at = sent.length;
      ptr(where === "on the terminal" ? term : document.body, "pointercancel");
      move(row, { x: 16, y: 600 - 6 * CELL_H }, 1032);
      runFrames(1048, 1200);
      expect(sent).toHaveLength(at);
      const held = mkTouch(1, row, 16, 600 - 6 * CELL_H);
      const next = mkTouch(2, row, 40, 200);
      fire("touchstart", row, [held, next], [next], 1300);
      expect(mouse.touchClaimed()).toBe(false);
    });
  }
});

describe("a physical press delivered to one terminal", () => {
  it("is released when the button lifts over another terminal", () => {
    track(1002);
    const mk = (): HTMLElement => {
      const term = document.createElement("div");
      document.body.append(term);
      onTestFinished(() => {
        term.remove();
      });
      return term;
    };
    const a = setup(mk());
    const b = setup(mk());
    mouseAt("mousedown", a.term, 16, 200, 1000, "physical");
    mouseAt("mouseup", b.term, 16, 216, 1010, "physical");
    expect([a.sent, b.sent]).toEqual([[press(3, 13), release(3, 14)], []]);
  });

  it("is released when a listener under the terminal changes the grid before the release bubbles", () => {
    track(1002);
    const term = document.createElement("div");
    const child = document.createElement("span");
    term.append(child);
    document.body.append(term);
    onTestFinished(() => {
      term.remove();
    });
    let revision = 0;
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes,
        sendReport: (d) => {
          sent.push(d);
          return true;
        },
        cellSize: () => ({ width: 8, height: CELL_H }),
        termElement: () => term,
        layoutRevision: () => revision,
      }),
    );
    child.addEventListener("mouseup", () => {
      revision++;
    });
    mouseAt("mousedown", child, 16, 200, 1000, "physical");
    mouseAt("mouseup", child, 16, 200, 1010, "physical");
    expect(sent).toEqual([press(3, 13), release(3, 13)]);
  });

  it("is released at its own cell when the release has no cell to report", () => {
    track(1002);
    const term = document.createElement("div");
    document.body.append(term);
    onTestFinished(() => {
      term.remove();
    });
    const { sent } = setup(term);
    mouseAt("mousedown", term, 16, 200, 1000, "physical");
    mouseAt("mouseup", document.body, -40, -40, 1010, "physical");
    expect(sent).toEqual([press(3, 13), release(3, 13)]);
  });
});

describe("a physical mouse's events beside a touch's late ones, without sourceCapabilities", () => {
  const trio = (target: HTMLElement, x: number, y: number, t: number): MouseEvent[] =>
    (["mousedown", "mouseup", "click"] as const).map((type, i) =>
      mouseAt(type, target, x, y, t + i, "unknown"),
    );
  // A pointermove with no button change carries button -1, which the constructor does not default to.
  const overlay = (): HTMLElement => {
    const el = document.createElement("div");
    document.body.append(el);
    return el;
  };

  it("a move over another element at a lifted tap's point leaves the tap's press and release its own", () => {
    track(1000);
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    end(term, { x: 16, y: 200 }, 1040);
    mouse.disarmGesture();
    track(1000);
    const over = overlay();
    over.dispatchEvent(
      new PointerEvent("pointermove", {
        pointerType: "mouse",
        button: -1,
        clientX: 16,
        clientY: 200,
        bubbles: true,
      }),
    );
    over.dispatchEvent(new MouseEvent("mousemove", { clientX: 16, clientY: 200, bubbles: true }));
    over.remove();
    const [, , click] = trio(term, 16, 200, 1045);
    expect([sent, click?.defaultPrevented]).toEqual([[], true]);
  });

  it("a pointer move whose mouse move never came classifies no press at its point", () => {
    track(1000);
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    end(term, { x: 16, y: 200 }, 1040);
    mouse.disarmGesture();
    track(1000);
    term.dispatchEvent(
      new PointerEvent("pointermove", {
        pointerType: "mouse",
        button: -1,
        clientX: 16,
        clientY: 200,
      }),
    );
    const [, , click] = trio(term, 16, 200, 1045);
    expect([sent, click?.defaultPrevented]).toEqual([[], true]);
  });

  it("another button's press at the point, its mouse events cancelled, classifies no press", () => {
    track(1000);
    const { term, sent, mouse } = setup();
    start(term, { x: 16, y: 200 }, 1000);
    end(term, { x: 16, y: 200 }, 1040);
    mouse.disarmGesture();
    track(1000);
    term.dispatchEvent(
      new PointerEvent("pointerdown", {
        pointerType: "mouse",
        button: 2,
        buttons: 2,
        clientX: 16,
        clientY: 200,
      }),
    );
    const [, , click] = trio(term, 16, 200, 1045);
    expect([sent, click?.defaultPrevented]).toEqual([[], true]);
  });

  it("a physical click after a move at the same point is still reported", () => {
    track(1000);
    const { term, sent } = setup();
    term.dispatchEvent(
      new PointerEvent("pointermove", {
        pointerType: "mouse",
        button: -1,
        clientX: 16,
        clientY: 200,
      }),
    );
    term.dispatchEvent(new MouseEvent("mousemove", { clientX: 16, clientY: 200 }));
    physicalClick(term, 16, 200, 2000);
    expect(sent).toEqual([press(3, 13), release(3, 13)]);
  });
});
