// Shapes an embedder wrote against the published API before touch input: each
// must still type-check (typecheck:tests compiles this file) and work.
import { describe, it, expect } from "vitest";
import { createModeState, POWER_ON_MODES } from "./modes.js";
import {
  createMouseController,
  type MouseController,
  type MouseControllerOptions,
} from "./mouse.js";
import type { Connection } from "./connection.js";
import { createRenderer, type Renderer } from "./render.js";
import {
  createScrollController,
  type HistoryScrollController,
  type ScrollController,
} from "./scroll.js";
import { registerForDispose } from "./test-helpers/engine-fixture.js";

describe("an embedder's own adapters keep working", () => {
  it("a mouse controller takes a four-reader modes adapter: the wheel reports, touch stays the browser's", () => {
    const state = registerForDispose(createModeState());
    state.applySnapshot({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    const term = document.createElement("div");
    const sent: string[] = [];
    const opts: MouseControllerOptions = {
      modes: {
        getMouseMode: () => state.getMouseMode(),
        isMouseSGR: () => state.isMouseSGR(),
        isMousePixels: () => state.isMousePixels(),
        isKnown: () => state.isKnown(),
      },
      sendReport: (d) => sent.push(d) > 0,
      cellSize: () => ({ width: 8, height: 16 }),
      termElement: () => term,
    };
    registerForDispose(createMouseController(opts));
    term.dispatchEvent(
      new WheelEvent("wheel", {
        deltaY: 10,
        clientX: 16,
        clientY: 200,
        bubbles: true,
        cancelable: true,
      }),
    );
    expect(sent).toEqual(["\x1b[<65;3;13M"]);
    const at = (y: number): Touch =>
      new Touch({ identifier: 1, target: term, clientX: 16, clientY: y });
    const touch = (type: string, y: number): TouchEvent => {
      const ev = new TouchEvent(type, {
        bubbles: true,
        cancelable: true,
        touches: [at(y)],
        changedTouches: [at(y)],
      });
      term.dispatchEvent(ev);
      return ev;
    };
    touch("touchstart", 200);
    expect(touch("touchmove", 100).defaultPrevented).toBe(false);
    expect(sent).toHaveLength(1);
  });

  it("a four-reader modes adapter reads no grid geometry for a touch", () => {
    const state = registerForDispose(createModeState());
    state.applySnapshot({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    state.setKnown(true);
    const term = document.createElement("div");
    let reads = 0;
    registerForDispose(
      createMouseController({
        modes: {
          getMouseMode: () => state.getMouseMode(),
          isMouseSGR: () => state.isMouseSGR(),
          isMousePixels: () => state.isMousePixels(),
          isKnown: () => state.isKnown(),
        },
        sendReport: () => true,
        cellSize: () => {
          reads++;
          return { width: 8, height: 16 };
        },
        termElement: () => term,
        gridElement: () => {
          reads++;
          return term;
        },
      }),
    );
    const at = (y: number): Touch =>
      new Touch({ identifier: 1, target: term, clientX: 16, clientY: y });
    for (const [type, y] of [
      ["touchstart", 200],
      ["touchmove", 100],
      ["touchend", 100],
    ] as const) {
      term.dispatchEvent(
        new TouchEvent(type, {
          bubbles: true,
          cancelable: true,
          touches: type === "touchend" ? [] : [at(y)],
          changedTouches: [at(y)],
        }),
      );
    }
    expect(reads).toBe(0);
  });

  it("a MouseController written to the three-method shape still type-checks where one is taken", () => {
    const own: MouseController = {
      resyncGesture: () => undefined,
      disarmGesture: () => undefined,
      dispose: () => undefined,
    };
    const claimed = (m: MouseController): boolean => m.touchClaimed?.() ?? false;
    expect(claimed(own)).toBe(false);
  });

  function swipe(term: HTMLElement): TouchEvent {
    const at = (y: number): Touch =>
      new Touch({ identifier: 1, target: term, clientX: 16, clientY: y });
    const touch = (type: string, y: number): TouchEvent => {
      const ev = new TouchEvent(type, {
        bubbles: true,
        cancelable: true,
        touches: type === "touchend" ? [] : [at(y)],
        changedTouches: [at(y)],
      });
      term.dispatchEvent(ev);
      return ev;
    };
    touch("touchstart", 200);
    return touch("touchmove", 120);
  }
  function trackingState(): ReturnType<typeof createModeState> {
    const state = registerForDispose(createModeState());
    state.applySnapshot({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    state.setKnown(true);
    return state;
  }

  it("a mouse controller with a full ModeState and only sendReport leaves a swipe to the browser and sends it nothing", () => {
    const term = document.createElement("div");
    const sent: string[] = [];
    registerForDispose(
      createMouseController({
        modes: trackingState(),
        sendReport: (d) => sent.push(d) > 0,
        cellSize: () => ({ width: 8, height: 16 }),
        termElement: () => term,
      }),
    );
    const moved = swipe(term);
    expect([sent, moved.defaultPrevented]).toEqual([[], false]);
  });

  it("a batch sender written as a method of its own transport object gets every swipe report", () => {
    const term = document.createElement("div");
    class Adapter {
      readonly sent: string[] = [];
      sendReport(d: string): boolean {
        return this.sent.push(d) > 0;
      }
      sendReportBatch(d: string): boolean {
        return this.sent.push(d) > 0;
      }
      cellSize(): { width: number; height: number } {
        return { width: 8, height: 16 };
      }
      termElement(): HTMLElement {
        return term;
      }
    }
    const adapter = new Adapter();
    const opts = Object.assign(adapter, { modes: trackingState() });
    registerForDispose(createMouseController(opts));
    swipe(term);
    expect(adapter.sent.join("")).toBe("\x1b[<65;3;13M".repeat(5));
  });

  it("a renderer takes a ScrollController that has no scrollBy", () => {
    const termWrap = document.createElement("div");
    const output = document.createElement("div");
    termWrap.appendChild(output);
    const real = registerForDispose(createScrollController({ scrollEl: termWrap }));
    const own: ScrollController = {
      noteContentShrink: (top) => real.noteContentShrink(top),
      reconcileScrollRange: () => real.reconcileScrollRange(),
      stickToBottom: () => real.stickToBottom(),
      scrollToBottom: (o) => real.scrollToBottom(o),
      scrollByPage: (d) => real.scrollByPage(d),
      isUserScrolledUp: () => real.isUserScrolledUp(),
      currentScrollTop: () => real.currentScrollTop(),
      adjustForContentShift: (d) => real.adjustForContentShift(d),
      restoreView: (v) => real.restoreView(v),
      dispose: () => real.dispose(),
    };
    const modes = registerForDispose(createModeState());
    const renderer = registerForDispose(createRenderer({ output, termWrap, scroll: own, modes }));
    expect(renderer.gridSize()).toEqual({ cols: expect.any(Number), rows: 0 });
  });
});

describe("structural shapes written before touch input still type-check", () => {
  it("a connection, renderer, scroll and mouse controller without the members touch added", () => {
    const term = document.createElement("div");
    const real = registerForDispose(
      createMouseController({
        modes: registerForDispose(createModeState()),
        sendReport: () => true,
        cellSize: () => ({ width: 8, height: 16 }),
        termElement: () => term,
      }),
    );
    const scroll = registerForDispose(createScrollController({ scrollEl: term }));
    const { interruptGesture: _i, touchOwned: _o, touchClaimed: _c, ...earlier } = real;
    const { dropPress: _d, ...earlierScroll } = scroll;
    const mouse: MouseController = earlier;
    const history: HistoryScrollController = earlierScroll;
    type EarlierConnection = Omit<Connection, "sendEphemeralOnly">;
    type EarlierRenderer = Omit<Renderer, "layoutRevision">;
    const asConnection = (c: EarlierConnection): Connection => c;
    const asRenderer = (r: EarlierRenderer): Renderer => r;
    expect([typeof asConnection, typeof asRenderer, mouse.dispose, history.dispose]).toEqual([
      "function",
      "function",
      real.dispose,
      scroll.dispose,
    ]);
  });
});
