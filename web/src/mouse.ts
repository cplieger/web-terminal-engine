// Mouse event encoding for terminal input, SGR 1006 only (no X10, urxvt or raw
// encoding): ESC[<code;col;rowM for press/move, ESC[<code;col;rowm for release,
// 1-based coordinates, xterm button codes (0/1/2 buttons, 64/65 wheel, +4
// shift, +8 alt, +16 ctrl, +32 motion). Reports are BEST-EFFORT: one carries no
// sequence number and describes a screen a resume may since have repainted, so
// a refused report is forgotten rather than retried. Focus is transport state
// the server derives and lives in `connection.setClientFocus`.

import type { ModeState } from "./modes.js";
import {
  createGestureState,
  step,
  type GestureEffect,
  type GestureEvent,
  type GestureState,
  type StartPoint,
  type TouchPoint,
  type TrackingMode,
  type WheelAnchor,
} from "./touch-gesture.js";
import { createContactPaths } from "./touch-path.js";

const ESC = "\x1b";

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
   * Sends one encoded report as best-effort input. Returns whether it reached a
   * live socket; `false` means it was NOT sent and must not be retried (see
   * `connection.sendEphemeral`).
   */
  sendReport: (data: string) => boolean;
  /**
   * Sends a run of identical wheel reports, at most 64 bytes, as one payload,
   * under `sendReport`'s contract. Omitted, a touch scroll calls `sendReport`
   * once per report.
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
   * anything, for a consumer pointing this terminal at another session. A touch
   * that stopped a fling stays no click.
   */
  disarmGesture(): void;
  /**
   * Whether the latest touch on the element was the terminal's: a swipe it
   * reported or scrolled, or a tap that stopped its fling. Holds from that touch
   * until the next one starts, so a host's tap-to-focus can read it at
   * `pointerup` or `click`.
   */
  touchClaimed(): boolean;
  /** Detaches every listener, cancels every frame, ends a touch gesture and forgets the held one. Idempotent. */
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
  let touchClaim = false;
  let gestureFrame: number | null = null;
  // The pointerType of the element's last pointerdown, which tells a touch's
  // compatibility mouse events from a physical press where the browser has no
  // `sourceCapabilities` (Safari: https://developer.mozilla.org/docs/Web/API/UIEvent/sourceCapabilities).
  let lastPointerType = "";
  const termEl = opts.termElement();
  const doc = termEl.ownerDocument;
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
    const p = pendingMotion;
    pendingMotion = null;
    if (p !== null && p.key === motionKey() && send(p.seq)) {
      lastMotion = p.key + p.seq;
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
    attachedEl.removeEventListener("pointerdown", onPointerDown);
    attachedEl.removeEventListener("touchstart", onTouchStart);
    attachedEl.removeEventListener("touchcancel", onTouchEnd);
    if (gesture.cancelling) {
      setCancelling(false);
    }
    unsubscribeModes?.();
    unsubscribeModes = null;
    attachedEl = null;
  }

  // A mode change reaches the gesture at once, so a frame left pending never
  // reports a swipe to modes it was not built for.
  function onModes(): void {
    dispatch({ type: "tracking", mode: trackingMode() });
    dispatch({ type: "known", known: modes.isKnown() });
  }

  function trackingMode(): TrackingMode {
    if (!trackingActive()) {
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
    dispatch({ type: "session", attached: false });
    dispatch({ type: "session", attached: true });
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

  // Hands a mouse event to the gesture, which may claim it as the stopping
  // touch's compatibility event; true when it did and nothing is reported.
  function touchMouse(e: MouseEvent, kind: "down" | "up" | "move" | "wheel"): boolean {
    const caps = (
      e as { readonly sourceCapabilities?: { readonly firesTouchEvents: boolean } | null }
    ).sourceCapabilities;
    const fromTouch =
      caps === undefined || caps === null ? lastPointerType === "touch" : caps.firesTouchEvents;
    return dispatch(
      {
        type: "mouse",
        t: e.timeStamp,
        kind,
        source: kind !== "wheel" && fromTouch ? "touch" : "physical",
        x: e.clientX,
        y: e.clientY,
      },
      e,
    );
  }

  function onPointerDown(e: PointerEvent): void {
    lastPointerType = e.pointerType;
  }

  function onMouseDown(e: MouseEvent): void {
    lastButtons = e.buttons;
    if (touchMouse(e, "down")) {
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
    if (touchMouse(e, "up")) {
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
    if (touchMouse(e, "move") || trackingOff() || !handler) {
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

  // Runs one gesture event and applies its effects in order; `e` is the DOM
  // event being handled, which the prevent and suppress effects act on. True
  // when a suppress effect claimed `e`.
  function dispatch(event: GestureEvent, e?: Event): boolean {
    const r = step(gesture, event);
    gesture = r.state;
    let suppressed = false;
    const rooms: number[] = [];
    for (const fx of r.effects) {
      switch (fx.type) {
        case "wheel":
          sendWheel(fx);
          break;
        case "history":
          rooms.push(scrollHistory?.(fx.deltaPx) ?? 0);
          break;
        case "prevent":
          e?.preventDefault();
          break;
        case "suppress":
          e?.preventDefault();
          suppressed = true;
          break;
        case "claim":
          touchClaim = fx.claimed;
          break;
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
      }
    }
    // The history's answer is the next event, run after this step's effects so
    // the listener and frame changes of both steps apply in order.
    for (const room of rooms) {
      dispatch({ type: "history", room });
    }
    return suppressed;
  }

  // A refused report still counts: a wheel report is best-effort and a retry
  // would scroll a repainted screen.
  function sendWheel(fx: Extract<GestureEffect, { type: "wheel" }>): void {
    const h = handler;
    if (h === null || !modes.isKnown()) {
      return;
    }
    cancelPendingMotion();
    const report = encodeSGR(fx.button, fx.col, fx.row, false);
    if (h.sendReportBatch === undefined) {
      for (let k = 0; k < fx.count; k++) {
        h.sendReport(report);
      }
      return;
    }
    const per = reportsPerPayload(report);
    for (let left = fx.count; left > 0; left -= per) {
      h.sendReportBatch(report.repeat(Math.min(per, left)));
    }
  }

  // The cell a swipe from `t` reports at, and how many of its reports one
  // payload carries, which the gesture's payload budget counts.
  function anchorAt(t: Touch): WheelAnchor | null {
    const h = handler;
    const pos = pixelToCell(t);
    if (h === null || pos === null) {
      return null;
    }
    const per =
      h.sendReportBatch === undefined
        ? 1
        : reportsPerPayload(encodeSGR(65, pos.col, pos.row, false));
    return { ...pos, perPayload: per };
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

  // Non-passive so a claimed swipe can cancel its moves and a fling's stopping
  // touch its touchend. Held only while the gesture can claim: a non-passive
  // touchmove makes every native touch scroll it covers wait on the main thread
  // (https://github.com/WICG/EventListenerOptions/blob/gh-pages/explainer.md).
  function setCancelling(on: boolean): void {
    const el = attachedEl;
    if (el === null) {
      return;
    }
    if (on) {
      el.addEventListener("touchmove", onTouchMove, { passive: false });
      el.addEventListener("touchend", onTouchEnd, { passive: false });
    } else {
      el.removeEventListener("touchmove", onTouchMove);
      el.removeEventListener("touchend", onTouchEnd);
    }
  }

  function setFrames(on: boolean): void {
    if (on) {
      gestureFrame ??= requestAnimationFrame(onGestureFrame);
      doc.addEventListener("visibilitychange", onVisibility);
      return;
    }
    if (gestureFrame !== null) {
      cancelAnimationFrame(gestureFrame);
      gestureFrame = null;
    }
    doc.removeEventListener("visibilitychange", onVisibility);
  }

  function onGestureFrame(t: number): void {
    gestureFrame = null;
    dispatch({ type: "frame", t });
  }

  // A hidden page delivers no frames, and the first frame after it returns
  // would send the whole remaining distance at once.
  function onVisibility(): void {
    if (doc.visibilityState === "hidden") {
      dispatch({ type: "hidden" });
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
    const el = attachedEl;
    if (el === null) {
      return;
    }
    const scrolls = trackingActive() && modes.isKnown();
    const changed: StartPoint[] = [];
    for (const t of e.changedTouches) {
      if (t.target instanceof Node && el.contains(t.target)) {
        changed.push({ ...touchPoint(t), anchor: scrolls ? anchorAt(t) : null });
      }
    }
    dispatch(
      {
        type: "start",
        t: e.timeStamp,
        cancelable: e.cancelable,
        changed,
        active: contactsIn(e.touches).map((p) => p.id),
        rowPx: scrolls ? rowHeight() : null,
      },
      e,
    );
  }

  function onTouchMove(e: TouchEvent): void {
    dispatch(
      { type: "move", t: e.timeStamp, cancelable: e.cancelable, points: contactsIn(e.touches) },
      e,
    );
  }

  function onTouchEnd(e: TouchEvent): void {
    dispatch(
      {
        type: e.type === "touchcancel" ? "cancel" : "end",
        t: e.timeStamp,
        cancelable: e.cancelable,
        changed: contactsIn(e.changedTouches),
        active: contactsIn(e.touches).map((p) => p.id),
      },
      e,
    );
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

  function dispose(): void {
    detach();
    contactPaths.release();
    setFrames(false);
    gesture = createGestureState({ history: false });
    touchClaim = false;
    handler = null;
    scrollHistory = null;
    shiftBypass = false;
    lastMotion = "";
    clearGesture();
    cancelPendingMotion();
  }

  attachedEl = termEl;
  try {
    termEl.addEventListener("mousedown", onMouseDown);
    termEl.addEventListener("mouseup", onMouseUp);
    termEl.addEventListener("mousemove", onMouseMove);
    termEl.addEventListener("wheel", onWheel, { passive: false });
    termEl.addEventListener("pointerdown", onPointerDown, { passive: true });
    termEl.addEventListener("touchstart", onTouchStart, { passive: true });
    termEl.addEventListener("touchcancel", onTouchEnd, { passive: true });
    if (modes.subscribe !== undefined) {
      unsubscribeModes = modes.subscribe(onModes);
      onModes();
    }
  } catch (err) {
    dispose();
    throw err;
  }

  return { resyncGesture, disarmGesture, touchClaimed: () => touchClaim, dispose };
}

/** Whether a measurement can divide a pixel offset: finite and positive. */
function measured(n: number): boolean {
  return Number.isFinite(n) && n > 0;
}

// How many copies of `report` fit one payload under the server's cap.
function reportsPerPayload(report: string): number {
  return Math.max(1, Math.floor(MAX_REPORT_BATCH_BYTES / report.length));
}
