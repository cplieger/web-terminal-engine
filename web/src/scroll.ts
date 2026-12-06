// Scroll controller: the single owner of one container's scrollTop and of the
// follow state. Every movement is classified by its delta from `expectedTop`,
// the offset the library last wrote or observed, so a user move that shares one
// coalesced scroll event with the library's own write is still seen. Input
// intent on the container's window disengages before any event arrives, and is
// undone when no movement follows; while a touch or scrollbar press is down the
// bottom pin holds off.
import { createContactPaths, TOUCH_SLOP_PX } from "./touch-path.js";

const BOTTOM_TOLERANCE_PX = 24;
// Absorbs fractional-layout rounding on a clamp or an echo; far below any real
// one-frame user scroll increment.
const CLAMP_EPSILON_PX = 1;
// Releases a pin hold where `scrollend` never fires: Safari shipped it in 26.2,
// https://developer.mozilla.org/docs/Web/API/Element/scrollend_event#browser_compatibility
const RELEASE_QUIET_MS = 200;

/** What `createScrollController` binds to and notifies. */
// What an event reached in the container: the touches it started there, and
// whether it pressed the container's scrollbar.
interface Reach {
  readonly touches: readonly Touch[];
  readonly scrollbar: boolean;
}

export interface ScrollControllerOptions {
  /** Element whose scroll position is observed and owned. */
  scrollEl: HTMLElement;
  /** Fired on a follow/hold toggle; the argument is true when the user has scrolled up. */
  onUserScrollChange?: (scrolledUp: boolean) => void;
  /** Fired on every scroll event that reflects a real position change. */
  onScrollPosition?: () => void;
}

/** The single owner of one scroll container's `scrollTop` and follow state. */
export interface ScrollController {
  /** Announce that the caller's own mutation just REMOVED content; pass the offset read before it. */
  noteContentShrink(scrollTopBefore: number): void;
  /** Move the offset back inside the range after an announced shrink left it past the end. */
  reconcileScrollRange(): void;
  /** Pin the viewport to the bottom iff the user is following. */
  stickToBottom(): void;
  /**
   * Re-engage following at once and move to the bottom. With `smooth` the
   * browser animates the move, and output arriving meanwhile is pinned when it settles.
   */
  scrollToBottom(opts?: { smooth?: boolean }): void;
  /** Move one viewport up (-1), which stops following, or down (1), which follows again at the bottom. */
  scrollByPage(direction: -1 | 1): void;
  /** Whether the user has scrolled away from the bottom (auto-follow disengaged). */
  isUserScrolledUp(): boolean;
  /** The viewport's current scroll offset; 0 once disposed. */
  currentScrollTop(): number;
  /** Shift the viewport by a content-height change ABOVE the reading position; a no-op while following. */
  adjustForContentShift(deltaPx: number): void;
  /** Restore a saved view: the offset and the follow state, together and explicitly. */
  restoreView(view: { top: number; following: boolean }): void;
  /** Removes every listener and drops the element and callbacks; every method is a no-op after. */
  dispose(): void;
}

/** The controller `createScrollController` returns: a `ScrollController` that also moves by a delta. */
export interface HistoryScrollController extends ScrollController {
  /**
   * Move the view by `deltaPx` (positive toward the bottom) as the user's own
   * scroll: leaving the bottom stops following and reaching it follows again.
   * Returns the pixels the view can still move that way; a zero or non-finite
   * delta moves nothing and returns 0.
   */
  scrollBy(deltaPx: number): number;
  /**
   * Ends a press and its quiet window and forgets an owed pin, without
   * pinning, for a view about to show another session. Optional, so an
   * earlier implementation still type-checks; the factory's always has it.
   */
  dropPress?(): void;
}

/**
 * Creates the scroll controller for `opts.scrollEl`, following from
 * construction. Throws, holding nothing, when the listener cannot be attached.
 */
export function createScrollController(
  opts: ScrollControllerOptions,
): HistoryScrollController & { dropPress(): void } {
  let scrollEl: HTMLElement | null = opts.scrollEl;
  const win = opts.scrollEl.ownerDocument.defaultView;
  let following = true;
  let expectedTop = opts.scrollEl.scrollTop;
  // Armed by noteContentShrink when the caller's own row removal moved the
  // position; consumed by the next classification, event or settle alike.
  let shrinkArmed = false;
  // Armed by noteContentShrink when the removal left the offset PAST the end
  // of the content; consumed by reconcileScrollRange in the same pass.
  // Independent of shrinkArmed: a partial reconciliation sets both.
  let rangeCorrectionOwed = false;
  // The echo of an anchor correction, a range correction or a restore notifies
  // nothing: a paged-in prepend corrects through adjustForContentShift, and
  // notifying for it would make every prepend a fetch trigger.
  let echoSilent = false;
  // A settle found user movement inside a write; the next event reports it.
  let positionOwed = false;
  // The pin hold: a press is down, or a movement the browser animates (a
  // press's momentum, a smooth scrollToBottom) has not settled yet.
  let pressHeld = false;
  let momentumPending = false;
  let scrolledSincePress = false;
  let pinOwed = false;
  // Intent turned follow off; no movement has confirmed it yet.
  let intentUnconfirmed = false;
  // The contacts that began inside the container, oldest first, each with its
  // start Y: the press is theirs, whatever other fingers the page has down.
  const ownTouches = new Map<number, number>();
  let quietTimer: number | undefined;
  // Bumped when the view stops being the one a call started on: a restore, a
  // dropped press or disposal.
  let view = 0;
  // The container itself never follows: its events reach the window listeners.
  const touchPath = createContactPaths(onDetachedTouch, { passive: true });
  let onFollowChange: ((scrolledUp: boolean) => void) | null = opts.onUserScrollChange ?? null;
  let onPosition: (() => void) | null = opts.onScrollPosition ?? null;

  function distanceFromBottom(): number {
    if (!scrollEl) {
      return 0;
    }
    return scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight;
  }

  // The largest offset the container can hold. Every write that means "the
  // bottom" targets this rather than `scrollHeight`: writing the maximum needs
  // no clamp to be correct on a container that leaves offsets out of range.
  function bottomOffset(): number {
    if (!scrollEl) {
      return 0;
    }
    return Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
  }

  function atBottom(): boolean {
    return distanceFromBottom() <= BOTTOM_TOLERANCE_PX;
  }

  // False once the callback disposed the controller or replaced the view: the
  // caller's next write would land on a view it was not called for.
  function setFollowing(next: boolean): boolean {
    if (next === following) {
      return true;
    }
    following = next;
    const at = view;
    onFollowChange?.(!following);
    return view === at;
  }

  // Returns whether `top` is a real movement. An echo leaves the baseline where
  // it is, so sub-epsilon steps accumulate into a movement rather than vanish.
  function classify(top: number): boolean {
    const delta = top - expectedTop;
    const wasShrink = shrinkArmed;
    shrinkArmed = false;
    if (Math.abs(delta) <= CLAMP_EPSILON_PX) {
      return false;
    }
    expectedTop = top;
    // Only a movement that leaves a gap below confirms intent: a clamp landing
    // at the tail (a viewport grow) is the browser's, not the reader's.
    if (!wasShrink && distanceFromBottom() > CLAMP_EPSILON_PX) {
      intentUnconfirmed = false;
    }
    if (delta < 0) {
      // Upward: neither a shrink clamp nor a user may ENGAGE follow this way, so
      // a clamp landing at the bottom under a holding reader keeps them holding.
      if (!wasShrink && distanceFromBottom() > CLAMP_EPSILON_PX) {
        setFollowing(false);
      }
      return true;
    }
    // Downward only engages: a pin hold lets output grow below a following
    // reader, and a move toward the tail that falls short is not leaving it.
    if (atBottom()) {
      setFollowing(true);
    }
    return true;
  }

  // Classifies a movement the page can see before its event: the order "user
  // moves, the library writes, the event dispatches" must not erase the move.
  // False once the follow callback it may run disposed the controller or
  // replaced the view.
  function settle(): boolean {
    const at = view;
    const moved = scrollEl !== null && classify(scrollEl.scrollTop);
    if (view !== at) {
      return false;
    }
    if (moved) {
      positionOwed = true;
      if (pressHeld) {
        scrolledSincePress = true;
      }
    }
    return scrollEl !== null;
  }

  // Every library write ends here, so the baseline is the post-clamp offset.
  function write(next: number, silent: boolean): void {
    if (!scrollEl) {
      return;
    }
    const before = scrollEl.scrollTop;
    scrollEl.scrollTop = next;
    expectedTop = scrollEl.scrollTop;
    if (expectedTop !== before) {
      echoSilent = silent;
    }
  }

  const onScroll = (): void => {
    if (!scrollEl) {
      return;
    }
    const top = scrollEl.scrollTop;
    const echo = Math.abs(top - expectedTop) <= CLAMP_EPSILON_PX;
    const silent = echoSilent && echo && !positionOwed;
    echoSilent = false;
    positionOwed = false;
    // Reported before the follow decision and apart from it: a reader browsing
    // history never toggles follow, and idle browsing is when paging must work.
    // Either callback may restore another view, which this event did not move.
    const at = view;
    if (!silent && onPosition) {
      onPosition();
      if (view !== at) {
        return;
      }
    }
    const moved = classify(top);
    if (view !== at) {
      return;
    }
    if (moved && pressHeld) {
      scrolledSincePress = true;
    }
    if (momentumPending) {
      armQuietTimer();
    }
  };

  function inside(target: EventTarget | null): boolean {
    return (
      scrollEl !== null &&
      target !== null &&
      typeof (target as Partial<Node>).nodeType === "number" &&
      scrollEl.contains(target as Node)
    );
  }

  // At the window an event from inside a shadow root targets its host, and so
  // do its touches (https://dom.spec.whatwg.org/#retarget), so what an event
  // reached in the container is read at the container and judged at the window.
  const reached = new WeakMap<Event, Reach>();
  function onReach(e: Event): void {
    const touches =
      e.type === "touchstart"
        ? [...(e as TouchEvent).changedTouches].filter((t) => inside(t.target))
        : [];
    const p = e as PointerEvent;
    const scrollbar =
      e.type === "pointerdown" &&
      p.pointerType === "mouse" &&
      scrollEl !== null &&
      e.target === scrollEl &&
      p.offsetX >= scrollEl.clientWidth;
    reached.set(e, { touches, scrollbar });
  }

  // Intent is provisional: it opens the quiet window a momentum scroll gets, and
  // the release restores follow unless a movement confirmed it meanwhile, so a
  // touch slop or a key that scrolled some other element cannot strand the reader.
  function disengageForIntent(): void {
    if (!following || !scrollEl || scrollEl.scrollTop <= CLAMP_EPSILON_PX) {
      return;
    }
    if (!setFollowing(false)) {
      return;
    }
    intentUnconfirmed = true;
    if (!pressHeld) {
      momentumPending = true;
      armQuietTimer();
    }
  }

  function clearQuietTimer(): void {
    if (quietTimer !== undefined && win) {
      win.clearTimeout(quietTimer);
    }
    quietTimer = undefined;
  }

  function armQuietTimer(): void {
    clearQuietTimer();
    if (win) {
      quietTimer = win.setTimeout(releaseHold, RELEASE_QUIET_MS);
    }
  }

  function releaseHold(): void {
    clearQuietTimer();
    momentumPending = false;
    if (intentUnconfirmed) {
      intentUnconfirmed = false;
      if (!setFollowing(true)) {
        return;
      }
      pinOwed = true;
    }
    if (pinOwed) {
      pinOwed = false;
      stickToBottom();
    }
  }

  // A press that scrolled nothing (a tap) releases at once; one that scrolled,
  // or whose intent has not shown its scroll yet, waits for the quiet window.
  function endPress(): void {
    if (!pressHeld) {
      return;
    }
    pressHeld = false;
    if (scrolledSincePress || intentUnconfirmed) {
      momentumPending = true;
      armQuietTimer();
    } else {
      releaseHold();
    }
  }

  function beginPress(): void {
    clearQuietTimer();
    pressHeld = true;
    momentumPending = false;
    scrolledSincePress = false;
  }

  // Window listeners run in the BUBBLE phase, after every element and document
  // listener, so a gesture the page consumed (mouse tracking cancels the wheel,
  // a mapped key is cancelled and sent) is visible as `defaultPrevented`.
  function onWheel(e: WheelEvent): void {
    if (e.deltaY < 0 && !e.ctrlKey && !e.defaultPrevented && reached.has(e)) {
      disengageForIntent();
    }
  }

  function onKeydown(e: KeyboardEvent): void {
    if (e.key !== "PageUp" && e.key !== "Home") {
      return;
    }
    if (e.defaultPrevented) {
      return;
    }
    const doc = scrollEl?.ownerDocument;
    if (e.target === doc?.body || reached.has(e)) {
      disengageForIntent();
    }
  }

  // Ends the press and its quiet window without pinning: a view boundary, or a
  // page that will not deliver the press's end.
  function dropHold(): void {
    view++;
    touchPath.release();
    ownTouches.clear();
    clearQuietTimer();
    pressHeld = false;
    momentumPending = false;
    scrolledSincePress = false;
  }

  function dropPress(): void {
    dropHold();
    pinOwed = false;
    intentUnconfirmed = false;
  }

  function listed(list: TouchList, id: number): Touch | undefined {
    for (const t of list) {
      if (t.identifier === id) {
        return t;
      }
    }
    return undefined;
  }

  // An own contact missing from a later event's list is gone, though its end
  // never reached the window (a page listener stopped it first). The press
  // ends with the last own contact; another finger on the page holds nothing.
  function forget(lifted: TouchList | null, down: TouchList): void {
    const held = ownTouches.size > 0;
    for (const id of ownTouches.keys()) {
      if ((lifted !== null && listed(lifted, id)) || !listed(down, id)) {
        ownTouches.delete(id);
        touchPath.unlisten(id);
      }
    }
    if (held && ownTouches.size === 0) {
      endPress();
    }
  }

  function onTouchStart(e: TouchEvent): void {
    forget(e.changedTouches, e.touches);
    const own = reached.get(e)?.touches;
    if (e.defaultPrevented || own === undefined || !scrollEl) {
      return;
    }
    const before = ownTouches.size;
    for (const t of own) {
      ownTouches.set(t.identifier, t.clientY);
      touchPath.listen(t.identifier, t.target, scrollEl);
    }
    if (before === 0 && ownTouches.size > 0) {
      beginPress();
    }
  }

  // Judged on the oldest own contact, whichever finger the page lists first.
  function notePull(e: TouchEvent): void {
    const [pull] = ownTouches;
    const y = pull && listed(e.touches, pull[0])?.clientY;
    if (pressHeld && pull && y !== undefined && y - pull[1] >= TOUCH_SLOP_PX) {
      disengageForIntent();
    }
  }

  function onTouchMove(e: TouchEvent): void {
    forget(null, e.touches);
    if (!e.defaultPrevented && reached.has(e)) {
      notePull(e);
    }
  }

  // Acts only once the touched node has left the container; an attached touch
  // stays on the window path. A move is judged at the last node of the detached
  // path, after every listener the page had on that path when the touch began,
  // so a cancel is visible; an end at the target, so no ancestor's listener can
  // stop the release.
  function onDetachedTouch(e: Event): void {
    if (inside(e.target)) {
      return;
    }
    if (e.type !== "touchmove") {
      if (e.currentTarget === e.target) {
        onTouchEnd(e as TouchEvent);
      }
      return;
    }
    if (e.currentTarget === touchPath.lastOn(e) && !e.defaultPrevented) {
      notePull(e as TouchEvent);
    }
  }

  function onTouchEnd(e: TouchEvent): void {
    forget(e.changedTouches, e.touches);
  }

  function onPointerDown(e: PointerEvent): void {
    if (reached.get(e)?.scrollbar === true && !e.defaultPrevented) {
      beginPress();
    }
  }

  function onPointerUp(e: PointerEvent): void {
    if (e.pointerType === "mouse") {
      endPress();
    }
  }

  // The browser took a touch for its own pan: its touchcancel may never come,
  // so the press ends and its scroll settles at `scrollend` or the quiet window.
  // A pointer id names no touch identifier, so every own contact goes.
  function onPointerCancel(e: PointerEvent): void {
    if (e.pointerType !== "touch") {
      onPointerUp(e);
      return;
    }
    if (ownTouches.size > 0) {
      ownTouches.clear();
      touchPath.release();
      endPress();
    }
  }

  // An element's `scrollend` does not bubble, so it is caught on the way down:
  // https://drafts.csswg.org/cssom-view/#scrolling-events
  function onScrollEnd(e: Event): void {
    if (e.target === scrollEl && momentumPending) {
      releaseHold();
    }
  }

  // A hidden page receives no further input, so a press whose end never
  // arrives must not keep holding the pin until the next touch. Captured, so a
  // page listener that stops the document's event cannot hide it.
  function onVisibilityChange(): void {
    if (scrollEl?.ownerDocument.visibilityState !== "hidden") {
      return;
    }
    const held = pressHeld || momentumPending;
    dropHold();
    if (held) {
      releaseHold();
    }
  }

  const windowListeners: readonly (readonly [
    string,
    (e: never) => void,
    AddEventListenerOptions,
  ])[] = [
    ["wheel", onWheel, { passive: true }],
    ["keydown", onKeydown, { passive: true }],
    ["touchstart", onTouchStart, { passive: true }],
    ["touchmove", onTouchMove, { passive: true }],
    // Captured, from wherever an own finger lifts: a release must not depend
    // on the page letting the event bubble.
    ["touchend", onTouchEnd, { passive: true, capture: true }],
    ["touchcancel", onTouchEnd, { passive: true, capture: true }],
    ["pointerdown", onPointerDown, { passive: true }],
    ["pointerup", onPointerUp, { passive: true }],
    ["pointercancel", onPointerCancel, { passive: true, capture: true }],
    ["scrollend", onScrollEnd, { passive: true, capture: true }],
    ["visibilitychange", onVisibilityChange, { passive: true, capture: true }],
  ];
  let windowAttached = false;
  const REACHED = ["wheel", "keydown", "touchstart", "touchmove", "pointerdown"] as const;
  const REACH_OPTIONS = { passive: true, capture: true } as const;

  /**
   * Announce that the caller's own mutation just REMOVED content, so the clamp
   * it produced is not classified as a gesture. Announced rather than inferred
   * because scrollHeight and clientHeight are integer-rounded while scrollTop
   * is fractional, so under zoom a clamp can read as a user scrolling up.
   * Call it AFTER the mutation with the offset read BEFORE it, having collapsed
   * the overlays anchored in that space.
   */
  function noteContentShrink(scrollTopBefore: number): void {
    if (!scrollEl) {
      return;
    }
    if (scrollEl.scrollTop < scrollTopBefore) {
      shrinkArmed = true;
    }
    // A correctly reconciled offset can read a fraction past the end because
    // scrollHeight and clientHeight are integer-rounded; do not correct that.
    if (distanceFromBottom() < -CLAMP_EPSILON_PX) {
      rangeCorrectionOwed = true;
    }
  }

  /**
   * Move the offset back inside the range when an announced row removal left
   * it past the end: CSSOM View does not say when a UA must reconcile an
   * established offset after the overflow shrinks, and WebKit can leave it there
   * until a manual scroll (stackoverflow.com/q/79752870). Call it in the same
   * pass as noteContentShrink and BEFORE the position invariants. Not folded
   * into stickToBottom, which is follow-gated while a HOLDING reader is stranded.
   */
  function reconcileScrollRange(): void {
    if (!scrollEl || !rangeCorrectionOwed) {
      return;
    }
    rangeCorrectionOwed = false;
    if (settle()) {
      write(bottomOffset(), true);
    }
  }

  /**
   * Pin the viewport to the bottom iff following, deferred while a press or its
   * momentum owns the offset: WebKit applies a programmatic scroll over an
   * in-flight pan with no user-scroll guard (ScrollingTreeScrollingNode::
   * handleScrollPositionRequest, https://github.com/WebKit/WebKit/blob/main/Source/WebCore/page/scrolling/ScrollingTreeScrollingNode.cpp).
   * Only a positive distance is corrected: an offset PAST the end is
   * reconcileScrollRange's, and here it would fight an overscroll bounce.
   */
  function stickToBottom(): void {
    if (!scrollEl || !settle()) {
      return;
    }
    if (!following || distanceFromBottom() <= 0) {
      return;
    }
    if (pressHeld || momentumPending) {
      pinOwed = true;
      return;
    }
    write(bottomOffset(), false);
  }

  function scrollToBottom(opts?: { smooth?: boolean }): void {
    if (!scrollEl || !settle()) {
      return;
    }
    intentUnconfirmed = false;
    if (!setFollowing(true)) {
      return;
    }
    if (opts?.smooth !== true || distanceFromBottom() <= 0) {
      write(bottomOffset(), false);
      return;
    }
    // The animation's target is fixed here and a pin write would abort it
    // (CSSOM View "perform a scroll"), so the hold defers every pin until the
    // animation settles; the release then pins to wherever the bottom is.
    if (!pressHeld) {
      momentumPending = true;
      armQuietTimer();
    }
    scrollEl.scrollTo({ top: bottomOffset(), behavior: "smooth" });
  }

  function scrollByPage(direction: -1 | 1): void {
    if (!scrollEl || !settle()) {
      return;
    }
    intentUnconfirmed = false;
    const top = scrollEl.scrollTop;
    const page = scrollEl.clientHeight;
    write(direction < 0 ? Math.max(0, top - page) : Math.min(bottomOffset(), top + page), false);
    if (direction < 0 && expectedTop < top) {
      setFollowing(false);
    } else if (direction > 0 && atBottom()) {
      setFollowing(true);
    }
  }

  function scrollBy(deltaPx: number): number {
    if (!scrollEl || !Number.isFinite(deltaPx) || deltaPx === 0 || !settle()) {
      return 0;
    }
    intentUnconfirmed = false;
    const top = scrollEl.scrollTop;
    write(Math.min(bottomOffset(), Math.max(0, top + deltaPx)), false);
    let next = following;
    if (deltaPx < 0 && expectedTop < top && distanceFromBottom() > CLAMP_EPSILON_PX) {
      next = false;
    } else if (deltaPx > 0 && atBottom()) {
      next = true;
    }
    if (!setFollowing(next)) {
      return 0;
    }
    return deltaPx < 0 ? expectedTop : Math.max(0, bottomOffset() - expectedTop);
  }

  function isUserScrolledUp(): boolean {
    return !following;
  }

  function currentScrollTop(): number {
    return scrollEl ? scrollEl.scrollTop : 0;
  }

  /**
   * Scroll anchoring by hand: Safari before 27 has no `overflow-anchor`
   * (https://developer.mozilla.org/docs/Web/CSS/Reference/Properties/overflow-anchor#browser_compatibility),
   * so every row evicted above a scrolled-up reader slid their position one
   * line up. `following` is deliberately NOT changed; deriving it would let a
   * correction that lands at the bottom silently re-engage auto-follow.
   */
  function adjustForContentShift(deltaPx: number): void {
    if (!scrollEl || following || deltaPx === 0 || !settle()) {
      return;
    }
    write(scrollEl.scrollTop + deltaPx, true);
  }

  /**
   * Restore both the offset and the follow state explicitly: writing only the
   * position cannot express a view holding AT the bottom, which a shrink under
   * a scrolled-up reader produces. A non-finite offset is ignored (the DOM
   * would coerce NaN to 0 and jump to the top); the follow state still applies.
   * A press held from the previous view holds no pin of this one.
   */
  function restoreView(next: { top: number; following: boolean }): void {
    if (!scrollEl || !settle()) {
      return;
    }
    dropPress();
    if (Number.isFinite(next.top)) {
      write(next.top, true);
    }
    setFollowing(next.following);
  }

  function dispose(): void {
    view++;
    if (scrollEl) {
      scrollEl.removeEventListener("scroll", onScroll);
      for (const type of REACHED) {
        scrollEl.removeEventListener(type, onReach, REACH_OPTIONS);
      }
    }
    if (windowAttached && win) {
      for (const [type, fn, options] of windowListeners) {
        win.removeEventListener(type, fn as EventListener, { capture: options.capture ?? false });
      }
    }
    windowAttached = false;
    touchPath.release();
    ownTouches.clear();
    clearQuietTimer();
    pressHeld = false;
    momentumPending = false;
    pinOwed = false;
    intentUnconfirmed = false;
    scrollEl = null;
    onFollowChange = null;
    onPosition = null;
    following = true;
  }

  try {
    // The scroll listener is the container's first.
    opts.scrollEl.addEventListener("scroll", onScroll, { passive: true });
    for (const type of REACHED) {
      opts.scrollEl.addEventListener(type, onReach, REACH_OPTIONS);
    }
    if (win) {
      windowAttached = true;
      for (const [type, fn, options] of windowListeners) {
        win.addEventListener(type, fn as EventListener, options);
      }
    }
  } catch (err) {
    dispose();
    throw err;
  }

  return {
    noteContentShrink,
    reconcileScrollRange,
    stickToBottom,
    scrollToBottom,
    scrollByPage,
    scrollBy,
    isUserScrolledUp,
    currentScrollTop,
    adjustForContentShift,
    restoreView,
    dropPress,
    dispose,
  };
}
