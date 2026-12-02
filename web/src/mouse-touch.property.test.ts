// Generated touch, mode, session, visibility and pointer sequences replayed as
// DOM events through the real mouse controller. Each finger moves on its own,
// lifts may go unheard, and a mouse or trackpad click can come between a lift
// and its compatibility events. The rules are checked against what leaves the
// controller (report bytes, cancelled events, listeners, frame requests), with
// the expected side derived from the input history alone.
import fc from "fast-check";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { createModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController } from "./mouse.js";

const CELL_H = 16;

type Mode = "off" | "cells" | "pixels";

type Command =
  | { readonly c: "down"; readonly id: number; readonly row: number; readonly y: number }
  | {
      readonly c: "move";
      readonly id: number;
      readonly dx: number;
      readonly dy: number;
      readonly cancelable: boolean;
    }
  | { readonly c: "up"; readonly id: number; readonly cancelable: boolean; readonly seen: boolean }
  | { readonly c: "flick"; readonly id: number }
  | { readonly c: "tap"; readonly id: number; readonly cancelable: boolean }
  | { readonly c: "mode"; readonly mode: Mode }
  | { readonly c: "known"; readonly known: boolean }
  | { readonly c: "disarm" }
  | { readonly c: "hidden" }
  | { readonly c: "repaint"; readonly row: number }
  | { readonly c: "trackpad" }
  | { readonly c: "frames"; readonly n: number }
  | { readonly c: "wait"; readonly ms: number };

const id = fc.integer({ min: 1, max: 3 });
const row = fc.integer({ min: 0, max: 1 });
const command: fc.Arbitrary<Command> = fc.oneof(
  {
    weight: 4,
    arbitrary: fc.record({
      c: fc.constant("down" as const),
      id,
      row,
      y: fc.integer({ min: 100, max: 500 }),
    }),
  },
  {
    weight: 8,
    arbitrary: fc.record({
      c: fc.constant("move" as const),
      id,
      dx: fc.integer({ min: -20, max: 20 }),
      dy: fc.integer({ min: -80, max: 80 }),
      cancelable: fc.boolean(),
    }),
  },
  {
    weight: 4,
    arbitrary: fc.record({
      c: fc.constant("up" as const),
      id,
      cancelable: fc.boolean(),
      seen: fc.boolean(),
    }),
  },
  { weight: 3, arbitrary: fc.record({ c: fc.constant("flick" as const), id }) },
  {
    weight: 3,
    arbitrary: fc.record({ c: fc.constant("tap" as const), id, cancelable: fc.boolean() }),
  },
  {
    weight: 1,
    arbitrary: fc.record({
      c: fc.constant("mode" as const),
      mode: fc.constantFrom<Mode>("off", "cells", "pixels"),
    }),
  },
  { weight: 1, arbitrary: fc.record({ c: fc.constant("known" as const), known: fc.boolean() }) },
  { weight: 1, arbitrary: fc.constant({ c: "disarm" as const }) },
  { weight: 1, arbitrary: fc.constant({ c: "hidden" as const }) },
  { weight: 1, arbitrary: fc.record({ c: fc.constant("repaint" as const), row }) },
  { weight: 1, arbitrary: fc.constant({ c: "trackpad" as const }) },
  {
    weight: 3,
    arbitrary: fc.record({ c: fc.constant("frames" as const), n: fc.integer({ min: 1, max: 4 }) }),
  },
  {
    weight: 2,
    arbitrary: fc.record({ c: fc.constant("wait" as const), ms: fc.integer({ min: 1, max: 600 }) }),
  },
);

const sequences = fc.record({
  history: fc.boolean(),
  batch: fc.boolean(),
  // Whether the browser reports `sourceCapabilities` (Chromium) or not (Safari, Firefox).
  caps: fc.boolean(),
  commands: fc.array(command, { maxLength: 50 }),
});

interface Finger {
  x: number;
  y: number;
  readonly x0: number;
  readonly y0: number;
  readonly t0: number;
  // No other finger was down when it started.
  readonly alone: boolean;
  readonly target: HTMLElement;
  // Started while a fling ran, or down when the terminal switched sessions.
  suppressed: boolean;
  // Down at a session switch or a change of the tracking modes.
  tainted: boolean;
}

interface Sent {
  readonly bytes: string;
  readonly tracking: boolean;
  readonly tainted: boolean;
}

let frames = new Map<number, FrameRequestCallback>();
let nextFrame = 1;
let now = 0;
let hidden = false;

beforeEach(() => {
  frames = new Map();
  vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => {
    const k = nextFrame++;
    frames.set(k, cb);
    return k;
  });
  vi.stubGlobal("cancelAnimationFrame", (k: number): void => {
    frames.delete(k);
  });
  vi.spyOn(performance, "now").mockImplementation(() => now);
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() =>
    hidden ? "hidden" : "visible",
  );
});

afterEach(() => {
  hidden = false;
});

const ESC = "\x1b";
const WHEEL = new RegExp(`${ESC}\\[<6[45];`);
const BUTTON = new RegExp(`${ESC}\\[<0;\\d+;\\d+[Mm]`, "g");

/** The replay of one generated case, and what it observed. */
interface Replay {
  readonly sent: readonly Sent[];
  // Each suppressed finger's cancelable end that reached the terminal, and whether it was cancelled.
  readonly suppressedEnds: readonly boolean[];
  // The bytes and click cancellation of each compatibility trio, with what the
  // history expects: "free" is a tap under tracking off, which stays the page's.
  readonly trios: readonly {
    readonly expect: "nothing" | "click" | "free" | "either";
    readonly buttons: number;
    readonly clickPrevented: boolean;
  }[];
  // Row-node listeners added and not removed once every lift is known and the frames ran out.
  readonly leftListeners: number;
  readonly leftFrames: number;
}

function replay(
  history: boolean,
  batch: boolean,
  caps: boolean,
  commands: readonly Command[],
): Replay {
  const modes = createModeState();
  const term = document.createElement("div");
  document.body.append(term);
  const rows = [document.createElement("span"), document.createElement("span")];
  term.append(...rows);
  const held = new Map<EventTarget, number>();
  const spyOn = (node: HTMLElement): void => {
    const add = node.addEventListener.bind(node);
    const remove = node.removeEventListener.bind(node);
    node.addEventListener = (
      type: string,
      ...rest: [EventListenerOrEventListenerObject, never]
    ) => {
      held.set(node, (held.get(node) ?? 0) + 1);
      add(type, ...rest);
    };
    node.removeEventListener = (
      type: string,
      ...rest: [EventListenerOrEventListenerObject, never]
    ) => {
      held.set(node, (held.get(node) ?? 0) - 1);
      remove(type, ...rest);
    };
  };
  rows.forEach(spyOn);
  let mode: Mode = "cells";
  let known = true;
  const tracking = () => known && mode !== "off";
  const fingers = new Map<number, Finger>();
  const sent: Sent[] = [];
  const record = (bytes: string): boolean => {
    sent.push({
      bytes,
      tracking: tracking(),
      tainted: [...fingers.values()].some((f) => f.tainted),
    });
    return true;
  };
  const applyModes = () => {
    modes.applySnapshot({
      ...POWER_ON_MODES,
      mouseMode: mode === "off" ? 0 : 1002,
      mouseSGR: mode === "cells",
      mousePixels: mode === "pixels",
    });
    modes.setKnown(known);
  };
  applyModes();
  const mouse = createMouseController({
    modes,
    sendReport: record,
    ...(batch ? { sendReportBatch: record } : {}),
    cellSize: () => ({ width: 8, height: CELL_H }),
    termElement: () => term,
    ...(history ? { scrollHistory: () => 1e6 } : {}),
  });
  let t = 1000;
  let unseen = false;
  const suppressedEnds: boolean[] = [];
  const trios: Replay["trios"][number][] = [];

  const touch = (
    type: "touchstart" | "touchmove" | "touchend",
    target: HTMLElement,
    changed: readonly number[],
    cancelable: boolean,
  ): TouchEvent => {
    const mk = (k: number): Touch => {
      const f = fingers.get(k);
      return new Touch({
        identifier: k,
        target: f?.target ?? target,
        clientX: f?.x ?? 0,
        clientY: f?.y ?? 0,
      });
    };
    const down = [...fingers.keys()].filter((k) => type !== "touchend" || !changed.includes(k));
    const ev = new TouchEvent(type, {
      bubbles: true,
      cancelable,
      touches: down.map(mk),
      changedTouches: changed.map(mk),
    });
    Object.defineProperty(ev, "timeStamp", { value: t });
    now = t;
    target.dispatchEvent(ev);
    return ev;
  };
  const mouseEvent = (
    type: "mousedown" | "mouseup" | "click",
    x: number,
    y: number,
    fromTouch: boolean,
  ): MouseEvent => {
    const ev = new MouseEvent(type, {
      clientX: x,
      clientY: y,
      button: 0,
      buttons: type === "mousedown" ? 1 : 0,
      bubbles: true,
      cancelable: true,
    });
    Object.defineProperty(ev, "timeStamp", { value: t });
    if (caps) {
      Object.defineProperty(ev, "sourceCapabilities", { value: { firesTouchEvents: fromTouch } });
    }
    now = t;
    term.dispatchEvent(ev);
    return ev;
  };
  // A tap's compatibility press, release and click, which the browser fires
  // only for an uncancelled end of the last finger down.
  const compat = (f: Finger, expectClick: boolean): void => {
    const at = sent.length;
    t += 1;
    mouseEvent("mousedown", f.x, f.y, true);
    mouseEvent("mouseup", f.x, f.y, true);
    const click = mouseEvent("click", f.x, f.y, true);
    const buttons = sent.slice(at).reduce((n, s) => n + (s.bytes.match(BUTTON)?.length ?? 0), 0);
    trios.push({
      // A finger down across a session or mode change touched what the terminal showed before.
      expect:
        f.suppressed || f.tainted
          ? "nothing"
          : expectClick
            ? "click"
            : tracking()
              ? "either"
              : "free",
      buttons,
      clickPrevented: click.defaultPrevented,
    });
  };
  const lift = (k: number, cancelable: boolean, seen: boolean): void => {
    const f = fingers.get(k);
    if (f === undefined) {
      return;
    }
    const alone = fingers.size === 1;
    let cancelled = false;
    if (seen) {
      cancelled = touch("touchend", f.target, [k], cancelable).defaultPrevented;
      if (f.suppressed && cancelable) {
        suppressedEnds.push(cancelled);
      }
    } else {
      unseen = true;
    }
    fingers.delete(k);
    if (!cancelled && alone) {
      // A plain tap: down and up in the slop, quickly, under tracking, with no
      // gesture or reset in between, is a click.
      const tap =
        tracking() &&
        !f.tainted &&
        f.alone &&
        Math.hypot(f.x - f.x0, f.y - f.y0) < 8 &&
        t - f.t0 < 400 &&
        f.x >= 0 &&
        f.y >= 0;
      compat(f, tap && seen);
    }
  };
  const rekey = (update: () => void): void => {
    const before = tracking() ? mode : "off";
    update();
    if ((tracking() ? mode : "off") !== before) {
      for (const f of fingers.values()) {
        f.tainted = true;
      }
    }
    applyModes();
  };
  const run = (cmd: Command): void => {
    t += 4;
    switch (cmd.c) {
      case "down": {
        if (fingers.has(cmd.id)) {
          return;
        }
        const target = rows[cmd.row] ?? term;
        const stops = frames.size > 0 && fingers.size === 0 && !unseen;
        unseen = false;
        const x = 16 + 40 * cmd.id;
        fingers.set(cmd.id, {
          x,
          y: cmd.y,
          x0: x,
          y0: cmd.y,
          t0: t,
          alone: fingers.size === 0,
          target,
          suppressed: stops,
          tainted: false,
        });
        touch("touchstart", target, [cmd.id], true);
        return;
      }
      case "move": {
        const f = fingers.get(cmd.id);
        if (f === undefined) {
          return;
        }
        f.x += cmd.dx;
        f.y += cmd.dy;
        touch("touchmove", f.target, [cmd.id], cmd.cancelable);
        return;
      }
      case "up":
        lift(cmd.id, cmd.cancelable, cmd.seen);
        return;
      case "flick":
        run({ c: "down", id: cmd.id, row: 0, y: 400 });
        run({ c: "move", id: cmd.id, dx: 0, dy: -60, cancelable: true });
        run({ c: "move", id: cmd.id, dx: 0, dy: -60, cancelable: true });
        run({ c: "up", id: cmd.id, cancelable: true, seen: true });
        return;
      case "tap":
        run({ c: "down", id: cmd.id, row: 1, y: 200 });
        run({ c: "up", id: cmd.id, cancelable: cmd.cancelable, seen: true });
        return;
      case "mode":
        rekey(() => {
          mode = cmd.mode;
        });
        return;
      case "known":
        rekey(() => {
          known = cmd.known;
        });
        return;
      case "disarm":
        for (const f of fingers.values()) {
          f.tainted = true;
          f.suppressed = true;
        }
        mouse.disarmGesture();
        return;
      case "hidden":
        // A hidden page delivers none of the lifts it misses.
        for (const k of [...fingers.keys()]) {
          lift(k, false, false);
        }
        hidden = true;
        document.dispatchEvent(new Event("visibilitychange"));
        hidden = false;
        return;
      case "repaint": {
        const old = rows[cmd.row];
        if (old !== undefined) {
          const fresh = document.createElement("span");
          spyOn(fresh);
          old.replaceWith(fresh);
          rows[cmd.row] = fresh;
        }
        return;
      }
      case "trackpad": {
        // A trackpad click far from every finger, each mouse event after its pointer event.
        const pointer = (type: string) =>
          term.dispatchEvent(
            new PointerEvent(type, {
              pointerType: "mouse",
              clientX: 300,
              clientY: 40,
              bubbles: true,
            }),
          );
        pointer("pointerdown");
        mouseEvent("mousedown", 300, 40, false);
        pointer("pointerup");
        mouseEvent("mouseup", 300, 40, false);
        return;
      }
      case "frames":
        for (let k = 0; k < cmd.n; k++) {
          t += 16;
          now = t;
          const due = [...frames.values()];
          frames = new Map();
          for (const cb of due) {
            cb(t);
          }
        }
        return;
      case "wait":
        t += cmd.ms;
        return;
    }
  };
  try {
    for (const cmd of commands) {
      run(cmd);
    }
    for (const k of [...fingers.keys()]) {
      lift(k, true, true);
    }
    // A closing tap tells the controller of every lift it missed.
    run({ c: "tap", id: 4, cancelable: true });
    for (let k = 0; k < 2000 && frames.size > 0; k++) {
      run({ c: "frames", n: 1 });
    }
    return {
      sent,
      suppressedEnds,
      trios,
      leftListeners: [...held.values()].reduce((a, b) => a + b, 0),
      leftFrames: frames.size,
    };
  } finally {
    mouse.dispose();
    modes.dispose();
    term.remove();
  }
}

describe("the mouse controller over generated touch input", () => {
  it("sends wheel reports only under tracking, and none while a finger from before a reset is down", () => {
    fc.assert(
      fc.property(sequences, ({ history, batch, caps, commands }) => {
        for (const s of replay(history, batch, caps, commands).sent) {
          if (WHEEL.test(s.bytes)) {
            expect([s.tracking, s.tainted]).toEqual([true, false]);
          }
        }
      }),
    );
  });

  it("cancels the end of a touch that stopped a fling or outlived its session", () => {
    let seen = 0;
    fc.assert(
      fc.property(sequences, ({ history, batch, caps, commands }) => {
        const ends = replay(history, batch, caps, commands).suppressedEnds;
        seen += ends.length;
        expect(ends.every(Boolean)).toBe(true);
      }),
    );
    expect(seen).toBeGreaterThan(0);
  });

  it("turns a stopping or outlived touch's compatibility events into nothing, a plain tap's into one click, and leaves an untracked tap's alone", () => {
    let suppressed = 0;
    let clicks = 0;
    let free = 0;
    fc.assert(
      fc.property(sequences, ({ history, batch, caps, commands }) => {
        for (const trio of replay(history, batch, caps, commands).trios) {
          if (trio.expect === "nothing") {
            suppressed++;
            expect([trio.buttons, trio.clickPrevented]).toEqual([0, true]);
          } else if (trio.expect === "click") {
            clicks++;
            expect([trio.buttons, trio.clickPrevented]).toEqual([2, false]);
          } else if (trio.expect === "free") {
            free++;
            expect([trio.buttons, trio.clickPrevented]).toEqual([0, false]);
          }
        }
      }),
    );
    expect([suppressed > 0, clicks > 0, free > 0]).toEqual([true, true, true]);
  });

  it("holds no row listener and no frame once every lift is known and the motion ran out", () => {
    fc.assert(
      fc.property(sequences, ({ history, batch, caps, commands }) => {
        const r = replay(history, batch, caps, commands);
        expect([r.leftListeners, r.leftFrames]).toEqual([0, 0]);
      }),
    );
  });
});
