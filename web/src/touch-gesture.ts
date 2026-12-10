// Touch gestures over a terminal whose program tracks the mouse, as one state
// machine. `step` is pure; the mouse controller is its one writer, turning DOM
// events into `GestureEvent`s and applying the returned `GestureEffect`s.

import { TOUCH_SLOP_PX } from "./touch-path.js";

// Fling decay: velocity falls as exp(-t / tau), an overdamped flick whose 325 ms
// time constant mimics iOS's normal deceleration,
// https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2
const FLING_TAU_MS = 325;
// Launch velocity is the vertical travel sampled over this window before the lift.
const VELOCITY_WINDOW_MS = 100;
// A finger with no vertical sample this long before lifting has stopped: no fling.
// Android's ASSUME_POINTER_STOPPED_TIME, https://android.googlesource.com/platform/frameworks/native/+/refs/heads/main/libs/input/VelocityTracker.cpp
const POINTER_STOPPED_MS = 40;
// Android's MINIMUM_FLING_VELOCITY (50 dp/s) and MAXIMUM_FLING_VELOCITY
// (8000 dp/s), in px/ms: https://android.googlesource.com/platform/frameworks/base/+/refs/heads/main/core/java/android/view/ViewConfiguration.java
const MIN_FLING_PX_PER_MS = 0.05;
const MAX_FLING_PX_PER_MS = 8;
// A press held this long before it moves is a long press, which never becomes a
// scroll: Android's DEFAULT_LONG_PRESS_TIMEOUT, ViewConfiguration above.
const LONG_PRESS_MS = 400;
// A tap's mouse events follow its touchend (https://w3c.github.io/touch-events/#mouse-events),
// after a double-tap wait of about 300 ms where zoom is allowed; 1000 ms covers it with margin.
export const COMPAT_MOUSE_MS = 1000;
export const COMPAT_MOUSE_PX = 2 * TOUCH_SLOP_PX;
// A spread change past twice the touch slop is a pinch: Android's
// ScaleGestureDetector span slop, getScaledTouchSlop() * 2,
// https://android.googlesource.com/platform/frameworks/base/+/refs/heads/main/core/java/android/view/ScaleGestureDetector.java
const SPAN_SLOP_PX = 2 * TOUCH_SLOP_PX;
// An angle change past 15.3 degrees is a rotation: DEFAULT_ROTATE_ANGLE_THRESHOLD,
// https://github.com/mapbox/mapbox-gestures-android/blob/master/library/src/main/java/com/mapbox/android/gestures/Constants.java
const ROTATE_SLOP_RAD = (15.3 * Math.PI) / 180;
// Wheel payloads a touch scroll may send: half the server's ephemeral input
// bucket (terminal/ephemeral_input.go: 500 payloads a second, burst 240),
// leaving the other half to the rest of the mouse input; the server reserves
// none of it for a release. Steps over it stay owed and drain on later frames.
const TOUCH_PAYLOADS_PER_MS = 0.25;
const TOUCH_PAYLOAD_BURST = 120;
// The most a swipe may owe. 4096 rows hold a fling at the launch cap over 1 px
// rows (8 px/ms * 325 ms = 2600) beside the drag before it, and drain within
// 17 s at one report a payload; 64 runs are a reversal every frame for a
// second. Past either, the finger's further travel is the browser's and the
// fling stops coasting, while the rows already owed still go out in order.
const MAX_OWED_ROWS = 4096;
const MAX_OWED_RUNS = 64;

/** What the program's mouse tracking asks for: nothing, cell reports, or pixel reports. */
export type TrackingMode = "off" | "cells" | "pixels";

/** The cell a swipe's reports carry, and how many of its reports fit one batched payload. */
export interface WheelAnchor {
  readonly col: number;
  readonly row: number;
  readonly perPayload: number;
}

/** One touch point as an event lists it. */
export interface TouchPoint {
  readonly id: number;
  readonly x: number;
  readonly y: number;
  readonly target: EventTarget | null;
}

/** A touch point at its touchstart, with the wheel anchor its position maps to (null while tracking is off). */
export interface StartPoint extends TouchPoint {
  readonly anchor: WheelAnchor | null;
}

/**
 * When a touch event or frame is handled. `t` is its DOM timestamp, which the
 * fling physics read; `now` is `performance.now()` at dispatch on the same
 * origin, which meters the payload allowance, since a delayed event's stamp
 * says nothing about when its reports leave.
 */
interface Clock {
  readonly t: number;
  readonly now: number;
}

/** Wheel steps of one direction: button 64 scrolls up, 65 down. */
export interface WheelRun {
  readonly button: 64 | 65;
  readonly count: number;
}

/** A machine input. */
export type GestureEvent =
  | (Clock & {
      readonly type: "start";
      readonly cancelable: boolean;
      /** The touches that started on the terminal with this event. */
      readonly changed: readonly StartPoint[];
      /** The terminal's contacts still on the surface (TouchEvent.touches): one missing lifted unseen. */
      readonly active: readonly TouchPoint[];
      /** The rendered row height, or null when it cannot divide a travel (unmeasured or under 1 px). */
      readonly rowPx: number | null;
    })
  | (Clock & {
      readonly type: "move";
      readonly cancelable: boolean;
      /** Every touch the event lists, changed and current. */
      readonly points: readonly TouchPoint[];
    })
  | (Clock & {
      readonly type: "end" | "cancel";
      readonly cancelable: boolean;
      readonly changed: readonly TouchPoint[];
      /** The terminal's contacts still down (TouchEvent.touches), at their current positions. */
      readonly active: readonly TouchPoint[];
    })
  /**
   * What the reports are built for. `mode` is "off" while the modes are
   * unknown. A new `modes` (tracking mode number, encoding, knownness) ends the
   * gesture and, unless `mode` is "off" before and after, makes every earlier
   * touch's compatibility events the terminal's; a new `geometry` (grid and
   * cell size) only ends the gesture.
   */
  | {
      readonly type: "context";
      readonly mode: TrackingMode;
      readonly modes: string;
      readonly geometry: string;
    }
  /** The terminal now shows another session. */
  | { readonly type: "disarm" }
  /** `sendable`: the host has a batch sender now; without one, the rows stay owed. */
  | (Clock & { readonly type: "frame"; readonly sendable: boolean })
  /** The page was hidden: it may deliver no frames and no lift. */
  | { readonly type: "hidden" }
  /**
   * The terminal lost input focus or its touch's pointer capture while the page
   * stayed shown: the gesture ends as on a hidden page, but what is under each
   * finger is unchanged, so every touch keeps its own compatibility events.
   */
  | { readonly type: "blur" }
  | {
      readonly type: "mouse";
      readonly t: number;
      readonly kind: "down" | "up" | "move" | "click" | "wheel";
      /** "touch" for a compatibility event the browser derived from a touch. */
      readonly source: "physical" | "touch";
      readonly x: number;
      readonly y: number;
      /** It landed outside a terminal the page no longer shows: a touch it fits owns it. */
      readonly outside?: boolean;
    }
  /** The answer to the last `history` effect: the pixels the history can still move that way. */
  | { readonly type: "history"; readonly room: number }
  /**
   * What became of a step's `wheel` effects, the answer every such step is
   * owed: the steps owed again ahead of the rows owed after them, because no
   * sender was there or they would have left later than the allowance charged
   * them; the payloads charged that did not leave, refunded; `at` is
   * `performance.now()` after the last payload left, from which the allowance refills.
   */
  | {
      readonly type: "sent";
      readonly anchor: WheelAnchor;
      readonly runs: readonly WheelRun[];
      readonly payloads: number;
      readonly at: number;
    };

/** A machine output, applied in order. */
export type GestureEffect =
  | {
      readonly type: "wheel";
      readonly button: 64 | 65;
      readonly col: number;
      readonly row: number;
      readonly count: number;
    }
  /** Move the history by `deltaPx`, positive toward later lines, then report the room left. */
  | { readonly type: "history"; readonly deltaPx: number }
  /** preventDefault the touch event being handled. */
  | { readonly type: "prevent" }
  /** preventDefault the mouse event being handled, and stop a click; report nothing for it. */
  | { readonly type: "suppress" }
  | { readonly type: "listen"; readonly id: number; readonly target: EventTarget | null }
  | { readonly type: "unlisten"; readonly id: number }
  /** Hold the terminal's non-passive touchmove listener, or drop it. */
  | { readonly type: "cancelling"; readonly on: boolean }
  /** Want the next animation frame, or no more frames. */
  | { readonly type: "frames"; readonly on: boolean };

interface Point {
  readonly x: number;
  readonly y: number;
}

interface Contact {
  readonly id: number;
  readonly target: EventTarget | null;
  readonly x0: number;
  readonly y0: number;
  readonly x: number;
  readonly y: number;
  readonly anchor: WheelAnchor | null;
  /** Its end and its compatibility mouse events must not click: it stopped a fling or outlived a session. */
  readonly suppress: boolean;
  /** A hidden page let go of its paths: only the terminal's own listeners can still hear it. */
  readonly unheard: boolean;
}

interface Sample {
  readonly t: number;
  readonly travel: number;
}

type Run = WheelRun;

// Rows counted but not yet sent, oldest first from `runs[head]`, of which
// `sent` rows already went; `rows` is what is left in all. A reversal appends
// a run and never nets.
interface Owed {
  readonly runs: readonly Run[];
  readonly head: number;
  readonly sent: number;
  readonly rows: number;
}

const NOTHING_OWED: Owed = { runs: [], head: 0, sent: 0, rows: 0 };

// One swipe's report state, shared by the drag and the fling that follows it.
interface WheelScroll {
  readonly anchor: WheelAnchor;
  readonly rowPx: number;
  // Finger-up pixels from the start point; positive reveals later content.
  readonly travel: number;
  // Signed travel not yet counted as a whole row.
  readonly remainder: number;
  readonly owed: Owed;
}

type Phase =
  | { readonly kind: "idle" }
  | {
      readonly kind: "pending";
      readonly ids: readonly number[];
      // When the group reached its size, and each contact's position then.
      readonly t0: number;
      readonly base: readonly Point[];
      readonly rowPx: number | null;
    }
  | {
      readonly kind: "wheel-drag";
      readonly id: number;
      readonly scroll: WheelScroll;
      readonly samples: readonly Sample[];
      // Past the owed-row bound: its moves are the browser's, its owed rows still go.
      readonly full: boolean;
    }
  | {
      readonly kind: "history-pan";
      readonly ids: readonly [number, number];
      readonly base: readonly [Point, Point];
      // Midpoint pixels moved up from the base, and the whole pixels handed to the history.
      readonly travel: number;
      readonly applied: number;
      readonly samples: readonly Sample[];
      // The last history step left no room in its direction.
      readonly stuck: boolean;
      // The endpoint of the finger that lifted first; null while both are down.
      readonly lifted: Point | null;
      // Where the other finger was then, if it stayed down; null when it lifts
      // in the same instant and its own end, on its own node, is still to come.
      readonly rest: Point | null;
    }
  | {
      readonly kind: "fling";
      // The swipe's reports, or null for a history fling.
      readonly scroll: WheelScroll | null;
      readonly from: number;
      readonly applied: number;
      readonly distance: number;
      readonly lift: number;
    }
  // Contacts down that are the browser's, or that a reset left ignored until they lift.
  | { readonly kind: "released" };

// A contact's claim on its compatibility mouse events, from its touchstart
// (`open` while it is down, at its finger) until its click or `until` after its
// end, at the lift point; `stage` is how far its press got. The events are the
// terminal's, never reported, when the contact stopped a fling or outlived a
// reset (`suppress`), started under an older `generation`, or shared an event
// with a touch whose ownership differs (`ambiguous`). `claimed`: the terminal
// took its swipe. `doubt`: its events may never come, as it caught a fling or
// its lift went unheard.
interface CompatGuard {
  readonly id: number;
  readonly generation: number;
  readonly suppress: boolean;
  readonly doubt: boolean;
  readonly ambiguous: boolean;
  readonly claimed: boolean;
  readonly open: boolean;
  readonly x: number;
  readonly y: number;
  readonly until: number;
  readonly stage: "none" | "down" | "up";
}

interface Bucket {
  readonly tokens: number;
  readonly at: number | null;
}

/** The machine's whole state; build it with `createGestureState`. */
export interface GestureState {
  /** Whether a two-finger vertical drag may scroll the history. */
  readonly history: boolean;
  readonly phase: Phase;
  readonly contacts: ReadonlyMap<number, Contact>;
  readonly listened: ReadonlySet<number>;
  readonly mode: TrackingMode;
  readonly modes: string;
  readonly geometry: string;
  readonly guards: readonly CompatGuard[];
  readonly bucket: Bucket;
  /**
   * Bumped by a session switch, and by a modes change or hidden page while
   * tracking is on: a touch that started under an older generation is the terminal's.
   */
  readonly generation: number;
  /** Whether the latest contact group is the terminal's, so a tap on it is no focus request. */
  readonly claimed: boolean;
  /**
   * Bumped when the gesture ends or another replaces it, or a physical press,
   * wheel or reset interrupts it, so a host applying a step's effects can tell
   * that a callback it ran ended them.
   */
  readonly serial: number;
  readonly cancelling: boolean;
  readonly frames: boolean;
  /**
   * A step's `wheel` effects are leaving: no drain sends more until the host
   * answers them with `sent`, so rows a sender's own callback adds wait behind them.
   */
  readonly sending: boolean;
}

export interface GestureStep {
  readonly state: GestureState;
  readonly effects: readonly GestureEffect[];
}

/** The idle machine: tracking off, no context yet. */
export function createGestureState(opts: { readonly history: boolean }): GestureState {
  return {
    history: opts.history,
    phase: { kind: "idle" },
    contacts: new Map(),
    listened: new Set(),
    mode: "off",
    modes: "",
    geometry: "",
    guards: [],
    bucket: { tokens: TOUCH_PAYLOAD_BURST, at: null },
    generation: 0,
    claimed: false,
    serial: 0,
    cancelling: false,
    frames: false,
    sending: false,
  };
}

type Mutable<T> = { -readonly [K in keyof T]: T[K] };

interface Draft extends Mutable<Omit<GestureState, "contacts">> {
  contacts: Map<number, Contact>;
  fx: GestureEffect[];
  // The step ends the effects in flight, though the phase stays.
  cut: boolean;
}

const RELEASED: Phase = { kind: "released" };
const IDLE: Phase = { kind: "idle" };

function draft(state: GestureState): Draft {
  return { ...state, contacts: new Map(state.contacts), fx: [], cut: false };
}

/** One transition: the next state and the effects to apply, in order. */
export function step(state: GestureState, event: GestureEvent): GestureStep {
  const d = draft(state);
  switch (event.type) {
    case "start":
      onStart(d, event);
      break;
    case "move":
      onMove(d, event);
      break;
    case "end":
    case "cancel":
      onEnd(d, event.changed, event.type === "end", event.cancelable, event, event.active);
      break;
    case "context":
      onContext(d, event);
      break;
    case "disarm":
      reset(d, "disarm");
      break;
    case "hidden":
    case "blur":
      reset(d, event.type);
      break;
    case "frame":
      onFrame(d, event);
      break;
    case "mouse":
      onMouse(d, event);
      break;
    case "history":
      onHistory(d, event.room);
      break;
    case "sent":
      onSent(d, event);
      break;
  }
  return finish(state, d, event.type === "frame");
}

// A new grid moves every cell a report names, but a tap's compatibility events
// are still the tap's: they are reported at the cell they land on. A change
// between modes that both leave tracking off is like one: no program saw the touch.
function onContext(d: Draft, e: Extract<GestureEvent, { type: "context" }>): void {
  const modes = e.modes !== d.modes && (d.mode !== "off" || e.mode !== "off");
  const geometry = e.geometry !== d.geometry || e.modes !== d.modes;
  d.mode = e.mode;
  d.modes = e.modes;
  d.geometry = e.geometry;
  if (modes) {
    reset(d, "rekey");
  } else if (geometry) {
    d.phase = d.contacts.size === 0 ? IDLE : RELEASED;
  }
}

// Ends the gesture and makes every earlier touch's compatibility events the
// terminal's (`owned`): they were aimed at what it showed before. A finger still
// down is ignored until it lifts, and after a session switch its end is
// cancelled too. A hidden page may deliver no lift, so its paths go, while its
// contacts and open guards stay until a lift or a later touch list ends them. A
// blurred page still delivers lifts, a repainted row's only on its path. With
// tracking off a hidden page owns no touch; a blur owns none either way.
function reset(d: Draft, kind: "disarm" | "rekey" | "hidden" | "blur"): void {
  if (kind === "disarm" || kind === "rekey" || (kind === "hidden" && d.mode !== "off")) {
    d.generation++;
  }
  d.cut = true;
  if (kind === "hidden") {
    for (const c of [...d.contacts.values()]) {
      d.contacts.set(c.id, { ...c, unheard: true });
    }
  } else if (kind === "disarm") {
    for (const c of [...d.contacts.values()]) {
      suppress(d, c);
    }
  }
  d.phase = d.contacts.size === 0 ? IDLE : RELEASED;
}

function suppress(d: Draft, c: Contact): void {
  if (c.suppress) {
    return;
  }
  d.contacts.set(c.id, { ...c, suppress: true });
  d.guards = d.guards.map((g) => (g.open && g.id === c.id ? { ...g, suppress: true } : g));
}

function owned(d: Pick<GestureState, "generation">, g: CompatGuard): boolean {
  return g.suppress || g.ambiguous || g.generation !== d.generation;
}

function claim(d: Draft, ids: readonly number[]): void {
  d.claimed = true;
  d.guards = d.guards.map((g) => (g.open && ids.includes(g.id) ? { ...g, claimed: true } : g));
}

function prune(d: Draft, t: number): void {
  d.guards = d.guards.filter((g) => g.open || t <= g.until);
}

function onStart(d: Draft, e: Extract<GestureEvent, { type: "start" }>): void {
  prune(d, e.t);
  // A started touch is new: a contact with its identifier lifted unseen
  // (https://w3c.github.io/touch-events/#dom-touch-identifier).
  for (const p of e.changed) {
    const stale = d.contacts.get(p.id);
    if (stale !== undefined) {
      lostLift(d, stale, e);
    }
  }
  const live = new Map(e.active.map((p) => [p.id, p]));
  for (const c of [...d.contacts.values()]) {
    const p = live.get(c.id);
    if (p === undefined) {
      lostLift(d, c, e);
    } else {
      d.contacts.set(c.id, { ...c, x: p.x, y: p.y });
    }
  }
  for (const p of e.changed) {
    d.contacts.set(p.id, {
      id: p.id,
      target: p.target,
      x0: p.x,
      y0: p.y,
      x: p.x,
      y: p.y,
      anchor: p.anchor,
      suppress: false,
      unheard: false,
    });
    d.guards = [
      ...d.guards.filter((g) => !(g.open && g.id === p.id)),
      {
        id: p.id,
        generation: d.generation,
        suppress: false,
        doubt: false,
        ambiguous: false,
        claimed: false,
        open: true,
        x: p.x,
        y: p.y,
        until: Infinity,
        stage: "none",
      },
    ];
  }
  switch (d.phase.kind) {
    case "idle":
      d.claimed = false;
      admit(d, e.t, e.rowPx);
      break;
    case "pending": {
      const ids = [...d.contacts.keys()];
      d.phase =
        d.phase.ids.length === 1 && ids.length === 2 && d.history
          ? { kind: "pending", ids, t0: e.t, base: ids.map(at(d)), rowPx: d.phase.rowPx }
          : RELEASED;
      break;
    }
    case "wheel-drag":
    case "history-pan":
      d.phase = RELEASED;
      break;
    case "fling":
      // The stopping touch never clicks, and is then a gesture of its own, as a
      // native scroller's catch is (Android ScrollView, mIsBeingDragged on ACTION_DOWN during a fling).
      if (e.changed.length > 0) {
        d.claimed = true;
        for (const p of e.changed) {
          const c = d.contacts.get(p.id);
          if (c !== undefined) {
            suppress(d, c);
          }
        }
        d.guards = d.guards.map((g) =>
          g.open && e.changed.some((p) => p.id === g.id) ? { ...g, doubt: true } : g,
        );
        admit(d, e.t, e.rowPx);
      }
      break;
    case "released":
      break;
  }
}

// A contact missing from a later event lifted unheard, so its compatibility
// events may still come: its guard waits the window from now.
function lostLift(d: Draft, c: Contact, clock: Clock): void {
  d.guards = d.guards.map((g) =>
    g.open && g.id === c.id
      ? { ...g, open: false, doubt: true, until: clock.t + COMPAT_MOUSE_MS }
      : g,
  );
  onEnd(d, [c], false, false, clock, []);
}

function admit(d: Draft, t: number, rowPx: number | null): void {
  const ids = [...d.contacts.keys()];
  if (d.mode === "off" || ids.length === 0 || ids.length > 2 || (ids.length === 2 && !d.history)) {
    d.phase = ids.length === 0 ? IDLE : RELEASED;
    return;
  }
  d.phase = { kind: "pending", ids, t0: t, base: ids.map(at(d)), rowPx };
}

function at(d: Draft): (id: number) => Point {
  return (id) => {
    const c = d.contacts.get(id);
    return { x: c?.x ?? 0, y: c?.y ?? 0 };
  };
}

function onMove(d: Draft, e: Extract<GestureEvent, { type: "move" }>): void {
  const seen = new Map(e.points.map((p) => [p.id, p]));
  for (const c of [...d.contacts.values()]) {
    const p = seen.get(c.id);
    if (p === undefined) {
      lostLift(d, c, e);
    } else {
      d.contacts.set(c.id, { ...c, x: p.x, y: p.y });
    }
  }
  const phase = d.phase;
  switch (phase.kind) {
    case "pending":
      if (!e.cancelable) {
        d.phase = RELEASED;
      } else if (phase.ids.length === 1) {
        movePendingOne(d, phase, e);
      } else {
        movePendingTwo(d, phase, e);
      }
      break;
    case "wheel-drag":
      if (phase.full) {
        break;
      }
      if (!e.cancelable) {
        d.phase = RELEASED;
      } else {
        const mark = d.fx.length;
        if (dragTo(d, phase, e)) {
          d.fx.splice(mark, 0, { type: "prevent" });
        }
      }
      break;
    case "history-pan":
      if (!e.cancelable) {
        d.phase = RELEASED;
      } else {
        movePan(d, phase, e.t);
      }
      break;
    case "idle":
    case "fling":
    case "released":
      break;
  }
}

type PendingPhase = Extract<Phase, { kind: "pending" }>;
type DragPhase = Extract<Phase, { kind: "wheel-drag" }>;
type PanPhase = Extract<Phase, { kind: "history-pan" }>;

function movePendingOne(d: Draft, p: PendingPhase, clock: Clock): void {
  const c = contact(d, p.ids[0]);
  const base = p.base[0];
  if (c === undefined || base === undefined) {
    return;
  }
  const dx = c.x - base.x;
  const dy = c.y - base.y;
  // Uncancelled moves inside the slop keep a jittery tap's click; the distance
  // is radial, as the platform's own scroll start is. A fling's catch is held,
  // not pressed: its resting moves are cancelled, so no long press of it opens
  // the host's menu.
  if (Math.hypot(dx, dy) < TOUCH_SLOP_PX) {
    if (c.suppress) {
      d.fx.push({ type: "prevent" });
    } else if (clock.t - p.t0 >= LONG_PRESS_MS) {
      d.phase = RELEASED;
    }
    return;
  }
  if (clock.t - p.t0 >= LONG_PRESS_MS || Math.abs(dx) >= Math.abs(dy) || c.anchor === null) {
    d.phase = RELEASED;
    return;
  }
  if (p.rowPx === null) {
    d.phase = RELEASED;
    return;
  }
  const drag: DragPhase = {
    kind: "wheel-drag",
    id: c.id,
    scroll: { anchor: c.anchor, rowPx: p.rowPx, travel: 0, remainder: 0, owed: NOTHING_OWED },
    samples: [{ t: p.t0, travel: 0 }],
    full: false,
  };
  const mark = d.fx.length;
  if (!dragTo(d, drag, clock)) {
    d.phase = RELEASED;
    return;
  }
  claim(d, [c.id]);
  d.fx.splice(mark, 0, { type: "prevent" });
}

// False, with the drag `full` and nothing counted, when the move would owe
// past the bound.
function dragTo(d: Draft, drag: DragPhase, clock: Clock): boolean {
  const c = contact(d, drag.id);
  if (c === undefined) {
    return true;
  }
  const travel = c.y0 - c.y;
  const next = scrollTo(drag.scroll, travel, false);
  if (next.full) {
    d.phase = { ...drag, full: true, scroll: drain(d, drag.scroll, clock) };
    return false;
  }
  d.phase = {
    ...drag,
    samples: sampled(drag.samples, clock.t, travel),
    scroll: drain(d, next.scroll, clock),
  };
  return true;
}

function movePendingTwo(d: Draft, p: PendingPhase, clock: Clock): void {
  const [ia, ib] = p.ids;
  const [a0, b0] = p.base;
  const a = contact(d, ia);
  const b = contact(d, ib);
  if (ia === undefined || ib === undefined || a0 === undefined || b0 === undefined) {
    return;
  }
  if (a === undefined || b === undefined) {
    return;
  }
  const shape = classifyTwoFinger(a0, b0, a, b);
  if (shape === "undecided") {
    return;
  }
  if (shape !== "pan") {
    d.phase = RELEASED;
    return;
  }
  claim(d, [ia, ib]);
  const pan: PanPhase = {
    kind: "history-pan",
    ids: [ia, ib],
    base: [a0, b0],
    travel: 0,
    applied: 0,
    samples: [{ t: p.t0, travel: 0 }],
    stuck: false,
    lifted: null,
    rest: null,
  };
  movePan(d, pan, clock.t);
}

// A claimed pan holds only while the pair still pans: a pinch or twist past its
// threshold, or a move that is no pan, is the browser's from there on.
function stillPans(p: PanPhase, a: Point, b: Point): boolean {
  const shape = classifyTwoFinger(p.base[0], p.base[1], a, b);
  return shape === "pan" || shape === "undecided";
}

function movePan(d: Draft, p: PanPhase, t: number): void {
  const a = contact(d, p.ids[0]);
  const b = contact(d, p.ids[1]);
  if (p.rest !== null) {
    // One finger lifted: the gesture holds the other only while it rests, and
    // its pinch or twist against the lifted endpoint releases it at once.
    const resting = a ?? b;
    const ea = a ?? p.lifted;
    const eb = b ?? p.lifted;
    const shape =
      ea === null || eb === null ? "undecided" : classifyTwoFinger(p.base[0], p.base[1], ea, eb);
    if (
      shape === "pinch" ||
      shape === "rotation" ||
      (resting !== undefined &&
        Math.hypot(resting.x - p.rest.x, resting.y - p.rest.y) >= TOUCH_SLOP_PX)
    ) {
      d.phase = RELEASED;
      return;
    }
    d.fx.push({ type: "prevent" });
    return;
  }
  if (a === undefined || b === undefined) {
    return;
  }
  if (!stillPans(p, a, b)) {
    d.phase = RELEASED;
    return;
  }
  d.fx.push({ type: "prevent" });
  const travel = panTravel(p.base, a, b);
  d.phase = panTo(d, { ...p, samples: sampled(p.samples, t, travel) }, travel);
}

function onEnd(
  d: Draft,
  changed: readonly { readonly id: number; readonly x: number; readonly y: number }[],
  ended: boolean,
  cancelable: boolean,
  clock: Clock,
  active: readonly TouchPoint[],
): void {
  prune(d, clock.t);
  const gone = new Set<number>();
  for (const p of changed) {
    const c = d.contacts.get(p.id);
    if (c !== undefined) {
      d.contacts.set(p.id, { ...c, x: p.x, y: p.y });
      gone.add(p.id);
    }
  }
  if (gone.size === 0) {
    return;
  }
  for (const p of active) {
    const c = d.contacts.get(p.id);
    if (c !== undefined && !gone.has(p.id)) {
      d.contacts.set(p.id, { ...c, x: p.x, y: p.y });
    }
  }
  const phase = d.phase;
  for (const id of gone) {
    const c = d.contacts.get(id);
    if (c !== undefined) {
      settleGuard(d, c, ended, cancelable, clock.t);
    }
  }
  switch (phase.kind) {
    case "pending":
      if (phase.ids.some((id) => gone.has(id))) {
        d.phase = RELEASED;
      }
      break;
    case "wheel-drag":
      if (gone.has(phase.id)) {
        if (phase.full) {
          d.phase = ended ? draining(phase.scroll) : IDLE;
        } else {
          d.phase = ended ? liftDrag(d, phase, clock) : IDLE;
        }
      }
      break;
    case "history-pan":
      if (phase.ids.some((id) => gone.has(id))) {
        d.phase = ended ? liftPan(d, phase, gone, active, clock.t) : RELEASED;
      }
      break;
    case "idle":
    case "fling":
    case "released":
      break;
  }
  for (const id of gone) {
    d.contacts.delete(id);
  }
  if (d.contacts.size === 0 && d.phase.kind === "released") {
    d.phase = IDLE;
  }
}

// A suppressed contact's cancelable end is cancelled. A cancelled touchend, a
// touchcancel and a swipe, which is no tap, fire no compatibility events
// (Touch Events, https://w3c.github.io/touch-events/#mouse-events), so the
// guard closes at the lift and answers only for this end; any other end leaves
// it at the lift point for the compatibility window.
function settleGuard(d: Draft, c: Contact, ended: boolean, cancelable: boolean, t: number): void {
  const prevented = c.suppress && ended && cancelable;
  if (prevented && !d.fx.some((f) => f.type === "prevent")) {
    d.fx.push({ type: "prevent" });
  }
  const none = prevented || (!ended && !c.suppress);
  d.guards = d.guards.map((g) =>
    g.open && g.id === c.id
      ? { ...g, open: false, x: c.x, y: c.y, until: none || g.claimed ? t : t + COMPAT_MOUSE_MS }
      : g,
  );
}

// The lift's travel counts and momentum starts where the finger left, but the
// lift is no velocity sample: Android's VelocityTracker ignores ACTION_UP's position.
function liftDrag(d: Draft, drag: DragPhase, clock: Clock): Phase {
  const c = contact(d, drag.id);
  const travel = c === undefined ? drag.scroll.travel : c.y0 - c.y;
  const next = scrollTo(drag.scroll, travel, false);
  if (next.full) {
    return draining(drain(d, drag.scroll, clock));
  }
  const scroll = drain(d, next.scroll, clock);
  const v = launchVelocity(drag.samples, clock.t, travel);
  if (v === 0 && scroll.owed.rows === 0) {
    return IDLE;
  }
  return {
    kind: "fling",
    scroll,
    from: travel,
    applied: 0,
    distance: v * FLING_TAU_MS,
    lift: clock.t,
  };
}

// A fling waits for the last finger's lift, so it never coasts under a finger
// still resting on the screen. The settled travel is the midpoint of both
// fingers' endpoints, so a pair whose ends arrive on separate nodes keeps the
// first one's while it waits for the second.
function liftPan(
  d: Draft,
  p: PanPhase,
  gone: ReadonlySet<number>,
  active: readonly TouchPoint[],
  t: number,
): Phase {
  // A partner whose contact is still listed but is neither lifting now nor in
  // the current touch list lifted unheard on its own node: its last-seen
  // position is stale, so settlement waits for its own end rather than inventing
  // travel or a twist from it.
  const trusted = (id: number): boolean => {
    const c = d.contacts.get(id);
    return c === undefined || gone.has(id) || active.some((q) => q.id === id);
  };
  const bothTrusted = trusted(p.ids[0]) && trusted(p.ids[1]);
  const ea = contact(d, p.ids[0]) ?? p.lifted;
  const eb = contact(d, p.ids[1]) ?? p.lifted;
  const geom = ea !== null && eb !== null;
  if (p.rest !== null) {
    // The finger left down ends here; past the slop, or a twist the final
    // geometry reveals, it was no longer a pan.
    const last = contact(d, p.ids[0]) ?? contact(d, p.ids[1]);
    if (last !== undefined && Math.hypot(last.x - p.rest.x, last.y - p.rest.y) >= TOUCH_SLOP_PX) {
      return RELEASED;
    }
    if (geom && !stillPans(p, ea, eb)) {
      return RELEASED;
    }
  } else if (bothTrusted && geom && !stillPans(p, ea, eb)) {
    return RELEASED;
  }
  const down = p.ids.find((id) => !gone.has(id) && d.contacts.has(id));
  const ready = p.rest !== null || bothTrusted;
  const settled = ready && geom ? panTo(d, p, panTravel(p.base, ea, eb)) : p;
  if (down !== undefined || !ready) {
    const l = contact(
      d,
      p.ids.find((id) => gone.has(id)),
    );
    const r = down === undefined ? undefined : contact(d, down);
    return {
      ...settled,
      lifted: l === undefined ? settled.lifted : { x: l.x, y: l.y },
      rest: r !== undefined && active.some((q) => q.id === down) ? { x: r.x, y: r.y } : null,
    };
  }
  const v = settled.stuck ? 0 : launchVelocity(settled.samples, t, settled.travel);
  if (v === 0) {
    return IDLE;
  }
  return {
    kind: "fling",
    scroll: null,
    from: settled.travel,
    applied: settled.applied,
    distance: v * FLING_TAU_MS,
    lift: t,
  };
}

// With no sender a drag keeps its rows for a later frame, and a fling keeps
// counting rows only while it still coasts.
function onFrame(d: Draft, e: Extract<GestureEvent, { type: "frame" }>): void {
  const phase = d.phase;
  const send = (s: WheelScroll) => (e.sendable ? drain(d, s, e) : s);
  if (phase.kind === "wheel-drag") {
    d.phase = { ...phase, scroll: send(phase.scroll) };
    return;
  }
  if (phase.kind !== "fling") {
    return;
  }
  const coast = phase.distance * (1 - Math.exp(-Math.max(0, e.t - phase.lift) / FLING_TAU_MS));
  const left = Math.abs(phase.distance - coast);
  if (phase.scroll !== null) {
    const done = left < phase.scroll.rowPx / 2;
    const next = scrollTo(phase.scroll, phase.from + coast, true);
    const scroll = send(next.scroll);
    if (!e.sendable && done) {
      d.phase = IDLE;
    } else if (next.full) {
      d.phase = draining(scroll);
    } else {
      d.phase = done && scroll.owed.rows === 0 ? IDLE : { ...phase, scroll };
    }
    return;
  }
  const whole = Math.trunc(phase.from + coast - phase.applied);
  if (whole !== 0) {
    d.fx.push({ type: "history", deltaPx: whole });
  }
  d.phase = left < 0.5 ? IDLE : { ...phase, applied: phase.applied + whole };
}

type MouseInput = Extract<GestureEvent, { type: "mouse" }>;

function onMouse(d: Draft, e: MouseInput): void {
  if (e.source === "physical") {
    if (e.kind === "down" || e.kind === "wheel") {
      d.cut = true;
      if (d.phase.kind === "fling") {
        d.phase = IDLE;
      }
    }
    return;
  }
  select([d], e);
}

/**
 * One compatibility mouse event against every machine on a document, as one
 * decision: the event lands where the browser put it, not on the terminal whose
 * touch it follows. `index` is the machine whose guard took it, or null; each
 * step is that machine's transition, its `suppress` the event's verdict.
 */
export function arbitrate(
  states: readonly GestureState[],
  e: MouseInput & { readonly source: "touch" },
): { readonly index: number | null; readonly steps: readonly GestureStep[] } {
  const drafts = states.map(draft);
  const index = select(drafts, e);
  return { index, steps: states.map((s, k) => finish(s, drafts[k] ?? draft(s), false)) };
}

interface Candidate {
  readonly d: Draft;
  readonly k: number;
  readonly i: number;
  readonly g: CompatGuard;
}

// Compatibility events follow their touches' ends in order, so the earliest
// heard lift at the point takes the event, and the guard that took a press
// keeps its click. A touch in doubt takes only what no heard lift fits, owned
// first, newest first. Where heard lifts that fit disagree on ownership or
// terminal, or a touch on another terminal fits beside them, any of them may
// have sent the event, so each is the terminal's.
function select(ds: readonly Draft[], e: MouseInput): number | null {
  for (const d of ds) {
    prune(d, e.t);
  }
  if (e.kind === "wheel") {
    return null;
  }
  const fits = (g: CompatGuard) =>
    e.t <= g.until &&
    Math.hypot(e.x - g.x, e.y - g.y) <= COMPAT_MOUSE_PX &&
    (e.kind === "down" ? g.stage === "none" : e.kind !== "up" || g.stage === "down");
  const fitting = ds.flatMap((d, k) =>
    d.guards.flatMap((g, i): Candidate[] => (fits(g) ? [{ d, k, i, g }] : [])),
  );
  const ownedBy = (c: Candidate) => owned(c.d, c.g);
  const firm = (c: Candidate) => !c.g.open && !c.g.doubt;
  const kinds = (cs: readonly Candidate[]) =>
    new Set(cs.map((c) => `${String(c.k)}:${String(ownedBy(c))}`)).size;
  const terminals = new Set(fitting.map((c) => c.k)).size;
  const marked =
    kinds(fitting.filter(firm)) > 1 || (terminals > 1 && kinds(fitting) > 1)
      ? fitting.map((c) => ({ ...c, g: { ...c.g, ambiguous: true } }))
      : fitting;
  for (const c of marked) {
    c.d.guards = c.d.guards.map((g, i) => (i === c.i ? c.g : g));
  }
  const bound = e.kind === "click" ? marked.filter((c) => c.g.stage !== "none") : [];
  const pool = bound.length > 0 ? bound : marked;
  const earliest = pool
    .filter(firm)
    .reduce<Candidate | undefined>(
      (a, c) => (a === undefined || c.g.until < a.g.until ? c : a),
      undefined,
    );
  const chosen = earliest ?? pool.findLast((c) => !c.g.open || ownedBy(c)) ?? pool.at(-1);
  if (chosen === undefined) {
    return null;
  }
  const { d, g } = chosen;
  if (owned(d, g) || e.outside === true) {
    d.fx.push({ type: "suppress" });
  }
  if (e.kind === "click") {
    d.guards = d.guards.filter((_, i) => i !== chosen.i);
  } else if (e.kind !== "move") {
    const stage = e.kind;
    d.guards = d.guards.map((x, i) => (i === chosen.i ? { ...g, stage } : x));
  }
  // A compatibility press or click follows its touch's end, so that touch lifted unheard.
  const c = g.open && e.kind !== "move" ? d.contacts.get(g.id) : undefined;
  if (c !== undefined) {
    lostLift(d, c, { t: e.t, now: e.t });
  }
  return chosen.k;
}

/**
 * Whether a touch is the terminal's, so its host acts on none of it: it
 * stopped a fling or outlived a reset. `ids` names the contacts of a touch
 * event; otherwise the newest touch at `x`, `y` answers, as for a pointer event.
 */
export function ownsTouch(
  s: GestureState,
  q: {
    readonly t: number;
    readonly x: number;
    readonly y: number;
    readonly ids?: readonly number[];
  },
): boolean {
  const live = s.guards.filter((g) => g.open || q.t <= g.until);
  const g =
    q.ids === undefined
      ? live.findLast((g) => Math.hypot(q.x - g.x, q.y - g.y) <= COMPAT_MOUSE_PX)
      : live.findLast((g) => q.ids?.includes(g.id) === true);
  return g !== undefined && (owned(s, g) || g.claimed);
}

// The refund is exact: the reducer charged these payloads and none went out.
// The time the payloads spent leaving refills nothing. Rows of a swipe that
// has since ended stay unsent.
function onSent(d: Draft, e: Extract<GestureEvent, { type: "sent" }>): void {
  d.sending = false;
  d.bucket = {
    tokens: Math.min(TOUCH_PAYLOAD_BURST, d.bucket.tokens + e.payloads),
    at: d.bucket.at === null ? e.at : Math.max(d.bucket.at, e.at),
  };
  const phase = d.phase;
  if (phase.kind === "wheel-drag") {
    d.phase = { ...phase, scroll: { ...phase.scroll, owed: oweFirst(phase.scroll.owed, e.runs) } };
  } else if (phase.kind === "fling" && phase.scroll !== null) {
    d.phase = { ...phase, scroll: { ...phase.scroll, owed: oweFirst(phase.scroll.owed, e.runs) } };
  } else if (phase.kind === "idle") {
    const owed = oweFirst(NOTHING_OWED, e.runs);
    if (owed.rows > 0) {
      d.phase = draining({ anchor: e.anchor, rowPx: 1, travel: 0, remainder: 0, owed });
    }
  }
}

// A fling that only sends the rows still owed, coasting nowhere.
function draining(scroll: WheelScroll): Phase {
  if (scroll.owed.rows === 0) {
    return IDLE;
  }
  return { kind: "fling", scroll, from: scroll.travel, applied: 0, distance: 0, lift: 0 };
}

function onHistory(d: Draft, room: number): void {
  const stuck = !(room >= 1);
  if (d.phase.kind === "history-pan") {
    d.phase = { ...d.phase, stuck };
  } else if (d.phase.kind === "fling" && d.phase.scroll === null && stuck) {
    d.phase = IDLE;
  }
}

// Diffs what the new phase holds against what the old state held, so a
// listener, the cancelling listeners and the frame request each follow the phase.
function finish(prev: GestureState, d: Draft, frameTick: boolean): GestureStep {
  const fx = d.fx;
  // An open guard is wherever its finger is, since its lift may go unheard.
  d.guards = d.guards.map((g) => {
    const c = g.open ? d.contacts.get(g.id) : undefined;
    return c === undefined ? g : { ...g, x: c.x, y: c.y };
  });
  // A contact the terminal owns is heard to its end, wherever its node went,
  // so its guard moves to the lift point.
  const ownedIds = d.guards.filter((g) => g.open && owned(d, g)).map((g) => g.id);
  const heard = (id: number) => d.contacts.get(id)?.unheard === false;
  const want = new Set([...listenedBy(d.phase), ...ownedIds].filter(heard));
  // An identifier restarted on another node needs that node's path.
  const moved = (id: number) => prev.contacts.get(id)?.target !== d.contacts.get(id)?.target;
  const kept = new Set([...prev.listened].filter((id) => want.has(id) && !moved(id)));
  for (const id of prev.listened) {
    if (!kept.has(id)) {
      fx.push({ type: "unlisten", id });
    }
  }
  for (const id of want) {
    if (!kept.has(id)) {
      fx.push({ type: "listen", id, target: d.contacts.get(id)?.target ?? null });
    }
  }
  // An owned contact's moves are heard too, so its guard follows it to a lift
  // the controller may never hear.
  const cancelling =
    d.mode !== "off" ||
    [...d.contacts.values()].some((c) => c.suppress) ||
    ownedIds.some((id) => d.contacts.has(id));
  if (cancelling !== prev.cancelling) {
    fx.push({ type: "cancelling", on: cancelling });
  }
  const frames =
    d.phase.kind === "fling" || (d.phase.kind === "wheel-drag" && d.phase.scroll.owed.rows > 0);
  if (frames ? !prev.frames || frameTick : prev.frames) {
    fx.push({ type: "frames", on: frames });
  }
  const serial = !d.cut && continues(prev.phase, d.phase) ? prev.serial : prev.serial + 1;
  const { fx: _fx, cut: _cut, ...rest } = d;
  return { state: { ...rest, listened: want, cancelling, frames, serial }, effects: fx };
}

// Whether `next` is still the gesture `prev` was: the same phase, or a pending
// group's claim, or a drag's fling.
function continues(prev: Phase, next: Phase): boolean {
  switch (prev.kind) {
    case "pending":
      return next.kind === "pending" || next.kind === "wheel-drag" || next.kind === "history-pan";
    case "wheel-drag":
    case "history-pan":
      return next.kind === prev.kind || next.kind === "fling";
    case "idle":
    case "fling":
    case "released":
      return next.kind === prev.kind;
  }
}

function listenedBy(phase: Phase): readonly number[] {
  switch (phase.kind) {
    case "pending":
    case "history-pan":
      return phase.ids;
    case "wheel-drag":
      return [phase.id];
    case "idle":
    case "fling":
    case "released":
      return [];
  }
}

function contact(d: Draft, id: number | undefined): Contact | undefined {
  return id === undefined ? undefined : d.contacts.get(id);
}

// The runs still owed, oldest first.
function liveRuns(o: Owed): Run[] {
  const runs = o.runs.slice(o.head);
  const first = runs[0];
  if (first !== undefined && o.sent > 0) {
    runs[0] = { ...first, count: first.count - o.sent };
  }
  return runs;
}

function owedOf(runs: readonly Run[]): Owed {
  const merged: Run[] = [];
  for (const r of runs) {
    const last = merged.at(-1);
    if (r.count <= 0) {
      continue;
    }
    if (last?.button === r.button) {
      merged[merged.length - 1] = { button: r.button, count: last.count + r.count };
    } else {
      merged.push(r);
    }
  }
  const rows = merged.reduce((n, r) => n + r.count, 0);
  return rows === 0 ? NOTHING_OWED : { runs: merged, head: 0, sent: 0, rows };
}

function oweFirst(o: Owed, runs: readonly Run[]): Owed {
  return owedOf([...runs, ...liveRuns(o)]);
}

// Moves the swipe to `travel` and queues each whole row of the signed
// remainder, so a jitter across a row boundary owes nothing. `full` when that
// would owe past the bound: with `clamp` the rows up to the bound are queued
// and the travel past it is dropped, otherwise the swipe is left as it was.
function scrollTo(
  s: WheelScroll,
  travel: number,
  clamp: boolean,
): { readonly scroll: WheelScroll; readonly full: boolean } {
  const remainder = s.remainder + travel - s.travel;
  const steps = Math.trunc(remainder / s.rowPx);
  if (steps === 0 || !Number.isSafeInteger(steps)) {
    return { scroll: { ...s, travel, remainder }, full: false };
  }
  const button: Run["button"] = steps > 0 ? 65 : 64;
  const runs = liveRuns(s.owed);
  const opens = runs.at(-1)?.button !== button;
  const room = MAX_OWED_ROWS - s.owed.rows;
  const count = Math.abs(steps);
  if ((opens && runs.length >= MAX_OWED_RUNS) || (count > room && (!clamp || room === 0))) {
    return { scroll: s, full: true };
  }
  const taken = Math.min(count, room);
  const owed = owedOf([...runs, { button, count: taken }]);
  return {
    scroll: { ...s, travel, remainder: remainder - steps * s.rowPx, owed },
    full: taken < count,
  };
}

// Sends the owed runs, in order, as far as the payload allowance admits at `now`.
function drain(d: Draft, s: WheelScroll, clock: Clock): WheelScroll {
  const o = s.owed;
  if (o.rows === 0 || d.sending) {
    return s;
  }
  const b = d.bucket;
  const now = b.at === null ? clock.now : Math.max(b.at, clock.now);
  let tokens =
    b.at === null
      ? TOUCH_PAYLOAD_BURST
      : Math.min(TOUCH_PAYLOAD_BURST, b.tokens + (now - b.at) * TOUCH_PAYLOADS_PER_MS);
  const per = Math.max(1, s.anchor.perPayload);
  let { head, sent, rows } = o;
  for (let run = o.runs[head]; run !== undefined; run = o.runs[head]) {
    const due = run.count - sent;
    const count = Math.min(due, Math.floor(tokens) * per);
    if (count === 0) {
      break;
    }
    tokens -= Math.ceil(count / per);
    rows -= count;
    d.sending = true;
    d.fx.push({
      type: "wheel",
      button: run.button,
      col: s.anchor.col,
      row: s.anchor.row,
      count,
    });
    if (count < due) {
      sent += count;
      break;
    }
    head++;
    sent = 0;
  }
  d.bucket = { tokens, at: now };
  return { ...s, owed: rows === 0 ? NOTHING_OWED : { runs: o.runs, head, sent, rows } };
}

// Hands the history the whole pixels of `travel` not yet applied.
function panTo(d: Draft, p: PanPhase, travel: number): PanPhase {
  const whole = Math.trunc(travel - p.applied);
  if (whole === 0) {
    return { ...p, travel };
  }
  d.fx.push({ type: "history", deltaPx: whole });
  return { ...p, travel, applied: p.applied + whole };
}

function panTravel(base: readonly [Point, Point], a: Point, b: Point): number {
  return (base[0].y + base[1].y) / 2 - (a.y + b.y) / 2;
}

/**
 * What a two-finger movement from `a0`/`b0` to `a`/`b` is. A spread change past
 * the span slop is a pinch and an angle change past the rotate threshold is a
 * rotation, both judged before either finger passes the slop, so a lagging
 * finger pans only while the angle stays under the threshold. A pan moves both
 * fingers mostly vertically the same way, its midpoint farther than the spread
 * change and the arc. Anything else is "other".
 */
export function classifyTwoFinger(
  a0: Point,
  b0: Point,
  a: Point,
  b: Point,
): "undecided" | "pan" | "pinch" | "rotation" | "other" {
  const span0 = Math.hypot(b0.x - a0.x, b0.y - a0.y);
  const spread = Math.abs(Math.hypot(b.x - a.x, b.y - a.y) - span0);
  if (spread > SPAN_SLOP_PX) {
    return "pinch";
  }
  const turned = Math.atan2(b.y - a.y, b.x - a.x) - Math.atan2(b0.y - a0.y, b0.x - a0.x);
  const turn = Math.abs(Math.atan2(Math.sin(turned), Math.cos(turned)));
  const ax = a.x - a0.x;
  const ay = a.y - a0.y;
  const bx = b.x - b0.x;
  const by = b.y - b0.y;
  const mid = Math.abs((ay + by) / 2);
  const arc = (turn * span0) / 2;
  if (turn > ROTATE_SLOP_RAD) {
    return "rotation";
  }
  if (Math.hypot(ax, ay) < TOUCH_SLOP_PX || Math.hypot(bx, by) < TOUCH_SLOP_PX) {
    return "undecided";
  }
  const vertical = Math.abs(ay) > Math.abs(ax) && Math.abs(by) > Math.abs(bx) && ay * by > 0;
  return vertical && Math.max(spread, arc) < mid ? "pan" : "other";
}

// A sample only when the vertical travel changed: a pause or a sideways move
// refreshes no velocity. Keeps the samples inside the window.
function sampled(samples: readonly Sample[], t: number, travel: number): readonly Sample[] {
  if (samples.at(-1)?.travel === travel) {
    return samples;
  }
  const next = [...samples, { t, travel }];
  while (next.length > 1 && t - (next[0]?.t ?? t) > VELOCITY_WINDOW_MS) {
    next.shift();
  }
  return next;
}

/**
 * Signed px/ms over the samples inside the window before `lift`, or 0 for no
 * fling: the last sample is older than the stop time, the speed is under the
 * minimum, or the lift landed a slop or more back against the velocity.
 */
export function launchVelocity(
  samples: readonly Sample[],
  lift: number,
  liftTravel: number,
): number {
  const last = samples.at(-1);
  const first = samples.find((s) => lift - s.t <= VELOCITY_WINDOW_MS);
  if (last === undefined || first === undefined || lift - last.t > POINTER_STOPPED_MS) {
    return 0;
  }
  const dt = last.t - first.t;
  const v = dt > 0 ? (last.travel - first.travel) / dt : 0;
  const back = liftTravel - last.travel;
  if (Math.abs(v) < MIN_FLING_PX_PER_MS || (back * v < 0 && Math.abs(back) >= TOUCH_SLOP_PX)) {
    return 0;
  }
  return Math.sign(v) * Math.min(Math.abs(v), MAX_FLING_PX_PER_MS);
}
