// Renderer half of behavioural display conformance: each case is an escape sequence
// run through the engine (TestRenderGoldenBehavior in terminal/render_golden_test.go),
// whose wire frame is decoded and rendered here. The Go generator authors the
// expected grid from the spec and asserts the engine against it too, so one grid
// pins both halves. Scope: in-place screen-grid operations; scrolling into history
// is render-store.test.ts's.
import { describe, it, expect, beforeEach } from "vitest";
import { decodeWireBinary } from "./wire-binary.js";
import { initHarness, renderScreen, rowSpans } from "./test-helpers/render-harness.js";
import manifestRaw from "../../render-golden/behavior.manifest.json?raw";
import type { ScreenMessage } from "./types.js";

interface BehaviorEntry {
  name: string;
  input: string;
  want: string[];
  curRow: number;
  curCol: number;
  frame: string; // base64 of the engine's real wire frame (Go marshals []byte so)
}

function loadManifest(): BehaviorEntry[] {
  return JSON.parse(manifestRaw) as BehaviorEntry[];
}

function frameBuffer(b64: string): ArrayBuffer {
  // atob + charCodeAt rather than Buffer.from: the browser has no Buffer, and
  // the base64 here is the engine's own wire bytes, so a lossy decode would
  // corrupt the frame under test.
  const binary = atob(b64);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes.buffer;
}

// rowText returns a rendered row's visible text, normalizing the nbsp filler an
// empty row uses and trimming trailing blanks so it matches the vt RowString
// convention the spec grid is written in.
function rowText(output: HTMLElement, y: number): string {
  const text = rowSpans(output, y)
    .map((s) => s.textContent ?? "")
    .join("");
  return text.replace(/\u00a0/g, " ").replace(/[ ]+$/, "");
}

describe("behavioral display conformance (escape sequence -> engine -> wire -> DOM)", () => {
  beforeEach(() => {
    initHarness();
  });

  for (const entry of loadManifest()) {
    it(`renders the on-screen grid after ${entry.name}`, async () => {
      const decoded = decodeWireBinary(frameBuffer(entry.frame));
      expect(decoded?.type, `${entry.name}: fixture must decode as a screen frame`).toBe("screen");
      const output = await renderScreen(decoded as ScreenMessage);
      const got = entry.want.map((_, y) => rowText(output, y));
      // The rendered DOM grid must equal the spec-expected screen for the
      // sequence `entry.input` — e.g. after ED2 (clear) every row is blank.
      expect(got, `input ${JSON.stringify(entry.input)}`).toEqual(entry.want);
    });
  }
});
