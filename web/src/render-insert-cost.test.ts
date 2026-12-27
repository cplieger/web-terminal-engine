// What placing a row costs: the renderer reads row indices off the DOM, and a scan
// over every row it keeps made each line of a burst as dear as the history is long.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRenderer, type Renderer } from "./render.js";
import { createModeState } from "./modes.js";
import { createScrollController } from "./scroll.js";
import { appendTerminalElements, registerForDispose } from "./test-helpers/engine-fixture.js";
import type { WireRun } from "./types.js";

const ROWS = 24;
const HISTORY = 1500;

const row = (t: string): WireRun[] => [{ t, f: -1, b: -1, a: 0, uc: -1 }];

describe("render: what placing a row costs", () => {
  let output: HTMLDivElement;
  let termWrap: HTMLDivElement;
  let render: Renderer;
  let frames: FrameRequestCallback[];

  function runFrame(): void {
    const due = frames;
    frames = [];
    for (const cb of due) {
      cb(performance.now());
    }
  }
  function pump(): void {
    while (frames.length > 0) {
      runFrame();
    }
  }
  /** Every child in index order, the gap markers at their gap's first index. */
  function expectOrder(): void {
    const all = [...output.children].map((el) => Number(el.getAttribute("data-abs")));
    expect(all).toEqual([...all].sort((a, b) => a - b));
  }
  /** Reads of a row's index off the DOM while `run` draws. */
  function indexReads(run: () => void): number {
    const read = vi.spyOn(HTMLElement.prototype, "dataset", "get");
    try {
      run();
      return read.mock.calls.length;
    } finally {
      read.mockRestore();
    }
  }
  function screen(base: number): void {
    render.handleScreen({
      type: "screen",
      base,
      screenHeight: ROWS,
      cursor: [ROWS - 1, 0],
      changed: Array.from({ length: ROWS }, (_, y) => y),
      rows: Array.from({ length: ROWS }, (_, y) => row(`line ${String(base + y)}`)),
      cursorStyle: 0,
      cursorHidden: false,
    });
  }
  function builtOrder(): number[] {
    return [...output.querySelectorAll<HTMLElement>(".term-row")].map((el) =>
      Number(el.getAttribute("data-abs")),
    );
  }

  beforeEach(() => {
    frames = [];
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => {
      frames.push(cb);
      return frames.length;
    });
    ({ output, termWrap } = appendTerminalElements());
    render = registerForDispose(
      createRenderer({
        output,
        termWrap,
        scroll: registerForDispose(createScrollController({ scrollEl: termWrap })),
        modes: createModeState(),
      }),
    );
    render.handleScroll({
      type: "scroll",
      firstIndex: 0,
      lines: Array.from({ length: HISTORY }, (_, i) => row(`line ${String(i)}`)),
    });
    screen(HISTORY);
    pump();
  });

  afterEach(() => {
    termWrap.remove();
    vi.unstubAllGlobals();
  });

  it("does not grow with the history when a whole screen of new lines arrives", () => {
    const reads = indexReads(() => {
      screen(HISTORY + ROWS);
      pump();
    });
    // Writing each row's index is one access; a handful more place the frame.
    expect(reads).toBeLessThan(ROWS * 4);
    expect(builtOrder()).toEqual(Array.from({ length: HISTORY + 2 * ROWS }, (_, i) => i));
  });

  it("searches for a page's first row only, and keeps the order across a gap", () => {
    screen(HISTORY + 1000);
    pump();
    const before = builtOrder().length;
    const page = 500; // more than one frame builds
    const reads = indexReads(() => {
      render.handleScroll({
        type: "scroll",
        firstIndex: HISTORY + 400,
        lines: Array.from({ length: page }, (_, i) => row(`line ${String(HISTORY + 400 + i)}`)),
      });
      runFrame();
      expectOrder(); // half built, the rows and the markers of both gaps
      pump();
    });
    expect(reads).toBeLessThan(page * 4);
    expect(builtOrder().length).toBe(before + page);
    expectOrder();
    expect(output.querySelectorAll(".term-gap-marker").length).toBe(2);
  });

  it("builds the cursor's row again after one failure, past the budget too", () => {
    // 302 rows and the cursor on the last: its turn comes after the budget of 300.
    const tall = 302;
    const paint = (mark: string): void => {
      render.handleScreen({
        type: "screen",
        base: HISTORY + ROWS,
        screenHeight: tall,
        cursor: [tall - 1, 0],
        changed: Array.from({ length: tall }, (_, y) => y),
        rows: Array.from({ length: tall }, (_, y) => row(`${mark}${String(y)}`)),
        cursorStyle: 0,
        cursorHidden: false,
      });
    };
    paint("a");
    runFrame();
    const last = output.querySelector(`[data-abs="${String(HISTORY + ROWS + tall - 1)}"]`)!;
    expect(last.textContent).toBe(`a${String(tall - 1)}`); // the caret stands on it
    pump();
    paint("b");
    const build = vi.spyOn(last, "replaceChildren").mockImplementationOnce(() => {
      throw new Error("once");
    });
    const said = vi.spyOn(console, "error").mockImplementation(() => undefined);
    pump();
    expect(build).toHaveBeenCalledTimes(2);
    expect(said).toHaveBeenCalledTimes(1);
    expect(last.textContent).toBe(`b${String(tall - 1)}`);
    build.mockRestore();
    said.mockRestore();
  });
});
