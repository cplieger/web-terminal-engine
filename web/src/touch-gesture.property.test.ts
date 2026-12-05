// Generated touch, mode, session, frame and mouse sequences against the
// gesture machine's safety rules, each checked at every step, and against
// its one liveness rule: a swipe under tracking is always taken. The expected
// side of each rule comes from the input history and the effects already
// emitted, never from the machine's state: which touch stopped a fling comes
// from a flick the history knows took, never from the frames the machine asked for.
import fc from "fast-check";
import { describe, expect, it } from "vitest";

import {
  arbitrate,
  COMPAT_MOUSE_MS,
  createGestureState,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
  type TrackingMode,
} from "./touch-gesture.js";

type Command =
  | {
      readonly c: "down";
      readonly id: number;
      readonly node: number;
      readonly x: number;
      readonly y: number;
      // The start of a flick.
      readonly flick?: true;
    }
  // One finger moves, or every finger by the same amount.
  | {
      readonly c: "move";
      readonly id: number | "all";
      readonly dx: number;
      readonly dy: number;
      readonly cancelable: boolean;
    }
  | {
      readonly c: "up";
      readonly id: number;
      readonly cancelable: boolean;
      readonly seen: boolean;
      // The lift of a flick, which the history knows launches a fling.
      readonly flick?: true;
    }
  | { readonly c: "cancel"; readonly id: number }
  | { readonly c: "tracking"; readonly mode: TrackingMode }
  | { readonly c: "known"; readonly known: boolean }
  | { readonly c: "disarm" }
  | { readonly c: "frame" }
  | { readonly c: "hidden" }
  | { readonly c: "blur" }
  // A mouse event far from every finger, physical or touch-derived.
  | {
      readonly c: "mouse";
      readonly kind: "down" | "up" | "move" | "click" | "wheel";
      readonly source: "physical" | "touch";
    }
  // The next of the browser's compatibility press, release and click at a tap's
  // lift, picked among the lifts still owed them; a release the terminal never
  // hears is a mouseup stopped before it.
  | { readonly c: "compat"; readonly pick: number; readonly heard: boolean }
  | { readonly c: "history"; readonly room: number }
  | { readonly c: "wait"; readonly ms: number }
  // A fast one-finger swipe that lifts at speed, and a tap: the generator's way to flings and their stops.
  | { readonly c: "flick"; readonly id: number; readonly dy: number }
  | { readonly c: "tap"; readonly id: number; readonly cancelable: boolean; readonly far: boolean }
  // A flick, then a tap that stops it with an uncancelable end.
  | { readonly c: "stop"; readonly id: number }
  // Every finger still down lifts where the terminal hears nothing.
  | { readonly c: "lift all unseen" };

const id = fc.integer({ min: 1, max: 3 });
// The row nodes a touch can start on.
const nodes: readonly EventTarget[] = [new EventTarget(), new EventTarget()];
const command: fc.Arbitrary<Command> = fc.oneof(
  {
    weight: 4,
    arbitrary: fc.record({
      c: fc.constant("down" as const),
      id,
      node: fc.integer({ min: 0, max: nodes.length - 1 }),
      x: fc.integer({ min: 0, max: 300 }),
      y: fc.integer({ min: 0, max: 300 }),
    }),
  },
  {
    weight: 8,
    arbitrary: fc.record({
      c: fc.constant("move" as const),
      id: fc.oneof(id, fc.constant("all" as const)),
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
  { weight: 1, arbitrary: fc.record({ c: fc.constant("cancel" as const), id }) },
  {
    weight: 1,
    arbitrary: fc.record({
      c: fc.constant("tracking" as const),
      mode: fc.constantFrom<TrackingMode>("off", "cells", "pixels"),
    }),
  },
  { weight: 1, arbitrary: fc.record({ c: fc.constant("known" as const), known: fc.boolean() }) },
  { weight: 1, arbitrary: fc.constant({ c: "disarm" as const }) },
  { weight: 4, arbitrary: fc.constant({ c: "frame" as const }) },
  { weight: 1, arbitrary: fc.constant({ c: "hidden" as const }) },
  { weight: 1, arbitrary: fc.constant({ c: "blur" as const }) },
  {
    weight: 2,
    arbitrary: fc.record({
      c: fc.constant("mouse" as const),
      kind: fc.constantFrom("down", "up", "move", "click", "wheel"),
      source: fc.constantFrom("physical", "touch"),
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
    arbitrary: fc.record({ c: fc.constant("history" as const), room: fc.constantFrom(0, 0.5, 40) }),
  },
  {
    weight: 2,
    arbitrary: fc.record({ c: fc.constant("wait" as const), ms: fc.integer({ min: 1, max: 600 }) }),
  },
  {
    weight: 3,
    arbitrary: fc.record({ c: fc.constant("flick" as const), id, dy: fc.constantFrom(-60, 60) }),
  },
  {
    weight: 3,
    arbitrary: fc.record({
      c: fc.constant("tap" as const),
      id,
      cancelable: fc.boolean(),
      far: fc.boolean(),
    }),
  },
  { weight: 1, arbitrary: fc.constant({ c: "lift all unseen" as const }) },
  { weight: 2, arbitrary: fc.record({ c: fc.constant("stop" as const), id }) },
);

const sequences = fc.record({
  history: fc.boolean(),
  commands: fc.array(command, { maxLength: 60 }),
});

// Why the history says a touch is the terminal's: it stopped a fling the
// history knows ran, it was down at a disarm, or a reset (a disarm, or a mode
// change or hidden page with tracking on) came between its start and its compatibility events.
type Cause = "stop" | "disarm" | "reset";

interface Finger {
  x: number;
  y: number;
  readonly target: EventTarget | null;
  // Whether it stopped a fling or was down at a disarm; null when the history cannot tell.
  suppressed: boolean | null;
  // Down when the session or the tracking modes changed.
  tainted: boolean;
  cause: Cause | "unknown" | null;
  // Started a flick with no other finger down or lifted unheard, so its lift launches a fling.
  readonly flick: boolean;
  // Moved while tracking was on: the machine may have taken it as a swipe, which fires no mouse events.
  swiped?: boolean;
  readonly key: number;
}

// Where a touch's compatibility events can land: its last point, from its
// start until COMPAT_MOUSE_MS after its lift.
interface Contact {
  readonly key: number;
  x: number;
  y: number;
  until: number;
}

// A last finger's lift the browser follows with a press, a release and a click.
interface Lift {
  readonly key: number;
  readonly x: number;
  readonly y: number;
  readonly t: number;
  cause: Cause | "unknown" | null;
  next: "down" | "up" | "click" | "done";
}

/** One applied step, with the input-history model before it. */
interface Applied {
  readonly before: GestureState;
  readonly event: GestureEvent;
  readonly after: GestureState;
  readonly effects: readonly GestureEffect[];
  readonly tracks: boolean;
  readonly tainted: boolean;
  // The lift whose compatibility event this is, and whether another touch's
  // events could land at the same point.
  readonly compatOf: Lift | null;
  readonly crowded: boolean;
  // The model's view of the finger a touchend lifts.
  readonly lifting: Finger | null;
}

const owner = (c: Lift["cause"]): c is Cause => c === "stop" || c === "disarm" || c === "reset";

const FAR = -5000;
// Twice the 16 px radius at which the machine matches a mouse event to a touch,
// so a point it could give to another touch is left out.
const CROWD_PX = 32;
// A fling launched at the speed cap runs well past this (FLING_TAU_MS 325 from 8 to 0.05 px/ms).
const FLING_KNOWN_MS = 1000;

function expand(cmd: Command): Command[] {
  if (cmd.c === "flick") {
    const move = { c: "move", id: cmd.id, dx: 0, dy: cmd.dy, cancelable: true } as const;
    return [
      { c: "down", id: cmd.id, node: 0, x: 150, y: 150, flick: true },
      move,
      move,
      { c: "up", id: cmd.id, cancelable: true, seen: true, flick: true },
    ];
  }
  if (cmd.c === "stop") {
    return [
      ...expand({ c: "flick", id: cmd.id, dy: -60 }),
      { c: "frame" },
      { c: "down", id: cmd.id, node: 1, x: 40, y: 40 },
      { c: "up", id: cmd.id, cancelable: false, seen: true },
    ];
  }
  if (cmd.c === "tap") {
    const at = cmd.far ? 240 : 40;
    return [
      { c: "down", id: cmd.id, node: 1, x: at, y: at },
      { c: "up", id: cmd.id, cancelable: cmd.cancelable, seen: true },
    ];
  }
  return [cmd];
}

// Runs the commands as a browser would deliver them: an unseen lift reaches
// the machine only through the next start's touch list, and a compatibility
// event lands where its finger lifted.
function* deliver(history: boolean, commands: readonly Command[]): Generator<Applied> {
  let mode: TrackingMode = "cells";
  let known = true;
  const context = (): GestureEvent => ({
    type: "context",
    mode: known ? mode : "off",
    modes: `${mode}:${String(known)}`,
    geometry: "",
  });
  let state = step(createGestureState({ history }), context()).state;
  const fingers = new Map<number, Finger>();
  const contacts: Contact[] = [];
  const owed: Lift[] = [];
  // A fling the history knows runs since `flingAt`, knows does not run, or cannot tell.
  let fling: "running" | "none" | "unknown" = "none";
  let flingAt = 0;
  // Whether any finger moved since the group's first finger went down.
  let groupMoved = false;
  let unseen = false;
  let keys = 0;
  let t = 0;
  const clock = () => ({ t, now: t });
  const key = () => (known ? mode : "off");
  const points = () => [...fingers].map(([k, f]) => ({ id: k, x: f.x, y: f.y, target: f.target }));
  const apply = function* (
    event: GestureEvent,
    compatOf: Lift | null = null,
    lifting: Finger | null = null,
  ): Generator<Applied> {
    const tainted = [...fingers.values()].some((f) => f.tainted);
    const crowded =
      compatOf !== null &&
      contacts.some(
        (c) =>
          c.key !== compatOf.key &&
          t <= c.until &&
          Math.hypot(c.x - compatOf.x, c.y - compatOf.y) <= CROWD_PX,
      );
    const r = step(state, event);
    yield {
      before: state,
      event,
      after: r.state,
      effects: r.effects,
      tracks: key() !== "off",
      tainted,
      compatOf,
      crowded,
      lifting,
    };
    state = r.state;
    // The host answers a step's wheel effects once its reports have left.
    const wheel = r.effects.find((f) => f.type === "wheel");
    if (wheel !== undefined) {
      const anchor = { col: wheel.col, row: wheel.row, perPayload: 1 };
      state = step(state, { type: "sent", anchor, runs: [], payloads: 0, at: t }).state;
    }
  };
  // A reset ends any fling and makes every touch so far the terminal's.
  const resetAll = (cause: "disarm" | "reset") => {
    fling = "none";
    for (const f of fingers.values()) {
      f.tainted = true;
      f.cause = owner(f.cause) ? f.cause : cause;
    }
    for (const l of owed) {
      // A lift the history cannot place may have been a fling's cancelled catch, which fires nothing.
      l.cause = owner(l.cause) || l.cause === "unknown" ? l.cause : cause;
    }
  };
  // No program saw a touch while tracking was off before and after the change.
  const rekey = (update: () => void) => {
    const before = `${mode}:${String(known)}`;
    const tracked = key() !== "off";
    update();
    if (`${mode}:${String(known)}` !== before && (tracked || key() !== "off")) {
      resetAll("reset");
    }
  };
  for (const cmd of commands.flatMap(expand)) {
    t += 4;
    switch (cmd.c) {
      case "down": {
        if (fingers.has(cmd.id)) {
          break;
        }
        const target = nodes[cmd.node] ?? null;
        const alone = fingers.size === 0 && !unseen;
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
        const k = ++keys;
        fingers.set(cmd.id, {
          x: cmd.x,
          y: cmd.y,
          target,
          suppressed: stops,
          tainted: false,
          cause: stops === true ? "stop" : stops === null ? "unknown" : null,
          flick: alone && cmd.flick === true,
          key: k,
        });
        contacts.push({ key: k, x: cmd.x, y: cmd.y, until: Infinity });
        const p = { id: cmd.id, x: cmd.x, y: cmd.y, target };
        yield* apply({
          type: "start",
          ...clock(),
          cancelable: true,
          changed: [{ ...p, anchor: { col: 2, row: 5, perPayload: 4 } }],
          active: points(),
          rowPx: 16,
        });
        break;
      }
      case "move": {
        const moving = cmd.id === "all" ? [...fingers.values()] : [fingers.get(cmd.id)];
        if (moving[0] === undefined) {
          break;
        }
        for (const f of moving) {
          if (f !== undefined) {
            f.x += cmd.dx;
            f.y += cmd.dy;
            groupMoved ||= cmd.dx !== 0 || cmd.dy !== 0;
            f.swiped ||= key() !== "off" && (cmd.dx !== 0 || cmd.dy !== 0);
            follow(f);
          }
        }
        yield* apply({ type: "move", ...clock(), cancelable: cmd.cancelable, points: points() });
        break;
      }
      case "up":
      case "cancel": {
        const f = fingers.get(cmd.id);
        if (f === undefined) {
          break;
        }
        fingers.delete(cmd.id);
        const seen = cmd.c === "cancel" || cmd.seen;
        // The terminal cancels only a cancelable end of a touch that is its own; a
        // cancelled end or a touchcancel fires no compatibility events.
        const prevented =
          cmd.c === "cancel" || (cmd.seen && cmd.cancelable && f.suppressed === true);
        const c = contacts.find((x) => x.key === f.key);
        if (c !== undefined) {
          c.until = prevented ? t : t + COMPAT_MOUSE_MS;
        }
        if (!prevented && fingers.size === 0) {
          owed.push({
            key: f.key,
            x: f.x,
            y: f.y,
            t,
            cause: f.swiped === true ? "unknown" : f.cause,
            next: "down",
          });
        }
        if (!seen) {
          unseen = true;
          break;
        }
        if (fingers.size === 0 && cmd.c === "up") {
          const flick =
            cmd.flick === true &&
            f.flick &&
            f.suppressed === false &&
            !f.tainted &&
            key() !== "off";
          if (flick) {
            fling = "running";
            flingAt = t;
          } else if (groupMoved) {
            fling = "unknown";
          }
        }
        yield* apply(
          {
            type: cmd.c === "up" ? "end" : "cancel",
            ...clock(),
            cancelable: cmd.c === "up" && cmd.cancelable,
            changed: [{ id: cmd.id, x: f.x, y: f.y, target: f.target }],
            active: points(),
          },
          null,
          f,
        );
        break;
      }
      case "tracking":
        rekey(() => {
          mode = cmd.mode;
        });
        yield* apply(context());
        break;
      case "known":
        rekey(() => {
          known = cmd.known;
        });
        yield* apply(context());
        break;
      case "disarm":
        for (const f of fingers.values()) {
          f.suppressed = true;
        }
        resetAll("disarm");
        yield* apply({ type: "disarm" });
        break;
      case "lift all unseen":
        for (const k of [...fingers.keys()]) {
          liftUnseen(k);
        }
        break;
      case "frame":
        yield* apply({ type: "frame", ...clock(), sendable: true });
        break;
      case "hidden":
        // The machine forgets every finger: their lifts stay unheard.
        for (const k of [...fingers.keys()]) {
          liftUnseen(k);
        }
        if (key() !== "off") {
          resetAll("reset");
        }
        yield* apply({ type: "hidden" });
        break;
      case "blur":
        // As on a hidden page, but what each touch landed on is unchanged.
        for (const k of [...fingers.keys()]) {
          liftUnseen(k);
        }
        fling = "none";
        yield* apply({ type: "blur" });
        break;
      case "mouse":
        if (cmd.source === "physical" && (cmd.kind === "down" || cmd.kind === "wheel")) {
          fling = "none";
        }
        yield* apply({ type: "mouse", t, kind: cmd.kind, source: cmd.source, x: FAR, y: FAR });
        break;
      case "compat": {
        const due = owed.filter((l) => l.next !== "done");
        const l = due[cmd.pick % Math.max(1, due.length)];
        if (l === undefined || l.next === "done") {
          break;
        }
        const kind = l.next;
        l.next = kind === "down" ? "up" : kind === "up" ? "click" : "done";
        if (kind === "up" && !cmd.heard) {
          break;
        }
        yield* apply({ type: "mouse", t, kind, source: "touch", x: l.x, y: l.y }, l);
        break;
      }
      case "history":
        yield* apply({ type: "history", room: cmd.room });
        break;
      case "wait":
        t += cmd.ms;
        break;
      case "flick":
      case "tap":
      case "stop":
        break;
    }
  }

  function follow(f: Finger): void {
    const c = contacts.find((x) => x.key === f.key);
    if (c !== undefined) {
      c.x = f.x;
      c.y = f.y;
    }
  }

  // A lift the terminal never hears, which the browser still follows with compatibility events.
  function liftUnseen(k: number): void {
    const f = fingers.get(k);
    if (f !== undefined) {
      fingers.delete(k);
      unseen = true;
      const c = contacts.find((x) => x.key === f.key);
      if (c !== undefined) {
        c.until = t + COMPAT_MOUSE_MS;
      }
      if (fingers.size === 0) {
        owed.push({
          key: f.key,
          x: f.x,
          y: f.y,
          t,
          cause: f.swiped === true ? "unknown" : f.cause,
          next: "down",
        });
      }
    }
  }
}

const wheels = (fx: readonly GestureEffect[]) =>
  fx.filter((e) => e.type === "wheel" || e.type === "history");

describe("touch gesture machine properties", () => {
  it("sends no wheel report while tracking is off", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          if (a.effects.some((e) => e.type === "wheel")) {
            expect(a.tracks).toBe(true);
          }
        }
      }),
    );
  });

  it("moves nothing while a finger down at a session or mode change is still down", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          if (a.tainted) {
            expect(wheels(a.effects)).toEqual([]);
          }
        }
      }),
    );
  });

  // A compatibility event may also retire the contact whose lift it shows, letting go of its path.
  const suppressions = (fx: readonly GestureEffect[]) => fx.filter((f) => f.type === "suppress");

  // One sequence per counted branch, so the count below never rests on what the generator happened to draw.
  const compat = (n: number): Command[] =>
    Array.from({ length: n }, () => ({ c: "compat", pick: 0, heard: true }));
  const lifted = (between: Command): Command[] => [
    { c: "down", id: 1, node: 1, x: 40, y: 40 },
    between,
    { c: "up", id: 1, cancelable: false, seen: true },
    ...compat(3),
  ];
  const everyOwner: [{ history: boolean; commands: Command[] }][] = [
    // The flick's own lift is owed first.
    [{ history: false, commands: [{ c: "stop", id: 1 }, ...compat(6)] }],
    [{ history: false, commands: lifted({ c: "disarm" }) }],
    [{ history: false, commands: lifted({ c: "tracking", mode: "pixels" }) }],
    [
      {
        history: false,
        commands: [{ c: "tap", id: 1, cancelable: false, far: false }, ...compat(3)],
      },
    ],
  ];

  it("lets no compatibility event out of a touch that stopped a fling or outlived a reset, and keeps every other touch's", () => {
    const owners = new Map<Cause, number>();
    let free = 0;
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          const l = a.compatOf;
          if (a.event.type !== "mouse" || l === null || a.crowded) {
            continue;
          }
          if (owner(l.cause) && a.event.t - l.t <= COMPAT_MOUSE_MS) {
            owners.set(l.cause, (owners.get(l.cause) ?? 0) + 1);
            expect(suppressions(a.effects)).toEqual([{ type: "suppress" }]);
          } else if (l.cause === null) {
            free++;
            expect(suppressions(a.effects)).toEqual([]);
          }
        }
      }),
      { examples: everyOwner },
    );
    const seen = [
      owners.get("stop") ?? 0,
      owners.get("disarm") ?? 0,
      owners.get("reset") ?? 0,
      free,
    ];
    expect(seen.map((n) => n > 0)).toEqual([true, true, true, true]);
  });

  it("cancels the end of a touch that stopped a fling or outlived its session", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          if (a.event.type === "end" && a.event.cancelable && a.lifting?.suppressed === true) {
            expect(a.effects).toContainEqual({ type: "prevent" });
          }
        }
      }),
    );
  });

  it("starts no fling and moves nothing once the gesture is released to the browser", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          const e = a.event;
          // A start is a new group when each of the group's contacts is gone from
          // its touch list or restarted by it.
          const over =
            e.type === "start" &&
            [...a.before.contacts.keys()].every(
              (k) => !e.active.some((p) => p.id === k) || e.changed.some((p) => p.id === k),
            );
          if (a.before.phase.kind !== "released" || over) {
            continue;
          }
          expect(["released", "idle"]).toContain(a.after.phase.kind);
          expect(wheels(a.effects)).toEqual([]);
          // Only the cancelled end of a suppressed touch is still prevented.
          if (e.type !== "end" || a.lifting?.suppressed === false) {
            expect(a.effects.filter((x) => x.type === "prevent")).toEqual([]);
          }
        }
      }),
    );
  });

  it("holds no listener and wants no frame once idle", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        const listened = new Set<number>();
        let frames = false;
        for (const a of deliver(history, commands)) {
          for (const e of a.effects) {
            if (e.type === "listen") {
              expect(listened.has(e.id)).toBe(false);
              listened.add(e.id);
            } else if (e.type === "unlisten") {
              expect(listened.delete(e.id)).toBe(true);
            } else if (e.type === "frames") {
              frames = e.on;
            }
          }
          if (a.after.phase.kind === "idle") {
            expect([[...listened], frames, a.after.contacts.size]).toEqual([[], false, 0]);
          }
        }
      }),
    );
  });

  it("takes a flick under tracking after any history of touches, modes and lifts", () => {
    fc.assert(
      fc.property(sequences, id, fc.constantFrom(-60, 60), ({ history, commands }, flickId, dy) => {
        const applied = [
          ...deliver(history, [
            ...commands,
            { c: "lift all unseen" },
            { c: "known", known: true },
            { c: "tracking", mode: "cells" },
            { c: "flick", id: flickId, dy },
          ]),
        ];
        const down = applied.findLastIndex((a) => a.event.type === "start");
        const swipe = applied.slice(down, -1).flatMap((a) => a.effects);
        expect(swipe.some((e) => e.type === "wheel")).toBe(true);
      }),
    );
  });
});

// Taps on one or two terminals of a document, some held through their
// terminal's session switch, at points that do or do not fit one another. A
// tap is the terminal's when its terminal switched session after it started;
// a held tap with a cancelable end is cancelled and sends no mouse events. The
// taps at 100 and 112 share every event's point: their events go to their
// lifts in lift order, and when the sending taps there disagree on whose they
// are, every one of their events is the terminal's.
interface Tap {
  readonly k: 0 | 1;
  readonly x: 100 | 112 | 300;
  readonly held: boolean;
  readonly cancelable: boolean;
}

const taps = fc.record({
  shared: fc.boolean(),
  taps: fc.array(
    fc.record({
      k: fc.constantFrom<0 | 1>(0, 1),
      x: fc.constantFrom<100 | 112 | 300>(100, 112, 300),
      held: fc.boolean(),
      cancelable: fc.boolean(),
    }),
    { minLength: 1, maxLength: 6 },
  ),
  order: fc.array(fc.nat(), { minLength: 18, maxLength: 18 }),
});

describe("compatibility events arbitrated across the terminals of one document", () => {
  it("are the terminal's for a tap that is, and reach the host for a tap no such tap is near", () => {
    fc.assert(
      fc.property(taps, ({ shared, taps: list, order }) => {
        const tapsOf: readonly Tap[] = list.map((t) => (shared ? { ...t, k: 0 } : t));
        let states = [0, 1].map(
          () =>
            step(createGestureState({ history: false }), {
              type: "context",
              mode: "cells",
              modes: "1000 sgr known",
              geometry: "8x16:80x40",
            }).state,
        );
        tapsOf.forEach((tap, i) => {
          const p = { id: i + 1, x: tap.x, y: 100, target: null };
          const events: GestureEvent[] = [
            {
              type: "start",
              t: 60 * i,
              now: 60 * i,
              cancelable: true,
              changed: [{ ...p, anchor: { col: 3, row: 13, perPayload: 4 } }],
              active: [p],
              rowPx: 16,
            },
            ...(tap.held ? [{ type: "disarm" } as const] : []),
            {
              type: "end",
              t: 60 * i + 40,
              now: 60 * i + 40,
              cancelable: tap.cancelable,
              changed: [p],
              active: [],
            },
          ];
          states = states.map((s, k) =>
            k === tap.k ? events.reduce((x, e) => step(x, e).state, s) : s,
          );
        });
        const ownedTap = (i: number) =>
          tapsOf.some((t, j) => j >= i && t.held && t.k === tapsOf[i]?.k);
        const sends = (t: Tap) => !(t.held && t.cancelable);
        const fits = (a: Tap, b: Tap) => Math.abs(a.x - b.x) <= 16;
        // Each sending tap's lift, oldest first, with how far its events got.
        const lifts = tapsOf.flatMap((t, i) =>
          sends(t) ? [{ i, stage: "none" as "none" | "down" | "up" | "done" }] : [],
        );
        const recipient = (tap: Tap, kind: "down" | "up" | "click"): number | undefined => {
          const want = kind === "down" ? ["none"] : kind === "up" ? ["down"] : ["down", "up"];
          const l = lifts.find((x) => fits(tapsOf[x.i] ?? tap, tap) && want.includes(x.stage));
          if (l !== undefined) {
            l.stage = kind === "click" ? "done" : kind;
          }
          return l === undefined ? undefined : tapsOf[l.i]?.k;
        };
        // Each sending tap's press, release and click, merged in a generated order that keeps each trio's own.
        const queues = tapsOf.map((t, i) =>
          (sends(t) ? (["down", "up", "click"] as const) : []).map((kind) => ({
            i,
            kind,
          })),
        );
        const merged: { i: number; kind: "down" | "up" | "click" }[] = [];
        for (let n = 0; queues.some((q) => q.length > 0); n++) {
          const live = queues.filter((q) => q.length > 0);
          const q = live[(order[n % order.length] ?? 0) % live.length];
          const next = q?.shift();
          if (next !== undefined) {
            merged.push(next);
          }
        }
        const t0 = 60 * tapsOf.length + 10;
        merged.forEach(({ i, kind }, n) => {
          const tap = tapsOf[i];
          if (tap === undefined) {
            return;
          }
          const r = arbitrate(states, {
            type: "mouse",
            t: t0 + n,
            kind,
            source: "touch",
            x: tap.x,
            y: 100,
          });
          states = r.steps.map((x) => x.state);
          const taker = r.index === null ? undefined : r.steps[r.index];
          const suppressed = taker?.effects.some((f) => f.type === "suppress") === true;
          const near = tapsOf.flatMap((t, j) =>
            fits(t, tap) && sends(t) ? [`${String(t.k)}:${String(ownedTap(j))}`] : [],
          );
          const mixed = new Set(near).size > 1;
          expect([r.index, suppressed]).toEqual([recipient(tap, kind), ownedTap(i) || mixed]);
        });
      }),
    );
  });
});
