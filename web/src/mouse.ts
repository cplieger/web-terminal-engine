// Mouse event encoding for terminal input, SGR 1006 only (no X10, urxvt or raw
// encoding): ESC[<code;col;rowM for press/move, ESC[<code;col;rowm for release,
// 1-based coordinates, xterm button codes (0/1/2 buttons, 64/65 wheel, +4
// shift, +8 alt, +16 ctrl, +32 motion). Reports are BEST-EFFORT: one carries no
// sequence number and describes a screen a resume may since have repainted, so
// a refused report is forgotten rather than retried. Focus is transport state
// the server derives and lives in `connection.setClientFocus`.

import type { ModeState } from "./modes.js";
import { createTouchPath, TOUCH_SLOP_PX } from "./touch-path.js";

const ESC = "\x1b";

// Fling decay: velocity falls as exp(-t / tau), an overdamped flick whose 325 ms
// time constant mimics iOS's normal deceleration,
// https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2
const FLING_TAU_MS = 325;
// Launch velocity is the travel over this window before the lift.
const VELOCITY_WINDOW_MS = 100;
// A finger still this long before lifting has stopped: no fling. Android's
// ASSUME_POINTER_STOPPED_TIME, https://android.googlesource.com/platform/frameworks/native/+/refs/heads/main/libs/input/VelocityTracker.cpp
const POINTER_STOPPED_MS = 40;
// Android's MINIMUM_FLING_VELOCITY (50 dp/s) and MAXIMUM_FLING_VELOCITY
// (8000 dp/s), in px/ms: https://android.googlesource.com/platform/frameworks/base/+/refs/heads/main/core/java/android/view/ViewConfiguration.java
const MIN_FLING_PX_PER_MS = 0.05;
const MAX_FLING_PX_PER_MS = 8;
// A press held this long before it moves is a long press, which never becomes a
// scroll: Android's DEFAULT_LONG_PRESS_TIMEOUT, ViewConfiguration above, and
// GestureDetector, which sends no onScroll once mInLongPress is set.
const LONG_PRESS_MS = 400;
// A tap's compatibility mouse events follow its touchend, after the browser's
// double-tap wait where the host allows double-tap zoom, at the tap's point.
const COMPAT_MOUSE_MS = 1000;
const COMPAT_MOUSE_PX = 2 * TOUCH_SLOP_PX;
// The server's cap on one ephemeral payload (terminal maxEphemeralInputBytes).
const MAX_REPORT_BATCH_BYTES = 64;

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
   * Sends one encoded report, or a run of identical wheel reports of at most 64
   * bytes, as best-effort input. Returns whether it reached a live socket;
   * `false` means it was NOT sent and must not be retried (see
   * `connection.sendEphemeral`).
   */
  sendReport: (data: string) => boolean;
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
}

// DOM MouseEvent.button index -> its bit in MouseEvent.buttons. Middle and right
// are SWAPPED between the two (button 1 = middle = bit 4; button 2 = right =
// bit 2), so `1 << button` is wrong.
const BUTTONS_BIT = [1, 4, 2, 8, 16] as const;

/** `MouseInputHandler` plus the mode state the listeners gate on. */
export interface MouseControllerOptions extends MouseInputHandler {
  /**
   * The mode readers the listeners gate on. Touch input needs `subscribe`,
   * which the controller follows to hold its cancelling touch listeners only
   * while tracking is on; without it the controller handles mouse and wheel only.
   */
  modes: Pick<ModeState, "getMouseMode" | "isMouseSGR" | "isMousePixels" | "isKnown"> &
    Partial<Pick<ModeState, "subscribe">>;
  /**
   * Moves the history by `deltaPx` as the user's own scroll (positive shows
   * later lines) and returns whether it moved. Supplying it makes a two-finger
   * vertical drag under tracking, and its fling, scroll the history; the fling
   * ends once it returns false. Omitting it leaves that gesture to the browser.
   */
  scrollHistory?: (deltaPx: number) => boolean;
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
   * Forgets the held gesture and stops a touch swipe or fling without reporting
   * anything, for a consumer pointing this terminal at another session.
   */
  disarmGesture(): void;
  /** Detaches every listener, cancels the pending motion frame, stops a fling and forgets the gesture. Idempotent. */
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
export function createMouseController(opts: MouseControllerOptions): MouseController {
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
  // Last motion report sent, for same-cell dedup: a drag within one cell fires
  // many DOM mousemove events that would all encode to the identical SGR
  // sequence and flood the PTY (xterm.js applies the same suppression). Cleared
  // on press/release so the first motion of a new gesture always reports.
  let lastMotion = "";
  // The element the listeners are attached to, so dispose detaches the exact set.
  let attachedEl: HTMLElement | null = null;
  let unsubscribeModes: (() => void) | null = null;
  // True once `modes.subscribe` is followed; touch input needs it.
  let followsModes = false;
  // True while the non-passive touchmove, and the touchend, listener is attached.
  let moveListening = false;
  let endListening = false;
  // What a gesture's reports were built for (gestureModes).
  let gestureKey = "";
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
  // The motion report waiting for the next animation frame, and the frame handle
  // that will flush it. Motion coalesces to one report per frame, latest wins.
  let pendingMotion: string | null = null;
  let motionFrame: number | null = null;
  // The one-finger swipe or the two-finger history drag in flight, from its
  // touchstart until a finger lifts or the page takes the gesture back.
  let drag: TouchDrag | null = null;
  let pan: TouchPan | null = null;
  let fling: Fling | null = null;
  // The touch that stopped a fling. A native scroller consumes that touch
  // (Chromium TapSuppressionController, Android ScrollView), but this fling is
  // the controller's own, so its touchend is cancelled here: a cancelled
  // touchend dispatches no compatibility mouse events or click
  // (https://w3c.github.io/touch-events/#mouse-events).
  let flingStopper: number | null = null;
  let compatGuard: CompatGuard | null = null;
  // Touches that started on the element, with their start target, from their
  // touchstart to their own end: TouchEvent.touches also lists ones elsewhere on
  // the page (https://w3c.github.io/touch-events/#dom-touchevent-touches). The
  // touch path is released only once none is left.
  const ownTouches = new Map<number, EventTarget>();
  const touchPath = createTouchPath(onPathTouch, { passive: false });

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

  function flushMotion(): void {
    motionFrame = null;
    const seq = pendingMotion;
    pendingMotion = null;
    if (seq === null || !handler) {
      return;
    }
    send(seq);
  }

  function detach(): void {
    if (!attachedEl) {
      return;
    }
    attachedEl.removeEventListener("mousedown", onMouseDown);
    attachedEl.removeEventListener("mouseup", onMouseUp);
    attachedEl.removeEventListener("mousemove", onMouseMove);
    attachedEl.removeEventListener("wheel", onWheel);
    attachedEl.removeEventListener("touchstart", onTouchStart);
    attachedEl.removeEventListener("touchcancel", onTouchEnd);
    setTouchListeners(false, false);
    unsubscribeModes?.();
    unsubscribeModes = null;
    attachedEl = null;
  }

  // Non-passive so a claimed swipe can cancel its moves and a fling's stopping
  // touch its touchend. touchmove is held only while tracking can claim a
  // gesture: a non-passive touchmove makes every native touch scroll it covers
  // wait on the main thread (https://github.com/WICG/EventListenerOptions/blob/gh-pages/explainer.md).
  // touchend, and the touch path's listeners, are held also while a stopping
  // touch is down. Attached on the mode change, never at a touchstart: a
  // listener added mid-gesture may not cancel that gesture.
  function syncTouchListeners(): void {
    const move = followsModes && trackingActive();
    const end = move || flingStopper !== null;
    setTouchListeners(move, end);
    if (!end) {
      touchPath.release();
    }
  }

  function setTouchListeners(move: boolean, end: boolean): void {
    const el = attachedEl;
    if (el === null) {
      return;
    }
    if (move !== moveListening) {
      moveListening = move;
      if (move) {
        el.addEventListener("touchmove", onTouchMove, { passive: false });
      } else {
        el.removeEventListener("touchmove", onTouchMove);
      }
    }
    if (end !== endListening) {
      endListening = end;
      if (end) {
        el.addEventListener("touchend", onTouchEnd, { passive: false });
      } else {
        el.removeEventListener("touchend", onTouchEnd);
      }
    }
  }

  // What a gesture's reports depend on: whether any can be sent, and whether
  // they carry cells or pixels.
  function gestureModes(): string {
    if (!modes.isKnown() || !trackingActive()) {
      return "";
    }
    return modes.isMousePixels() ? "pixels" : "cells";
  }

  // A swipe's start cell and a fling's velocity belong to the modes they began
  // under, so a change ends both at once: a frame left pending would report them
  // to the new ones. The touches themselves, a stopping one included, stay.
  function onModes(): void {
    const key = gestureModes();
    if (key !== gestureKey) {
      gestureKey = key;
      stopFling();
      drag = null;
      pan = null;
    }
    syncTouchListeners();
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
        pressed.delete(button); // only a DELIVERED release ends the gesture, as in onMouseUp
      }
    }
  }

  // The record says what the OUTGOING session's application believes is held,
  // and sessions multiplex over one controller, so a release surviving the
  // switch would reach a session that never saw the press.
  function disarmGesture(): void {
    cancelPendingMotion();
    clearGesture();
    drag = null;
    pan = null;
    stopFling();
    flingStopper = null;
    compatGuard = null;
    syncTouchListeners();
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

  // The stopping touch's own mouse events, which its uncancelable touchend let
  // through, are no click: inside the window and near its lift. Any other mouse
  // event ends the guard.
  function fromStoppingTouch(e: MouseEvent): CompatGuard | null {
    const g = compatGuard;
    if (g === null) {
      return null;
    }
    if (e.timeStamp > g.until || Math.hypot(e.clientX - g.x, e.clientY - g.y) > COMPAT_MOUSE_PX) {
      compatGuard = null;
      return null;
    }
    return g;
  }

  function onMouseDown(e: MouseEvent): void {
    lastButtons = e.buttons;
    const stopping = fromStoppingTouch(e);
    if (stopping !== null) {
      stopping.pressed = true;
      e.preventDefault();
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
    if (send(encodeSGR(code, pos.col, pos.row, false))) {
      // Only a DELIVERED press starts a gesture, so onMouseUp cannot report a
      // release for a press the application never saw.
      pressed.set(e.button, pos);
    }
    e.preventDefault();
  }

  function onMouseUp(e: MouseEvent): void {
    lastButtons = e.buttons;
    if (fromStoppingTouch(e)?.pressed === true) {
      compatGuard = null;
      e.preventDefault();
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
    if (pressed.has(e.button)) {
      const btn = domButtonToXterm(e.button);
      const code = buttonCode(btn, false, e.shiftKey, e.altKey, e.ctrlKey);
      if (send(encodeSGR(code, pos.col, pos.row, true))) {
        pressed.delete(e.button); // only a DELIVERED release ends the gesture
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
    if (fromStoppingTouch(e) !== null || trackingOff() || !handler) {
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
    if (seq === lastMotion) {
      return; // same cell, same buttons/modifiers: suppress the duplicate report
    }
    lastMotion = seq;
    // Coalesce MOTION to one report per animation frame, latest wins. Under DEC
    // 1016 the cell dedup above does nothing, so pixel mode would otherwise emit
    // one report per DOM mousemove.
    pendingMotion = seq;
    motionFrame ??= requestAnimationFrame(flushMotion);
  }

  function onWheel(e: WheelEvent): void {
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

  // Moves the swipe to `travel` pixels of finger-up movement from its start and
  // sends one report per whole row of the signed remainder, so a jitter across a
  // row boundary sends nothing. A refused report still counts: a wheel report is
  // best-effort and a retry would scroll a repainted screen.
  function scrollTo(s: TouchScroll, travel: number): void {
    s.remainder += travel - s.travel;
    s.travel = travel;
    const steps = Math.trunc(s.remainder / s.rowPx);
    if (steps === 0 || !Number.isSafeInteger(steps)) {
      return;
    }
    s.remainder -= steps * s.rowPx;
    cancelPendingMotion();
    sendSteps(encodeSGR(steps > 0 ? 65 : 64, s.pos.col, s.pos.row, false), Math.abs(steps));
  }

  // Each payload spends one token of the server's ephemeral-input bucket, so the
  // steps go in as few payloads as its per-payload cap allows, in order.
  function sendSteps(report: string, steps: number): void {
    const per = Math.max(1, Math.floor(MAX_REPORT_BATCH_BYTES / report.length));
    for (let left = steps; left > 0; left -= per) {
      send(report.repeat(Math.min(per, left)));
    }
  }

  // Hands the history the whole pixels of `travel` not yet applied, so no
  // sub-pixel step is lost to the offset's rounding. False once the history
  // could not move: a coast against its end would only swallow the next tap.
  function panTo(p: TouchPan, travel: number): boolean {
    p.travel = travel;
    const whole = Math.trunc(travel - p.applied);
    if (whole !== 0 && scrollHistory !== null) {
      p.applied += whole;
      p.stuck = !scrollHistory(whole);
    }
    return !p.stuck;
  }

  function stopFling(): void {
    if (fling === null) {
      return;
    }
    cancelAnimationFrame(fling.frame);
    fling.doc.removeEventListener("visibilitychange", onFlingVisibility);
    fling = null;
  }

  // A hidden page delivers no frames, and the first frame after it returns
  // would send the whole remaining distance at once.
  function onFlingVisibility(): void {
    if (fling?.doc.visibilityState === "hidden") {
      stopFling();
    }
  }

  // An identifier is reused once its touch ends, so a touch elsewhere on the
  // page can carry the identifier of one whose lift this element missed.
  function isOwn(t: Touch): boolean {
    return ownTouches.get(t.identifier) === t.target;
  }

  function onTouchStart(e: TouchEvent): void {
    const caught = fling !== null;
    stopFling();
    drag = null;
    pan = null;
    flingStopper = null;
    compatGuard = null;
    // Prunes a lift this element missed: tracking was off, or a repaint
    // detached the node of a touch no path followed.
    for (const [id, target] of ownTouches) {
      if (![...e.touches].some((t) => t.identifier === id && t.target === target)) {
        ownTouches.delete(id);
      }
    }
    if (ownTouches.size === 0) {
      touchPath.release();
    }
    for (const t of e.changedTouches) {
      ownTouches.set(t.identifier, t.target);
    }
    const el = attachedEl;
    if (el !== null && moveListening && !trackingOff()) {
      touchPath.follow(e, el);
      startGesture(e, caught);
    }
    syncTouchListeners();
  }

  function startGesture(e: TouchEvent, caught: boolean): void {
    const own = [...e.touches].filter(isOwn);
    const [a, b] = own;
    if (caught && own.length === 1 && a !== undefined) {
      flingStopper = a.identifier;
    }
    if (own.length === 2 && a !== undefined && b !== undefined) {
      if (scrollHistory !== null) {
        pan = {
          ids: [a.identifier, b.identifier],
          a0: point(a),
          b0: point(b),
          claimed: false,
          samples: [{ t: e.timeStamp, travel: 0 }],
          travel: 0,
          applied: 0,
          stuck: false,
          lifted: false,
        };
      }
      return;
    }
    const t = own.length === 1 ? a : undefined;
    if (t === undefined || handler === null) {
      return;
    }
    const pos = pixelToCell(t);
    const { width, height } = handler.cellSize();
    if (pos === null) {
      return;
    }
    // A sub-pixel row would turn one finger move into millions of reports.
    if (!measured(height) || height < 1) {
      warnUnmeasuredCell(width, height);
      return;
    }
    drag = {
      id: t.identifier,
      x0: t.clientX,
      y0: t.clientY,
      t0: e.timeStamp,
      claimed: false,
      samples: [{ t: e.timeStamp, travel: 0 }],
      scroll: { pos, rowPx: height, travel: 0, remainder: 0 },
    };
  }

  // Chromium treats any multi-finger scroll as a pinch for touch-action and
  // blocks it wherever pinch zoom is disallowed (crbug.com/632525,
  // components/input/touch_action_filter.cc ShouldSuppressScrolling), so a host
  // with `touch-action: pan-x pan-y` never scrolls a two-finger drag natively.
  // An uncancelable move means the browser took the gesture, and driving it
  // too would move the view twice.
  function onPanMove(p: TouchPan, e: TouchEvent): void {
    if (p.lifted) {
      return;
    }
    const a = touchById(e, p.ids[0]);
    const b = touchById(e, p.ids[1]);
    if (a === undefined || b === undefined || trackingOff() || !e.cancelable) {
      pan = null;
      return;
    }
    if (!p.claimed) {
      if (Math.max(distance(p.a0, a), distance(p.b0, b)) < TOUCH_SLOP_PX) {
        return;
      }
      if (!isTwoFingerScroll(p.a0, p.b0, a, b)) {
        // A finger still inside the slop has not shown its direction yet: it
        // may lag the other by a frame, or jitter against it.
        if (Math.min(distance(p.a0, a), distance(p.b0, b)) >= TOUCH_SLOP_PX) {
          pan = null;
        }
        return;
      }
      p.claimed = true;
    }
    e.preventDefault();
    const travel = panTravel(p, a, b);
    pushSample(p.samples, e.timeStamp, travel);
    panTo(p, travel);
  }

  function onTouchMove(e: TouchEvent): void {
    if (pan !== null) {
      onPanMove(pan, e);
      return;
    }
    const d = drag;
    if (d === null) {
      return;
    }
    const t = touchById(e, d.id);
    if (t === undefined || trackingOff() || !e.cancelable) {
      drag = null;
      return;
    }
    const dx = t.clientX - d.x0;
    const travel = d.y0 - t.clientY;
    if (!d.claimed) {
      if (e.timeStamp - d.t0 >= LONG_PRESS_MS) {
        drag = null;
        return;
      }
      // Uncancelled moves inside the slop keep a jittery tap's click; the
      // distance is radial, as the platform's own scroll start is.
      if (Math.hypot(dx, travel) < TOUCH_SLOP_PX) {
        return;
      }
      if (Math.abs(dx) > Math.abs(travel)) {
        drag = null;
        return;
      }
      d.claimed = true;
    }
    e.preventDefault();
    pushSample(d.samples, e.timeStamp, travel);
    scrollTo(d.scroll, travel);
  }

  function onTouchEnd(e: TouchEvent): void {
    const lifted = (id: number): Touch | undefined =>
      [...e.changedTouches].find((t) => t.identifier === id);
    for (const t of e.changedTouches) {
      ownTouches.delete(t.identifier);
    }
    const ended = e.type === "touchend";
    const stopper = flingStopper === null ? undefined : lifted(flingStopper);
    if (stopper !== undefined) {
      flingStopper = null;
      if (ended && e.cancelable) {
        e.preventDefault();
      } else if (ended) {
        compatGuard = {
          x: stopper.clientX,
          y: stopper.clientY,
          until: e.timeStamp + COMPAT_MOUSE_MS,
          pressed: false,
        };
      }
    }
    const p = pan;
    const d = drag;
    if (p?.ids.some((id) => lifted(id) !== undefined) === true) {
      const resting = p.ids.some((id) => touchById(e, id) !== undefined);
      if (!ended || !p.claimed) {
        pan = null;
      } else if (!resting) {
        pan = null;
        liftPan(p, e);
      } else if (!p.lifted) {
        settlePan(p, e);
        p.lifted = true;
      }
    } else if (d !== null) {
      const t = lifted(d.id);
      if (t !== undefined) {
        drag = null;
        if (ended && d.claimed) {
          liftDrag(d, t, e.timeStamp);
        }
      }
    }
    if (ownTouches.size === 0) {
      touchPath.release();
    }
    syncTouchListeners();
  }

  // The lift's travel counts and momentum starts where the finger left, but
  // the lift is no velocity sample: the rest before it is judged against the
  // last move, as Android's VelocityTracker ignores ACTION_UP's position.
  function liftDrag(d: TouchDrag, t: Touch, at: number): void {
    scrollTo(d.scroll, d.y0 - t.clientY);
    startFling(d.samples, at, d.scroll.travel, d.scroll.rowPx / 2, (next) => {
      scrollTo(d.scroll, next);
      return true;
    });
  }

  // A fling waits for the last finger's lift, so it never coasts under a
  // finger still resting on the screen.
  function liftPan(p: TouchPan, e: TouchEvent): void {
    if (!p.lifted) {
      settlePan(p, e);
    }
    if (!p.stuck) {
      startFling(p.samples, e.timeStamp, p.travel, 0.5, (next) => panTo(p, next));
    }
  }

  // Applies the travel up to the first finger's lift, where both are last seen.
  function settlePan(p: TouchPan, e: TouchEvent): void {
    const at = (id: number): Touch | undefined =>
      [...e.changedTouches, ...e.touches].find((t) => t.identifier === id);
    const a = at(p.ids[0]);
    const b = at(p.ids[1]);
    if (a !== undefined && b !== undefined) {
      panTo(p, panTravel(p, a, b));
    }
  }

  // A touch's later events target its start node, which a repaint can remove
  // from the element (touch-path.ts). Each event is handled once, at its target,
  // and only once it no longer reaches this element's own listeners.
  function onPathTouch(e: Event): void {
    const el = attachedEl;
    if (el === null || e.currentTarget !== e.target || el.contains(e.target as Node | null)) {
      return;
    }
    if (e.type === "touchmove") {
      onTouchMove(e as TouchEvent);
    } else {
      onTouchEnd(e as TouchEvent);
    }
  }

  // Coasts from `from` along the decay curve, handing `to` each frame's
  // travel, until less than `endPx` of the distance is left or `to` answers
  // that nothing moved.
  function startFling(
    samples: readonly VelocitySample[],
    lift: number,
    from: number,
    endPx: number,
    to: (travel: number) => boolean,
  ): void {
    const v0 = launchVelocity(samples, lift);
    const doc = attachedEl?.ownerDocument;
    if (v0 === 0 || doc === undefined) {
      return;
    }
    fling = {
      to,
      from,
      distance: v0 * FLING_TAU_MS,
      endPx,
      lift,
      doc,
      frame: requestAnimationFrame(flingFrame),
    };
    doc.addEventListener("visibilitychange", onFlingVisibility);
  }

  function flingFrame(now: number): void {
    const f = fling;
    if (f === null) {
      return;
    }
    if (!trackingActive() || !modes.isKnown()) {
      stopFling();
      return;
    }
    const coast = f.distance * (1 - Math.exp(-Math.max(0, now - f.lift) / FLING_TAU_MS));
    if (!f.to(f.from + coast) || Math.abs(f.distance - coast) < f.endPx) {
      stopFling();
      return;
    }
    f.frame = requestAnimationFrame(flingFrame);
  }

  function dispose(): void {
    detach();
    drag = null;
    pan = null;
    stopFling();
    flingStopper = null;
    compatGuard = null;
    ownTouches.clear();
    touchPath.release();
    handler = null;
    scrollHistory = null;
    shiftBypass = false;
    lastMotion = "";
    clearGesture();
    cancelPendingMotion();
  }

  const el = opts.termElement();
  attachedEl = el;
  try {
    el.addEventListener("mousedown", onMouseDown);
    el.addEventListener("mouseup", onMouseUp);
    el.addEventListener("mousemove", onMouseMove);
    el.addEventListener("wheel", onWheel, { passive: false });
    el.addEventListener("touchstart", onTouchStart, { passive: true });
    el.addEventListener("touchcancel", onTouchEnd, { passive: true });
    if (modes.subscribe !== undefined) {
      followsModes = true;
      unsubscribeModes = modes.subscribe(onModes);
      onModes();
    }
  } catch (err) {
    dispose();
    throw err;
  }

  return { resyncGesture, disarmGesture, dispose };
}

/** Whether a measurement can divide a pixel offset: finite and positive. */
function measured(n: number): boolean {
  return Number.isFinite(n) && n > 0;
}

// One swipe's report state, shared by the drag and the fling that follows it.
interface TouchScroll {
  // Every report of the swipe, fling included, carries the cell it started on.
  readonly pos: { col: number; row: number };
  readonly rowPx: number;
  // Finger-up pixels from the start point; positive reveals later content.
  travel: number;
  // Signed travel not yet sent as a whole row.
  remainder: number;
}

interface TouchDrag {
  readonly id: number;
  readonly x0: number;
  readonly y0: number;
  readonly t0: number;
  // Past the slop, vertical and cancelable: its moves are cancelled and reported.
  claimed: boolean;
  readonly samples: VelocitySample[];
  readonly scroll: TouchScroll;
}

interface Point {
  readonly x: number;
  readonly y: number;
}

interface TouchPan {
  readonly ids: readonly [number, number];
  // Each finger's position at the second touchstart.
  readonly a0: Point;
  readonly b0: Point;
  // A parallel vertical move past the slop: its moves are cancelled and drive scrollHistory.
  claimed: boolean;
  readonly samples: VelocitySample[];
  // Midpoint pixels moved up from the start, and the whole pixels handed to the history.
  travel: number;
  applied: number;
  // The last whole step handed to the history moved nothing.
  stuck: boolean;
  // One finger lifted while the other rests: its moves are the browser's.
  lifted: boolean;
}

// The compatibility mouse events of a fling's stopping touch whose touchend
// could not be cancelled.
interface CompatGuard {
  readonly x: number;
  readonly y: number;
  readonly until: number;
  pressed: boolean;
}

interface VelocitySample {
  readonly t: number;
  readonly travel: number;
}

interface Fling {
  readonly to: (travel: number) => boolean;
  readonly from: number;
  readonly distance: number;
  readonly endPx: number;
  readonly lift: number;
  readonly doc: Document;
  frame: number;
}

function touchById(e: TouchEvent, id: number): Touch | undefined {
  return [...e.touches].find((t) => t.identifier === id);
}

function point(t: Touch): Point {
  return { x: t.clientX, y: t.clientY };
}

function distance(from: Point, t: Touch): number {
  return Math.hypot(t.clientX - from.x, t.clientY - from.y);
}

function panTravel(p: TouchPan, a: Touch, b: Touch): number {
  return (p.a0.y + p.b0.y) / 2 - (a.clientY + b.clientY) / 2;
}

// Both fingers move the same way, mostly vertically, and their spread changes
// less than their midpoint travels: a scroll. A pinch or a rotation is the host's.
function isTwoFingerScroll(a0: Point, b0: Point, a: Touch, b: Touch): boolean {
  const ay = a.clientY - a0.y;
  const by = b.clientY - b0.y;
  const dy = (ay + by) / 2;
  const dx = (a.clientX - a0.x + (b.clientX - b0.x)) / 2;
  const spread = Math.abs(
    Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) - Math.hypot(a0.x - b0.x, a0.y - b0.y),
  );
  return ay * by > 0 && Math.abs(dx) <= Math.abs(dy) && spread < Math.abs(dy);
}

// Keeps the samples the launch velocity can read, plus one older as its base.
function pushSample(samples: VelocitySample[], t: number, travel: number): void {
  samples.push({ t, travel });
  while (samples.length > 2 && t - (samples[0]?.t ?? 0) > VELOCITY_WINDOW_MS) {
    samples.shift();
  }
}

// Signed px/ms of travel over the window before `lift`, or 0 for no fling.
function launchVelocity(samples: readonly VelocitySample[], lift: number): number {
  const last = samples.at(-1);
  const first = samples.find((s) => lift - s.t <= VELOCITY_WINDOW_MS);
  if (last === undefined || first === undefined || lift - last.t > POINTER_STOPPED_MS) {
    return 0;
  }
  const dt = last.t - first.t;
  const v = dt > 0 ? (last.travel - first.travel) / dt : 0;
  if (Math.abs(v) < MIN_FLING_PX_PER_MS) {
    return 0;
  }
  return Math.sign(v) * Math.min(Math.abs(v), MAX_FLING_PX_PER_MS);
}
