// Every phase of the touch gesture machine against every event, as one table.
// Expected values come from the rules the machine implements (one wheel report
// per 16 px row, the slop, the fling launch), worked by hand per row.
import { describe, expect, it } from "vitest";

import {
  classifyTwoFinger,
  COMPAT_MOUSE_MS,
  createGestureState,
  launchVelocity,
  phaseOf,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
  type PhaseKind,
  type StartPoint,
  type TouchPoint,
} from "./touch-gesture.js";

const ROW = 16;
const A = 1;
const B = 2;
const C = 3;
const D = 4;

function point(id: number, x: number, y: number): StartPoint {
  return { id, x, y, target: null, anchor: { col: 3, row: 13, perPayload: 4 } };
}

/** The state after `events`, and the time of the last one. */
interface Fixture {
  readonly state: GestureState;
  readonly t: number;
}

function run(state: GestureState, events: readonly GestureEvent[]): GestureState {
  let s = state;
  for (const e of events) {
    s = step(s, e).state;
  }
  return s;
}

function tracking(): GestureState {
  return run(createGestureState({ history: true }), [
    { type: "known", known: true },
    { type: "tracking", mode: "cells" },
  ]);
}

function start(t: number, ...changed: StartPoint[]): Extract<GestureEvent, { type: "start" }> {
  return {
    type: "start",
    t,
    cancelable: true,
    changed,
    active: changed.map((p) => p.id),
    rowPx: ROW,
  };
}

function move(t: number, points: readonly TouchPoint[], cancelable = true): GestureEvent {
  return { type: "move", t, cancelable, points };
}

const fixtures: Record<PhaseKind, () => Fixture> = {
  idle: () => ({ state: tracking(), t: 0 }),
  pending: () => ({ state: run(tracking(), [start(0, point(A, 100, 200))]), t: 0 }),
  "wheel-drag": () => ({
    state: run(fixtures.pending().state, [move(16, [point(A, 100, 180)])]),
    t: 16,
  }),
  "history-pan": () => ({
    state: run(tracking(), [
      start(0, point(A, 100, 200), point(B, 140, 200)),
      move(16, [point(A, 100, 180), point(B, 140, 180)]),
    ]),
    t: 16,
  }),
  fling: () => ({
    state: run(fixtures["wheel-drag"]().state, [
      move(32, [point(A, 100, 120)]),
      { type: "end", t: 40, cancelable: true, changed: [point(A, 100, 120)], active: [] },
    ]),
    t: 40,
  }),
  stopped: () => ({
    state: run(fixtures.fling().state, [{ ...start(60, point(C, 50, 50)), active: [C] }]),
    t: 60,
  }),
  released: () => ({
    state: run(fixtures.pending().state, [move(16, [point(A, 130, 200)])]),
    t: 16,
  }),
};

// The contacts a fixture holds, at their current positions.
function contactsOf(s: GestureState): TouchPoint[] {
  return [...s.contacts.values()].map((c) => ({ id: c.id, x: c.x, y: c.y, target: null }));
}

type EventName =
  | "start"
  | "move"
  | "move uncancelable"
  | "end"
  | "end uncancelable"
  | "cancel"
  | "tracking off"
  | "encoding change"
  | "modes unknown"
  | "session detach"
  | "session attach"
  | "frame"
  | "hidden"
  | "physical mouse down"
  | "touch mouse down"
  | "history bound";

const events: Record<EventName, (f: Fixture) => GestureEvent> = {
  start: (f) => ({
    ...start(f.t + 16, point(D, 60, 300)),
    active: [...f.state.contacts.keys(), D],
  }),
  move: (f) =>
    move(
      f.t + 16,
      contactsOf(f.state).map((p) => ({ ...p, y: p.y - 20 })),
    ),
  "move uncancelable": (f) =>
    move(
      f.t + 16,
      contactsOf(f.state).map((p) => ({ ...p, y: p.y - 20 })),
      false,
    ),
  end: (f) => ({
    type: "end",
    t: f.t + 16,
    cancelable: true,
    changed: contactsOf(f.state),
    active: [],
  }),
  "end uncancelable": (f) => ({
    type: "end",
    t: f.t + 16,
    cancelable: false,
    changed: contactsOf(f.state),
    active: [],
  }),
  cancel: (f) => ({
    type: "cancel",
    t: f.t + 16,
    cancelable: false,
    changed: contactsOf(f.state),
    active: [],
  }),
  "tracking off": () => ({ type: "tracking", mode: "off" }),
  "encoding change": () => ({ type: "tracking", mode: "pixels" }),
  "modes unknown": () => ({ type: "known", known: false }),
  "session detach": () => ({ type: "session", attached: false }),
  "session attach": () => ({ type: "session", attached: true }),
  frame: (f) => ({ type: "frame", t: f.t + 16 }),
  hidden: () => ({ type: "hidden" }),
  "physical mouse down": (f) => ({
    type: "mouse",
    t: f.t + 16,
    kind: "down",
    source: "physical",
    x: 50,
    y: 50,
  }),
  "touch mouse down": (f) => ({
    type: "mouse",
    t: f.t + 16,
    kind: "down",
    source: "touch",
    x: 50,
    y: 50,
  }),
  "history bound": () => ({ type: "history", room: 0 }),
};

function describeEffect(e: GestureEffect): string {
  switch (e.type) {
    case "wheel":
      return `wheel ${String(e.button)}x${String(e.count)}`;
    case "history":
      return `history ${String(e.deltaPx)}`;
    case "claim":
      return `claim ${String(e.claimed)}`;
    case "cancelling":
    case "frames":
      return `${e.type} ${String(e.on)}`;
    case "listen":
    case "unlisten":
      return `${e.type} ${String(e.id)}`;
    case "prevent":
    case "suppress":
      return e.type;
  }
}

type Row = readonly [PhaseKind, readonly string[]];

const none = (phase: PhaseKind): Row => [phase, []];

// phase x event -> [next phase, effects in order]
const table: Record<PhaseKind, Record<EventName, Row>> = {
  idle: {
    start: ["pending", ["listen 4"]],
    move: none("idle"),
    "move uncancelable": none("idle"),
    end: none("idle"),
    "end uncancelable": none("idle"),
    cancel: none("idle"),
    "tracking off": ["idle", ["cancelling false"]],
    "encoding change": none("idle"),
    "modes unknown": ["idle", ["cancelling false"]],
    "session detach": ["idle", ["cancelling false"]],
    "session attach": none("idle"),
    frame: none("idle"),
    hidden: none("idle"),
    "physical mouse down": none("idle"),
    "touch mouse down": none("idle"),
    "history bound": none("idle"),
  },
  pending: {
    start: ["pending", ["listen 4"]],
    move: ["wheel-drag", ["prevent", "wheel 65x1", "claim true"]],
    "move uncancelable": ["released", ["unlisten 1"]],
    end: ["idle", ["unlisten 1"]],
    "end uncancelable": ["idle", ["unlisten 1"]],
    cancel: ["idle", ["unlisten 1"]],
    "tracking off": ["released", ["unlisten 1", "cancelling false"]],
    "encoding change": ["released", ["unlisten 1"]],
    "modes unknown": ["released", ["unlisten 1", "cancelling false"]],
    "session detach": ["released", ["unlisten 1", "cancelling false"]],
    "session attach": none("pending"),
    frame: none("pending"),
    hidden: none("pending"),
    "physical mouse down": none("pending"),
    "touch mouse down": none("pending"),
    "history bound": none("pending"),
  },
  "wheel-drag": {
    start: ["released", ["unlisten 1"]],
    move: ["wheel-drag", ["prevent", "wheel 65x1"]],
    "move uncancelable": ["released", ["unlisten 1"]],
    end: ["fling", ["unlisten 1", "frames true"]],
    "end uncancelable": ["fling", ["unlisten 1", "frames true"]],
    cancel: ["idle", ["unlisten 1"]],
    "tracking off": ["released", ["unlisten 1", "cancelling false"]],
    "encoding change": ["released", ["unlisten 1"]],
    "modes unknown": ["released", ["unlisten 1", "cancelling false"]],
    "session detach": ["released", ["unlisten 1", "cancelling false"]],
    "session attach": none("wheel-drag"),
    frame: none("wheel-drag"),
    hidden: none("wheel-drag"),
    "physical mouse down": none("wheel-drag"),
    "touch mouse down": none("wheel-drag"),
    "history bound": none("wheel-drag"),
  },
  "history-pan": {
    start: ["released", ["unlisten 1", "unlisten 2"]],
    move: ["history-pan", ["prevent", "history 20"]],
    "move uncancelable": ["released", ["unlisten 1", "unlisten 2"]],
    end: ["fling", ["unlisten 1", "unlisten 2", "frames true"]],
    "end uncancelable": ["fling", ["unlisten 1", "unlisten 2", "frames true"]],
    cancel: ["idle", ["unlisten 1", "unlisten 2"]],
    "tracking off": ["released", ["unlisten 1", "unlisten 2", "cancelling false"]],
    "encoding change": ["released", ["unlisten 1", "unlisten 2"]],
    "modes unknown": ["released", ["unlisten 1", "unlisten 2", "cancelling false"]],
    "session detach": ["released", ["unlisten 1", "unlisten 2", "cancelling false"]],
    "session attach": none("history-pan"),
    frame: none("history-pan"),
    hidden: none("history-pan"),
    "physical mouse down": none("history-pan"),
    "touch mouse down": none("history-pan"),
    "history bound": none("history-pan"),
  },
  fling: {
    start: ["stopped", ["listen 4", "frames false"]],
    move: none("fling"),
    "move uncancelable": none("fling"),
    end: none("fling"),
    "end uncancelable": none("fling"),
    cancel: none("fling"),
    "tracking off": ["idle", ["cancelling false", "frames false"]],
    "encoding change": ["idle", ["frames false"]],
    "modes unknown": ["idle", ["cancelling false", "frames false"]],
    "session detach": ["idle", ["cancelling false", "frames false"]],
    "session attach": none("fling"),
    frame: ["fling", ["wheel 65x2", "frames true"]],
    hidden: ["idle", ["frames false"]],
    "physical mouse down": ["idle", ["frames false"]],
    "touch mouse down": none("fling"),
    "history bound": none("fling"),
  },
  stopped: {
    start: none("stopped"),
    move: ["wheel-drag", ["prevent", "wheel 65x1"]],
    "move uncancelable": none("stopped"),
    end: ["idle", ["prevent", "unlisten 3"]],
    "end uncancelable": ["idle", ["unlisten 3"]],
    cancel: ["idle", ["unlisten 3"]],
    "tracking off": none("stopped"),
    "encoding change": none("stopped"),
    "modes unknown": none("stopped"),
    "session detach": none("stopped"),
    "session attach": none("stopped"),
    frame: none("stopped"),
    hidden: none("stopped"),
    "physical mouse down": none("stopped"),
    "touch mouse down": none("stopped"),
    "history bound": none("stopped"),
  },
  released: {
    start: none("released"),
    move: none("released"),
    "move uncancelable": none("released"),
    end: none("idle"),
    "end uncancelable": none("idle"),
    cancel: none("idle"),
    "tracking off": ["released", ["cancelling false"]],
    "encoding change": none("released"),
    "modes unknown": ["released", ["cancelling false"]],
    "session detach": ["released", ["cancelling false"]],
    "session attach": none("released"),
    frame: none("released"),
    hidden: none("released"),
    "physical mouse down": none("released"),
    "touch mouse down": none("released"),
    "history bound": none("released"),
  },
};

const phases = Object.keys(fixtures) as PhaseKind[];
const eventNames = Object.keys(events) as EventName[];

describe("touch gesture machine: every phase against every event", () => {
  it.each(phases)("the %s fixture is in its phase", (phase) => {
    expect(phaseOf(fixtures[phase]().state)).toBe(phase);
  });

  const rows = phases.flatMap((phase) =>
    eventNames.map((name) => [phase, name, ...table[phase][name]] as const),
  );

  it("covers the whole product", () => {
    expect(rows).toHaveLength(7 * 16);
  });

  it.each(rows)("%s + %s -> %s %j", (phase, name, next, effects) => {
    const f = fixtures[phase]();
    const r = step(f.state, events[name](f));
    expect([phaseOf(r.state), r.effects.map(describeEffect)]).toEqual([next, effects]);
  });
});

describe("compat guard of an uncancelable stopping end", () => {
  // The stopping contact C lifted at (50, 50) at t 76 with an uncancelable end.
  function guarded(): GestureState {
    const f = fixtures.stopped();
    return step(f.state, events["end uncancelable"](f)).state;
  }
  const mouse = (
    kind: "down" | "up" | "move",
    source: "physical" | "touch",
    x: number,
    t: number,
  ): GestureEvent => ({ type: "mouse", t, kind, source, x, y: 50 });

  it("suppresses the touch-derived press and release at the lift point", () => {
    const down = step(guarded(), mouse("down", "touch", 52, 300));
    const up = step(down.state, mouse("up", "touch", 52, 310));
    expect([down.effects, up.effects, up.state.guard]).toEqual([
      [{ type: "suppress" }],
      [{ type: "suppress" }],
      null,
    ]);
  });

  it("leaves a physical press at the same point alone and keeps the guard", () => {
    const r = step(guarded(), mouse("down", "physical", 50, 300));
    expect([r.effects, r.state.guard?.pressed]).toEqual([[], false]);
  });

  it("drops the guard for a touch-derived press past the window or far away", () => {
    const late = step(guarded(), mouse("down", "touch", 50, 76 + COMPAT_MOUSE_MS + 1));
    const far = step(guarded(), mouse("down", "touch", 200, 300));
    expect([late.effects, late.state.guard, far.effects, far.state.guard]).toEqual([
      [],
      null,
      [],
      null,
    ]);
  });

  it("survives a new touchstart before the delayed pair arrives", () => {
    const s = run(guarded(), [start(200, point(D, 300, 300))]);
    expect(step(s, mouse("down", "touch", 50, 400)).effects).toEqual([{ type: "suppress" }]);
  });
});

describe("classifyTwoFinger", () => {
  const p = (x: number, y: number) => ({ x, y });
  it.each([
    ["parallel vertical drag", p(100, 200), p(140, 200), p(100, 170), p(140, 170), "pan"],
    [
      "a finger still inside the slop",
      p(100, 200),
      p(140, 200),
      p(100, 196),
      p(140, 170),
      "undecided",
    ],
    [
      "a 30 degree twist with the midpoint moving down 10 px",
      p(100, 100),
      p(100, 180),
      p(120, 115.4),
      p(80, 184.6),
      "rotation",
    ],
    [
      "one finger still, the other spreading 100 px",
      p(100, 100),
      p(100, 180),
      p(100, 100),
      p(100, 280),
      "pinch",
    ],
    [
      "horizontal fingers moving down 1 px and 20 px",
      p(0, 100),
      p(100, 100),
      p(0, 101),
      p(100, 120),
      "undecided",
    ],
    [
      "horizontal fingers moving down 9 px and 40 px",
      p(0, 100),
      p(100, 100),
      p(0, 109),
      p(100, 140),
      "rotation",
    ],
    ["a parallel horizontal swipe", p(100, 200), p(140, 200), p(60, 200), p(100, 200), "other"],
  ] as const)("%s is %s", (_name, a0, b0, a, b, want) => {
    expect(classifyTwoFinger(a0, b0, a, b)).toBe(want);
  });
});

describe("launchVelocity", () => {
  const samples = [
    { t: 0, travel: 0 },
    { t: 16, travel: 32 },
  ];
  it("reads the vertical samples inside the window", () => {
    expect(launchVelocity(samples, 20, 32)).toBe(2);
  });
  it("is zero when the last vertical sample is older than the stop time", () => {
    expect(launchVelocity(samples, 80, 32)).toBe(0);
  });
  it("is zero when the lift landed a slop back against the velocity", () => {
    expect(launchVelocity(samples, 20, 0)).toBe(0);
  });
  it("caps the speed at the maximum fling velocity", () => {
    expect(
      launchVelocity(
        [
          { t: 0, travel: 0 },
          { t: 1, travel: 100 },
        ],
        2,
        100,
      ),
    ).toBe(8);
  });
});
