// Every phase of the touch gesture machine against every event, as one table.
// Expected values come from the rules the machine implements (one wheel report
// per 16 px row, the slop, the fling launch), worked by hand per row.
import { describe, expect, it } from "vitest";

import {
  arbitrate,
  classifyTwoFinger,
  COMPAT_MOUSE_MS,
  createGestureState,
  launchVelocity,
  ownsTouch,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
  type GestureStep,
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

// Handled at its own timestamp.
const at = (t: number) => ({ t, now: t });

/** The state after `events`, and the time of the last one. */
interface Fixture {
  readonly state: GestureState;
  readonly t: number;
}

// A step as the host applies it: every report it sends leaves, and the host
// answers its wheel effects with a `sent` owing nothing back.
function hostStep(state: GestureState, event: GestureEvent): GestureStep {
  const r = step(state, event);
  const wheel = r.effects.find((f) => f.type === "wheel");
  if (wheel === undefined) {
    return r;
  }
  const anchor = { col: wheel.col, row: wheel.row, perPayload: 4 };
  const sent: GestureEvent = { type: "sent", anchor, runs: [], payloads: 0, at: 0 };
  return { state: step(r.state, sent).state, effects: r.effects };
}

function run(state: GestureState, events: readonly GestureEvent[]): GestureState {
  let s = state;
  for (const e of events) {
    s = hostStep(s, e).state;
  }
  return s;
}

// The modes and geometry every fixture's reports are built for.
const MODES = "1002 sgr known";
const GEOMETRY = "8x16:80x40";

function tracking(): GestureState {
  return run(createGestureState({ history: true }), [
    { type: "context", mode: "cells", modes: MODES, geometry: GEOMETRY },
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
  context: true,
  disarm: true,
  frame: true,
  hidden: true,
  blur: true,
  mouse: true,
  history: true,
  sent: true,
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
  | "context unchanged"
  | "tracking pixels"
  | "tracking 1003"
  | "unknown"
  | "geometry"
  | "disarm"
  | "frame"
  | "frame unsendable"
  | "hidden"
  | "blur"
  | MouseVariant
  | "history room 0"
  | "history room 40"
  | "sent";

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
  "tracking off": () => ({ type: "context", mode: "off", modes: "0", geometry: GEOMETRY }),
  "context unchanged": () => ({ type: "context", mode: "cells", modes: MODES, geometry: GEOMETRY }),
  "tracking pixels": () => ({
    type: "context",
    mode: "pixels",
    modes: "1002 pixels known",
    geometry: GEOMETRY,
  }),
  "tracking 1003": () => ({
    type: "context",
    mode: "cells",
    modes: "1003 sgr known",
    geometry: GEOMETRY,
  }),
  unknown: () => ({ type: "context", mode: "off", modes: "1002 sgr unknown", geometry: GEOMETRY }),
  geometry: () => ({ type: "context", mode: "cells", modes: MODES, geometry: "8x32:40x40" }),
  disarm: () => ({ type: "disarm" }),
  frame: (f) => ({ type: "frame", ...at(f.t + 16), sendable: true }),
  "frame unsendable": (f) => ({ type: "frame", ...at(f.t + 16), sendable: false }),
  hidden: () => ({ type: "hidden" }),
  blur: () => ({ type: "blur" }),
  ...mouseVariants,
  "history room 0": () => ({ type: "history", room: 0 }),
  "history room 40": () => ({ type: "history", room: 40 }),
  // Two rows a batch sender's removal left unsent, refunding the one payload charged for them.
  sent: (f) => ({
    type: "sent",
    anchor: { col: 3, row: 13, perPayload: 4 },
    runs: [{ button: 65, count: 2 }],
    payloads: 1,
    at: f.t + 16,
  }),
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
  "context unchanged",
  "frame",
  "frame unsendable",
  "history room 0",
  "history room 40",
];
const sentQuiet: Variant[] = ["sent"];

const table: Record<FixtureName, Rows> = {
  idle: {
    start: "pending: listen 4",
    "tracking off": "idle: cancelling false",
    unknown: "idle: cancelling false",
    sent: "fling: frames true",
    quiet: [
      "tracking 1003",
      "geometry",
      ...noTouches,
      ...steady,
      "tracking pixels",
      "disarm",
      "hidden",
      "blur",
      ...allMouse,
    ],
  },
  guarded: {
    start: "pending: listen 4",
    "tracking off": "idle: cancelling false",
    unknown: "idle: cancelling false",
    "mouse down touch": "idle: suppress",
    "mouse move touch": "idle: suppress",
    "mouse click touch": "idle: suppress",
    sent: "fling: frames true",
    quiet: [
      "tracking 1003",
      "geometry",
      ...noTouches,
      ...steady,
      "tracking pixels",
      "disarm",
      "hidden",
      "blur",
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
    "tracking off": "released:",
    "tracking pixels": "released:",
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 1",
    blur: "released: unlisten 1",
    "tracking 1003": "released:",
    geometry: "released: unlisten 1",
    quiet: [...sentQuiet, ...steady, ...allMouse],
  },
  "pending two": {
    start: "released: unlisten 1, unlisten 2",
    move: "history-pan: prevent, history 20",
    "move uncancelable": "released: unlisten 1, unlisten 2",
    end: "idle: unlisten 1, unlisten 2",
    "end uncancelable": "idle: unlisten 1, unlisten 2",
    cancel: "idle: unlisten 1, unlisten 2",
    "tracking off": "released:",
    "tracking pixels": "released:",
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 1, unlisten 2",
    blur: "released: unlisten 1, unlisten 2",
    "tracking 1003": "released:",
    geometry: "released: unlisten 1, unlisten 2",
    quiet: [...sentQuiet, "rest", ...steady, ...allMouse],
  },
  "wheel-drag": {
    start: "released: unlisten 1",
    move: "wheel-drag: prevent, wheel 65x1",
    "move uncancelable": "released: unlisten 1",
    rest: "wheel-drag: prevent",
    end: "fling: unlisten 1, frames true",
    "end uncancelable": "fling: unlisten 1, frames true",
    cancel: "idle: unlisten 1",
    "tracking off": "released:",
    "tracking pixels": "released:",
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 1",
    blur: "released: unlisten 1",
    "tracking 1003": "released:",
    geometry: "released: unlisten 1",
    sent: "wheel-drag: frames true",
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
    "tracking off": "released:",
    "tracking pixels": "released:",
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 1, unlisten 2",
    blur: "released: unlisten 1, unlisten 2",
    "tracking 1003": "released:",
    geometry: "released: unlisten 1, unlisten 2",
    quiet: [...sentQuiet, ...steady, ...allMouse],
  },
  "history-pan after the first lift": {
    start: "released: unlisten 2",
    move: "released: unlisten 2",
    "move uncancelable": "released: unlisten 2",
    rest: "history-pan: prevent",
    end: "fling: unlisten 2, frames true",
    "end uncancelable": "fling: unlisten 2, frames true",
    cancel: "idle: unlisten 2",
    "tracking off": "released:",
    "tracking pixels": "released:",
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 2",
    blur: "released: unlisten 2",
    "tracking 1003": "released:",
    geometry: "released: unlisten 2",
    quiet: [...sentQuiet, ...steady, ...allMouse],
  },
  "wheel fling": {
    start: "pending: listen 4, frames false",
    "tracking off": "idle: cancelling false, frames false",
    "tracking pixels": "idle: frames false",
    unknown: "idle: cancelling false, frames false",
    disarm: "idle: frames false",
    // 812.5 px to coast; 16 ms in, 39.0 px of it: two rows.
    frame: "fling: wheel 65x2, frames true",
    // Still coasting: the two rows stay owed for a frame with a sender.
    "frame unsendable": "fling: frames true",
    hidden: "idle: frames false",
    blur: "idle: frames false",
    "mouse down physical": "idle: frames false",
    "mouse wheel physical": "idle: frames false",
    "tracking 1003": "idle: frames false",
    geometry: "idle: frames false",
    quiet: [
      ...sentQuiet,
      ...noTouches,
      "context unchanged",
      "history room 0",
      "history room 40",
      ...allMouse.filter((m) => m !== "mouse down physical" && m !== "mouse wheel physical"),
    ],
  },
  "history fling": {
    start: "pending: listen 4, frames false",
    "tracking off": "idle: cancelling false, frames false",
    "tracking pixels": "idle: frames false",
    unknown: "idle: cancelling false, frames false",
    disarm: "idle: frames false",
    frame: "fling: history 39, frames true",
    "frame unsendable": "fling: history 39, frames true",
    hidden: "idle: frames false",
    blur: "idle: frames false",
    "mouse down physical": "idle: frames false",
    "mouse wheel physical": "idle: frames false",
    "history room 0": "idle: frames false",
    "tracking 1003": "idle: frames false",
    geometry: "idle: frames false",
    quiet: [
      ...sentQuiet,
      ...noTouches,
      "context unchanged",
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
    unknown: "released:",
    disarm: "released:",
    hidden: "released: unlisten 3",
    // A blurred page still delivers the lift, on the path of a row a repaint removed.
    blur: "released:",
    // A compatibility press or click shows the catch lifted unheard.
    "mouse down touch": "idle: suppress, unlisten 3",
    "mouse move touch": "pending: suppress",
    "mouse click touch": "idle: suppress, unlisten 3",
    "tracking 1003": "released:",
    geometry: "released:",
    quiet: [...sentQuiet, ...steady, ...allMouse.filter((m) => !/(down|move|click) touch/.test(m))],
  },
  released: {
    end: "idle:",
    "end uncancelable": "idle:",
    cancel: "idle:",
    // A finger down across a mode change is the terminal's, heard to its lift
    // and its moves followed, tracking or not.
    "tracking off": "released: listen 1",
    "tracking pixels": "released: listen 1",
    unknown: "released: listen 1",
    disarm: "released: listen 1",
    hidden: "released:",
    blur: "released:",
    "tracking 1003": "released: listen 1",
    quiet: [
      ...sentQuiet,
      "geometry",
      "start",
      "move",
      "move uncancelable",
      "rest",
      ...steady,
      ...allMouse,
    ],
  },
  disarmed: {
    end: "idle: prevent, unlisten 1",
    "end uncancelable": "idle: unlisten 1",
    cancel: "idle: unlisten 1",
    hidden: "released: unlisten 1",
    blur: "released:",
    quiet: [
      ...sentQuiet,
      "tracking 1003",
      "geometry",
      "start",
      "move",
      "move uncancelable",
      "rest",
      "tracking off",
      "tracking pixels",
      "unknown",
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

// A physical press or wheel interrupts whatever reports are still leaving,
// even after the step sending them already ended its gesture.
describe("a physical press or wheel in any fixture", () => {
  const kinds = ["down", "wheel"] as const;
  it.each(fixtureNames.flatMap((name) => kinds.map((kind) => [name, kind] as const)))(
    "%s + physical %s bumps the serial",
    (name, kind) => {
      const f = fixtures[name]();
      const r = step(f.state, {
        type: "mouse",
        t: f.t + 16,
        kind,
        source: "physical",
        x: 50,
        y: 50,
      });
      expect(r.state.serial).toBe(f.state.serial + 1);
    },
  );
});

// So do the page hiding, focus moving away, a disarm and a modes change.
describe("an interruption in any fixture", () => {
  const interruptions: Record<string, GestureEvent> = {
    blur: { type: "blur" },
    hidden: { type: "hidden" },
    disarm: { type: "disarm" },
    "modes change": { type: "context", mode: "cells", modes: "1003 sgr known", geometry: GEOMETRY },
  };
  it.each(
    fixtureNames.flatMap((name) => Object.keys(interruptions).map((k) => [name, k] as const)),
  )("%s + %s bumps the serial", (name, kind) => {
    const f = fixtures[name]();
    const e = interruptions[kind];
    expect(e === undefined ? null : step(f.state, e).state.serial).toBe(f.state.serial + 1);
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
    expect(step(run(s, pair), mouse("down", "touch", 52, 320)).effects).toEqual([]);
  });

  it("are suppressed even when the stopping touch's end was never heard", () => {
    const s = fixtures.stopper().state;
    expect(effects(s, [mouse("down", "touch", 50, 300), mouse("click", "touch", 50, 310)])).toEqual(
      [["suppress", "unlisten 3"], ["suppress"]],
    );
  });

  it("leave a physical press at the same point alone and keep the guard", () => {
    const s = fixtures.guarded().state;
    expect(
      effects(s, [mouse("down", "physical", 50, 300), mouse("down", "touch", 50, 310)]),
    ).toEqual([[], ["suppress"]]);
  });

  it("are not matched by a touch press far away, which keeps the guard", () => {
    const s = fixtures.guarded().state;
    const far = step(s, mouse("down", "touch", 200, 300));
    expect(far.effects).toEqual([]);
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
    expect(
      effects(s, [
        mouse("down", "touch", 50, 300),
        mouse("up", "touch", 50, 301),
        mouse("click", "touch", 50, 302),
      ]),
    ).toEqual([[], [], []]);
  });

  it("are not awaited after a cancelled end, which the browser follows with none", () => {
    const f = fixtures.stopper();
    const s = step(f.state, events.end(f)).state;
    expect(step(s, mouse("down", "touch", 50, f.t + 17)).effects).toEqual([]);
  });
});

describe("classifyTwoFinger", () => {
  const p = (x: number, y: number) => ({ x, y });
  it.each([
    ["parallel vertical drag", p(100, 200), p(140, 200), p(100, 170), p(140, 170), "pan"],
    [
      "a finger still inside the slop",
      p(100, 200),
      p(200, 200),
      p(100, 196),
      p(200, 176),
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
    [
      "a 17.2 degree twist whose pivot drifts 4 px",
      p(100, 100),
      p(180, 100),
      p(100, 104),
      p(100 + 80 * Math.cos(0.3), 104 + 80 * Math.sin(0.3)),
      "rotation",
    ],
  ] as const)("%s is %s", (_name, a0, b0, a, b, want) => {
    expect(classifyTwoFinger(a0, b0, a, b)).toBe(want);
  });
});

describe("two fingers that twist before the drag is taken", () => {
  it("a 17.2 degree twist whose pivot drifts 4 px, then straightens, is released and scrolls no history", () => {
    const pivot = point(A, 100, 100);
    const arm = point(B, 180, 100);
    const twisted = [
      { ...pivot, y: 104 },
      { ...arm, x: 100 + 80 * Math.cos(0.3), y: 104 + 80 * Math.sin(0.3) },
    ];
    const s = run(tracking(), [start(0, pivot, arm), move(16, twisted)]);
    const r = step(
      s,
      move(32, [
        { ...pivot, y: 140 },
        { ...arm, y: 140 },
      ]),
    );
    expect([s.phase.kind, r.state.phase.kind, r.effects.map(describeEffect)]).toEqual([
      "released",
      "released",
      [],
    ]);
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

describe("a change to what the gesture's reports describe", () => {
  const context = (modes: string, geometry: string): GestureEvent => ({
    type: "context",
    mode: "cells",
    modes,
    geometry,
  });
  const tapped = (): GestureState =>
    run(tracking(), [start(0, point(C, 50, 50)), end(10, [point(C, 50, 50)])]);
  const down: GestureEvent = { type: "mouse", t: 20, kind: "down", source: "touch", x: 50, y: 50 };

  it("a new tracking mode number ends a wheel fling", () => {
    const r = step(fixtures["wheel fling"]().state, context("1003 sgr known", GEOMETRY));
    expect(r.state.phase.kind).toBe("idle");
    expect(r.effects).toContainEqual({ type: "frames", on: false });
  });

  it("a new tracking mode number makes a lifted tap's compatibility events the terminal's", () => {
    const s = run(tapped(), [context("1003 sgr known", GEOMETRY)]);
    expect(step(s, down).effects).toEqual([{ type: "suppress" }]);
  });

  it("a new tracking mode number between an unheard lift's press and its release swallows the release and click", () => {
    const pressed = run(tracking(), [start(0, point(C, 50, 50)), down]);
    const s = run(pressed, [context("1003 sgr known", GEOMETRY)]);
    const up: GestureEvent = { ...down, t: 21, kind: "up" };
    const click: GestureEvent = { ...down, t: 22, kind: "click" };
    const r = step(s, up);
    const suppressed = (fx: readonly GestureEffect[]) => fx.filter((e) => e.type === "suppress");
    expect([r.effects, suppressed(step(r.state, click).effects)]).toEqual([
      [{ type: "suppress" }],
      [{ type: "suppress" }],
    ]);
  });

  it("a new grid ends a drag, and the finger still down sends nothing until it lifts", () => {
    const s = run(fixtures["wheel-drag"]().state, [context(MODES, "8x16:40x24")]);
    expect(s.phase.kind).toBe("released");
    const r = step(s, move(32, [point(A, 100, 100)]));
    expect(r.effects.filter((e) => e.type === "wheel")).toEqual([]);
  });

  it("a new grid leaves a lifted tap's compatibility events to be reported", () => {
    const s = run(tapped(), [context(MODES, "8x16:40x24")]);
    expect(step(s, down).effects).toEqual([]);
  });

  it("a hidden page keeps a finger still down as no gesture beside a fresh one", () => {
    const s = run(fixtures["pending one"]().state, [{ type: "hidden" }]);
    const r = step(s, {
      ...start(3000, point(D, 60, 300)),
      active: [{ id: A, x: 100, y: 200, target: null }, point(D, 60, 300)],
    });
    expect(r.state.phase.kind).toBe("released");
  });
});

describe("a tap with tracking off keeps its compatibility events", () => {
  const off = (known: boolean): GestureEvent => ({
    type: "context",
    mode: "off",
    modes: `0 sgr ${known ? "known" : "unknown"}`,
    geometry: GEOMETRY,
  });
  const mouse = (kind: "down" | "up" | "click", t: number): GestureEvent => ({
    type: "mouse",
    t,
    kind,
    source: "touch",
    x: 50,
    y: 50,
  });
  // A tap at (50, 50) down at 0 and lifted at 40 with an uncancelable end, `between`
  // handled while it is down.
  const tap = (between: readonly GestureEvent[]): { owned: boolean; effects: string[][] } => {
    let s = run(createGestureState({ history: true }), [off(true), start(0, point(C, 50, 50))]);
    s = run(s, between);
    const owned = ownsTouch(s, { t: 40, x: 50, y: 50 });
    s = run(s, [end(40, [point(C, 50, 50)], [], false)]);
    const effects: string[][] = [];
    for (const [i, kind] of (["down", "up", "click"] as const).entries()) {
      const r = step(s, mouse(kind, 41 + i));
      effects.push(r.effects.map(describeEffect));
      s = r.state;
    }
    return { owned, effects };
  };
  it.each([
    ["the modes becoming unknown and known again, as a reconnect does", [off(false), off(true)]],
    ["the page hiding", [{ type: "hidden" }]],
  ] as const)("across %s", (_name, between) => {
    expect(tap(between)).toEqual({ owned: false, effects: [[], [], []] });
  });

  it("not across a session switch, which makes them the terminal's", () => {
    expect(tap([{ type: "disarm" }])).toEqual({
      owned: true,
      effects: [["suppress"], ["suppress"], ["suppress"]],
    });
  });
});

describe("a swipe owing more than the server can take", () => {
  // The admission bound: 4096 rows or 64 runs owed. Handled with the clock
  // stopped, the allowance never refills past its first burst of 120 payloads
  // of one report each.
  const still = (t: number) => ({ t, now: 0 });
  const single = (id: number, x: number, y: number): StartPoint => ({
    ...point(id, x, y),
    anchor: { col: 3, row: 13, perPayload: 1 },
  });
  const swipeStart = (y: number): GestureEvent => ({
    type: "start",
    ...still(0),
    cancelable: true,
    changed: [single(A, 100, y)],
    active: [single(A, 100, y)],
    rowPx: 1,
  });
  const to = (t: number, y: number): GestureEvent => ({
    type: "move",
    ...still(t),
    cancelable: true,
    points: [point(A, 100, y)],
  });
  interface Trace {
    readonly state: GestureState;
    readonly wheels: string[];
    readonly prevented: boolean;
  }
  function drive(s: GestureState, events: readonly GestureEvent[]): Trace {
    let state = s;
    const wheels: string[] = [];
    let prevented = false;
    for (const e of events) {
      const r = hostStep(state, e);
      state = r.state;
      prevented = r.effects.some((f) => f.type === "prevent");
      for (const f of r.effects) {
        if (f.type === "wheel") {
          wheels.push(...Array<string>(f.count).fill(String(f.button)));
        }
      }
    }
    return { state, wheels, prevented };
  }
  // Frames on a running clock until the machine wants none.
  function drainAll(s: GestureState, t0: number): Trace {
    let state = s;
    const wheels: string[] = [];
    for (let t = t0; state.frames && t < t0 + 1_000_000; t += 16) {
      const r = hostStep(state, { type: "frame", t, now: t, sendable: true });
      state = r.state;
      for (const f of r.effects) {
        if (f.type === "wheel") {
          wheels.push(...Array<string>(f.count).fill(String(f.button)));
        }
      }
    }
    return { state, wheels, prevented: false };
  }

  it("at 4096 rows leaves its further travel to the browser and still sends what it owed", () => {
    const y0 = 10_000;
    const filled = drive(tracking(), [swipeStart(y0), to(16, y0 - 120), to(32, y0 - 120 - 4096)]);
    expect(filled.prevented).toBe(true);
    expect(filled.state.phase.kind).toBe("wheel-drag");
    const over = drive(filled.state, [to(48, y0 - 120 - 4106)]);
    expect(over.prevented).toBe(false);
    const later = drive(over.state, [to(64, y0 - 120 - 4500)]);
    expect(later.prevented).toBe(false);
    const lifted = drive(later.state, [end(80, [point(A, 100, y0 - 4620)])]);
    const drained = drainAll(lifted.state, 96);
    expect(drained.state.phase.kind).toBe("idle");
    const total = [...filled.wheels, ...over.wheels, ...later.wheels, ...lifted.wheels];
    expect([...total, ...drained.wheels]).toEqual(Array<string>(120 + 4096).fill("65"));
  });

  it("owing 64 reversals leaves the next one to the browser and sends the 64 in order", () => {
    const y0 = 1000;
    const events: GestureEvent[] = [swipeStart(y0), to(16, y0 - 120)];
    for (let k = 1; k <= 64; k++) {
      events.push(to(16 + 16 * k, y0 - 120 + (k % 2 === 1 ? 1 : 0)));
    }
    const full = drive(tracking(), events);
    expect(full.prevented).toBe(true);
    const next = drive(full.state, [to(16 + 16 * 65, y0 - 120 + 1)]);
    expect(next.prevented).toBe(false);
    const lifted = drive(next.state, [end(16 + 16 * 66, [point(A, 100, y0 - 119)])]);
    const drained = drainAll(lifted.state, 16 + 16 * 67);
    expect(drained.state.phase.kind).toBe("idle");
    const reversals = Array.from({ length: 64 }, (_, k) => (k % 2 === 0 ? "64" : "65"));
    expect([...lifted.wheels, ...drained.wheels]).toEqual(reversals);
  });

  it("cancelled past the bound, sends none of what it owed", () => {
    const y0 = 10_000;
    const over = drive(tracking(), [
      swipeStart(y0),
      to(16, y0 - 120),
      to(32, y0 - 120 - 4096),
      to(48, y0 - 120 - 4106),
    ]);
    expect(over.prevented).toBe(false);
    const cancelled = drive(over.state, [
      {
        type: "cancel",
        ...still(64),
        cancelable: false,
        changed: [single(A, 100, y0 - 4226)],
        active: [],
      },
    ]);
    expect([cancelled.state.phase.kind, cancelled.state.frames, cancelled.wheels]).toEqual([
      "idle",
      false,
      [],
    ]);
  });

  it("a fling whose owed rows reach 4096 coasts no further and still sends what it owed", () => {
    const y0 = 20_000;
    const events: GestureEvent[] = [swipeStart(y0)];
    // 1000 px every 16 ms: past the 8 px/ms launch cap, so the coast is 2600 rows.
    for (let k = 1; k <= 4; k++) {
      events.push(to(16 * k, y0 - 1000 * k));
    }
    events.push({
      type: "end",
      ...still(68),
      cancelable: true,
      changed: [point(A, 100, y0 - 4000)],
      active: [],
    });
    const lifted = drive(tracking(), events);
    expect(lifted.state.phase.kind).toBe("fling");
    let s = lifted.state;
    for (let t = 84; t < 84 + 16 * 200; t += 16) {
      s = step(s, { type: "frame", ...still(t), sendable: true }).state;
    }
    const drained = drainAll(s, 84 + 16 * 200);
    expect(drained.state.phase.kind).toBe("idle");
    expect([...lifted.wheels, ...drained.wheels]).toEqual(Array<string>(120 + 4096).fill("65"));
  });
});

describe("rows a batch sender's change left unsent", () => {
  it("go out at the next frame before the rows owed after them", () => {
    const still = { now: 0 };
    // A 30-row swipe at 1 px rows with the allowance spent: 30 rows owed.
    let s = tracking();
    s = step(s, {
      type: "start",
      t: 0,
      ...still,
      cancelable: true,
      changed: [point(A, 100, 1000)],
      active: [point(A, 100, 1000)],
      rowPx: 1,
    }).state;
    s = step(s, {
      type: "move",
      t: 16,
      ...still,
      cancelable: true,
      points: [point(A, 100, 520)],
    }).state;
    s = step(s, {
      type: "move",
      t: 32,
      ...still,
      cancelable: true,
      points: [point(A, 100, 550)],
    }).state;
    s = step(s, {
      type: "sent",
      anchor: { col: 3, row: 13, perPayload: 4 },
      runs: [{ button: 65, count: 3 }],
      payloads: 1,
      at: 0,
    }).state;
    expect(s.frames).toBe(true);
    // Three tokens refilled plus the one refunded: the refunded run's payload, then three of four reports.
    const r = step(s, { type: "frame", t: 48, now: 12, sendable: true });
    const wheels = r.effects.filter((f) => f.type === "wheel");
    expect(wheels.map((w) => `${String(w.button)}x${String(w.count)}`)).toEqual(["65x3", "64x12"]);
  });
});

type TouchMouse = Extract<GestureEvent, { type: "mouse" }>;

// A tap's press, release and click at (x, 100), each timed where an order puts it.
const trio = (x: number): ((t: number) => TouchMouse)[] =>
  (["down", "up", "click"] as const).map((kind) => (t: number) => ({
    type: "mouse",
    t,
    kind,
    source: "touch",
    x,
    y: 100,
  }));

// Two taps' compatibility events in each order a browser may deliver them, from t = 110.
const orders: Record<string, (a: readonly TouchMouse[], b: readonly TouchMouse[]) => TouchMouse[]> =
  {
    "A's trio first": (a, b) => [...a, ...b],
    "B's trio first": (a, b) => [...b, ...a],
    interleaved: (a, b) => a.flatMap((e, k) => [e, ...b.slice(k, k + 1)]),
  };
const delivered = (order: string, ax: number, bx: number): TouchMouse[] => {
  const at = (x: number) => trio(x).map((mk) => mk(0));
  const merged = orders[order]?.(at(ax), at(bx)) ?? [];
  return merged.map((e, k) => ({ ...e, t: 110 + k }));
};

describe("taps on both sides of a session switch at nearby points", () => {
  const at100 = (kind: "down" | "up" | "click", x: number, t: number): GestureEvent => ({
    type: "mouse",
    t,
    kind,
    source: "touch",
    x,
    y: 100,
  });
  const suppressed = (s: GestureState, events: readonly GestureEvent[]): boolean[] => {
    let state = s;
    return events.map((e) => {
      const r = step(state, e);
      state = r.state;
      return r.effects.some((f) => f.type === "suppress");
    });
  };
  // A at (100, 100), the switch, then B's tap 12 px away: inside each other's radius.
  const fresh: GestureEvent[] = [start(60, point(B, 112, 100)), end(100, [point(B, 112, 100)])];
  const scenarios: Record<string, GestureEvent[]> = {
    "A lifted before the switch": [
      start(0, point(A, 100, 100)),
      end(40, [point(A, 100, 100)]),
      { type: "disarm" },
      ...fresh,
    ],
    "A held through the switch and lifted with an uncancelable end": [
      start(0, point(A, 100, 100)),
      { type: "disarm" },
      end(40, [point(A, 100, 100)], [], false),
      ...fresh,
    ],
  };

  for (const [scenario, events] of Object.entries(scenarios)) {
    for (const order of Object.keys(orders)) {
      it(`${scenario}, ${order}: every event of both taps is the terminal's`, () => {
        const s = run(tracking(), events);
        expect(suppressed(s, delivered(order, 100, 112))).toEqual(Array<boolean>(6).fill(true));
      });
    }
  }

  it("the outgoing tap's press before the fresh tap starts, and its release and click after it lifts, are all the terminal's, and so are the fresh tap's", () => {
    let s = run(tracking(), [
      start(0, point(A, 100, 100)),
      end(40, [point(A, 100, 100)]),
      { type: "disarm" },
    ]);
    const first = suppressed(s, [at100("down", 100, 45)]);
    s = step(s, at100("down", 100, 45)).state;
    s = run(s, fresh);
    const rest = suppressed(s, [
      at100("up", 100, 110),
      at100("click", 100, 111),
      at100("down", 112, 112),
      at100("up", 112, 113),
      at100("click", 112, 114),
    ]);
    expect([...first, ...rest]).toEqual(Array<boolean>(6).fill(true));
  });
});

// Each event's verdict across a document's terminals: whether the terminal took it.
const verdicts = (initial: readonly GestureState[], events: readonly TouchMouse[]): boolean[] => {
  let s = initial;
  return events.map((e) => {
    const r = arbitrate(s, { ...e, source: "touch" });
    s = r.steps.map((x) => x.state);
    const taker = r.index === null ? undefined : r.steps[r.index];
    return taker?.effects.some((f) => f.type === "suppress") === true;
  });
};

describe("taps on two terminals at nearby points, one held through its session switch", () => {
  // A's finger held through its switch, lifted with an uncancelable end; then B's tap 12 px away.
  const states = (): GestureState[] => [
    run(tracking(), [
      start(0, point(A, 100, 100)),
      { type: "disarm" },
      end(40, [point(A, 100, 100)], [], false),
    ]),
    run(tracking(), [start(60, point(B, 112, 100)), end(100, [point(B, 112, 100)])]),
  ];
  for (const order of Object.keys(orders)) {
    it(`${order}: every event is the terminal's`, () => {
      expect(verdicts(states(), delivered(order, 100, 112))).toEqual(Array<boolean>(6).fill(true));
    });
  }
});

describe("taps at nearby points that the events cannot tell apart", () => {
  const tapAt = (id: number, x: number, t: number): GestureEvent[] => [
    start(t, point(id, x, 100)),
    end(t + 20, [point(id, x, 100)]),
  ];
  // A's touch caught A's fling and was held through A's session switch, lifted with an uncancelable end.
  const caught = (): GestureState =>
    run(fixtures["wheel fling"]().state, [
      start(60, point(C, 100, 100)),
      { type: "disarm" },
      end(76, [point(C, 100, 100)], [], false),
    ]);
  const cases: Record<string, { states: () => GestureState[]; taken: boolean }> = {
    "a fling's catch on A held through its switch, then an ordinary tap on B": {
      states: () => [caught(), run(tracking(), tapAt(B, 112, 80))],
      taken: true,
    },
    "ordinary taps on two terminals": {
      states: () => [run(tracking(), tapAt(A, 100, 0)), run(tracking(), tapAt(B, 112, 40))],
      taken: true,
    },
    "ordinary taps on one terminal": {
      states: () => [run(tracking(), [...tapAt(A, 100, 0), ...tapAt(B, 112, 40)]), tracking()],
      taken: false,
    },
  };
  for (const [name, { states, taken }] of Object.entries(cases)) {
    for (const order of Object.keys(orders)) {
      it(`${name}, ${order}: ${taken ? "every event is the terminal's" : "every event reaches the host"}`, () => {
        expect(verdicts(states(), delivered(order, 100, 112))).toEqual(
          Array<boolean>(6).fill(taken),
        );
      });
    }
  }
});

describe("a finger held across a hidden page and a session switch", () => {
  it("lifted past the compatibility window with an uncancelable end, gets no click", () => {
    const s = run(tracking(), [
      start(0, point(A, 100, 100)),
      { type: "hidden" },
      { type: "disarm" },
      end(1500, [point(A, 100, 100)], [], false),
    ]);
    const r = step(s, { type: "mouse", t: 1505, kind: "click", source: "touch", x: 100, y: 100 });
    expect(r.effects).toContainEqual({ type: "suppress" });
  });
});

describe("a two-finger drag left to its second finger", () => {
  it("whose resting finger twists past the rotation threshold against the lifted one is released at once and coasts nothing", () => {
    // 24 px apart; after the first lift, B 7 px down turns the pair 16.3 degrees.
    const s = run(tracking(), [
      start(0, point(A, 100, 200), point(B, 124, 200)),
      move(16, [point(A, 100, 180), point(B, 124, 180)]),
      end(32, [point(A, 100, 180)], [point(B, 124, 180)]),
    ]);
    expect(s.phase.kind).toBe("history-pan");
    const twisted = step(s, move(40, [point(B, 124, 187)]));
    expect([twisted.state.phase.kind, twisted.effects.some((f) => f.type === "prevent")]).toEqual([
      "released",
      false,
    ]);
    const lifted = run(twisted.state, [
      move(44, [point(B, 124, 180)]),
      end(48, [point(B, 124, 180)]),
    ]);
    expect([lifted.phase.kind, lifted.frames]).toEqual(["idle", false]);
  });
});

describe("a terminal that loses input focus while the page stays shown", () => {
  const mouse = (kind: "down" | "up" | "click", t: number): GestureEvent => ({
    type: "mouse",
    t,
    kind,
    source: "touch",
    x: 50,
    y: 50,
  });

  it("ends a fling", () => {
    const r = step(fixtures["wheel fling"]().state, { type: "blur" });
    expect([r.state.phase.kind, r.effects]).toEqual(["idle", [{ type: "frames", on: false }]]);
  });

  it("leaves a lifted tap's press, release and click to be reported", () => {
    let s = run(tracking(), [
      start(0, point(C, 50, 50)),
      end(10, [point(C, 50, 50)], [], false),
      { type: "blur" },
    ]);
    const effects: string[][] = [];
    for (const [i, kind] of (["down", "up", "click"] as const).entries()) {
      const r = step(s, mouse(kind, 20 + i));
      effects.push(r.effects.map(describeEffect));
      s = r.state;
    }
    expect([s.phase.kind, effects]).toEqual(["idle", [[], [], []]]);
  });

  it("leaves a finger still down no part of a later gesture, and its own tap", () => {
    const s = run(fixtures["pending one"]().state, [{ type: "blur" }]);
    const r = step(s, {
      ...start(3000, point(D, 60, 300)),
      active: [{ id: A, x: 100, y: 200, target: null }, point(D, 60, 300)],
    });
    expect([r.state.phase.kind, ownsTouch(s, { t: 3000, x: 100, y: 200, ids: [A] })]).toEqual([
      "released",
      false,
    ]);
  });
});
