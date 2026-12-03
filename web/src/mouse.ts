// Mouse event encoding for terminal input, SGR 1006 only (no X10, urxvt or raw
// encoding): ESC[<code;col;rowM for press/move, ESC[<code;col;rowm for release,
// 1-based coordinates, xterm button codes (0/1/2 buttons, 64/65 wheel, +4
// shift, +8 alt, +16 ctrl, +32 motion). Reports are BEST-EFFORT: one carries no
// sequence number and describes a screen a resume may since have repainted, so
// a refused report is forgotten rather than retried. Focus is transport state
// the server derives and lives in `connection.setClientFocus`.

import type { ModeState } from "./modes.js";
import {
  COMPAT_MOUSE_MS,
  createGestureState,
  ownsTouch,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
  type StartPoint,
  type TouchPoint,
  type TrackingMode,
  type WheelAnchor,
  type WheelRun,
} from "./touch-gesture.js";
import { createContactPaths, isNode } from "./touch-path.js";

const ESC = "\x1b";

// The server's cap on one ephemeral payload (terminal maxEphemeralInputBytes).
const MAX_REPORT_BATCH_BYTES = 64;
// A touch scroll's payload leaves within this long of the allowance charging
// it, or goes back to be charged again: the server's bucket sees at most
// 0.25 payloads a millisecond times this beyond the touch allowance.
const STALE_CHARGE_MS = 8;

/** Encode a mouse button code for SGR protocol. */
function buttonCode(
  button: number,
  motion: boolean,
  shift: boolean,
  alt: boolean,
  ctrl: boolean,
): number {
  let code = button;
  if (shift) {
    code |= 4;
  }
  if (alt) {
    code |= 8;
  }
  if (ctrl) {
    code |= 16;
  }
  if (motion) {
    code |= 32;
  }
  return code;
}

/**
 * Encode a mouse event into an SGR 1006 escape sequence: `code` is the xterm
 * button code plus modifier bits, `col` and `row` are 1-based, and `release`
 * selects the `m` terminator over `M`.
 */
export function encodeSGR(code: number, col: number, row: number, release: boolean): string {
  const final = release ? "m" : "M";
  return `${ESC}[<${code};${col};${row}${final}`;
}

/** Map DOM button index to xterm button number. */
function domButtonToXterm(button: number): number {
  // DOM MouseEvent.button: 0=left, 1=middle, 2=right, 3=back, 4=forward.
  // xterm: 0/1/2 for left/middle/right; the "additional buttons" (X11 8-11,
  // reached via DOM back/forward) use the +128 extended-button encoding, so
  // back (DOM 3 = X11 8) → 128 and forward (DOM 4 = X11 9) → 129.
  if (button <= 2) {
    return button;
  }
  return 128 + (button - 3);
}

/**
 * Adapter the consumer supplies so the mouse controller can: send encoded
 * input bytes to the server, query current cell pixel size for hit-testing,
 * and access the terminal DOM element to attach listeners to.
 */
export interface MouseInputHandler {
  /**
   * Sends one encoded report as best-effort input. Returns whether it reached a
   * live socket; `false` means it was NOT sent and must not be retried (see
   * `connection.sendEphemeral`).
   */
  sendReport: (data: string) => boolean;
  /**
   * Sends a run of one or more identical wheel reports, at most 64 bytes, as
   * one payload, under `sendReport`'s contract. A touch scroll generates
   * these, so they must never become typed input: wire it to
   * `connection.sendEphemeralOnly`. Omitted, a one-finger swipe is the browser's.
   */
  sendReportBatch?: (data: string) => boolean;
  /** Returns the current cell pixel size for hit-testing pointer coordinates. */
  cellSize: () => { width: number; height: number };
  /** Returns the terminal DOM element to attach mouse listeners to. */
  termElement: () => HTMLElement;
  /**
   * Returns the element whose box IS the grid: its top-left is cell (1,1)'s
   * origin and its bottom edge is the last row's bottom. Defaults to
   * `termElement()`, which is only the same box when that element carries no
   * padding and no reserved scrollbar gutter.
   */
  gridElement?: () => HTMLElement;
  /**
   * Returns the dimensions of the grid currently on screen (the engine
   * renderer's `gridSize`). Supplying it clamps every report into the grid and
   * anchors the row arithmetic to the grid's bottom edge; omitting it keeps the
   * top-anchored, unclamped hit test. Rows must be the RENDERED height, not the
   * height this client would like: the hit test anchors on it, so a disagreement
   * shifts every reported row rather than loosening a bound.
   */
  gridSize?: () => { cols: number; rows: number };
  /**
   * A number that changes whenever the grid or cell size this element shows
   * changes (the engine renderer's `layoutRevision`), so a change and its
   * reversal between two reads still ends a touch scroll built on the first.
   */
  layoutRevision?: () => number;
}

// DOM MouseEvent.button index -> its bit in MouseEvent.buttons. Middle and right
// are SWAPPED between the two (button 1 = middle = bit 4; button 2 = right =
// bit 2), so `1 << button` is wrong.
const BUTTONS_BIT = [1, 4, 2, 8, 16] as const;

/** `MouseInputHandler` plus the mode state the listeners gate on. */
export interface MouseControllerOptions extends MouseInputHandler {
  /**
   * The mode readers the listeners gate on. Touch input needs `subscribe`,
   * which the controller follows to hold its cancelling touchmove listener only
   * while tracking is on; without it the controller handles mouse and wheel only.
   */
  modes: Pick<ModeState, "getMouseMode" | "isMouseSGR" | "isMousePixels" | "isKnown"> &
    Partial<Pick<ModeState, "subscribe">>;
  /**
   * Moves the history by `deltaPx` as the user's own scroll (positive shows
   * later lines) and returns the pixels it can still move that way. Supplying
   * it makes a two-finger vertical drag under tracking, and its fling, scroll
   * the history; a step that leaves no room arms or ends no fling. Omitting it
   * leaves that gesture to the browser.
   */
  scrollHistory?: (deltaPx: number) => number;
}

/** Pointer and wheel forwarding for one terminal element. */
export interface MouseController {
  /**
   * Cancels a gesture left in flight once the new socket's server has declared
   * its capabilities and modes: emits one release for each recorded button the
   * last reading says is now up, so a drag is not left pressed across a reconnect.
   */
  resyncGesture(): void;
  /**
   * Forgets the held gesture and ends a touch swipe or fling without reporting
   * anything, for a consumer pointing this terminal at another session. A
   * finger still down moves nothing until it lifts, and is no click.
   */
  disarmGesture(): void;
  /**
   * Whether the latest touch on the element was the terminal's: a swipe it
   * reported or scrolled, or a tap that stopped its fling. Holds from that touch
   * until a touch starts with no other finger of the terminal down, so a host's
   * tap-to-focus can read it at `pointerup` or `click`. Optional, so a
   * controller written to the earlier three-method shape still type-checks;
   * `createMouseController`'s controller always has it.
   */
  touchClaimed?(): boolean;
  /**
   * Whether the touch behind `e` is the terminal's, so a host acts on none of
   * it: it stopped a fling, or was down or awaiting its compatibility mouse
   * events when the terminal switched session or modes. A touch event answers
   * for its changed touches; a pointer or mouse event for the newest touch at
   * its point. Read it at `pointerup`, `touchend` or `click`, before focusing,
   * clearing a selection or opening a menu.
   */
  touchOwned?(e: Event): boolean;
  /**
   * Ends a touch swipe or fling and drops a queued hover; a tap already lifted
   * stays the program's. The host calls it whenever focus moves to another
   * control in the same window, from the terminal or not (a capture `focusin`
   * on the document); where focus already rests is no signal, because a swipe
   * moves no focus. `setClientFocus` does not call it. Optional, like
   * `touchOwned`.
   */
  interruptGesture?(): void;
  /**
   * Detaches every listener, cancels every frame, ends a touch gesture and
   * forgets the held one. Idempotent. A touch's compatibility mouse events
   * still due are stopped wherever they land, for at most `COMPAT_MOUSE_MS`.
   */
  dispose(): void;
}

/**
 * Creates a mouse controller over `opts.termElement()`, inert until the
 * application enables tracking with SGR 1006 encoding. Under tracking a
 * one-finger vertical swipe and its fling send one wheel report per rendered
 * row at the start cell, and a two-finger drag scrolls the history through
 * `scrollHistory`; taps and other gestures stay the browser's. Throws,
 * holding nothing, when a listener cannot be attached.
 */
export function createMouseController(opts: MouseControllerOptions): MouseController & {
  touchClaimed(): boolean;
  touchOwned(e: Event): boolean;
  interruptGesture(): void;
} {
  // Invariant: `modes` and `handler` are read by member call at each call site, never as captured methods.
  const modes = opts.modes;
  let handler: MouseInputHandler | null = opts;
  let scrollHistory = opts.scrollHistory ?? null;
  // True while a Shift-initiated press is in flight. Shift+click/drag is the
  // xterm convention for "bypass application mouse tracking": the gesture is
  // reserved for the browser's native text selection instead of being reported
  // to (and preventDefault-ed away from) the TUI. Tracked from press to release
  // so the move/up of a bypassed drag stay bypassed even if Shift is lifted
  // mid-drag.
  let shiftBypass = false;
  // Last motion report delivered, keyed by the modes it was built under, for
  // same-cell dedup: a drag within one cell fires many DOM mousemove events that
  // would all encode to the identical SGR sequence and flood the PTY (xterm.js
  // applies the same suppression). Cleared on press/release so the first motion
  // of a new gesture always reports.
  let lastMotion = "";
  // The element the listeners are attached to, so dispose detaches the exact set.
  let attachedEl: HTMLElement | null = null;
  let unsubscribeModes: (() => void) | null = null;
  // One warning per wiring, not per event: a non-positive cell size makes every
  // report vanish, which is indistinguishable from mouse-tracking being off, and
  // that silence is why a consumer wiring cellSize to a guess went unnoticed.
  let warnedDegenerateCell = false;
  // The same silence for the other divisor, and it is worse: an empty grid clamps
  // every coordinate to 0, so instead of vanishing the report becomes a confident
  // (1,1) for every pointer position.
  let warnedDegenerateGrid = false;
  // The buttons whose PRESS was actually delivered, with the coordinates that
  // press reported. This is what the APPLICATION believes is held, so it also
  // decides which reports are truthful: a release is emitted only for a recorded
  // button, and a motion report claims a held button only for a recorded one.
  const pressed = new Map<number, { col: number; row: number }>();
  // The freshest `buttons` bitmask any mouse event gave this element, which is the
  // only reading of present button state the DOM offers outside an event.
  let lastButtons = 0;
  // The motion report waiting for the next animation frame, keyed like
  // `lastMotion`, and the frame handle that will flush it. Motion coalesces to
  // one report per frame, latest wins.
  let pendingMotion: { readonly key: string; readonly seq: string } | null = null;
  let motionFrame: number | null = null;
  // The touch gesture (touch-gesture.ts). Only `dispatch` writes it.
  let gesture: GestureState = createGestureState({ history: scrollHistory !== null });
  let gestureFrame: number | null = null;
  let disposed = false;
  // Touch input needs the modes to be followed (MouseControllerOptions.modes).
  const touch = modes.subscribe !== undefined;
  // The element's latest mouse or pen pointer event, until a mouse event matches
  // it or a touch event shows it came from a touch. Where the browser has no
  // `sourceCapabilities` (Safari, Firefox:
  // https://developer.mozilla.org/docs/Web/API/UIEvent/sourceCapabilities), a
  // physical mouse event follows its own pointer event at its own point
  // (https://w3c.github.io/pointerevents/#compatibility-mapping-with-mouse-events).
  // Safari delivers a pen as touch events too, which follow its pointer events
  // (https://developer.mozilla.org/docs/Web/API/Touch/touchType); Firefox does not.
  let physicalPointer: { readonly x: number; readonly y: number } | null = null;
  let lastUpFromTouch = false;
  // The epoch each press or release the capture listener let through was
  // classified under; the element's own listener reports it only under that epoch.
  const heardAt = new WeakMap<Event, number>();
  // Every press, release and click the gesture was shown, once each: the
  // document and the element both capture, for an element outside a document.
  const classified = new WeakSet<Event>();
  // Touch pointers whose up or cancel arrived: their capture's loss is the normal end.
  const endedPointers = new Set<number>();
  // What every report is built for: the modes and the grid, read again before
  // each event and each payload. `epoch` is bumped by every change of them and
  // every reset (session switch, hidden page, lost focus); a write made after a
  // host callback returns holds only under the epoch it started in.
  let contextModes = "";
  let contextGeometry = "";
  let epoch = 0;
  const termEl = opts.termElement();
  const doc = termEl.ownerDocument;
  const win = doc.defaultView;
  // An event's timeStamp counts from its own document's time origin, and a
  // frame's from this realm's (https://dom.spec.whatwg.org/#dom-event-timestamp):
  // a terminal in an iframe needs its events moved onto the frames' clock.
  const skew =
    (doc.defaultView?.performance.timeOrigin ?? performance.timeOrigin) - performance.timeOrigin;
  const contactPaths = createContactPaths(onPathTouch, { passive: false });

  // The one predicate every read and every write of `pressed` is gated on: the
  // application is asking for SGR-encoded reports right now. A record written
  // under tracking outlives the mode that created it, and an SGR release written
  // once tracking is off lands in the PTY as ordinary keystrokes.
  function trackingActive(): boolean {
    return modes.getMouseMode() !== 0 && (modes.isMouseSGR() || modes.isMousePixels());
  }

  // Forget the held-gesture record and the button reading it is judged against.
  function clearGesture(): void {
    pressed.clear();
    lastButtons = 0;
  }

  // True when the application is not tracking, and the shared gate for every
  // handler and for resyncGesture. Forgetting the record here is what closes the
  // stranded-gesture sequence: an SGR release written while nothing asked for one
  // reaches the PTY as keystrokes, and carrying the record into a later re-enable
  // would describe a press that program never saw. tmux answers the same way at
  // attach, disabling every mouse mode and clearing mouse_drag_flag with it
  // (tty.c, tty_start_tty).
  function trackingOff(): boolean {
    if (trackingActive()) {
      return false;
    }
    clearGesture();
    return true;
  }

  // Drop the pending motion report and disarm its frame. A press, release or wheel
  // CANCELS rather than flushes: the button event carries a newer position, so
  // ordering is correct by construction and the superseded motion is exactly what
  // coalescing is entitled to drop.
  function cancelPendingMotion(): void {
    pendingMotion = null;
    if (motionFrame !== null) {
      cancelAnimationFrame(motionFrame);
      motionFrame = null;
    }
  }

  // Every report goes through here: none while the modes are unknown, since the
  // program may not be tracking the mouse at all. false means not delivered.
  function send(seq: string): boolean {
    return handler !== null && modes.isKnown() && handler.sendReport(seq);
  }

  // What a motion report's bytes depend on: a change of mode or encoding
  // since it was queued leaves it describing motion the program no longer
  // asks for, or in the wrong coordinates.
  function motionKey(): string {
    return `${String(modes.getMouseMode())}:${String(modes.isMouseSGR())}:${String(modes.isMousePixels())}:`;
  }

  function flushMotion(): void {
    motionFrame = null;
    syncContext();
    const p = pendingMotion;
    pendingMotion = null;
    const at = epoch;
    if (p !== null && p.key === motionKey() && send(p.seq) && epoch === at) {
      lastMotion = p.key + p.seq;
    }
  }

  // Forgets every report queued or remembered for the context it was built in.
  function invalidate(): void {
    epoch++;
    cancelPendingMotion();
    lastMotion = "";
  }

  function geometryKey(): string {
    const h = handler;
    if (h === null) {
      return "";
    }
    const cell = h.cellSize();
    const grid = h.gridSize?.();
    const g = grid === undefined ? "" : `${String(grid.cols)}x${String(grid.rows)}`;
    return `${String(cell.width)}x${String(cell.height)}:${g}:${String(h.layoutRevision?.() ?? "")}`;
  }

  // Compares the context with the one the last report was built for, and on
  // any change invalidates and tells the gesture before anything else runs.
  function syncContext(): void {
    const now = `${motionKey()}${String(modes.isKnown())}`;
    const geometry = geometryKey();
    if (now === contextModes && geometry === contextGeometry) {
      return;
    }
    contextModes = now;
    contextGeometry = geometry;
    invalidate();
    // A press the program saw ends with its tracking: re-enabled, it is a new program's.
    if (modes.isKnown() && !trackingActive()) {
      clearGesture();
    }
    if (touch) {
      dispatch({ type: "context", mode: trackingMode(), modes: now, geometry });
    }
  }

  function detach(): void {
    if (!attachedEl) {
      return;
    }
    attachedEl.removeEventListener("mousedown", onMouseDown);
    attachedEl.removeEventListener("mouseup", onMouseUp);
    attachedEl.removeEventListener("mousemove", onMouseMove);
    attachedEl.removeEventListener("wheel", onWheel);
    for (const type of POINTER_EVENTS) {
      attachedEl.removeEventListener(type, onPointer, CAPTURE);
    }
    attachedEl.removeEventListener("lostpointercapture", onLostCapture, CAPTURE);
    unlistenButtons(doc, onClick, onButtonCapture);
    unlistenButtons(attachedEl, onClick, onButtonCapture);
    attachedEl.removeEventListener("touchstart", onTouchStart, CAPTURE);
    attachedEl.removeEventListener("touchend", onTouchEnd, CAPTURE);
    attachedEl.removeEventListener("touchcancel", onTouchEnd, CAPTURE);
    doc.removeEventListener("visibilitychange", onVisibility);
    doc.removeEventListener("freeze", onLeave);
    win?.removeEventListener("pagehide", onLeave);
    win?.removeEventListener("pageshow", onShow);
    win?.removeEventListener("blur", onInterrupt);
    if (gesture.cancelling) {
      setCancelling(false);
    }
    unsubscribeModes?.();
    unsubscribeModes = null;
    attachedEl = null;
  }

  function onModes(): void {
    syncContext();
  }

  function trackingMode(): TrackingMode {
    if (!trackingActive() || !modes.isKnown()) {
      return "off";
    }
    return modes.isMousePixels() ? "pixels" : "cells";
  }

  // Reports PRESENT state (what RFB and Guacamole do implicitly with their next
  // message), one release per recorded button the last reading says is UP; a
  // release that happened off-element is invisible either way.
  function resyncGesture(): void {
    if (!handler) {
      return;
    }
    cancelPendingMotion();
    if (trackingOff()) {
      return;
    }
    for (const [button, pos] of [...pressed]) {
      if ((lastButtons & (BUTTONS_BIT[button] ?? 0)) !== 0) {
        continue; // still held
      }
      const code = buttonCode(domButtonToXterm(button), false, false, false, false);
      if (send(encodeSGR(code, pos.col, pos.row, true))) {
        release(button, pos);
      }
    }
  }

  // The record says what the OUTGOING session's application believes is held,
  // and sessions multiplex over one controller, so a release surviving the
  // switch would reach a session that never saw the press.
  function disarmGesture(): void {
    invalidate();
    clearGesture();
    dispatch({ type: "disarm" });
  }

  // Only a DELIVERED release ends the gesture, and only the press it answered:
  // a callback that recorded a new press of the button keeps it.
  function release(button: number, pos: { col: number; row: number }): void {
    if (pressed.get(button) === pos) {
      pressed.delete(button);
    }
  }

  // pixelToCell returns the coordinate pair to report for a mouse event. Normally
  // that's the 1-based cell column/row; under DEC 1016 (SGR-pixels) it's instead
  // the 1-based pixel offset within the terminal element (same SGR grammar, so
  // encodeSGR is reused unchanged). The {col,row} field names carry whichever the
  // active mode reports.
  function pixelToCell(e: {
    clientX: number;
    clientY: number;
  }): { col: number; row: number } | null {
    const h = handler;
    if (!h) {
      return null;
    }
    const el = (h.gridElement ?? h.termElement)();
    const rect = el.getBoundingClientRect();
    const grid = h.gridSize?.() ?? null;
    if (grid !== null && (!measured(grid.cols) || !measured(grid.rows))) {
      // rows 0 is the documented pre-first-frame answer (render.gridSize): the
      // server has not described the screen yet, so refuse without spending the
      // warning latch that exists to make a genuine mis-wiring loud.
      if (grid.cols > 0 && grid.rows === 0) {
        return null;
      }
      warnUnmeasuredGrid(grid.cols, grid.rows);
      return null;
    }
    if (modes.isMousePixels()) {
      const box = grid === null ? null : pixelBox(h, grid);
      if (box === null) {
        const px = Math.round(e.clientX - rect.left);
        const py = Math.round(e.clientY - rect.top);
        if (px < 0 || py < 0) {
          return null;
        }
        return { col: px + 1, row: py + 1 }; // 1-based pixel offsets
      }
      // Same origin as the cell branch below — the grid's BOTTOM edge — so one
      // press resolves to the same row under either encoding. Measured from the
      // box's top edge instead, a partial top row shifts every pixel report by up
      // to a cell.
      return {
        col: clampToGrid(Math.round(e.clientX - rect.left), box.width) + 1,
        row: clampToGrid(Math.round(e.clientY - (rect.bottom - box.height)), box.height) + 1,
      };
    }
    const { width, height } = h.cellSize();
    if (!measured(width) || !measured(height)) {
      warnUnmeasuredCell(width, height);
      return null;
    }
    const col0 = Math.floor((e.clientX - rect.left) / width);
    if (grid === null) {
      const row0 = Math.floor((e.clientY - rect.top) / height);
      if (col0 < 0 || row0 < 0) {
        return null;
      }
      return { col: col0 + 1, row: row0 + 1 };
    }
    // The screen window is the TAIL of the content, so the grid is bottom-anchored:
    // on the primary screen a bottom-pinned view shows a PARTIAL row at the top and
    // row 0 begins below the box's top edge, which top-anchored arithmetic reports
    // one row out for.
    const row0 = grid.rows - 1 - Math.floor((rect.bottom - e.clientY) / height);
    return { col: clampToGrid(col0, grid.cols) + 1, row: clampToGrid(row0, grid.rows) + 1 };
  }

  /** Clamp a 0-based grid coordinate into `0..limit-1`, and never below 0. */
  function clampToGrid(value: number, limit: number): number {
    return Math.max(0, Math.min(value, limit - 1));
  }

  // The grid's own box in pixels, or null while the cell is unmeasured — in which
  // case a pixel report goes out UNCLAMPED rather than being withheld: the offset
  // is still the right offset, only its bound is unknown.
  function pixelBox(
    h: MouseInputHandler,
    grid: { cols: number; rows: number },
  ): { width: number; height: number } | null {
    const { width, height } = h.cellSize();
    if (!measured(width) || !measured(height)) {
      return null;
    }
    return { width: grid.cols * width, height: grid.rows * height };
  }

  function warnUnmeasuredCell(width: number, height: number): void {
    if (warnedDegenerateCell) {
      return;
    }
    warnedDegenerateCell = true;
    console.warn(
      `vterm: mouse reports suppressed, cellSize() answered ${String(width)}x${String(height)}`,
    );
  }

  function warnUnmeasuredGrid(cols: number, rows: number): void {
    if (warnedDegenerateGrid) {
      return;
    }
    warnedDegenerateGrid = true;
    console.warn(
      `vterm: mouse reports suppressed, gridSize() answered ${String(cols)}x${String(rows)}`,
    );
  }

  // Hands a mouse event to the gesture, which may claim it as a suppressed
  // touch's compatibility event; true when it did and nothing is reported.
  function touchMouse(e: MouseEvent, kind: "down" | "up" | "move" | "click" | "wheel"): boolean {
    if (!touch) {
      return false;
    }
    // Outside the element only a page that stopped showing the terminal under
    // a touch puts that touch's events, so they are judged only then.
    const outside = !inside(e.target);
    if (outside && shown()) {
      return false;
    }
    const fromTouch = kind !== "wheel" && isFromTouch(e, kind);
    if (outside && !fromTouch) {
      return false;
    }
    return dispatch(
      {
        type: "mouse",
        t: e.timeStamp + skew,
        kind,
        source: fromTouch ? "touch" : "physical",
        x: e.clientX,
        y: e.clientY,
        outside,
      },
      e,
    );
  }

  function inside(target: EventTarget | null): boolean {
    return attachedEl !== null && isNode(target) && attachedEl.contains(target);
  }

  function shown(): boolean {
    return attachedEl?.isConnected === true && attachedEl.getClientRects().length > 0;
  }

  function isFromTouch(e: MouseEvent, kind: "down" | "up" | "move" | "click"): boolean {
    const caps = (
      e as { readonly sourceCapabilities?: { readonly firesTouchEvents: boolean } | null }
    ).sourceCapabilities;
    if (caps !== undefined && caps !== null) {
      return caps.firesTouchEvents;
    }
    if (kind === "click") {
      return lastUpFromTouch;
    }
    const p = physicalPointer;
    const physical = p !== null && Math.abs(p.x - e.clientX) <= 1 && Math.abs(p.y - e.clientY) <= 1;
    if (physical) {
      physicalPointer = null;
    }
    if (kind === "up") {
      lastUpFromTouch = !physical;
    }
    return !physical;
  }

  function onPointer(e: PointerEvent): void {
    if (e.pointerType === "touch" && (e.type === "pointerup" || e.type === "pointercancel")) {
      endedPointers.add(e.pointerId);
      for (const id of endedPointers) {
        if (endedPointers.size <= MAX_ENDED_POINTERS) {
          break;
        }
        endedPointers.delete(id);
      }
    }
    physicalPointer =
      e.pointerType === "mouse" || e.pointerType === "pen" ? { x: e.clientX, y: e.clientY } : null;
  }

  // Another control taking a touch's pointer capture takes its drag.
  function onLostCapture(e: PointerEvent): void {
    if (!endedPointers.delete(e.pointerId) && e.pointerType === "touch") {
      onInterrupt();
    }
  }

  // Captured on the document, so a touch's press or release is stopped before
  // anything sees it, wherever a changed page put it: one the terminal owns is
  // the terminal's even outside the element, and a child's own dispatch inside
  // it cannot interleave a second classification.
  function onButtonCapture(e: MouseEvent): void {
    if (classified.has(e) || deferToElement(e)) {
      return;
    }
    classified.add(e);
    if (touchMouse(e, e.type === "mousedown" ? "down" : "up")) {
      e.stopImmediatePropagation();
      return;
    }
    heardAt.set(e, epoch);
  }

  // At the document an event from inside a shadow root is retargeted to its
  // host (https://dom.spec.whatwg.org/#retarget), so while the terminal is
  // shown only the element's own listener sees whether the event is its.
  function deferToElement(e: MouseEvent): boolean {
    return e.currentTarget === doc && !inside(e.target) && shown();
  }

  // Whether the element's own listener may report `e`: the capture listener let
  // it through, and nothing it reached since changed what reports describe.
  function heard(e: MouseEvent): boolean {
    syncContext();
    return !touch || heardAt.get(e) === epoch;
  }

  function touchOwned(e: Event): boolean {
    const t = e.timeStamp + skew;
    // Read structurally: an event from a child document fails this realm's instanceof.
    const touches = (e as Partial<TouchEvent>).changedTouches;
    if (touches !== undefined) {
      const ids = [...touches].map((p) => p.identifier);
      return ownsTouch(gesture, { t, x: 0, y: 0, ids });
    }
    const m = e as Partial<MouseEvent>;
    return ownsTouch(gesture, { t, x: m.clientX ?? NaN, y: m.clientY ?? NaN });
  }

  // Captured on the document, so a suppressed touch's click is stopped before
  // any link handler runs.
  function onClick(e: MouseEvent): void {
    if (classified.has(e) || deferToElement(e)) {
      return;
    }
    classified.add(e);
    if (touchMouse(e, "click")) {
      e.stopImmediatePropagation();
    }
  }

  function listenButtons(
    on: EventTarget,
    click: (e: MouseEvent) => void,
    button: (e: MouseEvent) => void,
  ): void {
    on.addEventListener("click", click as EventListener, CAPTURE);
    on.addEventListener("mousedown", button as EventListener, CAPTURE);
    on.addEventListener("mouseup", button as EventListener, CAPTURE);
  }

  function unlistenButtons(
    on: EventTarget,
    click: (e: MouseEvent) => void,
    button: (e: MouseEvent) => void,
  ): void {
    on.removeEventListener("click", click as EventListener, CAPTURE);
    on.removeEventListener("mousedown", button as EventListener, CAPTURE);
    on.removeEventListener("mouseup", button as EventListener, CAPTURE);
  }

  function onMouseDown(e: MouseEvent): void {
    lastButtons = e.buttons;
    if (!heard(e)) {
      return;
    }
    if (trackingOff() || !handler) {
      return;
    }
    if (e.shiftKey) {
      // Shift+press: leave the whole gesture to the browser (native selection).
      shiftBypass = true;
      return;
    }
    shiftBypass = false;
    lastMotion = ""; // new gesture: next motion always reports
    const pos = pixelToCell(e);
    if (!pos) {
      return;
    }
    cancelPendingMotion();
    const code = buttonCode(domButtonToXterm(e.button), false, e.shiftKey, e.altKey, e.ctrlKey);
    const at = epoch;
    if (send(encodeSGR(code, pos.col, pos.row, false)) && epoch === at) {
      // Only a DELIVERED press starts a gesture, so onMouseUp cannot report a
      // release for a press the application never saw.
      pressed.set(e.button, pos);
    }
    e.preventDefault();
  }

  function onMouseUp(e: MouseEvent): void {
    lastButtons = e.buttons;
    if (!heard(e)) {
      return;
    }
    if (trackingOff() || !handler) {
      return;
    }
    const bypassed = shiftBypass;
    shiftBypass = false;
    cancelPendingMotion();
    const pos = pixelToCell(e);
    if (!pos) {
      // The record SURVIVES a release that could not be reported. `pressed` is what
      // the application believes is held, and it was told nothing here, so
      // resyncGesture must still find the button and cancel it after a reconnect.
      return;
    }
    const held = pressed.get(e.button);
    if (held !== undefined) {
      const btn = domButtonToXterm(e.button);
      const code = buttonCode(btn, false, e.shiftKey, e.altKey, e.ctrlKey);
      if (send(encodeSGR(code, pos.col, pos.row, true))) {
        release(e.button, held);
      }
    }
    if (bypassed) {
      // The Shift-initiated gesture is the browser's (native selection), so its
      // own default is left alone; a button recorded BEFORE the bypass began
      // belongs to a delivered gesture and is still owed the release above.
      return;
    }
    lastMotion = ""; // gesture over: next motion always reports
    e.preventDefault();
  }

  // The button to report as held: the highest-priority DOM button that is both
  // down now and recorded as delivered, or null when the application believes none
  // is. Priority matches the DOM's own left/middle/right order.
  function heldButton(buttons: number): number | null {
    for (const button of [0, 1, 2]) {
      if ((buttons & (BUTTONS_BIT[button] ?? 0)) !== 0 && pressed.has(button)) {
        return button;
      }
    }
    return null;
  }

  function onMouseMove(e: MouseEvent): void {
    lastButtons = e.buttons;
    syncContext();
    if (touchMouse(e, "move") || trackingOff() || !handler || !modes.isKnown()) {
      return;
    }
    const mode = modes.getMouseMode();
    if (shiftBypass && e.buttons) {
      return; // a Shift-initiated drag is a native selection; don't report it
    }
    // mode 1000: no motion events
    // mode 1002: motion only while button held (drag)
    // mode 1003: all motion events
    if (mode === 1000) {
      return;
    }
    // A button the application never saw pressed is not held for reporting
    // purposes: a drag whose press was refused (or began off the element) would
    // otherwise start a drag the pairing rule above then refuses to end.
    const held = heldButton(e.buttons);
    if (mode === 1002 && held === null) {
      return;
    }
    const pos = pixelToCell(e);
    if (!pos) {
      return;
    }
    // No button held (bare motion in mode 1003) reports xterm's "no button"
    // code 3, not 0 — code 0 would be read as a left-button drag during hover.
    const code = buttonCode(held ?? 3, true, e.shiftKey, e.altKey, e.ctrlKey);
    const seq = encodeSGR(code, pos.col, pos.row, false);
    const key = motionKey();
    const last = pendingMotion === null ? lastMotion : pendingMotion.key + pendingMotion.seq;
    if (key + seq === last) {
      return; // same cell, same buttons/modifiers: suppress the duplicate report
    }
    // Coalesce MOTION to one report per animation frame, latest wins. Under DEC
    // 1016 the cell dedup above does nothing, so pixel mode would otherwise emit
    // one report per DOM mousemove.
    pendingMotion = { key, seq };
    motionFrame ??= requestAnimationFrame(flushMotion);
  }

  function onWheel(e: WheelEvent): void {
    touchMouse(e, "wheel");
    if (trackingOff() || !handler) {
      return;
    }
    const pos = pixelToCell(e);
    if (!pos) {
      return;
    }
    cancelPendingMotion();
    // A gesture with NO vertical component (a horizontal swipe, shift-wheel
    // routed to deltaX) has no wheel button: xterm.js reports nothing and still
    // calls preventDefault, since a terminal owns the wheel and a sideways swipe
    // let through would scroll the page. A wheel report is never coalesced: it
    // is a NOTCH COUNT against a screen, so dropping one loses scroll distance.
    if (e.deltaY !== 0) {
      const btn = e.deltaY < 0 ? 64 : 65;
      const code = buttonCode(btn, false, e.shiftKey, e.altKey, e.ctrlKey);
      send(encodeSGR(code, pos.col, pos.row, false));
    }
    e.preventDefault();
  }

  // Runs one gesture event and applies its effects; `e` is the DOM event being
  // handled, which the prevent and suppress effects act on. True when a
  // suppress effect claimed `e`. Listener and frame effects go first, so a
  // report callback that re-enters (a disarm, a mode change, dispose) finds
  // them applied; each report then runs only while the step's epoch holds.
  function dispatch(event: GestureEvent, e?: Event): boolean {
    if (disposed) {
      return false;
    }
    syncContext();
    const r = step(gesture, event);
    gesture = r.state;
    const at = epoch;
    const live = (): boolean => {
      syncContext();
      return !disposed && epoch === at && gesture.serial === r.state.serial;
    };
    let suppressed = false;
    for (const fx of r.effects) {
      switch (fx.type) {
        case "listen":
          if (attachedEl !== null) {
            contactPaths.listen(fx.id, fx.target, attachedEl);
          }
          break;
        case "unlisten":
          contactPaths.unlisten(fx.id);
          break;
        case "cancelling":
          setCancelling(fx.on);
          break;
        case "frames":
          setFrames(fx.on);
          break;
        case "prevent":
          e?.preventDefault();
          break;
        case "suppress":
          e?.preventDefault();
          suppressed = true;
          break;
        case "wheel":
        case "history":
          break;
      }
    }
    const charged = "now" in event ? event.now : performance.now();
    let anchor: WheelAnchor | null = null;
    const runs: WheelRun[] = [];
    let payloads = 0;
    for (const fx of r.effects) {
      if (!live()) {
        break;
      }
      if (fx.type === "wheel") {
        const left: Unsent | null = anchor === null ? sendWheel(fx, live, charged) : wholeWheel(fx);
        if (left !== null) {
          anchor ??= left.anchor;
          runs.push({ button: fx.button, count: left.count });
          payloads += left.payloads;
        }
      } else if (fx.type === "history") {
        const room = scrollHistory?.(fx.deltaPx) ?? 0;
        if (live()) {
          dispatch({ type: "history", room });
        }
      }
    }
    if (anchor !== null && live()) {
      dispatch({ type: "unsent", anchor, runs, payloads });
    }
    return suppressed;
  }

  interface Unsent {
    anchor: WheelAnchor;
    count: number;
    payloads: number;
  }

  // Sends a wheel effect a payload at a time through the batch sender there is
  // at that payload. A refused report, or one with no sender, still counts: a
  // wheel report is best-effort and a retry would scroll a repainted screen.
  // Payloads that would leave more than STALE_CHARGE_MS after the step charged
  // them at `charged` go back, with their charge, to be metered when they leave.
  function sendWheel(
    fx: Extract<GestureEffect, { type: "wheel" }>,
    live: () => boolean,
    charged: number,
  ): Unsent | null {
    if (!modes.isKnown()) {
      return null;
    }
    cancelPendingMotion();
    const report = encodeSGR(fx.button, fx.col, fx.row, false);
    const per = reportsPerPayload(report);
    let left = fx.count;
    while (left > 0 && live()) {
      const h = handler;
      if (h === null) {
        return null;
      }
      if (performance.now() - charged > STALE_CHARGE_MS) {
        return { ...unsentAt(fx, per), count: left, payloads: Math.ceil(left / per) };
      }
      const n = Math.min(per, left);
      h.sendReportBatch?.call(h, report.repeat(n));
      left -= n;
    }
    return null;
  }

  // A wheel effect after one that went back: none of it went out.
  function wholeWheel(fx: Extract<GestureEffect, { type: "wheel" }>): Unsent {
    const report = encodeSGR(fx.button, fx.col, fx.row, false);
    const per = reportsPerPayload(report);
    return { ...unsentAt(fx, per), count: fx.count, payloads: Math.ceil(fx.count / per) };
  }

  function unsentAt(
    fx: Extract<GestureEffect, { type: "wheel" }>,
    per: number,
  ): { anchor: WheelAnchor } {
    return { anchor: { col: fx.col, row: fx.row, perPayload: per } };
  }

  // The cell a swipe from `t` reports at, and how many of its reports one
  // payload carries, which the gesture's payload budget counts.
  function anchorAt(t: Touch): WheelAnchor | null {
    const h = handler;
    const pos = pixelToCell(t);
    if (h === null || pos === null) {
      return null;
    }
    return { ...pos, perPayload: reportsPerPayload(encodeSGR(65, pos.col, pos.row, false)) };
  }

  // A sub-pixel row would turn one finger move into millions of reports.
  function rowHeight(): number | null {
    const h = handler;
    if (h === null) {
      return null;
    }
    const { width, height } = h.cellSize();
    if (!measured(height) || height < 1) {
      warnUnmeasuredCell(width, height);
      return null;
    }
    return height;
  }

  // Non-passive so a claimed swipe can cancel its moves; capture, so a
  // listener under it that stops propagation cannot hide them. Held only while
  // the gesture can claim: a non-passive touchmove makes every native touch
  // scroll it covers wait on the main thread, which a touchend does not
  // (https://github.com/WICG/EventListenerOptions/blob/gh-pages/explainer.md).
  function setCancelling(on: boolean): void {
    const el = attachedEl;
    if (el === null) {
      return;
    }
    if (on) {
      el.addEventListener("touchmove", onTouchMove, { passive: false, capture: true });
    } else {
      el.removeEventListener("touchmove", onTouchMove, CAPTURE);
    }
  }

  function setFrames(on: boolean): void {
    if (on) {
      gestureFrame ??= requestAnimationFrame(onGestureFrame);
      return;
    }
    if (gestureFrame !== null) {
      cancelAnimationFrame(gestureFrame);
      gestureFrame = null;
    }
  }

  function clock(t: number): { t: number; now: number } {
    return { t, now: performance.now() };
  }

  function onGestureFrame(t: number): void {
    gestureFrame = null;
    dispatch({ type: "frame", ...clock(t) });
  }

  // A hidden page delivers no frames and may deliver no lift: the first frame
  // after it returns would send a whole fling at once, or one launched unseen.
  function onVisibility(): void {
    if (doc.visibilityState === "hidden") {
      onLeave();
    }
  }

  // A page restored from the back-forward cache missed everything since it froze.
  function onShow(e: PageTransitionEvent): void {
    if (e.persisted) {
      onLeave();
    }
  }

  function onLeave(): void {
    invalidate();
    if (touch) {
      dispatch({ type: "hidden" });
    }
  }

  function onInterrupt(): void {
    invalidate();
    if (touch) {
      dispatch({ type: "blur" });
    }
  }

  function touchPoint(t: Touch): TouchPoint {
    return { id: t.identifier, x: t.clientX, y: t.clientY, target: t.target };
  }

  // TouchEvent.touches lists touches anywhere on the page, and an identifier is
  // reused once its touch ends, so a touch is a contact only with the target it
  // started on (https://w3c.github.io/touch-events/#dom-touchevent-touches).
  function contactsIn(list: TouchList): TouchPoint[] {
    return [...list]
      .filter((t) => gesture.contacts.get(t.identifier)?.target === t.target)
      .map(touchPoint);
  }

  function onTouchStart(e: TouchEvent): void {
    physicalPointer = null;
    const el = attachedEl;
    if (el === null) {
      return;
    }
    const scrolls = trackingActive() && modes.isKnown() && handler?.sendReportBatch !== undefined;
    const changed: StartPoint[] = [];
    for (const t of e.changedTouches) {
      if (isNode(t.target) && el.contains(t.target)) {
        changed.push({ ...touchPoint(t), anchor: scrolls ? anchorAt(t) : null });
      }
    }
    dispatch(
      {
        type: "start",
        ...clock(e.timeStamp + skew),
        cancelable: e.cancelable,
        changed,
        active: contactsIn(e.touches),
        rowPx: scrolls ? rowHeight() : null,
      },
      e,
    );
  }

  function onTouchMove(e: TouchEvent): void {
    physicalPointer = null;
    dispatch(
      {
        type: "move",
        ...clock(e.timeStamp + skew),
        cancelable: e.cancelable,
        points: contactsIn(e.touches),
      },
      e,
    );
  }

  function onTouchEnd(e: TouchEvent): void {
    physicalPointer = null;
    dispatch(
      {
        type: e.type === "touchcancel" ? "cancel" : "end",
        ...clock(e.timeStamp + skew),
        cancelable: e.cancelable,
        changed: contactsIn(e.changedTouches),
        active: contactsIn(e.touches),
      },
      e,
    );
  }

  // A touch's later events target its start node, which a repaint can remove
  // from the element (touch-path.ts). Each event is handled once, at its target,
  // and only once it no longer reaches this element's own listeners.
  function onPathTouch(e: Event): void {
    const el = attachedEl;
    if (el === null || e.currentTarget !== e.target || !isNode(e.target) || el.contains(e.target)) {
      return;
    }
    if (e.type === "touchmove") {
      onTouchMove(e as TouchEvent);
    } else {
      onTouchEnd(e as TouchEvent);
    }
  }

  function dispose(): void {
    const owed = disposed ? createGestureState({ history: false }) : gesture;
    detach();
    contactPaths.release();
    setFrames(false);
    disposed = true;
    retire(owed);
    gesture = createGestureState({ history: false });
    handler = null;
    scrollHistory = null;
    shiftBypass = false;
    lastMotion = "";
    clearGesture();
    cancelPendingMotion();
  }

  // A disposed controller still owns the compatibility events its touches are
  // owed: every one is the terminal's now, wherever it lands, until the last
  // could still come.
  function retire(owed: GestureState): void {
    if (!touch || owed.guards.length === 0) {
      return;
    }
    // A finger still down lifts, at the latest, within the window from now.
    const at = performance.now();
    const disarmed = step(owed, { type: "disarm" }).state;
    let state: GestureState = {
      ...disarmed,
      guards: disarmed.guards.map((g) =>
        g.open ? { ...g, open: false, until: at + COMPAT_MOUSE_MS } : g,
      ),
    };
    const last = Math.max(...state.guards.map((g) => g.until));
    const claim = (e: MouseEvent, kind: "down" | "up" | "click"): void => {
      const caps = (e as { readonly sourceCapabilities?: { readonly firesTouchEvents: boolean } })
        .sourceCapabilities;
      if (caps?.firesTouchEvents === false || e.timeStamp + skew < at) {
        return;
      }
      const r = step(state, {
        type: "mouse",
        t: e.timeStamp + skew,
        kind,
        source: "touch",
        x: e.clientX,
        y: e.clientY,
        outside: true,
      });
      state = r.state;
      if (r.effects.some((f) => f.type === "suppress")) {
        e.preventDefault();
        e.stopImmediatePropagation();
      }
      if (state.guards.length === 0) {
        unlistenButtons(doc, onRetiredClick, onRetiredButton);
      }
    };
    const onRetiredClick = (e: MouseEvent): void => {
      claim(e, "click");
    };
    const onRetiredButton = (e: MouseEvent): void => {
      claim(e, e.type === "mousedown" ? "down" : "up");
    };
    listenButtons(doc, onRetiredClick, onRetiredButton);
    (win ?? globalThis).setTimeout(
      () => {
        unlistenButtons(doc, onRetiredClick, onRetiredButton);
      },
      Math.max(0, last - at),
    );
  }

  attachedEl = termEl;
  try {
    termEl.addEventListener("mousedown", onMouseDown);
    termEl.addEventListener("mouseup", onMouseUp);
    termEl.addEventListener("mousemove", onMouseMove);
    termEl.addEventListener("wheel", onWheel, { passive: false });
    doc.addEventListener("visibilitychange", onVisibility);
    doc.addEventListener("freeze", onLeave);
    win?.addEventListener("pagehide", onLeave);
    win?.addEventListener("pageshow", onShow);
    win?.addEventListener("blur", onInterrupt);
    if (modes.subscribe !== undefined) {
      for (const type of POINTER_EVENTS) {
        termEl.addEventListener(type, onPointer, { passive: true, capture: true });
      }
      termEl.addEventListener("lostpointercapture", onLostCapture, CAPTURE);
      listenButtons(doc, onClick, onButtonCapture);
      listenButtons(termEl, onClick, onButtonCapture);
      termEl.addEventListener("touchstart", onTouchStart, { passive: true, capture: true });
      // Every lift is heard, so no contact outlives its finger: non-passive, so
      // a suppressed touch can cancel its end.
      termEl.addEventListener("touchend", onTouchEnd, { passive: false, capture: true });
      termEl.addEventListener("touchcancel", onTouchEnd, { passive: true, capture: true });
      unsubscribeModes = modes.subscribe(onModes);
      onModes();
    }
  } catch (err) {
    dispose();
    throw err;
  }

  return {
    resyncGesture,
    disarmGesture,
    touchClaimed: () => gesture.claimed,
    touchOwned,
    interruptGesture: onInterrupt,
    dispose,
  };
}

const CAPTURE = { capture: true } as const;
const POINTER_EVENTS = ["pointerdown", "pointermove", "pointerup", "pointercancel"] as const;
// Touch pointers whose capture loss is still awaited; a removed target loses
// it at the document, so the oldest are forgotten past this many.
const MAX_ENDED_POINTERS = 16;

/** Whether a measurement can divide a pixel offset: finite and positive. */
function measured(n: number): boolean {
  return Number.isFinite(n) && n > 0;
}

// How many copies of `report` fit one payload under the server's cap.
function reportsPerPayload(report: string): number {
  return Math.max(1, Math.floor(MAX_REPORT_BATCH_BYTES / report.length));
}
