// The mouse controller's two DOM-contract obligations no behavioural test can
// see, asserted at the registration: the `passive: false` of the listeners
// that cancel, which is what makes their preventDefault legal (a passive
// listener's preventDefault is ignored with a console warning and the page
// scrolls behind the terminal; xterm.js swallows the gesture the same way), and
// the disposer's detach, since nulling the handler already stops every report,
// so a dropped detach leaves its listeners on a released element with nothing
// to show it.

import { describe, it, expect, beforeEach, vi } from "vitest";

import { createModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController, type MouseInputHandler } from "./mouse.js";

const modes = createModeState();

/** Every listener the constructor attaches with tracking off, as type and capture, in order. */
const ATTACHED = [
  ["mousedown", false],
  ["mouseup", false],
  ["mousemove", false],
  ["wheel", false],
  ["pointerdown", true],
  ["pointermove", true],
  ["pointerup", true],
  ["pointercancel", true],
  ["lostpointercapture", true],
  ["click", true],
  ["mousedown", true],
  ["mouseup", true],
  ["touchstart", true],
  ["touchend", true],
  ["touchcancel", true],
] as const;
/** The cancelling touch listener, attached only while the program tracks the mouse. */
const TRACKING_ONLY = [["touchmove", true]] as const;

// The listeners added in the capture phase are removed with it.
function captured(capture: boolean): [] | [{ capture: true }] {
  return capture ? [{ capture: true }] : [];
}

function track(): void {
  modes.applySnapshot({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
}

beforeEach(() => {
  modes.applySnapshot(POWER_ON_MODES);
});

function setup(): { term: HTMLDivElement; sent: string[]; handler: MouseInputHandler } {
  const term = document.createElement("div");
  const sent: string[] = [];
  return {
    term,
    sent,
    handler: {
      sendReport: (data) => {
        sent.push(data);
        return true;
      },
      cellSize: () => ({ width: 8, height: 16 }),
      termElement: () => term,
    },
  };
}

describe("mouse: the wheel listener's passive flag", () => {
  it("registers the wheel, touchmove and touchend listeners as NON-passive so preventDefault holds", () => {
    track();
    const { term, handler } = setup();
    const spy = vi.spyOn(term, "addEventListener");

    const controller = createMouseController({ ...handler, modes });

    expect(spy).toHaveBeenCalledWith("wheel", expect.any(Function), { passive: false });
    for (const type of ["touchmove", "touchend"]) {
      expect(spy).toHaveBeenCalledWith(type, expect.any(Function), {
        passive: false,
        capture: true,
      });
    }
    controller.dispose();
    spy.mockRestore();
  });

  it("registers the pointer and touch listeners it never cancels as passive", () => {
    const { term, handler } = setup();
    const spy = vi.spyOn(term, "addEventListener");

    const controller = createMouseController({ ...handler, modes });

    for (const type of ["pointerdown", "pointermove", "pointerup", "touchstart", "touchcancel"]) {
      expect(spy).toHaveBeenCalledWith(type, expect.any(Function), {
        passive: true,
        capture: true,
      });
    }
    controller.dispose();
    spy.mockRestore();
  });

  it("registers the mouse button and motion listeners with no options at all", () => {
    // The control for the cases above: the flags sit on the listeners that
    // cancel or touch the scroll path, never on the mouse ones.
    const { term, handler } = setup();
    const spy = vi.spyOn(term, "addEventListener");

    const controller = createMouseController({ ...handler, modes });

    for (const type of ["mousedown", "mouseup", "mousemove"]) {
      expect(spy).toHaveBeenCalledWith(type, expect.any(Function));
    }
    controller.dispose();
    spy.mockRestore();
  });
});

describe("mouse: dispose detaches", () => {
  it("removes every listener it attached from the element", () => {
    // Silence is not detachment. The module nulls its handler on dispose, so
    // every listener that stays behind reports nothing and looks correct; what
    // it does instead is keep the element (and the closure holding the previous
    // consumer) alive for as long as the node is referenced.
    const { term, handler } = setup();
    const removed = vi.spyOn(term, "removeEventListener");

    const controller = createMouseController({ ...handler, modes });
    controller.dispose();

    for (const [type, capture] of ATTACHED) {
      expect(removed).toHaveBeenCalledWith(type, expect.any(Function), ...captured(capture));
    }
    expect(removed).toHaveBeenCalledTimes(ATTACHED.length);
    removed.mockRestore();
  });

  it("removes the tracking-only listeners too when tracking is on", () => {
    track();
    const { term, handler } = setup();
    const removed = vi.spyOn(term, "removeEventListener");

    const controller = createMouseController({ ...handler, modes });
    controller.dispose();

    for (const [type, capture] of [...ATTACHED, ...TRACKING_ONLY]) {
      expect(removed).toHaveBeenCalledWith(type, expect.any(Function), ...captured(capture));
    }
    expect(removed).toHaveBeenCalledTimes(ATTACHED.length + TRACKING_ONLY.length);
    removed.mockRestore();
  });

  it("stops following the modes once disposed", () => {
    const { term, handler } = setup();
    const added = vi.spyOn(term, "addEventListener");

    const controller = createMouseController({ ...handler, modes });
    controller.dispose();
    track();

    expect(added).toHaveBeenCalledTimes(ATTACHED.length);
    added.mockRestore();
  });

  it("detaches nothing twice when dispose is called again", () => {
    // dispose is documented idempotent, and detach() is what has to be
    // idempotent for that to hold.
    const { term, handler } = setup();
    const controller = createMouseController({ ...handler, modes });
    const removed = vi.spyOn(term, "removeEventListener");

    controller.dispose();
    controller.dispose();

    expect(removed).toHaveBeenCalledTimes(ATTACHED.length);
    removed.mockRestore();
  });
});
