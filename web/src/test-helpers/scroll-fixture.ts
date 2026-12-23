// Scroll-container fixtures that CLAMP scrollTop to [0, scrollHeight -
// clientHeight] like a real scroller, faking all three values from one
// derivation so they cannot disagree. The clamp is what loses a held view's
// position on shrink, so a non-clamping double cannot fail for the reason a
// test exists.
// makeClampingScrollEl is a standalone container, installRowGeometry derives
// height from real DOM rows, and makeDeferredClampScrollEl clamps writes but
// leaves the offset past the end after a shrink until something writes it.

/** A standalone clamping scroll container whose content height is settable. */
interface ClampingScrollEl {
  el: HTMLElement;
  /** Set the content height; re-clamps the current offset exactly as a browser
   *  does when content is removed. */
  setScrollHeight(next: number): void;
  /** Move the offset the way a USER does: clamped, then a scroll event. */
  userScrollTo(top: number): void;
  /** The offset a browser would settle on for this request. */
  clampedTo(top: number): number;
}

export function makeClampingScrollEl(scrollHeight: number, clientHeight: number): ClampingScrollEl {
  const el = document.createElement("div");
  let height = scrollHeight;
  let top = 0;
  const maxTop = (): number => Math.max(0, height - clientHeight);
  const clamp = (v: number): number => Math.max(0, Math.min(v, maxTop()));
  Object.defineProperty(el, "scrollHeight", { get: () => height, configurable: true });
  Object.defineProperty(el, "clientHeight", { get: () => clientHeight, configurable: true });
  Object.defineProperty(el, "scrollTop", {
    get: () => top,
    set: (v: number) => {
      top = clamp(v);
    },
    configurable: true,
  });
  return {
    el,
    setScrollHeight(next: number): void {
      height = next;
      // A shrink below the current offset clamps it, and the browser delivers
      // that as a scroll event — the event this library must not mistake for a
      // user scrolling up.
      const before = top;
      top = clamp(top);
      if (top !== before) {
        el.dispatchEvent(new Event("scroll"));
      }
    },
    userScrollTo(top_: number): void {
      el.scrollTop = top_;
      el.dispatchEvent(new Event("scroll"));
    },
    clampedTo: clamp,
  };
}

/** A container that does NOT reconcile its offset when the content shrinks. */
interface DeferredClampScrollEl {
  el: HTMLElement;
  /** Shrink or grow the content, leaving the stored offset exactly where it is
   *  even when that is now past the end, and firing no event. */
  setScrollHeight(next: number): void;
  /** Move the offset the way a USER does: clamped, then a scroll event, which also
   *  reconciles a real container of this shape. */
  userScrollTo(top: number): void;
  /** The largest offset the geometry allows right now. */
  maxTop(): number;
}

/**
 * A WebKit-shaped container: a write clamps, but an offset the content shrinks out
 * from under stays out of range until a write or a user scroll. makeClampingScrollEl
 * and installRowGeometry's default mode reconcile synchronously, so that state is
 * unreachable on them. No spec says when a UA must reconcile (CSSOM View clamps
 * only writes), so test a position invariant on both. Writes still clamp here: it
 * models one divergence only.
 */
export function makeDeferredClampScrollEl(
  scrollHeight: number,
  clientHeight: number,
): DeferredClampScrollEl {
  const el = document.createElement("div");
  let height = scrollHeight;
  let top = 0;
  const maxTop = (): number => Math.max(0, height - clientHeight);
  Object.defineProperty(el, "scrollHeight", { get: () => height, configurable: true });
  Object.defineProperty(el, "clientHeight", { get: () => clientHeight, configurable: true });
  Object.defineProperty(el, "scrollTop", {
    get: () => top,
    // A write is clamped (CSSOM View), and is the supported way back into range.
    set: (v: number) => {
      top = Math.max(0, Math.min(v, maxTop()));
    },
    configurable: true,
  });
  return {
    el,
    setScrollHeight(next: number): void {
      // The whole point: the offset is not touched and no event fires, so a
      // shrink below it leaves the container reporting an offset it cannot
      // legally hold, silently.
      height = next;
    },
    userScrollTo(top_: number): void {
      el.scrollTop = top_;
      el.dispatchEvent(new Event("scroll"));
    },
    maxTop,
  };
}

/** Handle for a patched row/container geometry, restored by `restore()`. */ export interface RowGeometry {
  restore(): void;
  /** Change the row height, the way a font load, a zoom, or a CSS change does.
   *  Every row's offset and the container's height move together, which is what
   *  makes a saved PIXEL offset meaningless and a saved LINE survive — and what
   *  a fixture with a fixed row height cannot express at all. */
  setRowHeight(next: number): void;
}

/**
 * Makes rows under `output` report offsetTop (see `offsets`) and makes `termWrap` a
 * clamping scroller whose content height derives from the rows built.
 */
export function installRowGeometry(opts: {
  output: HTMLElement;
  termWrap: HTMLElement;
  rowHeight: number;
  clientHeight: number;
  /** How a row's offsetTop is derived. `"documentOrder"` (the default) uses the
   *  row's index among its siblings, as a real surface does. `"byAbs"` uses
   *  `data-abs * rowHeight`, which makes a pixel-offset restore and a line restore
   *  indistinguishable: use it only for a test about sparse geometry. */
  offsets?: "documentOrder" | "byAbs";
  /** Rows above the first built one still occupy space in a real surface; this
   *  keeps the container's height honest for a sparse store. */
  heightOf?: (output: HTMLElement) => number;
  /** How the container answers for an offset the content shrank out from under.
   *  `"synchronous"` (the default; Blink and Gecko) clamps in the getter, so an
   *  out-of-range offset is never observable. `"deferred"` (WebKit) reads scrollTop
   *  back unclamped after a content shrink until a write, so use it for a position
   *  invariant across a shrink. setRowHeight() settles in both modes. */
  reconcile?: "synchronous" | "deferred";
}): RowGeometry {
  const { output, termWrap, clientHeight } = opts;
  let rowHeight = opts.rowHeight;
  const mode = opts.offsets ?? "documentOrder";
  const reconcile = opts.reconcile ?? "synchronous";
  const prevOffsetTop = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetTop");
  // A prototype patch reaches every element in the page for as long as it is
  // installed, the runner's own DOM included, and rows are built by the renderer
  // AFTER this call so a per-element assignment cannot cover them. Containment
  // is the next best thing: answer only for descendants of the fixture's own
  // container and let everything else fall through to the browser's real
  // offsetTop.
  Object.defineProperty(HTMLElement.prototype, "offsetTop", {
    configurable: true,
    get(this: HTMLElement): number {
      if (this !== output && !output.contains(this)) {
        return Number(prevOffsetTop?.get?.call(this) ?? 0);
      }
      if (mode === "byAbs") {
        const abs = Number(this.dataset["abs"] ?? "");
        if (Number.isFinite(abs)) {
          return abs * rowHeight;
        }
      }
      const parent = this.parentElement;
      if (!parent) {
        return 0;
      }
      return Array.prototype.indexOf.call(parent.children, this) * rowHeight;
    },
  });

  const contentHeight =
    opts.heightOf ??
    ((out: HTMLElement): number => {
      if (mode === "byAbs") {
        const last = out.lastElementChild as HTMLElement | null;
        return last === null ? 0 : last.offsetTop + rowHeight;
      }
      return out.children.length * rowHeight;
    });

  let top = 0;
  const maxTop = (): number => Math.max(0, contentHeight(output) - clientHeight);
  // DESTRUCTIVE clamping, which is the whole point. A browser clamps the stored
  // offset when the content shrinks and does NOT remember the larger value: the
  // reading position is GONE, which is the property this design exists to work
  // around. A getter that clamps for display while retaining the old number
  // silently restores the position when the content grows back — modelling a
  // container that never loses a position, the fiction that hides the
  // tab-switch bug.
  const settle = (): number => {
    top = Math.max(0, Math.min(top, maxTop()));
    return top;
  };
  Object.defineProperty(termWrap, "scrollHeight", {
    configurable: true,
    get: () => Math.max(contentHeight(output), clientHeight),
  });
  Object.defineProperty(termWrap, "clientHeight", { configurable: true, get: () => clientHeight });
  Object.defineProperty(termWrap, "scrollTop", {
    configurable: true,
    // The getter settles only in the synchronous mode. In the deferred mode it
    // reports the stored offset verbatim, which is how an offset past the end of
    // the content becomes observable at all.
    get: () => (reconcile === "synchronous" ? settle() : top),
    set: (v: number) => {
      top = v;
      settle();
    },
  });

  return {
    restore(): void {
      // RESTORE the descriptor, never `delete`. `offsetTop` is defined on
      // HTMLElement.prototype by the platform, so deleting the patched property
      // removes the real accessor with it and every later read returns
      // `undefined`. The else branch is therefore unreachable in a browser and
      // exists only so a missing descriptor cannot leave the patch installed.
      if (prevOffsetTop) {
        Object.defineProperty(HTMLElement.prototype, "offsetTop", prevOffsetTop);
      } else {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>)["offsetTop"];
      }
    },
    setRowHeight(next: number): void {
      rowHeight = next;
      // Re-settle: taller rows can push the current offset past the new maximum
      // exactly as a real reflow does, and the clamp is destructive.
      settle();
    },
  };
}
