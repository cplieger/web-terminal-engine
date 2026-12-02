// Generated touch, mode, session, frame and mouse sequences against the
// gesture machine's safety rules, each checked at every step, and against
// its one liveness rule: a swipe under tracking is always taken. The expected
// side of each rule comes from the input history and the effects already
// emitted, never from the machine's state.
import fc from "fast-check";
import { describe, expect, it } from "vitest";

import {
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
    }
  // One finger moves, or every finger by the same amount.
  | {
      readonly c: "move";
      readonly id: number | "all";
      readonly dx: number;
      readonly dy: number;
      readonly cancelable: boolean;
    }
  | { readonly c: "up"; readonly id: number; readonly cancelable: boolean; readonly seen: boolean }
  | { readonly c: "cancel"; readonly id: number }
  | { readonly c: "tracking"; readonly mode: TrackingMode }
  | { readonly c: "known"; readonly known: boolean }
  | { readonly c: "disarm" }
  | { readonly c: "frame" }
  | { readonly c: "hidden" }
  // A mouse event far from every finger, physical or touch-derived.
  | {
      readonly c: "mouse";
      readonly kind: "down" | "up" | "move" | "click" | "wheel";
      readonly source: "physical" | "touch";
    }
  // The browser's compatibility press, release and click at a finger's last lift.
  | { readonly c: "compat"; readonly id: number }
  | { readonly c: "history"; readonly room: number }
  | { readonly c: "wait"; readonly ms: number }
  // A fast one-finger swipe that lifts at speed, and a tap: the generator's way to flings and their stops.
  | { readonly c: "flick"; readonly id: number; readonly dy: number }
  | { readonly c: "tap"; readonly id: number; readonly cancelable: boolean }
  // A flick, then a tap that stops it with an uncancelable end, then its compatibility events.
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
  {
    weight: 2,
    arbitrary: fc.record({
      c: fc.constant("mouse" as const),
      kind: fc.constantFrom("down", "up", "move", "click", "wheel"),
      source: fc.constantFrom("physical", "touch"),
    }),
  },
  { weight: 3, arbitrary: fc.record({ c: fc.constant("compat" as const), id }) },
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
    arbitrary: fc.record({ c: fc.constant("tap" as const), id, cancelable: fc.boolean() }),
  },
  { weight: 1, arbitrary: fc.constant({ c: "lift all unseen" as const }) },
  { weight: 2, arbitrary: fc.record({ c: fc.constant("stop" as const), id }) },
);

const sequences = fc.record({
  history: fc.boolean(),
  commands: fc.array(command, { maxLength: 60 }),
});

interface Finger {
  x: number;
  y: number;
  readonly target: EventTarget | null;
  // Started while a fling ran, or down when the terminal switched sessions.
  suppressed: boolean;
  // Down when the session or the tracking modes changed.
  tainted: boolean;
}

// What the input history says about a finger's last lift.
interface Lift {
  readonly x: number;
  readonly y: number;
  readonly t: number;
  readonly suppressed: boolean;
  // How the terminal heard it end: cancelled touchend, uncancelled, or not at all.
  readonly heard: "prevented" | "uncancelled" | "unseen";
  // A later tap's seen end, whose own compatibility events come first.
  overtaken: boolean;
  compat: boolean;
}

/** One applied step, with the input-history model before it. */
interface Applied {
  readonly before: GestureState;
  readonly event: GestureEvent;
  readonly after: GestureState;
  readonly effects: readonly GestureEffect[];
  readonly tracks: boolean;
  readonly tainted: boolean;
  readonly compatOf: Lift | null;
  // The model's view of the finger a touchend lifts.
  readonly lifting: Finger | null;
}

const FAR = -5000;

function expand(cmd: Command): Command[] {
  if (cmd.c === "flick") {
    const move = { c: "move", id: cmd.id, dx: 0, dy: cmd.dy, cancelable: true } as const;
    return [
      { c: "down", id: cmd.id, node: 0, x: 150, y: 150 },
      move,
      move,
      { c: "up", id: cmd.id, cancelable: true, seen: true },
    ];
  }
  if (cmd.c === "stop") {
    return [
      ...expand({ c: "flick", id: cmd.id, dy: -60 }),
      { c: "frame" },
      { c: "down", id: cmd.id, node: 1, x: 40, y: 40 },
      { c: "up", id: cmd.id, cancelable: false, seen: true },
      { c: "compat", id: cmd.id },
    ];
  }
  if (cmd.c === "tap") {
    return [
      { c: "down", id: cmd.id, node: 1, x: 40, y: 40 },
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
  const lifts = new Map<number, Lift>();
  // Frames requested and no lift unheard since: a fling is running.
  let framesOn = false;
  let unseen = false;
  let t = 0;
  const clock = () => ({ t, now: t, batch: true });
  const key = () => (known ? mode : "off");
  const points = () => [...fingers].map(([k, f]) => ({ id: k, x: f.x, y: f.y, target: f.target }));
  const apply = function* (
    event: GestureEvent,
    compatOf: Lift | null = null,
    lifting: Finger | null = null,
  ): Generator<Applied> {
    const tainted = [...fingers.values()].some((f) => f.tainted);
    const r = step(state, event);
    yield {
      before: state,
      event,
      after: r.state,
      effects: r.effects,
      tracks: key() !== "off",
      tainted,
      compatOf,
      lifting,
    };
    state = r.state;
    for (const e of r.effects) {
      if (e.type === "frames") {
        framesOn = e.on;
      }
    }
  };
  const rekey = (update: () => void) => {
    const before = `${mode}:${String(known)}`;
    update();
    if (`${mode}:${String(known)}` !== before) {
      for (const f of fingers.values()) {
        f.tainted = true;
      }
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
        const stops = framesOn && fingers.size === 0 && !unseen;
        unseen = false;
        fingers.set(cmd.id, { x: cmd.x, y: cmd.y, target, suppressed: stops, tainted: false });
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
        const ends = cmd.c === "up" && cmd.seen;
        if (ends) {
          for (const l of lifts.values()) {
            l.overtaken = true;
          }
        }
        lifts.set(cmd.id, {
          x: f.x,
          y: f.y,
          t,
          suppressed: f.suppressed,
          heard: !ends ? "unseen" : cmd.cancelable ? "prevented" : "uncancelled",
          overtaken: false,
          compat: cmd.c === "cancel",
        });
        if (!seen) {
          unseen = true;
          break;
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
          f.tainted = true;
          f.suppressed = true;
        }
        yield* apply({ type: "disarm" });
        break;
      case "lift all unseen":
        for (const k of [...fingers.keys()]) {
          liftUnseen(k);
        }
        break;
      case "frame":
        yield* apply({ type: "frame", ...clock() });
        break;
      case "hidden":
        // The machine forgets every finger: their lifts stay unheard.
        for (const k of [...fingers.keys()]) {
          liftUnseen(k);
        }
        yield* apply({ type: "hidden", t });
        break;
      case "mouse":
        yield* apply({ type: "mouse", t, kind: cmd.kind, source: cmd.source, x: FAR, y: FAR });
        break;
      case "compat": {
        const l = lifts.get(cmd.id);
        if (l === undefined || l.compat) {
          break;
        }
        l.compat = true;
        for (const kind of ["down", "up", "click"] as const) {
          t += 1;
          yield* apply({ type: "mouse", t, kind, source: "touch", x: l.x, y: l.y }, l);
        }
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

  // A lift the terminal never hears.
  function liftUnseen(k: number): void {
    const f = fingers.get(k);
    if (f !== undefined) {
      fingers.delete(k);
      unseen = true;
      lifts.set(k, {
        x: f.x,
        y: f.y,
        t,
        suppressed: f.suppressed,
        heard: "unseen",
        overtaken: false,
        compat: false,
      });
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

  it("lets no click out of a touch that stopped a fling or outlived its session", () => {
    let checked = 0;
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        const all = [...deliver(history, commands)];
        for (const [i, a] of all.entries()) {
          const l = a.compatOf;
          if (a.event.type !== "mouse" || a.event.kind !== "down" || l === null) {
            continue;
          }
          // An earlier finger's compatibility events at the same point may have taken the guard.
          const near = (o: Lift) => o !== l && Math.hypot(o.x - l.x, o.y - l.y) <= 16;
          const crowded = all.slice(0, i).some((b) => b.compatOf !== null && near(b.compatOf));
          const due =
            l.suppressed &&
            l.heard !== "prevented" &&
            !l.overtaken &&
            a.event.t - l.t <= COMPAT_MOUSE_MS &&
            !crowded;
          if (!due) {
            continue;
          }
          checked++;
          const trio = all.slice(i, i + 3).map((b) => b.effects);
          expect(trio).toEqual([
            [{ type: "suppress" }],
            [{ type: "suppress" }],
            [{ type: "suppress" }],
          ]);
        }
      }),
    );
    expect(checked).toBeGreaterThan(0);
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
          if (e.type !== "end" || a.lifting?.suppressed !== true) {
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
