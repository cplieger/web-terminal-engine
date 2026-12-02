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
// A tap's compatibility mouse events follow its touchend, after the browser's
// double-tap wait where the host allows double-tap zoom, at the tap's point.
export const COMPAT_MOUSE_MS = 1000;
const COMPAT_MOUSE_PX = 2 * TOUCH_SLOP_PX;
// A spread change past twice the touch slop is a pinch: Android's
// ScaleGestureDetector span slop, getScaledTouchSlop() * 2,
// https://android.googlesource.com/platform/frameworks/base/+/refs/heads/main/core/java/android/view/ScaleGestureDetector.java
const SPAN_SLOP_PX = 2 * TOUCH_SLOP_PX;
// An angle change past 15.3 degrees is a rotation: DEFAULT_ROTATE_ANGLE_THRESHOLD,
// https://github.com/mapbox/mapbox-gestures-android/blob/master/library/src/main/java/com/mapbox/android/gestures/Constants.java
const ROTATE_SLOP_RAD = (15.3 * Math.PI) / 180;
// Wheel payloads a touch scroll may send: half the server's ephemeral input
// bucket (terminal/ephemeral_input.go: 500 payloads a second, burst 240), so
// presses, releases and per-frame motion keep the other half. Steps over it
// stay owed and drain on later frames.
const TOUCH_PAYLOADS_PER_MS = 0.25;
const TOUCH_PAYLOAD_BURST = 120;

/** What the program's mouse tracking asks for: nothing, cell reports, or pixel reports. */
export type TrackingMode = "off" | "cells" | "pixels";

/** The cell a swipe's reports carry, and how many of its reports fit one payload. */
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

/** A machine input. Times are DOM timestamps on one clock (event.timeStamp, frame time). */
export type GestureEvent =
  | {
      readonly type: "start";
      readonly t: number;
      readonly cancelable: boolean;
      /** The touches that started on the terminal with this event. */
      readonly changed: readonly StartPoint[];
      /** Every touch on the surface (TouchEvent.touches): a contact missing from it lifted unseen. */
      readonly active: readonly number[];
      /** The rendered row height, or null when it cannot divide a travel (unmeasured or under 1 px). */
      readonly rowPx: number | null;
    }
  | {
      readonly type: "move";
      readonly t: number;
      readonly cancelable: boolean;
      /** Every touch the event lists, changed and current. */
      readonly points: readonly TouchPoint[];
    }
  | {
      readonly type: "end" | "cancel";
      readonly t: number;
      readonly cancelable: boolean;
      readonly changed: readonly TouchPoint[];
      /** The contacts still down (TouchEvent.touches). */
      readonly active: readonly number[];
    }
  | { readonly type: "tracking"; readonly mode: TrackingMode }
  | { readonly type: "known"; readonly known: boolean }
  /** The terminal now shows another session: a gesture in flight ends unreported. */
  | { readonly type: "disarm" }
  | { readonly type: "frame"; readonly t: number }
  | { readonly type: "hidden" }
  | {
      readonly type: "mouse";
      readonly t: number;
      readonly kind: "down" | "up" | "move" | "wheel";
      /** "touch" for a compatibility event the browser derived from a touch. */
      readonly source: "physical" | "touch";
      readonly x: number;
      readonly y: number;
    }
  /** The answer to the last `history` effect: the pixels the history can still move that way. */
  | { readonly type: "history"; readonly room: number };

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
  /** preventDefault the mouse event being handled and report nothing for it. */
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
}

interface Sample {
  readonly t: number;
  readonly travel: number;
}

// One swipe's report state, shared by the drag and the fling that follows it.
interface WheelScroll {
  readonly anchor: WheelAnchor;
  readonly rowPx: number;
  // Finger-up pixels from the start point; positive reveals later content.
  readonly travel: number;
  // Signed travel not yet counted as a whole row.
  readonly remainder: number;
  // Signed whole rows counted but not yet sent.
  readonly owed: number;
}

type Phase =
  | { readonly kind: "idle" }
  | {
      readonly kind: "pending";
      readonly ids: readonly number[];
      readonly t0: number;
      // Each contact's position when the group reached its size.
      readonly base: readonly Point[];
      readonly rowPx: number | null;
    }
  | {
      readonly kind: "wheel-drag";
      readonly id: number;
      readonly scroll: WheelScroll;
      readonly samples: readonly Sample[];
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
  | {
      readonly kind: "stopped";
      readonly id: number;
      readonly t0: number;
      readonly rowPx: number | null;
    }
  | { readonly kind: "released" };

// The compatibility mouse events of a stopping contact whose touchend could not be cancelled.
interface CompatGuard {
  readonly x: number;
  readonly y: number;
  readonly until: number;
  readonly pressed: boolean;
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
  readonly known: boolean;
  readonly guard: CompatGuard | null;
  readonly bucket: Bucket;
  /** Whether the latest contact group is the terminal's, so a tap on it is no focus request. */
  readonly claimed: boolean;
  readonly cancelling: boolean;
  readonly frames: boolean;
}

export interface GestureStep {
  readonly state: GestureState;
  readonly effects: readonly GestureEffect[];
}

/** The idle machine: tracking off, modes unknown. */
export function createGestureState(opts: { readonly history: boolean }): GestureState {
  return {
    history: opts.history,
    phase: { kind: "idle" },
    contacts: new Map(),
    listened: new Set(),
    mode: "off",
    known: false,
    guard: null,
    bucket: { tokens: TOUCH_PAYLOAD_BURST, at: null },
    claimed: false,
    cancelling: false,
    frames: false,
  };
}

type Mutable<T> = { -readonly [K in keyof T]: T[K] };

interface Draft extends Mutable<Omit<GestureState, "contacts">> {
  contacts: Map<number, Contact>;
  fx: GestureEffect[];
}

/** One transition: the next state and the effects to apply, in order. */
export function step(state: GestureState, event: GestureEvent): GestureStep {
  const d: Draft = { ...state, contacts: new Map(state.contacts), fx: [] };
  switch (event.type) {
    case "start":
      onStart(d, event);
      break;
    case "move":
      onMove(d, event);
      break;
    case "end":
    case "cancel":
      onEnd(d, event.changed, event.type === "end", event.cancelable, event.t, event.active);
      break;
    case "tracking":
      rekey(d, () => {
        d.mode = event.mode;
      });
      break;
    case "known":
      rekey(d, () => {
        d.known = event.known;
      });
      break;
    case "disarm":
      endGesture(d);
      break;
    case "frame":
      onFrame(d, event.t);
      break;
    case "hidden":
      if (d.phase.kind === "fling") {
        d.phase = { kind: "idle" };
      } else if (d.phase.kind === "wheel-drag") {
        d.phase = { ...d.phase, scroll: { ...d.phase.scroll, owed: 0 } };
      }
      break;
    case "mouse":
      onMouse(d, event);
      break;
    case "history":
      onHistory(d, event.room);
      break;
  }
  return finish(state, d, event.type === "frame");
}

// The modes the gesture's reports are built for; any change ends the gesture.
function key(d: Pick<GestureState, "mode" | "known">): TrackingMode {
  return d.known ? d.mode : "off";
}

function rekey(d: Draft, update: () => void): void {
  const before = key(d);
  update();
  if (key(d) !== before) {
    endGesture(d);
  }
}

// A stopping contact is kept: its end must still be cancelled or guarded.
function endGesture(d: Draft): void {
  switch (d.phase.kind) {
    case "pending":
    case "wheel-drag":
    case "history-pan":
      d.phase = { kind: "released" };
      break;
    case "fling":
      d.phase = { kind: "idle" };
      break;
    case "idle":
    case "stopped":
    case "released":
      break;
  }
}

function onStart(d: Draft, e: Extract<GestureEvent, { type: "start" }>): void {
  // A started touch is new: a contact with its identifier lifted unseen
  // (https://w3c.github.io/touch-events/#dom-touch-identifier).
  for (const p of e.changed) {
    const stale = d.contacts.get(p.id);
    if (stale !== undefined) {
      onEnd(d, [stale], false, false, e.t, []);
    }
  }
  const live = new Set(e.active);
  for (const c of [...d.contacts.values()]) {
    if (!live.has(c.id)) {
      onEnd(d, [c], false, false, e.t, []);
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
    });
  }
  const first = e.changed[0];
  switch (d.phase.kind) {
    case "idle":
      d.claimed = false;
      admit(d, e.t, e.rowPx);
      break;
    case "pending": {
      const ids = [...d.contacts.keys()];
      d.phase =
        d.phase.ids.length === 1 && ids.length === 2 && d.history
          ? { kind: "pending", ids, t0: d.phase.t0, base: ids.map(at(d)), rowPx: d.phase.rowPx }
          : { kind: "released" };
      break;
    }
    case "wheel-drag":
    case "history-pan":
      d.phase = { kind: "released" };
      break;
    case "fling":
      if (first !== undefined) {
        d.phase = { kind: "stopped", id: first.id, t0: e.t, rowPx: e.rowPx };
        d.claimed = true;
      }
      break;
    case "stopped":
    case "released":
      break;
  }
}

function admit(d: Draft, t: number, rowPx: number | null): void {
  const ids = [...d.contacts.keys()];
  if (key(d) === "off" || ids.length === 0 || ids.length > 2 || (ids.length === 2 && !d.history)) {
    d.phase = ids.length === 0 ? { kind: "idle" } : { kind: "released" };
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
      onEnd(d, [c], false, false, e.t, []);
    } else {
      d.contacts.set(c.id, { ...c, x: p.x, y: p.y });
    }
  }
  const phase = d.phase;
  switch (phase.kind) {
    case "pending":
      if (!e.cancelable) {
        d.phase = { kind: "released" };
      } else if (phase.ids.length === 1) {
        movePendingOne(d, phase, e.t);
      } else {
        movePendingTwo(d, phase, e.t);
      }
      break;
    case "wheel-drag":
      if (!e.cancelable) {
        d.phase = { kind: "released" };
      } else {
        d.fx.push({ type: "prevent" });
        dragTo(d, phase, e.t);
      }
      break;
    case "history-pan":
      if (!e.cancelable) {
        d.phase = { kind: "released" };
      } else {
        movePan(d, phase, e.t);
      }
      break;
    case "stopped":
      moveStopped(d, phase, e);
      break;
    case "idle":
    case "fling":
    case "released":
      break;
  }
}

type PendingPhase = Extract<Phase, { kind: "pending" }>;

function movePendingOne(d: Draft, p: PendingPhase, t: number): void {
  const c = contact(d, p.ids[0]);
  const base = p.base[0];
  if (c === undefined || base === undefined) {
    return;
  }
  const dx = c.x - base.x;
  const dy = c.y - base.y;
  // Uncancelled moves inside the slop keep a jittery tap's click; the distance
  // is radial, as the platform's own scroll start is.
  if (Math.hypot(dx, dy) < TOUCH_SLOP_PX) {
    if (t - p.t0 >= LONG_PRESS_MS) {
      d.phase = { kind: "released" };
    }
    return;
  }
  if (t - p.t0 >= LONG_PRESS_MS || Math.abs(dx) > Math.abs(dy)) {
    d.phase = { kind: "released" };
    return;
  }
  claimDrag(d, c, p.rowPx, p.t0, t);
}

function claimDrag(d: Draft, c: Contact, rowPx: number | null, t0: number, t: number): void {
  if (c.anchor === null || rowPx === null) {
    d.phase = { kind: "released" };
    return;
  }
  d.claimed = true;
  d.fx.push({ type: "prevent" });
  const drag: Extract<Phase, { kind: "wheel-drag" }> = {
    kind: "wheel-drag",
    id: c.id,
    scroll: { anchor: c.anchor, rowPx, travel: 0, remainder: 0, owed: 0 },
    samples: [{ t: t0, travel: 0 }],
  };
  dragTo(d, drag, t);
}

function dragTo(d: Draft, drag: Extract<Phase, { kind: "wheel-drag" }>, t: number): void {
  const c = contact(d, drag.id);
  if (c === undefined) {
    return;
  }
  const travel = c.y0 - c.y;
  d.phase = {
    ...drag,
    samples: sampled(drag.samples, t, travel),
    scroll: drain(d, scrollTo(drag.scroll, travel), t),
  };
}

function movePendingTwo(d: Draft, p: PendingPhase, t: number): void {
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
    d.phase = { kind: "released" };
    return;
  }
  d.claimed = true;
  const pan: Extract<Phase, { kind: "history-pan" }> = {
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
  movePan(d, pan, t);
}

function movePan(d: Draft, p: Extract<Phase, { kind: "history-pan" }>, t: number): void {
  const a = contact(d, p.ids[0]);
  const b = contact(d, p.ids[1]);
  if (p.rest !== null) {
    // One finger lifted: the gesture holds the other only while it rests.
    const resting = a ?? b;
    if (
      resting !== undefined &&
      Math.hypot(resting.x - p.rest.x, resting.y - p.rest.y) >= TOUCH_SLOP_PX
    ) {
      d.phase = { kind: "released" };
      return;
    }
    d.fx.push({ type: "prevent" });
    return;
  }
  if (a === undefined || b === undefined) {
    return;
  }
  const shape = classifyTwoFinger(p.base[0], p.base[1], a, b);
  if (shape === "pinch" || shape === "rotation") {
    d.phase = { kind: "released" };
    return;
  }
  d.fx.push({ type: "prevent" });
  const travel = panTravel(p.base, a, b);
  d.phase = panTo(d, { ...p, samples: sampled(p.samples, t, travel) }, travel);
}

function moveStopped(
  d: Draft,
  s: Extract<Phase, { kind: "stopped" }>,
  e: Extract<GestureEvent, { type: "move" }>,
): void {
  const c = contact(d, s.id);
  if (c === undefined || !e.cancelable) {
    return;
  }
  const dx = c.x - c.x0;
  const dy = c.y - c.y0;
  // The stopping touch may go on to drag, as a native scroller's catch does
  // (Android ScrollView, mIsBeingDragged on ACTION_DOWN during a fling).
  const drags = Math.hypot(dx, dy) >= TOUCH_SLOP_PX && Math.abs(dy) >= Math.abs(dx);
  if (drags && key(d) !== "off" && c.anchor !== null && s.rowPx !== null) {
    claimDrag(d, c, s.rowPx, s.t0, e.t);
  } else {
    d.fx.push({ type: "prevent" });
  }
}

function onEnd(
  d: Draft,
  changed: readonly { readonly id: number; readonly x: number; readonly y: number }[],
  ended: boolean,
  cancelable: boolean,
  t: number,
  active: readonly number[],
): void {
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
  const phase = d.phase;
  switch (phase.kind) {
    case "pending":
      if (phase.ids.some((id) => gone.has(id))) {
        d.phase = { kind: "released" };
      }
      break;
    case "wheel-drag":
      if (gone.has(phase.id)) {
        d.phase = ended ? liftDrag(d, phase, t) : { kind: "idle" };
      }
      break;
    case "history-pan":
      if (phase.ids.some((id) => gone.has(id))) {
        d.phase = ended ? liftPan(d, phase, gone, active, t) : { kind: "released" };
      }
      break;
    case "stopped":
      if (gone.has(phase.id)) {
        const stopper = d.contacts.get(phase.id);
        if (ended && cancelable) {
          d.fx.push({ type: "prevent" });
        } else if (ended && stopper !== undefined) {
          d.guard = { x: stopper.x, y: stopper.y, until: t + COMPAT_MOUSE_MS, pressed: false };
        }
        d.phase = { kind: "released" };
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
    d.phase = { kind: "idle" };
  }
}

// The lift's travel counts and momentum starts where the finger left, but the
// lift is no velocity sample: Android's VelocityTracker ignores ACTION_UP's position.
function liftDrag(d: Draft, drag: Extract<Phase, { kind: "wheel-drag" }>, t: number): Phase {
  const c = contact(d, drag.id);
  const travel = c === undefined ? drag.scroll.travel : c.y0 - c.y;
  const scroll = drain(d, scrollTo(drag.scroll, travel), t);
  const v = launchVelocity(drag.samples, t, travel);
  if (v === 0 && scroll.owed === 0) {
    return { kind: "idle" };
  }
  return { kind: "fling", scroll, from: travel, applied: 0, distance: v * FLING_TAU_MS, lift: t };
}

// A fling waits for the last finger's lift, so it never coasts under a finger
// still resting on the screen. The settled travel is the midpoint of both
// fingers' endpoints, so a pair whose ends arrive on separate nodes keeps the
// first one's while it waits for the second.
function liftPan(
  d: Draft,
  p: Extract<Phase, { kind: "history-pan" }>,
  gone: ReadonlySet<number>,
  active: readonly number[],
  t: number,
): Phase {
  const ea = contact(d, p.ids[0]) ?? p.lifted;
  const eb = contact(d, p.ids[1]) ?? p.lifted;
  if (p.rest !== null) {
    // The finger left down ends here; past the slop it was no longer resting.
    const last = contact(d, p.ids[0]) ?? contact(d, p.ids[1]);
    if (last !== undefined && Math.hypot(last.x - p.rest.x, last.y - p.rest.y) >= TOUCH_SLOP_PX) {
      return { kind: "released" };
    }
  }
  const settled = ea !== null && eb !== null ? panTo(d, p, panTravel(p.base, ea, eb)) : p;
  const down = p.ids.find((id) => !gone.has(id) && d.contacts.has(id));
  if (down !== undefined) {
    const l = contact(
      d,
      p.ids.find((id) => gone.has(id)),
    );
    const r = contact(d, down);
    return {
      ...settled,
      lifted: l === undefined ? null : { x: l.x, y: l.y },
      rest: r !== undefined && active.includes(down) ? { x: r.x, y: r.y } : null,
    };
  }
  const v = settled.stuck ? 0 : launchVelocity(settled.samples, t, settled.travel);
  if (v === 0) {
    return { kind: "idle" };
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

function onFrame(d: Draft, t: number): void {
  const phase = d.phase;
  if (phase.kind === "wheel-drag") {
    d.phase = { ...phase, scroll: drain(d, phase.scroll, t) };
    return;
  }
  if (phase.kind !== "fling") {
    return;
  }
  const coast = phase.distance * (1 - Math.exp(-Math.max(0, t - phase.lift) / FLING_TAU_MS));
  const left = Math.abs(phase.distance - coast);
  if (phase.scroll !== null) {
    const scroll = drain(d, scrollTo(phase.scroll, phase.from + coast), t);
    d.phase =
      left < phase.scroll.rowPx / 2 && scroll.owed === 0 ? { kind: "idle" } : { ...phase, scroll };
    return;
  }
  const whole = Math.trunc(phase.from + coast - phase.applied);
  if (whole !== 0) {
    d.fx.push({ type: "history", deltaPx: whole });
  }
  d.phase = left < 0.5 ? { kind: "idle" } : { ...phase, applied: phase.applied + whole };
}

function onMouse(d: Draft, e: Extract<GestureEvent, { type: "mouse" }>): void {
  if (e.source === "physical") {
    if (d.phase.kind === "fling" && (e.kind === "down" || e.kind === "wheel")) {
      d.phase = { kind: "idle" };
    }
    return;
  }
  const g = d.guard;
  if (g === null || e.kind === "wheel") {
    return;
  }
  const near = e.t <= g.until && Math.hypot(e.x - g.x, e.y - g.y) <= COMPAT_MOUSE_PX;
  if (e.kind === "down") {
    if (near) {
      d.guard = { ...g, pressed: true };
      d.fx.push({ type: "suppress" });
    } else {
      d.guard = null;
    }
  } else if (e.kind === "up") {
    if (g.pressed) {
      d.guard = null;
      d.fx.push({ type: "suppress" });
    }
  } else if (near) {
    d.fx.push({ type: "suppress" });
  }
}

function onHistory(d: Draft, room: number): void {
  const stuck = !(room >= 1);
  if (d.phase.kind === "history-pan") {
    d.phase = { ...d.phase, stuck };
  } else if (d.phase.kind === "fling" && d.phase.scroll === null && stuck) {
    d.phase = { kind: "idle" };
  }
}

// Diffs what the new phase holds against what the old state held, so a
// listener, the move listener and the frame request each follow the phase.
function finish(prev: GestureState, d: Draft, frameTick: boolean): GestureStep {
  const fx = d.fx;
  const want = new Set([...listenedBy(d.phase)].filter((id) => d.contacts.has(id)));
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
  const cancelling = key(d) !== "off" || d.phase.kind === "stopped";
  if (cancelling !== prev.cancelling) {
    fx.push({ type: "cancelling", on: cancelling });
  }
  const frames =
    d.phase.kind === "fling" || (d.phase.kind === "wheel-drag" && d.phase.scroll.owed !== 0);
  if (frames ? !prev.frames || frameTick : prev.frames) {
    fx.push({ type: "frames", on: frames });
  }
  const { fx: _fx, ...rest } = d;
  return { state: { ...rest, listened: want, cancelling, frames }, effects: fx };
}

function listenedBy(phase: Phase): readonly number[] {
  switch (phase.kind) {
    case "pending":
      return phase.ids;
    case "wheel-drag":
    case "stopped":
      return [phase.id];
    case "history-pan":
      return phase.ids;
    case "idle":
    case "fling":
    case "released":
      return [];
  }
}

function contact(d: Draft, id: number | undefined): Contact | undefined {
  return id === undefined ? undefined : d.contacts.get(id);
}

// Moves the swipe to `travel` and counts each whole row of the signed
// remainder as owed, so a jitter across a row boundary owes nothing.
function scrollTo(s: WheelScroll, travel: number): WheelScroll {
  const remainder = s.remainder + travel - s.travel;
  const steps = Math.trunc(remainder / s.rowPx);
  if (steps === 0 || !Number.isSafeInteger(steps)) {
    return { ...s, travel, remainder };
  }
  return { ...s, travel, remainder: remainder - steps * s.rowPx, owed: s.owed + steps };
}

// Sends the owed rows the payload bucket admits at `t`, as one wheel effect.
function drain(d: Draft, s: WheelScroll, t: number): WheelScroll {
  if (s.owed === 0) {
    return s;
  }
  const b = d.bucket;
  const tokens =
    b.at === null
      ? TOUCH_PAYLOAD_BURST
      : Math.min(TOUCH_PAYLOAD_BURST, b.tokens + Math.max(0, t - b.at) * TOUCH_PAYLOADS_PER_MS);
  const per = Math.max(1, s.anchor.perPayload);
  const count = Math.min(Math.abs(s.owed), Math.floor(tokens) * per);
  d.bucket = { tokens: tokens - Math.ceil(count / per), at: t };
  if (count === 0) {
    return s;
  }
  d.fx.push({
    type: "wheel",
    button: s.owed > 0 ? 65 : 64,
    col: s.anchor.col,
    row: s.anchor.row,
    count,
  });
  return { ...s, owed: s.owed - Math.sign(s.owed) * count };
}

// Hands the history the whole pixels of `travel` not yet applied.
function panTo(
  d: Draft,
  p: Extract<Phase, { kind: "history-pan" }>,
  travel: number,
): Extract<Phase, { kind: "history-pan" }> {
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
 * the span slop is a pinch whatever else moves. Until each finger passed the
 * touch slop it is undecided, so a lagging finger is not read as a twist. Then
 * an angle change past the rotate slop is a rotation, and a pan needs both
 * fingers mostly vertical and the same way, with a midpoint travel larger than
 * both the spread change and the rotation's arc. Anything else is the browser's.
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
  const ax = a.x - a0.x;
  const ay = a.y - a0.y;
  const bx = b.x - b0.x;
  const by = b.y - b0.y;
  if (Math.hypot(ax, ay) < TOUCH_SLOP_PX || Math.hypot(bx, by) < TOUCH_SLOP_PX) {
    return "undecided";
  }
  const turned = Math.atan2(b.y - a.y, b.x - a.x) - Math.atan2(b0.y - a0.y, b0.x - a0.x);
  const turn = Math.abs(Math.atan2(Math.sin(turned), Math.cos(turned)));
  if (turn > ROTATE_SLOP_RAD) {
    return "rotation";
  }
  const mid = Math.abs((ay + by) / 2);
  const vertical = Math.abs(ay) > Math.abs(ax) && Math.abs(by) > Math.abs(bx) && ay * by > 0;
  return vertical && Math.max(spread, (turn * span0) / 2) < mid ? "pan" : "other";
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
