// The layout revision the mouse controller folds into its geometry key: it
// must move whenever what `gridSize()` or `cellSize()` answers moves, whichever
// input moved it, and stay put when a re-measurement answers the same numbers.

import { describe, it, expect, beforeEach, afterEach } from "vitest";
import type { Renderer } from "./render.js";
import { createEngineFixture } from "./test-helpers/engine-fixture.js";
import type { ScreenMessage, WireRun } from "./types.js";

let realGetContext: typeof HTMLCanvasElement.prototype.getContext;
let realRect: typeof HTMLElement.prototype.getBoundingClientRect;
let termWrap: HTMLDivElement;
let render: Renderer;
let boxWidth = 500;

beforeEach(() => {
  realGetContext = HTMLCanvasElement.prototype.getContext;
  HTMLCanvasElement.prototype.getContext = function fakeGetContext(): unknown {
    return { font: "", measureText: (t: string) => ({ width: [...t].length * 8 }) };
  } as typeof HTMLCanvasElement.prototype.getContext;
  // An 8px advance for the cell probe, whatever monospace font this machine has.
  realRect = HTMLElement.prototype.getBoundingClientRect;
  HTMLElement.prototype.getBoundingClientRect = function fakeRect(this: HTMLElement): DOMRect {
    const width = [...(this.textContent ?? "")].length * 8;
    return new DOMRect(0, 0, width, 17);
  };
  boxWidth = 500;
  const fx = createEngineFixture();
  termWrap = fx.termWrap;
  render = fx.engine.renderer;
  termWrap.style.fontSize = "16px";
  termWrap.style.fontFamily = "monospace";
  termWrap.style.lineHeight = "17px";
  termWrap.style.padding = "0px";
  Object.defineProperty(termWrap, "clientWidth", { configurable: true, get: () => boxWidth });
  Object.defineProperty(termWrap, "clientHeight", { configurable: true, get: () => 300 });
  render.updateFontMetrics();
});

afterEach(() => {
  HTMLCanvasElement.prototype.getContext = realGetContext;
  HTMLElement.prototype.getBoundingClientRect = realRect;
});

function revision(): number {
  const read = render.layoutRevision;
  if (read === undefined) {
    throw new Error("createRenderer's renderer has no layoutRevision");
  }
  return read();
}

function screenFrame(rows: number, altActive = false): ScreenMessage {
  const content: WireRun[][] = [];
  for (let i = 0; i < rows; i++) {
    content.push([{ t: `line ${String(i)}`, f: -1, b: -1, a: 0, uc: -1 }]);
  }
  return {
    type: "screen",
    base: 0,
    rows: content,
    cursor: [0, 0],
    changed: [0],
    cursorHidden: true,
    cursorStyle: 0,
    cursorBlink: false,
    altActive,
  };
}

describe("the layout revision without a server grid", () => {
  it("moves with each screen height, there and back", () => {
    render.handleScreen(screenFrame(24));
    const at24 = revision();
    render.handleScreen(screenFrame(8));
    expect(render.gridSize().rows).toBe(8);
    expect(revision()).toBe(at24 + 1);
    render.handleScreen(screenFrame(24));
    expect(revision()).toBe(at24 + 2);
  });

  it("moves with each height a consumer writes into the bound store, then rebuilds", () => {
    render.handleScreen(screenFrame(24));
    const at24 = revision();
    render.boundStore().applyScreen(screenFrame(8));
    render.rebuild();
    expect(render.gridSize().rows).toBe(8);
    expect(revision()).toBe(at24 + 1);
    render.boundStore().applyScreen(screenFrame(24));
    render.rebuild();
    expect(revision()).toBe(at24 + 2);
  });

  it("moves when the alt screen takes over with another height", () => {
    render.handleScreen(screenFrame(12));
    const before = revision();
    render.handleScreen(screenFrame(6, true));
    expect(revision()).toBe(before + 1);
  });

  it("stays put for a screen frame of the same height", () => {
    render.handleScreen(screenFrame(8));
    const before = revision();
    render.handleScreen(screenFrame(8));
    expect(revision()).toBe(before);
  });

  it("moves when the measured box changes the columns", () => {
    render.handleScreen(screenFrame(8));
    expect(render.gridSize().cols).toBe(62);
    const before = revision();
    boxWidth = 400;
    expect(render.computeSize().cols).toBe(50);
    expect(revision()).toBe(before + 1);
  });
});

describe("the layout revision with a server grid", () => {
  it("stays put across re-measurements that answer the same metrics", () => {
    render.handleScreen(screenFrame(8));
    render.handleGrid({ type: "grid", cols: 40, rows: 8 });
    render.computeSize();
    render.gridSize();
    const before = revision();
    render.updateFontMetrics();
    render.computeSize();
    render.gridSize();
    render.updateFontMetrics();
    render.computeSize();
    expect(revision()).toBe(before);
  });

  it("stays put when this client's box changes under the server's grid", () => {
    render.handleScreen(screenFrame(8));
    render.handleGrid({ type: "grid", cols: 40, rows: 8 });
    const before = revision();
    boxWidth = 400;
    render.computeSize();
    expect(revision()).toBe(before);
  });

  it("moves once for a cell height change", () => {
    render.handleScreen(screenFrame(8));
    render.handleGrid({ type: "grid", cols: 40, rows: 8 });
    const before = revision();
    termWrap.style.lineHeight = "24px";
    render.updateFontMetrics();
    render.computeSize();
    expect(revision()).toBe(before + 1);
  });

  it("moves when the grid frame is forgotten for a different measured grid", () => {
    render.handleScreen(screenFrame(8));
    render.handleGrid({ type: "grid", cols: 40, rows: 10 });
    const before = revision();
    render.clearGrid();
    expect(render.gridSize()).toEqual({ cols: 62, rows: 8 });
    expect(revision()).toBe(before + 1);
  });
});
