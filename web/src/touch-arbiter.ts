// A tap's compatibility mouse events land wherever the browser puts them, so
// each document has one arbiter that decides them against every terminal's
// gesture at once, and against a disposed terminal's until its touches' events
// can no longer come. It also owns where a mouse event came from: a physical
// mouse or pen, or a touch.

import {
  arbitrate,
  step,
  type GestureEvent,
  type GestureState,
  type GestureStep,
} from "./touch-gesture.js";
import { isNode } from "./touch-path.js";

/** A live terminal on the document, as its mouse controller registers it. */
export interface ArbiterMember {
  /** The gesture now, after the controller caught up with its context. */
  state(): GestureState;
  /** Adopts `r`, its transition from `from` for `e`, unless its gesture moved on since; true when it claimed `e`. */
  apply(from: GestureState, r: GestureStep, e: Event): boolean;
  /** The element the member's terminal listens on, or null once it detached. */
  element(): Element | null;
  /** `e` reached the member's terminal and goes on to its report: a physical event, or a touch's that no gesture claimed. */
  pass(e: MouseEvent, kind: ButtonKind, physical: boolean): void;
}

/** A member's handle on its document's arbiter. */
export interface Membership {
  /** Handles a press, release or click; the element forwards those a document never sees. */
  button(e: MouseEvent): void;
  /** Observes a touch event, for provenance and for a disposed member's touches. */
  touch(e: TouchEvent): void;
  /** Observes a pointer event, for provenance. */
  pointer(e: PointerEvent): void;
  /** Whether a mouse move came from a touch. */
  fromTouch(e: MouseEvent): boolean;
  /** Whether `node` is in the member's terminal and in no terminal inside it. */
  holds(node: Node): boolean;
  /**
   * Leaves the arbiter. `owed` is the gesture the member ends with: its touches
   * keep their compatibility events, each until its lift is seen or a later
   * touch list shows it gone, and the window after that.
   */
  leave(owed: GestureState): void;
}

type ButtonKind = "down" | "up" | "click";

interface Arbiter {
  readonly live: Set<ArbiterMember>;
  retired: GestureState[];
}

const arbiters = new WeakMap<Document, Arbiter>();
const CAPTURE = { capture: true } as const;
const PASSIVE = { capture: true, passive: true } as const;
const BUTTONS = ["mousedown", "mouseup", "click"] as const;
const POINTERS = ["pointerdown", "pointermove", "pointerup", "pointercancel"] as const;
const TOUCHES = ["touchstart", "touchmove", "touchend", "touchcancel"] as const;

/** Joins `m` to `doc`'s arbiter, which listens on `doc` while it has a member. */
export function joinArbiter(doc: Document, m: ArbiterMember): Membership {
  let a = arbiters.get(doc);
  if (a === undefined) {
    a = { live: new Set(), retired: [] };
    arbiters.set(doc, a);
    attach(doc);
  }
  a.live.add(m);
  const arbiter = a;
  let left = false;
  return {
    button,
    touch,
    pointer,
    fromTouch: (e) => fromTouch(doc, e, "move"),
    holds: (node) => holderOf(arbiter, node) === m,
    leave(owed) {
      if (left) {
        return;
      }
      left = true;
      arbiter.live.delete(m);
      if (owed.guards.length > 0) {
        arbiter.retired.push(retire(owed));
      }
      sweep(doc);
    },
  };
}

// A disposed gesture keeps only what decides its compatibility events: no
// node, no listener, no frame.
function retire(owed: GestureState): GestureState {
  const s = step(owed, { type: "disarm" }).state;
  const contacts = new Map([...s.contacts].map(([id, c]) => [id, { ...c, target: null }]));
  return { ...s, contacts, listened: new Set(), cancelling: false, frames: false };
}

interface Provenance {
  // The latest mouse or pen pointer event, until a mouse event matches it or
  // a touch event shows it came from a touch. Where the browser has no
  // `sourceCapabilities` (Safari, Firefox:
  // https://developer.mozilla.org/docs/Web/API/UIEvent/sourceCapabilities), a
  // physical mouse event follows its own pointer event at its own point
  // (https://w3c.github.io/pointerevents/#compatibility-mapping-with-mouse-events).
  // Safari delivers a pen as touch events too, which follow its pointer events
  // (https://developer.mozilla.org/docs/Web/API/Touch/touchType); Firefox does not.
  pointer: { readonly x: number; readonly y: number } | null;
  upFromTouch: boolean;
  readonly seen: WeakSet<Event>;
  readonly source: WeakMap<Event, boolean>;
  timer: ReturnType<typeof setTimeout> | null;
}

const provenance = new WeakMap<Document, Provenance>();

function attach(doc: Document): void {
  provenance.set(doc, {
    pointer: null,
    upFromTouch: false,
    seen: new WeakSet(),
    source: new WeakMap(),
    timer: null,
  });
  for (const type of BUTTONS) {
    doc.addEventListener(type, onButton, CAPTURE);
  }
  for (const type of POINTERS) {
    doc.addEventListener(type, onPointer, PASSIVE);
  }
  for (const type of TOUCHES) {
    // Non-passive only where a disposed touch's end may need cancelling.
    doc.addEventListener(type, onTouch, type === "touchend" ? CAPTURE : PASSIVE);
  }
}

function detachFrom(doc: Document): void {
  for (const type of BUTTONS) {
    doc.removeEventListener(type, onButton, CAPTURE);
  }
  for (const type of POINTERS) {
    doc.removeEventListener(type, onPointer, CAPTURE);
  }
  for (const type of TOUCHES) {
    doc.removeEventListener(type, onTouch, CAPTURE);
  }
  const p = provenance.get(doc);
  if (p?.timer != null) {
    clearTimeout(p.timer);
  }
  provenance.delete(doc);
  arbiters.delete(doc);
}

function docOf(e: Event): Document | null {
  const t = e.currentTarget as Partial<Node> | null;
  if (t === null) {
    return null;
  }
  return t.nodeType === 9 ? (t as Document) : (t.ownerDocument ?? null);
}

function onButton(e: Event): void {
  button(e as MouseEvent);
}

function onPointer(e: Event): void {
  pointer(e as PointerEvent);
}

function onTouch(e: Event): void {
  touch(e as TouchEvent);
}

// An event's timeStamp counts from its own document's time origin, and the
// gesture's clock from this realm's (https://dom.spec.whatwg.org/#dom-event-timestamp).
function skewOf(doc: Document): number {
  return (
    (doc.defaultView?.performance.timeOrigin ?? performance.timeOrigin) - performance.timeOrigin
  );
}

function button(e: MouseEvent): void {
  const doc = docOf(e);
  const a = doc === null ? undefined : arbiters.get(doc);
  const p = doc === null ? undefined : provenance.get(doc);
  if (doc === null || a === undefined || p === undefined || p.seen.has(e)) {
    return;
  }
  p.seen.add(e);
  const kind: ButtonKind = e.type === "mousedown" ? "down" : e.type === "mouseup" ? "up" : "click";
  const holder = holderAt(a, e);
  if (!fromTouch(doc, e, kind)) {
    holder?.pass(e, kind, true);
    return;
  }
  const event: GestureEvent & { readonly type: "mouse"; readonly source: "touch" } = {
    type: "mouse",
    t: e.timeStamp + skewOf(doc),
    kind,
    source: "touch",
    x: e.clientX,
    y: e.clientY,
  };
  // A member's read can run a host callback that disposes another member, which
  // then retires its gesture; so the retired list is taken after every read.
  const read = [...a.live].map((m) => ({ m, from: m.state() }));
  const members = read.filter((x) => a.live.has(x.m));
  const retired = a.retired.length;
  const { index, steps } = arbitrate([...a.retired, ...members.map((x) => x.from)], event);
  a.retired = steps.slice(0, retired).map((s) => s.state);
  let claimed = false;
  members.forEach(({ m, from }, k) => {
    const r = steps[retired + k];
    if (r !== undefined && m.apply(from, r, e)) {
      claimed = true;
    }
  });
  // A touch's event that lands off its own terminal is aimed at what the page
  // showed there before; nothing else may take it.
  const owner = index === null ? undefined : index < retired ? null : members[index - retired]?.m;
  if (owner === null || (owner !== undefined && owner !== holder)) {
    claimed = true;
  }
  if (claimed) {
    e.preventDefault();
    e.stopImmediatePropagation();
  } else {
    holder?.pass(e, kind, false);
  }
  sweep(doc);
}

// The member whose terminal holds `node`: its innermost ancestor's, across
// shadow roots (https://dom.spec.whatwg.org/#concept-shadow-including-inclusive-ancestor).
function holderOf(a: Arbiter, node: Node): ArbiterMember | undefined {
  const byElement = new Map([...a.live].map((m) => [m.element(), m]));
  for (let n: Node | null = node; n !== null;) {
    const m = byElement.get(n as Element);
    if (m !== undefined) {
      return m;
    }
    n = n.parentNode ?? (n as Partial<ShadowRoot>).host ?? null;
  }
  return undefined;
}

// At the document an event from inside a shadow root is retargeted to its host
// (https://dom.spec.whatwg.org/#retarget), and a closed root's nodes are left
// off the path, so where the path stops at a member's closed host, the node
// under the event's point in that root stands for its target.
function holderAt(a: Arbiter, e: MouseEvent): ArbiterMember | undefined {
  const path = e.composedPath();
  let node = path[0];
  for (const m of a.live) {
    const root = m.element()?.getRootNode();
    const host = (root as Partial<ShadowRoot> | undefined)?.host;
    if (host !== undefined && root !== undefined && path.includes(host) && !path.includes(root)) {
      node = (root as ShadowRoot).elementFromPoint(e.clientX, e.clientY) ?? node;
      break;
    }
  }
  return node !== undefined && isNode(node) ? holderOf(a, node) : undefined;
}

function pointer(e: PointerEvent): void {
  const p = provenanceOf(e);
  if (p === undefined || p.seen.has(e)) {
    return;
  }
  p.seen.add(e);
  p.pointer =
    e.pointerType === "mouse" || e.pointerType === "pen" ? { x: e.clientX, y: e.clientY } : null;
}

function provenanceOf(e: Event): Provenance | undefined {
  const doc = docOf(e);
  return doc === null ? undefined : provenance.get(doc);
}

// A disposed member's touches are followed by identifier: a touchstart that
// lists one of them as new, or a list that no longer holds it, shows it lifted unseen.
function touch(e: TouchEvent): void {
  const doc = docOf(e);
  const a = doc === null ? undefined : arbiters.get(doc);
  const p = doc === null ? undefined : provenance.get(doc);
  if (doc === null || a === undefined || p === undefined || p.seen.has(e)) {
    return;
  }
  p.seen.add(e);
  p.pointer = null;
  if (a.retired.length === 0) {
    return;
  }
  const t = e.timeStamp + skewOf(doc);
  const clock = { t, now: performance.now() };
  const fresh = new Set(
    e.type === "touchstart" ? [...e.changedTouches].map((x) => x.identifier) : [],
  );
  a.retired = a.retired.map((s) => {
    const points = (list: TouchList) =>
      [...list]
        .filter((x) => s.contacts.has(x.identifier) && !fresh.has(x.identifier))
        .map((x) => ({ id: x.identifier, x: x.clientX, y: x.clientY, target: null }));
    const event: GestureEvent =
      e.type === "touchend" || e.type === "touchcancel"
        ? {
            type: e.type === "touchend" ? "end" : "cancel",
            ...clock,
            cancelable: e.cancelable,
            changed: points(e.changedTouches),
            active: points(e.touches),
          }
        : { type: "move", ...clock, cancelable: false, points: points(e.touches) };
    const r = step(s, event);
    if (r.effects.some((f) => f.type === "prevent")) {
      e.preventDefault();
    }
    return r.state;
  });
  sweep(doc);
}

function fromTouch(doc: Document, e: MouseEvent, kind: ButtonKind | "move"): boolean {
  const p = provenance.get(doc);
  if (p === undefined) {
    return false;
  }
  const known = p.source.get(e);
  if (known !== undefined) {
    return known;
  }
  const touch = classify(p, e, kind);
  p.source.set(e, touch);
  return touch;
}

function classify(p: Provenance, e: MouseEvent, kind: ButtonKind | "move"): boolean {
  const caps = (
    e as { readonly sourceCapabilities?: { readonly firesTouchEvents: boolean } | null }
  ).sourceCapabilities;
  if (caps !== undefined && caps !== null) {
    return caps.firesTouchEvents;
  }
  if (kind === "click") {
    // A click is a PointerEvent where the browser says which pointer made it
    // (https://w3c.github.io/pointerevents/#the-click-auxclick-and-contextmenu-events);
    // without one, a click with no press count is a keyboard activation.
    const type = (e as Partial<PointerEvent>).pointerType;
    if (typeof type === "string" && type !== "") {
      return type === "touch";
    }
    return e.detail !== 0 && p.upFromTouch;
  }
  const at = p.pointer;
  const physical =
    at !== null && Math.abs(at.x - e.clientX) <= 1 && Math.abs(at.y - e.clientY) <= 1;
  if (physical) {
    p.pointer = null;
  }
  if (kind === "up") {
    p.upFromTouch = !physical;
  }
  return !physical;
}

// Drops each disposed gesture whose events can no longer come, and the
// document's listeners once nothing is left; a gesture whose touches all
// lifted is dropped on time even if no event comes.
function sweep(doc: Document, due = -Infinity): void {
  const a = arbiters.get(doc);
  const p = provenance.get(doc);
  if (a === undefined || p === undefined) {
    return;
  }
  const now = Math.max(performance.now(), due);
  a.retired = a.retired.filter((s) => s.guards.some((g) => g.open || now <= g.until));
  if (p.timer !== null) {
    clearTimeout(p.timer);
    p.timer = null;
  }
  if (a.live.size === 0 && a.retired.length === 0) {
    detachFrom(doc);
    return;
  }
  const guards = a.retired.flatMap((s) => s.guards);
  if (guards.length > 0 && guards.every((g) => !g.open)) {
    const last = Math.max(...guards.map((g) => g.until));
    p.timer = setTimeout(
      () => {
        p.timer = null;
        sweep(doc, last + 1);
      },
      Math.max(0, last - now),
    );
  }
}

/**
 * Forgets every disposed gesture on `doc`. @internal For test isolation only:
 * each test restarts the clock its events carry.
 */
export function dropRetired(doc: Document): void {
  const a = arbiters.get(doc);
  if (a !== undefined) {
    a.retired = [];
    sweep(doc);
  }
}
