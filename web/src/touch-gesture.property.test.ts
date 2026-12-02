// Generated touch, mode, session, frame and mouse sequences against the
// gesture machine's safety rules, each checked at every step, and against
// its one liveness rule: a swipe under tracking is always taken.
import fc from "fast-check";
import { describe, expect, it } from "vitest";

import {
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
  | { readonly c: "move"; readonly dx: number; readonly dy: number; readonly cancelable: boolean }
  | { readonly c: "up"; readonly id: number; readonly cancelable: boolean; readonly seen: boolean }
  | { readonly c: "cancel"; readonly id: number }
  | { readonly c: "tracking"; readonly mode: TrackingMode }
  | { readonly c: "known"; readonly known: boolean }
  | { readonly c: "disarm" }
  | { readonly c: "frame" }
  | { readonly c: "hidden" }
  | {
      readonly c: "mouse";
      readonly kind: "down" | "up" | "move" | "wheel";
      readonly source: "physical" | "touch";
    }
  | { readonly c: "history"; readonly room: number }
  | { readonly c: "wait"; readonly ms: number }
  // A fast one-finger swipe that lifts at speed, and a tap: the generator's way to flings and their stops.
  | { readonly c: "flick"; readonly id: number; readonly dy: number }
  | { readonly c: "tap"; readonly id: number; readonly cancelable: boolean }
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
      kind: fc.constantFrom("down" as const, "up" as const, "move" as const, "wheel" as const),
      source: fc.constantFrom("physical" as const, "touch" as const),
    }),
  },
  {
    weight: 1,
    arbitrary: fc.record({ c: fc.constant("history" as const), room: fc.constantFrom(0, 0.5, 40) }),
  },
  {
    weight: 2,
    arbitrary: fc.record({ c: fc.constant("wait" as const), ms: fc.integer({ min: 1, max: 120 }) }),
  },
  {
    weight: 3,
    arbitrary: fc.record({ c: fc.constant("flick" as const), id, dy: fc.constantFrom(-60, 60) }),
  },
  {
    weight: 3,
    arbitrary: fc.record({ c: fc.constant("tap" as const), id, cancelable: fc.boolean() }),
  },
);

const sequences = fc.record({
  history: fc.boolean(),
  commands: fc.array(command, { maxLength: 60 }),
});

interface Finger {
  x: number;
  y: number;
  readonly target: EventTarget | null;
}

/** One applied step, with the state it started from. */
interface Applied {
  readonly before: GestureState;
  readonly event: GestureEvent;
  readonly after: GestureState;
  readonly effects: readonly GestureEffect[];
}

// Runs the commands as a browser would deliver them: fingers that are down
// move together, an unseen lift reaches the machine only through the next
// start's touch list, and a touch-sourced mouse event lands where the last
// finger lifted.
function* deliver(history: boolean, commands: readonly Command[]): Generator<Applied> {
  let state = step(createGestureState({ history }), { type: "known", known: true }).state;
  state = step(state, { type: "tracking", mode: "cells" }).state;
  const fingers = new Map<number, Finger>();
  let t = 0;
  let lastLift = { x: 0, y: 0 };
  const apply = function* (event: GestureEvent): Generator<Applied> {
    const r = step(state, event);
    yield { before: state, event, after: r.state, effects: r.effects };
    state = r.state;
  };
  const expanded = commands.flatMap((cmd): Command[] => {
    if (cmd.c === "flick") {
      const move = { c: "move", dx: 0, dy: cmd.dy, cancelable: true } as const;
      return [
        { c: "down", id: cmd.id, node: 0, x: 150, y: 150 },
        move,
        move,
        { c: "up", id: cmd.id, cancelable: true, seen: true },
      ];
    }
    if (cmd.c === "tap") {
      return [
        { c: "down", id: cmd.id, node: 1, x: 40, y: 40 },
        { c: "up", id: cmd.id, cancelable: cmd.cancelable, seen: true },
      ];
    }
    return [cmd];
  });
  for (const cmd of expanded) {
    t += 4;
    const points = () =>
      [...fingers].map(([k, f]) => ({ id: k, x: f.x, y: f.y, target: f.target }));
    switch (cmd.c) {
      case "down": {
        if (fingers.has(cmd.id)) {
          break;
        }
        const target = nodes[cmd.node] ?? null;
        fingers.set(cmd.id, { x: cmd.x, y: cmd.y, target });
        yield* apply({
          type: "start",
          t,
          cancelable: true,
          changed: [
            {
              id: cmd.id,
              x: cmd.x,
              y: cmd.y,
              target,
              anchor: { col: 2, row: 5, perPayload: 4 },
            },
          ],
          active: [...fingers.keys()],
          rowPx: 16,
        });
        break;
      }
      case "move":
        if (fingers.size === 0) {
          break;
        }
        for (const f of fingers.values()) {
          f.x += cmd.dx;
          f.y += cmd.dy;
        }
        yield* apply({ type: "move", t, cancelable: cmd.cancelable, points: points() });
        break;
      case "up":
      case "cancel": {
        const f = fingers.get(cmd.id);
        if (f === undefined) {
          break;
        }
        fingers.delete(cmd.id);
        lastLift = { x: f.x, y: f.y };
        if (cmd.c === "cancel" || cmd.seen) {
          yield* apply({
            type: cmd.c === "up" ? "end" : "cancel",
            t,
            cancelable: cmd.c === "up" && cmd.cancelable,
            changed: [{ id: cmd.id, x: f.x, y: f.y, target: f.target }],
            active: [...fingers.keys()],
          });
        }
        break;
      }
      case "tracking":
        yield* apply({ type: "tracking", mode: cmd.mode });
        break;
      case "known":
        yield* apply({ type: "known", known: cmd.known });
        break;
      case "disarm":
        yield* apply({ type: "disarm" });
        break;
      case "lift all unseen":
        fingers.clear();
        break;
      case "frame":
        yield* apply({ type: "frame", t });
        break;
      case "hidden":
        yield* apply({ type: "hidden" });
        break;
      case "mouse":
        yield* apply({ type: "mouse", t, kind: cmd.kind, source: cmd.source, ...lastLift });
        break;
      case "history":
        yield* apply({ type: "history", room: cmd.room });
        break;
      case "wait":
        t += cmd.ms;
        break;
      case "flick":
      case "tap":
        break;
    }
  }
}

const tracks = (s: GestureState) => s.known && s.mode !== "off";

describe("touch gesture machine properties", () => {
  it("sends no wheel report while tracking is off", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          if (a.effects.some((e) => e.type === "wheel")) {
            expect(tracks(a.before) && tracks(a.after)).toBe(true);
          }
        }
      }),
    );
  });

  it("lets no click out of a contact that stopped a fling", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        for (const a of deliver(history, commands)) {
          const p = a.before.phase;
          if (a.event.type !== "end" || p.kind !== "stopped") {
            continue;
          }
          const lift = a.event.changed.find((c) => c.id === p.id);
          if (lift === undefined) {
            continue;
          }
          if (a.event.cancelable) {
            expect(a.effects).toContainEqual({ type: "prevent" });
            continue;
          }
          // The browser's compatibility pair for the uncancelled end.
          const down = step(a.after, {
            type: "mouse",
            t: a.event.t + 300,
            kind: "down",
            source: "touch",
            x: lift.x,
            y: lift.y,
          });
          const up = step(down.state, {
            type: "mouse",
            t: a.event.t + 310,
            kind: "up",
            source: "touch",
            x: lift.x,
            y: lift.y,
          });
          expect([down.effects, up.effects]).toEqual([
            [{ type: "suppress" }],
            [{ type: "suppress" }],
          ]);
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
              (k) => !e.active.includes(k) || e.changed.some((p) => p.id === k),
            );
          if (a.before.phase.kind !== "released" || over) {
            continue;
          }
          expect(["released", "idle"]).toContain(a.after.phase.kind);
          expect(
            a.effects.filter(
              (e) => e.type === "wheel" || e.type === "history" || e.type === "prevent",
            ),
          ).toEqual([]);
        }
      }),
    );
  });

  it("holds no listener and wants no frame once idle", () => {
    fc.assert(
      fc.property(sequences, ({ history, commands }) => {
        const listened = new Set<number>();
        let frames = false;
        let cancelling = true;
        for (const a of deliver(history, commands)) {
          for (const e of a.effects) {
            if (e.type === "listen") {
              expect(listened.has(e.id)).toBe(false);
              listened.add(e.id);
            } else if (e.type === "unlisten") {
              expect(listened.delete(e.id)).toBe(true);
            } else if (e.type === "frames") {
              frames = e.on;
            } else if (e.type === "cancelling") {
              cancelling = e.on;
            }
          }
          if (a.after.phase.kind === "idle") {
            expect([[...listened], frames, a.after.contacts.size]).toEqual([[], false, 0]);
          }
          expect(cancelling).toBe(tracks(a.after) || a.after.phase.kind === "stopped");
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
