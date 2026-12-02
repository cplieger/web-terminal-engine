// Every phase of the touch gesture machine against every event, as one table.
// Expected values come from the rules the machine implements (one wheel report
// per 16 px row, the slop, the fling launch), worked by hand per row.
import { describe, expect, it } from "vitest";

import {
  classifyTwoFinger,
  COMPAT_MOUSE_MS,
  createGestureState,
  launchVelocity,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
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

// Handled at its own timestamp, with a batch sender.
const at = (t: number) => ({ t, now: t, batch: true });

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
  return { type: "start", ...at(t), cancelable: true, changed, active: changed, rowPx: ROW };
}

function move(t: number, points: readonly TouchPoint[], cancelable = true): GestureEvent {
  return { type: "move", ...at(t), cancelable, points };
}

function end(
  t: number,
  changed: readonly TouchPoint[],
  active: readonly TouchPoint[] = [],
  cancelable = true,
): GestureEvent {
  return { type: "end", ...at(t), cancelable, changed, active };
}

type PhaseKind = GestureState["phase"]["kind"];
type EventType = GestureEvent["type"];
type MouseEvent_ = Extract<GestureEvent, { type: "mouse" }>;

// Records over the production unions: a phase, event type, mouse kind or
// source added to the machine does not compile here until it has rows.
const phaseKinds: Record<PhaseKind, true> = {
  idle: true,
  pending: true,
  "wheel-drag": true,
  "history-pan": true,
  fling: true,
  released: true,
};
const eventTypes: Record<EventType, true> = {
  start: true,
  move: true,
  end: true,
  cancel: true,
  tracking: true,
  known: true,
  disarm: true,
  frame: true,
  hidden: true,
  mouse: true,
  history: true,
};
const mouseKinds: Record<MouseEvent_["kind"], true> = {
  down: true,
  up: true,
  move: true,
  click: true,
  wheel: true,
};
const mouseSources: Record<MouseEvent_["source"], true> = { physical: true, touch: true };

type FixtureName =
  | "idle"
  | "guarded"
  | "pending one"
  | "pending two"
  | "wheel-drag"
  | "history-pan"
  | "history-pan after the first lift"
  | "wheel fling"
  | "history fling"
  | "stopper"
  | "released"
  | "disarmed";

const fixtures: Record<FixtureName, () => Fixture> = {
  idle: () => ({ state: tracking(), t: 0 }),
  // A fling's stopping tap lifted with an uncancelable end at (50, 50), t 76.
  guarded: () => ({
    state: run(fixtures.stopper().state, [end(76, [point(C, 50, 50)], [], false)]),
    t: 76,
  }),
  "pending one": () => ({ state: run(tracking(), [start(0, point(A, 100, 200))]), t: 0 }),
  "pending two": () => ({
    state: run(tracking(), [start(0, point(A, 100, 200), point(B, 140, 200))]),
    t: 0,
  }),
  "wheel-drag": () => ({
    state: run(fixtures["pending one"]().state, [move(16, [point(A, 100, 180)])]),
    t: 16,
  }),
  "history-pan": () => ({
    state: run(fixtures["pending two"]().state, [
      move(16, [point(A, 100, 180), point(B, 140, 180)]),
    ]),
    t: 16,
  }),
  "history-pan after the first lift": () => ({
    state: run(fixtures["history-pan"]().state, [
      end(32, [point(A, 100, 180)], [point(B, 140, 180)]),
    ]),
    t: 32,
  }),
  "wheel fling": () => ({
    state: run(fixtures["wheel-drag"]().state, [
      move(32, [point(A, 100, 120)]),
      end(40, [point(A, 100, 120)]),
    ]),
    t: 40,
  }),
  "history fling": () => ({
    state: run(fixtures["history-pan"]().state, [
      move(32, [point(A, 100, 120), point(B, 140, 120)]),
      end(40, [point(A, 100, 120), point(B, 140, 120)]),
    ]),
    t: 40,
  }),
  // C touched down at (50, 50) during the wheel fling.
  stopper: () => ({
    state: run(fixtures["wheel fling"]().state, [start(60, point(C, 50, 50))]),
    t: 60,
  }),
  released: () => ({
    state: run(fixtures["pending one"]().state, [move(16, [point(A, 130, 200)])]),
    t: 16,
  }),
  // A tap down on the old session when the terminal switched to another.
  disarmed: () => ({
    state: run(fixtures["pending one"]().state, [{ type: "disarm" }]),
    t: 0,
  }),
};

const fixturePhase: Record<FixtureName, PhaseKind> = {
  idle: "idle",
  guarded: "idle",
  "pending one": "pending",
  "pending two": "pending",
  "wheel-drag": "wheel-drag",
  "history-pan": "history-pan",
  "history-pan after the first lift": "history-pan",
  "wheel fling": "fling",
  "history fling": "fling",
  stopper: "pending",
  released: "released",
  disarmed: "released",
};

// The contacts a fixture holds, at their current positions.
function contactsOf(s: GestureState): TouchPoint[] {
  return [...s.contacts.values()].map((c) => ({ id: c.id, x: c.x, y: c.y, target: null }));
}

type MouseVariant = `mouse ${MouseEvent_["kind"]} ${MouseEvent_["source"]}`;
type Variant =
  | "start"
  | "move"
  | "move uncancelable"
  | "rest"
  | "end"
  | "end uncancelable"
  | "cancel"
  | "tracking off"
  | "tracking cells"
  | "tracking pixels"
  | "known true"
  | "known false"
  | "disarm"
  | "frame"
  | "hidden"
  | MouseVariant
  | "history room 0"
  | "history room 40";

const mouseVariants = Object.fromEntries(
  (Object.keys(mouseKinds) as MouseEvent_["kind"][]).flatMap((kind) =>
    (Object.keys(mouseSources) as MouseEvent_["source"][]).map((source) => [
      `mouse ${kind} ${source}`,
      (f: Fixture): GestureEvent => ({ type: "mouse", t: f.t + 16, kind, source, x: 50, y: 50 }),
    ]),
  ),
) as Record<MouseVariant, (f: Fixture) => GestureEvent>;

const events: Record<Variant, (f: Fixture) => GestureEvent> = {
  start: (f) => ({
    ...start(f.t + 16, point(D, 60, 300)),
    active: [...contactsOf(f.state), point(D, 60, 300)],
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
  // Every contact 2 px down, inside the slop, 500 ms on: a held finger's jitter.
  rest: (f) =>
    move(
      f.t + 500,
      contactsOf(f.state).map((p) => ({ ...p, y: p.y + 2 })),
    ),
  end: (f) => end(f.t + 16, contactsOf(f.state)),
  "end uncancelable": (f) => end(f.t + 16, contactsOf(f.state), [], false),
  cancel: (f) => ({
    type: "cancel",
    ...at(f.t + 16),
    cancelable: false,
    changed: contactsOf(f.state),
    active: [],
  }),
  "tracking off": () => ({ type: "tracking", mode: "off" }),
  "tracking cells": () => ({ type: "tracking", mode: "cells" }),
  "tracking pixels": () => ({ type: "tracking", mode: "pixels" }),
  "known true": () => ({ type: "known", known: true }),
  "known false": () => ({ type: "known", known: false }),
  disarm: () => ({ type: "disarm" }),
  frame: (f) => ({ type: "frame", ...at(f.t + 16) }),
  hidden: (f) => ({ type: "hidden", t: f.t + 16 }),
  ...mouseVariants,
  "history room 0": () => ({ type: "history", room: 0 }),
  "history room 40": () => ({ type: "history", room: 40 }),
};

function describeEffect(e: GestureEffect): string {
  switch (e.type) {
    case "wheel":
      return `wheel ${String(e.button)}x${String(e.count)}`;
    case "history":
      return `history ${String(e.deltaPx)}`;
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

// "next phase: effect, effect"; a variant left out of a fixture's rows is
// "same phase, no effect", listed once per fixture in `quiet`.
type Rows = Partial<Record<Variant, string>> & { readonly quiet: readonly Variant[] };

const allMouse = Object.keys(mouseVariants) as MouseVariant[];
const noTouches: Variant[] = [
  "move",
  "move uncancelable",
  "rest",
  "end",
  "end uncancelable",
  "cancel",
];
const steady: Variant[] = [
  "tracking cells",
  "known true",
  "frame",
  "history room 0",
  "history room 40",
];

const table: Record<FixtureName, Rows> = {
  idle: {
    start: "pending: listen 4",
    "tracking off": "idle: cancelling false",
    "known false": "idle: cancelling false",
    quiet: [...noTouches, ...steady, "tracking pixels", "disarm", "hidden", ...allMouse],
  },
  guarded: {
    start: "pending: listen 4",
    "tracking off": "idle: cancelling false",
    "known false": "idle: cancelling false",
    "mouse down touch": "idle: suppress",
    "mouse move touch": "idle: suppress",
    "mouse click touch": "idle: suppress",
    quiet: [
      ...noTouches,
      ...steady,
      "tracking pixels",
      "disarm",
      "hidden",
      ...allMouse.filter((m) => !/(down|move|click) touch/.test(m)),
    ],
  },
  "pending one": {
    start: "pending: listen 4",
    move: "wheel-drag: prevent, wheel 65x1",
    "move uncancelable": "released: unlisten 1",
    // Held past the long-press time: no longer a swipe.
    rest: "released: unlisten 1",
    end: "idle: unlisten 1",
    "end uncancelable": "idle: unlisten 1",
    cancel: "idle: unlisten 1",
    "tracking off": "released: unlisten 1, cancelling false",
    "tracking pixels": "released: unlisten 1",
    "known false": "released: unlisten 1, cancelling false",
    disarm: "released:",
    hidden: "idle: unlisten 1",
    quiet: [...steady, ...allMouse],
  },
  "pending two": {
    start: "released: unlisten 1, unlisten 2",
    move: "history-pan: prevent, history 20",
    "move uncancelable": "released: unlisten 1, unlisten 2",
    end: "idle: unlisten 1, unlisten 2",
    "end uncancelable": "idle: unlisten 1, unlisten 2",
    cancel: "idle: unlisten 1, unlisten 2",
    "tracking off": "released: unlisten 1, unlisten 2, cancelling false",
    "tracking pixels": "released: unlisten 1, unlisten 2",
    "known false": "released: unlisten 1, unlisten 2, cancelling false",
    disarm: "released:",
    hidden: "idle: unlisten 1, unlisten 2",
    quiet: ["rest", ...steady, ...allMouse],
  },
  "wheel-drag": {
    start: "released: unlisten 1",
    move: "wheel-drag: prevent, wheel 65x1",
    "move uncancelable": "released: unlisten 1",
    rest: "wheel-drag: prevent",
    end: "fling: unlisten 1, frames true",
    "end uncancelable": "fling: unlisten 1, frames true",
    cancel: "idle: unlisten 1",
    "tracking off": "released: unlisten 1, cancelling false",
    "tracking pixels": "released: unlisten 1",
    "known false": "released: unlisten 1, cancelling false",
    disarm: "released:",
    hidden: "idle: unlisten 1",
    quiet: [...steady, ...allMouse],
  },
  "history-pan": {
    start: "released: unlisten 1, unlisten 2",
    move: "history-pan: prevent, history 20",
    "move uncancelable": "released: unlisten 1, unlisten 2",
    rest: "history-pan: prevent, history -2",
    end: "fling: unlisten 1, unlisten 2, frames true",
    "end uncancelable": "fling: unlisten 1, unlisten 2, frames true",
    cancel: "idle: unlisten 1, unlisten 2",
    "tracking off": "released: unlisten 1, unlisten 2, cancelling false",
    "tracking pixels": "released: unlisten 1, unlisten 2",
    "known false": "released: unlisten 1, unlisten 2, cancelling false",
    disarm: "released:",
    hidden: "idle: unlisten 1, unlisten 2",
    quiet: [...steady, ...allMouse],
  },
  "history-pan after the first lift": {
    start: "released: unlisten 2",
    move: "released: unlisten 2",
    "move uncancelable": "released: unlisten 2",
    rest: "history-pan: prevent",
    end: "fling: unlisten 2, frames true",
    "end uncancelable": "fling: unlisten 2, frames true",
    cancel: "idle: unlisten 2",
    "tracking off": "released: unlisten 2, cancelling false",
    "tracking pixels": "released: unlisten 2",
    "known false": "released: unlisten 2, cancelling false",
    disarm: "released:",
    hidden: "idle: unlisten 2",
    quiet: [...steady, ...allMouse],
  },
  "wheel fling": {
    start: "pending: listen 4, frames false",
    "tracking off": "idle: cancelling false, frames false",
    "tracking pixels": "idle: frames false",
    "known false": "idle: cancelling false, frames false",
    disarm: "idle: frames false",
    // 812.5 px to coast; 16 ms in, 39.0 px of it: two rows.
    frame: "fling: wheel 65x2, frames true",
    hidden: "idle: frames false",
    "mouse down physical": "idle: frames false",
    "mouse wheel physical": "idle: frames false",
    quiet: [
      ...noTouches,
      "tracking cells",
      "known true",
      "history room 0",
      "history room 40",
      ...allMouse.filter((m) => m !== "mouse down physical" && m !== "mouse wheel physical"),
    ],
  },
  "history fling": {
    start: "pending: listen 4, frames false",
    "tracking off": "idle: cancelling false, frames false",
    "tracking pixels": "idle: frames false",
    "known false": "idle: cancelling false, frames false",
    disarm: "idle: frames false",
    frame: "fling: history 39, frames true",
    hidden: "idle: frames false",
    "mouse down physical": "idle: frames false",
    "mouse wheel physical": "idle: frames false",
    "history room 0": "idle: frames false",
    quiet: [
      ...noTouches,
      "tracking cells",
      "known true",
      "history room 40",
      ...allMouse.filter((m) => m !== "mouse down physical" && m !== "mouse wheel physical"),
    ],
  },
  stopper: {
    start: "pending: listen 4",
    move: "wheel-drag: prevent, wheel 65x1",
    "move uncancelable": "released:",
    // A fling's catch held still stays the terminal's, so no long press of it reaches the host.
    rest: "pending: prevent",
    end: "idle: prevent, unlisten 3",
    "end uncancelable": "idle: unlisten 3",
    cancel: "idle: unlisten 3",
    "tracking off": "released:",
    "tracking pixels": "released:",
    "known false": "released:",
    disarm: "released:",
    hidden: "idle: unlisten 3",
    "mouse down touch": "pending: suppress",
    "mouse move touch": "pending: suppress",
    "mouse click touch": "pending: suppress",
    quiet: [...steady, ...allMouse.filter((m) => !/(down|move|click) touch/.test(m))],
  },
  released: {
    end: "idle:",
    "end uncancelable": "idle:",
    cancel: "idle:",
    "tracking off": "released: cancelling false",
    "known false": "released: cancelling false",
    disarm: "released: listen 1",
    hidden: "idle:",
    quiet: [
      "start",
      "move",
      "move uncancelable",
      "rest",
      "tracking pixels",
      ...steady,
      ...allMouse,
    ],
  },
  disarmed: {
    end: "idle: prevent, unlisten 1",
    "end uncancelable": "idle: unlisten 1",
    cancel: "idle: unlisten 1",
    hidden: "idle: unlisten 1",
    quiet: [
      "start",
      "move",
      "move uncancelable",
      "rest",
      "tracking off",
      "tracking pixels",
      "known false",
      "disarm",
      ...steady,
      ...allMouse,
    ],
  },
};

const fixtureNames = Object.keys(fixtures) as FixtureName[];
const variants = Object.keys(events) as Variant[];

function expected(name: FixtureName, v: Variant): string {
  const rows: Rows = table[name];
  const row = rows[v];
  if (row !== undefined) {
    return row;
  }
  return rows.quiet.includes(v) ? `${fixturePhase[name]}:` : "(no row)";
}

function actual(f: Fixture, v: Variant): string {
  const r = step(f.state, events[v](f));
  return `${r.state.phase.kind}: ${r.effects.map(describeEffect).join(", ")}`.trimEnd();
}

describe("touch gesture machine: every fixture against every event", () => {
  it("the fixtures cover every phase, and the variants every event type, mouse kind and source", () => {
    const f = fixtures.idle();
    expect(new Set(Object.values(fixturePhase))).toEqual(new Set(Object.keys(phaseKinds)));
    expect(new Set(variants.map((v) => events[v](f).type))).toEqual(
      new Set(Object.keys(eventTypes)),
    );
    expect(allMouse).toHaveLength(
      Object.keys(mouseKinds).length * Object.keys(mouseSources).length,
    );
  });

  it.each(fixtureNames)("the %s fixture is in its phase", (name) => {
    expect(fixtures[name]().state.phase.kind).toBe(fixturePhase[name]);
  });

  it.each(fixtureNames)("the %s rows name each variant once", (name) => {
    const rows: Rows = table[name];
    const named = [...(Object.keys(rows).filter((k) => k !== "quiet") as Variant[]), ...rows.quiet];
    expect(named.toSorted()).toEqual(variants.toSorted());
  });

  const rows = fixtureNames.flatMap((name) => variants.map((v) => [name, v] as const));

  it.each(rows)("%s + %s", (name, v) => {
    expect(actual(fixtures[name](), v)).toBe(expected(name, v));
  });
});

describe("the compatibility events of a touch that stopped a fling", () => {
  const mouse = (
    kind: "down" | "up" | "move" | "click",
    source: "physical" | "touch",
    x: number,
    t: number,
  ): GestureEvent => ({ type: "mouse", t, kind, source, x, y: 50 });
  const effects = (s: GestureState, events: readonly GestureEvent[]): string[][] => {
    const out: string[][] = [];
    let state = s;
    for (const e of events) {
      const r = step(state, e);
      out.push(r.effects.map(describeEffect));
      state = r.state;
    }
    return out;
  };

  it("are suppressed at the lift point, press, release and click, and the click ends the guard", () => {
    const pair = [
      mouse("down", "touch", 52, 300),
      mouse("up", "touch", 52, 310),
      mouse("click", "touch", 52, 311),
    ];
    const s = fixtures.guarded().state;
    expect(effects(s, pair)).toEqual([["suppress"], ["suppress"], ["suppress"]]);
    expect(run(s, pair).guards).toEqual([]);
  });

  it("are suppressed even when the stopping touch's end was never heard", () => {
    const s = fixtures.stopper().state;
    expect(effects(s, [mouse("down", "touch", 50, 300), mouse("click", "touch", 50, 310)])).toEqual(
      [["suppress"], ["suppress"]],
    );
  });

  it("leave a physical press at the same point alone and keep the guard", () => {
    const s = fixtures.guarded().state;
    expect(effects(s, [mouse("down", "physical", 50, 300)])).toEqual([[]]);
    expect(step(s, mouse("down", "physical", 50, 300)).state.guards).toHaveLength(1);
  });

  it("are not matched by a touch press far away, which keeps the guard", () => {
    const s = fixtures.guarded().state;
    const far = step(s, mouse("down", "touch", 200, 300));
    expect([far.effects, far.state.guards.length]).toEqual([[], 1]);
    expect(step(far.state, mouse("down", "touch", 50, 310)).effects).toEqual([
      { type: "suppress" },
    ]);
  });

  it("are not matched past the compatibility window", () => {
    const late = step(
      fixtures.guarded().state,
      mouse("down", "touch", 50, 76 + COMPAT_MOUSE_MS + 1),
    );
    expect([late.effects, late.state.guards]).toEqual([[], []]);
  });

  it("survive a new touchstart before the delayed pair arrives", () => {
    const s = run(fixtures.guarded().state, [start(200, point(D, 300, 300))]);
    expect(step(s, mouse("down", "touch", 50, 400)).effects).toEqual([{ type: "suppress" }]);
  });

  it("are no longer awaited once a later tap ended as a click: that tap's own pair follows", () => {
    const s = run(fixtures.guarded().state, [
      start(200, point(D, 50, 50)),
      end(260, [point(D, 50, 50)], [], false),
    ]);
    expect(s.guards).toEqual([]);
    expect(step(s, mouse("down", "touch", 50, 300)).effects).toEqual([]);
  });

  it("are not awaited after a cancelled end, which the browser follows with none", () => {
    const f = fixtures.stopper();
    const s = step(f.state, events.end(f)).state;
    expect(s.guards).toEqual([]);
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
    // A 30 degree pivot about a still finger: the arc (20.9 px) outruns the
    // midpoint's travel (20 px), so it is a rotation before the moving finger
    // passes the slop, never a pan to be reclaimed later.
    [
      "a 30 degree pivot about a still finger",
      p(100, 100),
      p(180, 100),
      p(100, 100),
      p(169.3, 140),
      "rotation",
    ],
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

describe("a one-finger swipe at exactly 45 degrees stays the browser's", () => {
  // The documented rule is "more vertically than horizontally": at a 45 degree
  // diagonal neither axis dominates, so the move is never taken as a swipe.
  it.each([
    ["up and to the right", 16, -16],
    ["up and to the left", -16, -16],
    ["down and to the right", 16, 16],
    ["down and to the left", -16, 16],
  ])("%s sends no wheel report and is not prevented", (_name, dx, dy) => {
    const s = run(tracking(), [start(0, point(A, 100, 200))]);
    const r = step(s, move(16, [point(A, 100 + dx, 200 + dy)]));
    expect(r.state.phase.kind).toBe("released");
    expect(r.effects.filter((e) => e.type === "wheel" || e.type === "prevent")).toEqual([]);
  });

  it("one pixel more vertical than horizontal is still a swipe", () => {
    const s = run(tracking(), [start(0, point(A, 100, 200))]);
    const r = step(s, move(16, [point(A, 116, 183)]));
    expect(r.state.phase.kind).toBe("wheel-drag");
    expect(r.effects.some((e) => e.type === "wheel")).toBe(true);
  });
});
