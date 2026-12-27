// Generated touch, mode, session, visibility and pointer sequences replayed as
// DOM events through the real mouse controller. Each finger moves on its own,
// lifts may go unheard, and a tap's compatibility press, release and click are
// commands of their own that any other command can come between. The rules are
// checked against what leaves the controller (report bytes, cancelled events,
// listeners, frame requests), with the expected side derived from the input
// history alone: which touch stopped a fling comes from a flick the history
// knows launched one, never from the frames the controller asked for.
import * as fc from "fast-check";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { createModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController } from "./mouse.js";
import { COMPAT_MOUSE_MS, COMPAT_MOUSE_PX } from "./touch-gesture.js";

const CELL_H = 16;
// Leave time to replay DOM commands and shrink a counterexample.
const SLOW = { timeout: 30_000 } as const;

type Mode = "off" | "cells" | "pixels";

type Command =
  | {
      readonly c: "down";
      readonly id: number;
      readonly row: number;
      readonly y: number;
      readonly flick?: true;
    }
  | {
      readonly c: "move";
      readonly id: number;
      readonly dx: number;
      readonly dy: number;
      readonly cancelable: boolean;
    }
  | {
      readonly c: "up";
      readonly id: number;
      readonly cancelable: boolean;
      readonly seen: boolean;
      readonly flick?: true;
    }
  | { readonly c: "flick"; readonly id: number }
  | { readonly c: "tap"; readonly id: number; readonly cancelable: boolean; readonly far: boolean }
  // The next compatibility event of a lift still owed them; a release the
  // terminal does not hear is one a child stopped before it.
  | { readonly c: "compat"; readonly pick: number; readonly heard: boolean }
  | { readonly c: "mode"; readonly mode: Mode }
  | { readonly c: "known"; readonly known: boolean }
  | { readonly c: "disarm" }
  // The terminal's controller is disposed and a new one takes its element.
  | { readonly c: "dispose" }
  | { readonly c: "hidden" }
  | { readonly c: "blur" }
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
    arbitrary: fc.record({
      c: fc.constant("tap" as const),
      id,
      cancelable: fc.boolean(),
      far: fc.boolean(),
    }),
  },
  {
    weight: 6,
    arbitrary: fc.record({
      c: fc.constant("compat" as const),
      pick: fc.integer({ min: 0, max: 3 }),
      heard: fc.boolean(),
    }),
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
  { weight: 1, arbitrary: fc.constant({ c: "dispose" as const }) },
  { weight: 1, arbitrary: fc.constant({ c: "hidden" as const }) },
  { weight: 1, arbitrary: fc.constant({ c: "blur" as const }) },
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

interface Sequence {
  readonly history: boolean;
  readonly caps: boolean;
  readonly bystander: boolean;
  readonly commands: readonly Command[];
}

// A finger down across a dispose, then a fling under it that the next touch stops.
const flingBesideRetired: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "down", id: 1, row: 0, y: 100 },
    { c: "dispose" },
    { c: "flick", id: 2 },
    { c: "flick", id: 2 },
  ],
};

// The same, with the retired finger still down through the fling and lifting unseen after it.
const flingBesideHeldRetired: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "down", id: 3, row: 0, y: 100 },
    { c: "dispose" },
    { c: "flick", id: 1 },
    { c: "up", id: 3, cancelable: false, seen: false },
  ],
};

// A fling the next touch stops, that touch moving without a cancelable event: the
// fling's own lift travelled too far for a tap, so no browser fires mouse events for it.
const flingCaughtUncancelable: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "flick", id: 2 },
    { c: "down", id: 2, row: 0, y: 233 },
    { c: "move", id: 2, dx: 0, dy: 31, cancelable: false },
    { c: "compat", pick: 0, heard: false },
  ],
};

// Two taps lifted at one point, both outlived by a disarm: their events cannot
// be told apart, and each is the terminal's.
const crowdedDisarm: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "disarm" },
  ],
};

// A finger down when its terminal is disposed, on a row the page then replaces.
const disposedOnReplacedRow: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [{ c: "down", id: 1, row: 0, y: 100 }, { c: "dispose" }, { c: "repaint", row: 0 }],
};

// A tap the disarm outlived and a fresh one at the same point: whose events are
// whose cannot be told, so each is the terminal's.
const crowdedMixed: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "disarm" },
    { c: "tap", id: 1, cancelable: true, far: false },
    { c: "compat", pick: 1, heard: true },
  ],
};

// Taps at one point, the first one's events arriving a millisecond past its
// window after a disarm: they take the next tap's guard, that tap's events the
// third's, and the third's click finds none.
const lateAtSharedPoint: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "wait", ms: 480 },
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "wait", ms: 465 },
    { c: "disarm" },
    { c: "known", known: false },
    { c: "trackpad" },
  ],
};

// A tap's events arriving past its window where a finger held through a disarm
// rests: no closed guard fits, so the press takes the finger's and ends it.
const lateOnHeldFinger: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "wait", ms: 500 },
    { c: "wait", ms: 500 },
    { c: "down", id: 1, row: 1, y: 200 },
    { c: "disarm" },
    { c: "compat", pick: 0, heard: true },
    { c: "up", id: 1, cancelable: true, seen: true },
  ],
};

// As above with the finger moved while tracking was off: its guard stays at
// its start, where the late press lands.
const lateOnUnheardMove: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "mode", mode: "off" },
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "wait", ms: 500 },
    { c: "wait", ms: 500 },
    { c: "down", id: 1, row: 1, y: 216 },
    { c: "move", id: 1, dx: 0, dy: 30, cancelable: true },
    { c: "compat", pick: 0, heard: true },
    { c: "mode", mode: "cells" },
    { c: "up", id: 1, cancelable: true, seen: true },
  ],
};

// With tracking unknown a finger moves, unheard, further than a mouse event is matched
// over, its lift goes unheard on a hidden page, and the terminal goes: nothing tells
// whose the late click is.
const lateWhereTheFingerWas: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "known", known: false },
    { c: "down", id: 1, row: 0, y: 100 },
    { c: "move", id: 1, dx: 8, dy: -14, cancelable: false },
    { c: "hidden" },
    { c: "dispose" },
  ],
};
// As above, but a second finger's start tells the terminal where the first one is, so
// the late click is known to be the first one's.
const lateWhereAnotherStartTold: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "known", known: false },
    { c: "down", id: 1, row: 0, y: 100 },
    { c: "move", id: 1, dx: 8, dy: -14, cancelable: false },
    { c: "down", id: 2, row: 0, y: 300 },
    { c: "up", id: 2, cancelable: true, seen: true },
    { c: "hidden" },
    { c: "dispose" },
  ],
};
// As above with both fingers down before the move, so that the second one's lift tells.
const lateWhereAnotherLiftTold: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "known", known: false },
    { c: "down", id: 1, row: 0, y: 100 },
    { c: "down", id: 2, row: 0, y: 300 },
    { c: "move", id: 1, dx: 8, dy: -14, cancelable: false },
    { c: "up", id: 2, cancelable: true, seen: true },
    { c: "hidden" },
    { c: "dispose" },
  ],
};
// As lateOnUnheardMove with the finger lifted unheard before the late events: its lift's
// own events then find its guard spent.
const lateOnUnheardLift: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "mode", mode: "off" },
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "wait", ms: 500 },
    { c: "wait", ms: 500 },
    { c: "down", id: 1, row: 1, y: 216 },
    { c: "move", id: 1, dx: 0, dy: 30, cancelable: true },
    { c: "up", id: 1, cancelable: true, seen: false },
    { c: "compat", pick: 0, heard: true },
    { c: "compat", pick: 0, heard: true },
    { c: "compat", pick: 0, heard: true },
    { c: "mode", mode: "cells" },
    { c: "compat", pick: 0, heard: true },
    { c: "compat", pick: 0, heard: true },
    { c: "compat", pick: 0, heard: true },
  ],
};

// A tap whose release comes while the modes are unknown, as across a dropped
// connection: its click, once they are known again, reports no release.
const releasedWhileUnknown: Sequence = {
  history: false,
  caps: false,
  bystander: false,
  commands: [
    { c: "tap", id: 1, cancelable: false, far: false },
    { c: "compat", pick: 0, heard: true },
    { c: "known", known: false },
    { c: "compat", pick: 0, heard: true },
    { c: "known", known: true },
  ],
};

const sequences = fc.record({
  history: fc.boolean(),
  // Whether the browser reports `sourceCapabilities` (Chromium) or not (Safari, Firefox).
  caps: fc.boolean(),
  // Whether a second terminal, touched by nothing, shares the document.
  bystander: fc.boolean(),
  commands: fc.array(command, { maxLength: 50 }),
});

// Why the history says a touch is the terminal's: it stopped a fling the
// history knows ran, it was down at a disarm, or a reset (a disarm, or a mode
// change or hidden page with tracking on) came between its start and its compatibility events.
type Cause = "stop" | "disarm" | "reset";

interface Finger {
  x: number;
  y: number;
  readonly x0: number;
  readonly y0: number;
  readonly t0: number;
  // No other finger was down, or lifted unheard, when it started.
  readonly alone: boolean;
  readonly flick: boolean;
  readonly target: HTMLElement;
  readonly key: number;
  // Whether it stopped a fling or was down at a disarm; null when the history cannot tell.
  suppressed: boolean | null;
  // Down at a session switch or a change of the tracking modes.
  tainted: boolean;
  // Moved while tracking was on: the terminal may have taken it as a swipe, which fires no mouse events.
  swiped?: boolean;
  // Down when its controller was disposed: the new one never saw it start.
  retired?: boolean;
  // Down where a displacing event landed: the controller may have taken it as this finger's, ending it.
  displaced?: boolean;
  // Every point it has held: its guard stays at the last one the controller heard.
  readonly path: { readonly x: number; readonly y: number }[];
  // The last point the controller heard: it listens to no move while tracking is off.
  heardAt: { readonly x: number; readonly y: number };
  cause: Cause | "unknown" | null;
}

// Where a touch's compatibility events can land: its last point, from its
// start until COMPAT_MOUSE_MS after its lift.
interface Contact {
  readonly key: number;
  x: number;
  y: number;
  until: number;
  // Null while down.
  lift: { readonly seen: boolean; cause: Lift["cause"] } | null;
  // Down or lifted when a controller was disposed.
  retired?: true;
}

// A last finger's lift the browser follows with a press, a release and a click.
interface Lift {
  readonly key: number;
  readonly x: number;
  readonly y: number;
  readonly t: number;
  // A plain tap under tracking, which the terminal reports as a click.
  readonly tap: boolean;
  readonly seen: boolean;
  cause: Cause | "unknown" | null;
  next: "down" | "up" | "click" | "done";
  // Another lift's events or a physical click came between its own: one mouse
  // cannot press twice, so what reaches the program is not a single tap's click.
  overlapped: boolean;
  // The lifts that shared its point with differing ownership when its point's
  // first press came: from then on each of their events is the terminal's.
  shared?: ReadonlySet<number>;
  // Its press reached the program, and nothing since told the program the button is up.
  pressed?: boolean;
  // An event past its own lift's window, or of a lift displaced so, landed at its
  // guard while it was owed: it may have spent this lift's claim.
  displaced?: boolean;
  // Where its guard may sit: its finger's path.
  readonly path: readonly { readonly x: number; readonly y: number }[];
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

// Twice the radius at which the controller matches a mouse event to a touch,
// so a point it could give to another touch is left out.
const CROWD_PX = 2 * COMPAT_MOUSE_PX;
// A flick's fling, launched at the speed cap, runs well past this (FLING_TAU_MS 325 from 8 to 0.05 px/ms).
const FLING_KNOWN_MS = 1000;
const owner = (c: Lift["cause"]): c is Cause => c === "stop" || c === "disarm" || c === "reset";

const ESC = "\x1b";
const WHEEL = new RegExp(`${ESC}\\[<6[45];`);
const BUTTON = new RegExp(`${ESC}\\[<0;\\d+;\\d+[Mm]`, "g");

/** The replay of one generated case, and what it observed. */
interface Replay {
  readonly sent: readonly Sent[];
  // What the terminal no touch reached sent.
  readonly otherSent: readonly string[];
  // Each suppressed finger's cancelable end that reached the terminal, and whether it was cancelled.
  readonly suppressedEnds: readonly boolean[];
  // Ends of touches the history knows are no stopper and outlived no session, that the controller cancelled anyway.
  readonly wrongCancels: number;
  // The button reports and cancellation of each compatibility event, with what
  // the history expects: "free" is a touch under tracking off, which stays the page's.
  readonly compat: readonly {
    // "crowd": every touch whose events can land there is the terminal's.
    // "release": the program saw a press of the button, so the mouseup reports its release.
    readonly expect: Cause | "crowd" | "click" | "free" | "either" | "release";
    readonly kind: "mousedown" | "mouseup" | "click";
    readonly heard: boolean;
    readonly buttons: number;
    readonly prevented: boolean;
  }[];
  // Row-node listeners added and not removed once every lift is known and the frames ran out.
  readonly leftListeners: number;
  readonly leftFrames: number;
}

function replay(
  history: boolean,
  caps: boolean,
  bystander: boolean,
  commands: readonly Command[],
): Replay {
  const modes = createModeState();
  const term = document.createElement("div");
  document.body.append(term);
  const rows = [document.createElement("span"), document.createElement("span")];
  // A child that keeps a mouseup to itself.
  const stopper = document.createElement("span");
  stopper.addEventListener("mouseup", (e) => e.stopPropagation());
  term.append(...rows, stopper);
  // Each node's listeners as the DOM keys them: type, callback and capture flag.
  const held = new Map<EventTarget, Set<string>>();
  const ids = new Map<EventListenerOrEventListenerObject, number>();
  const tuple = (
    type: string,
    cb: EventListenerOrEventListenerObject,
    opts?: boolean | EventListenerOptions,
  ): string => {
    if (!ids.has(cb)) {
      ids.set(cb, ids.size);
    }
    const capture = typeof opts === "boolean" ? opts : opts?.capture === true;
    return `${type}:${String(ids.get(cb))}:${String(capture)}`;
  };
  const spyOn = (node: HTMLElement): void => {
    const add = node.addEventListener.bind(node);
    const remove = node.removeEventListener.bind(node);
    const set = new Set<string>();
    held.set(node, set);
    node.addEventListener = (
      type: string,
      cb: EventListenerOrEventListenerObject | null,
      opts?: boolean | AddEventListenerOptions,
    ) => {
      if (cb !== null) {
        set.add(tuple(type, cb, opts));
        add(type, cb, opts);
      }
    };
    node.removeEventListener = (
      type: string,
      cb: EventListenerOrEventListenerObject | null,
      opts?: boolean | EventListenerOptions,
    ) => {
      if (cb !== null) {
        set.delete(tuple(type, cb, opts));
        remove(type, cb, opts);
      }
    };
  };
  rows.forEach(spyOn);
  let mode: Mode = "cells";
  let known = true;
  const tracking = () => known && mode !== "off";
  const fingers = new Map<number, Finger>();
  const contacts: Contact[] = [];
  const owed: Lift[] = [];
  // A fling the history knows runs since `flingAt`, knows does not run, or cannot tell.
  let fling: "running" | "none" | "unknown" = "none";
  let flingAt = 0;
  let groupMoved = false;
  let keys = 0;
  const sent: Sent[] = [];
  const record = (bytes: string): boolean => {
    sent.push({
      bytes,
      tracking: tracking(),
      tainted: [...fingers.values()].some((f) => f.tainted && f.retired !== true),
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
  const controller = (el: HTMLElement, send: (bytes: string) => boolean) =>
    createMouseController({
      modes,
      sendReport: send,
      sendReportBatch: send,
      cellSize: () => ({ width: 8, height: CELL_H }),
      termElement: () => el,
      ...(history ? { scrollHistory: () => 1e6 } : {}),
    });
  let mouse = controller(term, record);
  const other = document.createElement("div");
  const otherSent: string[] = [];
  const otherMouse = bystander
    ? controller(other, (bytes) => {
        otherSent.push(bytes);
        return true;
      })
    : null;
  if (bystander) {
    document.body.append(other);
  }
  // Event time runs on across replays, as it does across a page's life.
  let t = replayClock;
  let unseen = false;
  const suppressedEnds: boolean[] = [];
  let wrongCancels = 0;
  const compatSeen: Replay["compat"][number][] = [];
  const unpress = (): void => {
    for (const l of owed) {
      l.pressed = false;
    }
  };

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
    heard = true,
  ): MouseEvent => {
    const ev = new MouseEvent(type, {
      clientX: x,
      clientY: y,
      button: 0,
      buttons: type === "mousedown" ? 1 : 0,
      detail: 1,
      bubbles: true,
      cancelable: true,
    });
    Object.defineProperty(ev, "timeStamp", { value: t });
    if (caps) {
      Object.defineProperty(ev, "sourceCapabilities", { value: { firesTouchEvents: fromTouch } });
    }
    now = t;
    (heard ? term : stopper).dispatchEvent(ev);
    return ev;
  };
  const contactOf = (f: Finger): Contact | undefined => contacts.find((c) => c.key === f.key);
  const causeOf = (c: Contact): Lift["cause"] => {
    const f = [...fingers.values()].find((g) => g.key === c.key);
    if (f !== undefined) {
      return f.swiped === true ? "unknown" : f.cause;
    }
    return c.lift?.cause ?? "unknown";
  };
  // A heard lift the history can place, whose guard the machine closed with no
  // doubt: these are the lifts whose ownership decides a shared point.
  const firm = (c: Contact): boolean =>
    c.lift?.seen === true &&
    c.retired !== true &&
    c.lift.cause !== "unknown" &&
    c.lift.cause !== "stop";
  const compatAt: { readonly x: number; readonly y: number; readonly t: number }[] = [];
  // The browser fires a press, a release and a click only for an uncancelled
  // end of the last finger down.
  const lift = (k: number, cancelable: boolean, seen: boolean, flick = false): void => {
    const f = fingers.get(k);
    if (f === undefined) {
      return;
    }
    const alone = fingers.size === 1;
    // A finger down when its controller was disposed is no part of the new one's gesture.
    const last = [...fingers.values()].every((g) => g === f || g.retired === true);
    // A displaced finger may already be over for the controller, whose end then cancels nothing.
    const suppressed = f.displaced === true ? null : f.suppressed;
    let cancelled = false;
    if (seen) {
      cancelled = touch("touchend", f.target, [k], cancelable).defaultPrevented;
      if (cancelled && f.suppressed === false) {
        wrongCancels++;
      }
      if (suppressed === true && cancelable) {
        suppressedEnds.push(cancelled);
      }
      // The end of a touch the controller knows tells where the others are.
      if (f.retired !== true && f.displaced !== true) {
        for (const g of fingers.values()) {
          g.heardAt = { x: g.x, y: g.y };
        }
      }
    } else if (f.retired !== true) {
      unseen = true;
    }
    fingers.delete(k);
    // The terminal cancels only a cancelable end of a touch that is its own; a
    // disposed one's end reaches it on the row the touch started on, even once removed.
    const prevented = seen && cancelable && suppressed === true;
    const c = contactOf(f);
    if (c !== undefined) {
      c.until = prevented ? t : t + COMPAT_MOUSE_MS;
      c.lift = { seen, cause: f.swiped === true ? "unknown" : f.cause };
    }
    if (seen && last) {
      if (flick && f.flick && suppressed === false && !f.tainted && tracking()) {
        fling = "running";
        flingAt = t;
      } else if (groupMoved) {
        fling = "unknown";
      }
    }
    // Whether the end fires the trio follows from the history; only a touch the
    // history cannot place leaves it to what the terminal did.
    const fires = suppressed === null && seen && cancelable ? !cancelled : !prevented;
    // No browser takes a touch that travelled this far for a tap.
    if (fires && alone && Math.hypot(f.x - f.x0, f.y - f.y0) <= CROWD_PX) {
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
      owed.push({
        key: f.key,
        x: f.x,
        y: f.y,
        t,
        tap,
        seen,
        cause: f.swiped === true ? "unknown" : f.cause,
        next: "down",
        overlapped: false,
        // An unheard lift further off than the guard reaches: nothing tells whose it is.
        displaced:
          f.displaced === true ||
          (!seen && Math.hypot(f.x - f.heardAt.x, f.y - f.heardAt.y) > COMPAT_MOUSE_PX),
        path: f.path,
      });
    }
  };
  const compat = (pick: number, heard: boolean): void => {
    const due = owed.filter((l) => l.next !== "done");
    const l = due[pick % Math.max(1, due.length)];
    if (l === undefined || l.next === "done") {
      return;
    }
    for (const o of owed) {
      if (o !== l && (o.next === "up" || o.next === "click")) {
        o.overlapped = true;
        l.overlapped = true;
      }
    }
    const kind = l.next === "down" ? "mousedown" : l.next === "up" ? "mouseup" : "click";
    l.next = l.next === "down" ? "up" : l.next === "up" ? "click" : "done";
    const crowd = contacts.filter(
      (c) => c.key !== l.key && t <= c.until && Math.hypot(c.x - l.x, c.y - l.y) <= CROWD_PX,
    );
    const late = t - l.t > COMPAT_MOUSE_MS;
    // The controller may give such an event any guard at its point, a finger's included (touch-gesture.ts select).
    if (late || l.displaced === true) {
      const near = (p: { readonly x: number; readonly y: number }) =>
        Math.hypot(p.x - l.x, p.y - l.y) <= COMPAT_MOUSE_PX;
      for (const o of owed) {
        if (o.next !== "done" && o.path.some(near)) {
          o.displaced = true;
        }
      }
      for (const f of fingers.values()) {
        if (f.path.some(near)) {
          f.displaced = true;
        }
      }
    }
    const allOwned = owner(l.cause) && crowd.every((c) => owner(causeOf(c)));
    // Firm lifts at this one point that disagree on whose they are, before any
    // event there could have moved one of them on: each is the terminal's.
    const self = contacts.find((c) => c.key === l.key);
    const cluster = self === undefined ? [] : [self, ...crowd];
    const mixed =
      kind === "mousedown" &&
      !compatAt.some(
        (p) => Math.hypot(p.x - l.x, p.y - l.y) <= 2 * CROWD_PX && t - p.t <= 2 * COMPAT_MOUSE_MS,
      ) &&
      crowd.every((c) => Math.hypot(c.x - l.x, c.y - l.y) <= CROWD_PX / 2) &&
      cluster.every(firm) &&
      new Set(cluster.map((c) => owner(causeOf(c)))).size > 1;
    compatAt.push({ x: l.x, y: l.y, t });
    if (mixed) {
      const keys = new Set(cluster.map((c) => c.key));
      for (const o of owed) {
        if (keys.has(o.key)) {
          o.shared = keys;
        }
      }
    }
    const shared = l.shared;
    const sharedOnly =
      shared !== undefined && crowd.every((c) => shared.has(c.key) || owner(causeOf(c)));
    const at = sent.length;
    // One button: any mouseup may end a press another lift's events interleaved with.
    const pressed = kind === "mouseup" && owed.some((o) => o.pressed === true);
    const releases = kind === "mouseup" && l.pressed === true && !l.overlapped && tracking();
    const ev = mouseEvent(kind, l.x, l.y, true, kind !== "mouseup" || heard);
    const buttons = sent.slice(at).reduce((n, s) => n + (s.bytes.match(BUTTON)?.length ?? 0), 0);
    if (kind === "mousedown") {
      l.pressed = buttons > 0;
    } else if (kind === "mouseup" && buttons > 0) {
      unpress();
    }
    compatSeen.push({
      expect: releases
        ? "release"
        : pressed
          ? "either"
          : late || l.displaced === true
            ? "either"
            : crowd.length > 0
              ? allOwned || sharedOnly
                ? "crowd"
                : "either"
              : owner(l.cause)
                ? l.cause
                : l.cause !== null || l.overlapped
                  ? "either"
                  : l.tap && l.seen
                    ? "click"
                    : tracking()
                      ? "either"
                      : "free",
      kind,
      heard: kind !== "mouseup" || heard,
      buttons,
      prevented: ev.defaultPrevented,
    });
  };
  // A reset ends any fling and makes every touch so far the terminal's.
  const resetAll = (cause: "disarm" | "reset"): void => {
    fling = "none";
    for (const f of fingers.values()) {
      f.tainted = true;
      f.cause = owner(f.cause) ? f.cause : cause;
    }
    for (const l of owed) {
      // A lift the history cannot place may have been a fling's cancelled catch, which fires nothing.
      l.cause = owner(l.cause) || l.cause === "unknown" ? l.cause : cause;
    }
    for (const c of contacts) {
      if (c.lift !== null) {
        c.lift.cause = owner(c.lift.cause) || c.lift.cause === "unknown" ? c.lift.cause : cause;
      }
    }
  };
  // No program saw a touch while tracking was off before and after the change.
  const rekey = (update: () => void): void => {
    const before = `${mode}:${String(known)}`;
    const tracked = tracking();
    update();
    if (known && mode === "off") {
      unpress();
    }
    if (`${mode}:${String(known)}` !== before && (tracked || tracking())) {
      resetAll("reset");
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
        // A finger down when its controller was disposed is no part of the new one's gesture.
        const alone = [...fingers.values()].every((f) => f.retired === true) && !unseen;
        // A fling runs only while no finger is known down, and a new touch stops it.
        const stops = !alone
          ? false
          : fling === "running" && t - flingAt <= FLING_KNOWN_MS
            ? true
            : fling === "none"
              ? false
              : null;
        if (fingers.size === 0) {
          groupMoved = false;
        }
        fling = "none";
        unseen = false;
        // A touch's start tells where the others are.
        for (const f of fingers.values()) {
          f.heardAt = { x: f.x, y: f.y };
        }
        const x = 16 + 40 * cmd.id;
        const key = ++keys;
        fingers.set(cmd.id, {
          x,
          y: cmd.y,
          x0: x,
          y0: cmd.y,
          t0: t,
          alone,
          flick: alone && cmd.flick === true,
          target,
          key,
          suppressed: stops,
          tainted: false,
          path: [{ x, y: cmd.y }],
          heardAt: { x, y: cmd.y },
          cause: stops === true ? "stop" : stops === null ? "unknown" : null,
        });
        contacts.push({ key, x, y: cmd.y, until: Infinity, lift: null });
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
        f.path.push({ x: f.x, y: f.y });
        groupMoved ||= cmd.dx !== 0 || cmd.dy !== 0;
        f.swiped ||= tracking() && (cmd.dx !== 0 || cmd.dy !== 0);
        if (tracking()) {
          f.heardAt = { x: f.x, y: f.y };
        }
        const c = contactOf(f);
        if (c !== undefined) {
          c.x = f.x;
          c.y = f.y;
        }
        touch("touchmove", f.target, [cmd.id], cmd.cancelable);
        return;
      }
      case "up":
        lift(cmd.id, cmd.cancelable, cmd.seen, cmd.flick === true);
        return;
      case "flick":
        run({ c: "down", id: cmd.id, row: 0, y: 400, flick: true });
        run({ c: "move", id: cmd.id, dx: 0, dy: -60, cancelable: true });
        run({ c: "move", id: cmd.id, dx: 0, dy: -60, cancelable: true });
        run({ c: "up", id: cmd.id, cancelable: true, seen: true, flick: true });
        return;
      case "tap":
        run({ c: "down", id: cmd.id, row: 1, y: cmd.far ? 450 : 200 });
        run({ c: "up", id: cmd.id, cancelable: cmd.cancelable, seen: true });
        return;
      case "compat":
        compat(cmd.pick, cmd.heard);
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
          f.suppressed = true;
        }
        resetAll("disarm");
        unpress();
        mouse.disarmGesture();
        return;
      case "dispose":
        // Disposing ends the gesture as a session switch does.
        for (const f of fingers.values()) {
          f.suppressed = true;
        }
        resetAll("disarm");
        for (const f of fingers.values()) {
          f.retired = true;
        }
        for (const c of contacts) {
          c.retired = true;
        }
        unpress();
        mouse.dispose();
        mouse = controller(term, record);
        return;
      case "hidden":
        // A hidden page delivers none of the lifts it misses.
        for (const k of [...fingers.keys()]) {
          lift(k, false, false);
        }
        if (tracking()) {
          resetAll("reset");
        }
        hidden = true;
        document.dispatchEvent(new Event("visibilitychange"));
        hidden = false;
        return;
      case "blur":
        // As on a hidden page, but what each touch landed on is unchanged.
        for (const k of [...fingers.keys()]) {
          lift(k, false, false);
        }
        fling = "none";
        window.dispatchEvent(new FocusEvent("blur"));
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
        // A trackpad click far from every finger, each mouse event after its pointer
        // event. None comes inside a tap's press, release and click, which the
        // browser fires in one task.
        if (owed.some((l) => l.next === "up" || l.next === "click")) {
          return;
        }
        const pointer = (type: string) =>
          term.dispatchEvent(
            new PointerEvent(type, {
              pointerType: "mouse",
              clientX: 300,
              clientY: 40,
              bubbles: true,
            }),
          );
        fling = "none";
        pointer("pointerdown");
        mouseEvent("mousedown", 300, 40, false);
        pointer("pointerup");
        mouseEvent("mouseup", 300, 40, false);
        unpress();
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
    // A closing tap tells the controller of every lift it missed; the
    // browser then fires every compatibility event still owed.
    run({ c: "tap", id: 4, cancelable: true, far: false });
    while (owed.some((l) => l.next !== "done")) {
      compat(0, true);
    }
    for (let k = 0; k < 2000 && frames.size > 0; k++) {
      run({ c: "frames", n: 1 });
    }
    return {
      sent,
      otherSent,
      suppressedEnds,
      wrongCancels,
      compat: compatSeen,
      leftListeners: [...held.values()].reduce((a, b) => a + b.size, 0),
      leftFrames: frames.size,
    };
  } finally {
    mouse.dispose();
    otherMouse?.dispose();
    modes.dispose();
    term.remove();
    other.remove();
    replayClock = t + 2 * COMPAT_MOUSE_MS;
  }
}

let replayClock = 1000;

describe("the mouse controller over generated touch input", SLOW, () => {
  it("sends wheel reports only under tracking, none while a finger from before a reset is down, and none to a terminal no touch reached", async () => {
    await fc.assert(
      fc.property(sequences, ({ history, caps, bystander, commands }) => {
        const r = replay(history, caps, bystander, commands);
        expect(r.otherSent).toEqual([]);
        for (const s of r.sent) {
          if (WHEEL.test(s.bytes)) {
            expect([s.tracking, s.tainted]).toEqual([true, false]);
          }
        }
      }),
    );
  });

  it("cancels the end of a touch that stopped a fling or outlived its session, and of no ordinary touch", async () => {
    let seen = 0;
    await fc.assert(
      fc.property(sequences, ({ history, caps, bystander, commands }) => {
        const r = replay(history, caps, bystander, commands);
        expect(r.wrongCancels).toBe(0);
        const ends = r.suppressedEnds;
        seen += ends.length;
        expect(ends.every(Boolean)).toBe(true);
      }),
      {
        examples: [
          [flingBesideRetired],
          [flingBesideHeldRetired],
          [flingCaughtUncancelable],
          [lateOnHeldFinger],
        ],
      },
    );
    expect(seen).toBeGreaterThan(0);
  });

  it("turns a stopping or outlived touch's compatibility events into nothing, a plain tap's into its press and release, and leaves an untracked tap's alone", async () => {
    const seen = new Map<string, number>();
    await fc.assert(
      fc.property(sequences, ({ history, caps, bystander, commands }) => {
        for (const ev of replay(history, caps, bystander, commands).compat) {
          seen.set(ev.expect, (seen.get(ev.expect) ?? 0) + 1);
          // A reported press may be cancelled (it starts no native selection); a click never is.
          const clickFree = ev.kind !== "click" || !ev.prevented;
          if (ev.expect === "release") {
            // A delivered press is released wherever its mouseup's propagation stops.
            expect([ev.kind, ev.buttons]).toEqual(["mouseup", 1]);
          } else if (ev.expect === "click") {
            const want = ev.kind === "click" || !ev.heard ? 0 : 1;
            expect([ev.kind, ev.buttons, clickFree]).toEqual([ev.kind, want, true]);
          } else if (ev.expect === "free") {
            expect([ev.kind, ev.buttons, clickFree]).toEqual([ev.kind, 0, true]);
          } else if (ev.expect !== "either") {
            // A cause, or a crowd of touches that are each the terminal's.
            expect([ev.kind, ev.buttons, ev.prevented]).toEqual([ev.kind, 0, true]);
          }
        }
      }),
      {
        examples: [
          [crowdedDisarm],
          [crowdedMixed],
          [disposedOnReplacedRow],
          [lateAtSharedPoint],
          [lateOnHeldFinger],
          [lateOnUnheardMove],
          [lateOnUnheardLift],
          [lateWhereTheFingerWas],
          [lateWhereAnotherStartTold],
          [lateWhereAnotherLiftTold],
          [releasedWhileUnknown],
        ],
      },
    );
    const reached = ["stop", "disarm", "reset", "crowd", "click", "free", "release"].map(
      (k) => (seen.get(k) ?? 0) > 0,
    );
    expect(reached).toEqual([true, true, true, true, true, true, true]);
  });

  it("holds no row listener and no frame once every lift is known and the motion ran out", async () => {
    await fc.assert(
      fc.property(sequences, ({ history, caps, bystander, commands }) => {
        const r = replay(history, caps, bystander, commands);
        expect([r.leftListeners, r.leftFrames]).toEqual([0, 0]);
      }),
    );
  });
});

// Taps on two terminals of one page, some held through their terminal's
// session switch, their press, release and click merged in a generated order,
// each landing on a generated element: either terminal or the page. Every
// event of a tap that is not the terminal's reaches its own terminal. When the
// sending taps at a shared point differ in terminal or ownership, or the event
// lands off its tap's terminal, it is the terminal's; a press a program got is
// still released there.
interface Tap {
  readonly k: 0 | 1;
  readonly x: 100 | 112 | 300;
  readonly held: boolean;
  readonly cancelable: boolean;
}

const crossTaps = fc.record({
  caps: fc.boolean(),
  taps: fc.array(
    fc.record({
      k: fc.constantFrom<0 | 1>(0, 1),
      x: fc.constantFrom<100 | 112 | 300>(100, 112, 300),
      held: fc.boolean(),
      cancelable: fc.boolean(),
    }),
    { minLength: 1, maxLength: 5 },
  ),
  order: fc.array(fc.nat(), { minLength: 15, maxLength: 15 }),
  // 0 and 1 are the terminals, 2 the page.
  lands: fc.array(fc.constantFrom<0 | 1 | 2>(0, 1, 2), { minLength: 15, maxLength: 15 }),
});

describe("tap events across two terminals of one page", SLOW, () => {
  it("reach their own tap's terminal, or none when they cannot be told apart or land elsewhere", async () => {
    await fc.assert(
      fc.property(crossTaps, ({ caps, taps, order, lands }) => {
        const page = document.createElement("div");
        document.body.append(page);
        const boxes = [0, 1].map(() => {
          const el = document.createElement("div");
          el.style.cssText = "position: fixed; left: 0; top: 0; width: 800px; height: 400px";
          const row = document.createElement("span");
          el.append(row);
          page.append(el);
          const modes = createModeState();
          modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1002, mouseSGR: true });
          modes.setKnown(true);
          const sent: string[] = [];
          const send = (bytes: string): boolean => {
            sent.push(bytes);
            return true;
          };
          const mouse = createMouseController({
            modes,
            sendReport: send,
            sendReportBatch: send,
            cellSize: () => ({ width: 8, height: CELL_H }),
            termElement: () => el,
          });
          return { el, row, modes, sent, mouse };
        });
        let t = replayClock;
        try {
          const stamp = <E extends Event>(ev: E): E => {
            Object.defineProperty(ev, "timeStamp", { value: t });
            now = t;
            return ev;
          };
          taps.forEach((tap, i) => {
            const box = boxes[tap.k];
            if (box === undefined) {
              return;
            }
            const finger = new Touch({
              identifier: i + 1,
              target: box.row,
              clientX: tap.x,
              clientY: 100,
            });
            t += 40;
            const start = { bubbles: true, cancelable: true, changedTouches: [finger] };
            box.row.dispatchEvent(
              stamp(new TouchEvent("touchstart", { ...start, touches: [finger] })),
            );
            if (tap.held) {
              box.mouse.disarmGesture();
            }
            t += 20;
            const end = stamp(
              new TouchEvent("touchend", {
                bubbles: true,
                cancelable: tap.cancelable,
                changedTouches: [finger],
                touches: [],
              }),
            );
            box.row.dispatchEvent(end);
            expect(end.defaultPrevented).toBe(tap.held && tap.cancelable);
          });
          const owned = (i: number) => taps.some((o, j) => j >= i && o.held && o.k === taps[i]?.k);
          const sends = (tap: Tap) => !(tap.held && tap.cancelable);
          const fits = (a: Tap, b: Tap) => Math.abs(a.x - b.x) <= 16;
          const queues = taps.map((tap, i) =>
            (sends(tap) ? (["mousedown", "mouseup", "click"] as const) : []).map((type) => ({
              i,
              type,
            })),
          );
          const merged: { i: number; type: "mousedown" | "mouseup" | "click" }[] = [];
          for (let n = 0; queues.some((q) => q.length > 0); n++) {
            const live = queues.filter((q) => q.length > 0);
            const next = live[(order[n % order.length] ?? 0) % live.length]?.shift();
            if (next !== undefined) {
              merged.push(next);
            }
          }
          // Whether each terminal's program holds a press, and whether each tap's press reached it.
          const held = [false, false];
          const pressed = taps.map(() => false);
          merged.forEach(({ i, type }, n) => {
            const tap = taps[i];
            const target = [boxes[0]?.el, boxes[1]?.el, page][lands[n % lands.length] ?? 2];
            if (tap === undefined || target === undefined) {
              return;
            }
            t += 1;
            const before = boxes.map((b) => b.sent.length);
            const ev = stamp(
              new MouseEvent(type, {
                clientX: tap.x,
                clientY: 100,
                button: 0,
                buttons: type === "mousedown" ? 1 : 0,
                detail: 1,
                bubbles: true,
                cancelable: true,
              }),
            );
            if (caps) {
              Object.defineProperty(ev, "sourceCapabilities", {
                value: { firesTouchEvents: true },
              });
            }
            target.dispatchEvent(ev);
            const reports = boxes.map(
              (b, k) => b.sent.slice(before[k]).join("").match(BUTTON) ?? [],
            );
            const near = taps.flatMap((o, j) =>
              fits(o, tap) && sends(o) ? [`${String(o.k)}:${String(owned(j))}`] : [],
            );
            const theirs = owned(i) || new Set(near).size > 1 || target !== boxes[tap.k]?.el;
            const got = reports.map((r) => r.map((s) => s.slice(-1)));
            // A press of its own tap is released there; the page has one compatibility
            // mouse, so a mouseup may also end a press a program holds from another tap.
            const want = [0, 1].map((k): string[] => {
              if (type === "mousedown") {
                return k === tap.k && !theirs ? ["M"] : [];
              }
              const owes = k === tap.k && pressed[i] === true;
              return type === "mouseup" && held[k] === true && (owes || got[k]?.length === 1)
                ? ["m"]
                : [];
            });
            want.forEach((w, k) => {
              held[k] = w[0] === "M" || (held[k] === true && w[0] !== "m");
            });
            pressed[i] = want[tap.k]?.[0] === "M";
            // A reported press or release may be cancelled; a click the program got never is.
            const prevented = theirs || (type !== "click" && ev.defaultPrevented);
            expect([reports.map((r) => r.map((s) => s.slice(-1))), ev.defaultPrevented]).toEqual([
              want,
              prevented,
            ]);
          });
        } finally {
          for (const b of boxes) {
            b.mouse.dispose();
            b.modes.dispose();
          }
          page.remove();
          replayClock = t + 2 * COMPAT_MOUSE_MS;
        }
      }),
    );
  });
});
