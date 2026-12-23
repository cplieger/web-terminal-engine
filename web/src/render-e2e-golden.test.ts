// Tier 2 cross-language display conformance: ../../render-golden/attributes.bin is
// the engine's wire output for real escape sequences (terminal/render_golden_test.go),
// decoded by decodeWireBinary and rendered by render.ts, then asserted against the
// spec (256-color and truecolor RGB from the standard formulas). The row layout is
// shared with renderGoldenRows in that Go test: change both together. The fixture
// is a `?url` import fetched as an ArrayBuffer: `?raw` would decode the bytes as
// UTF-8, and `?inline` refuses a .bin.
import { describe, it, expect, beforeEach } from "vitest";
import { decodeWireBinary } from "./wire-binary.js";
import {
  initHarness,
  renderScreen,
  rowSpans,
  firstTextSpan,
} from "./test-helpers/render-harness.js";
import { standard256, rgb, cssColor } from "./test-helpers/spec-colors.js";
import goldenUrl from "../../render-golden/attributes.bin?url";
import type { ScreenMessage } from "./types.js";

const ROW = {
  bold: 0,
  italic: 1,
  underline: 2,
  strikethrough: 3,
  overline: 4,
  color256Red: 5,
  color256Blue: 6,
  color256Gray: 7,
  truecolorFg: 8,
  truecolorBg: 9,
  underlineColor: 10,
  inverseDefault: 11,
  hyperlink: 12,
  // The autolink-wrap entry prints a 45-char bare URL on a 40-col screen, so
  // it occupies TWO rows: the head and the soft-wrapped tail.
  autolinkWrapHead: 13,
  autolinkWrapTail: 14,
} as const;

// The full URL the Go fixture prints for the autolink-wrap rows (see
// renderGoldenRows in terminal/render_golden_test.go; keep in lockstep).
const WRAPPED_URL = "https://example.com/wrapped/path/abcdefghijkl";

async function loadFixture(): Promise<ArrayBuffer> {
  const response = await fetch(goldenUrl);
  if (!response.ok) {
    throw new Error(`golden fixture fetch failed: ${String(response.status)}`);
  }
  return response.arrayBuffer();
}

describe("cross-language display conformance (real sequences → engine → wire → render)", () => {
  let output: HTMLElement;

  beforeEach(async () => {
    const decoded = decodeWireBinary(await loadFixture());
    expect(decoded?.type, "fixture must decode as a screen frame").toBe("screen");
    initHarness();
    output = await renderScreen(decoded as ScreenMessage);
  });

  function styleAt(rowIndex: number): CSSStyleDeclaration {
    const span = firstTextSpan(rowSpans(output, rowIndex));
    expect(span, `row ${rowIndex} must render a glyph span`).toBeDefined();
    return span!.style;
  }

  it("SGR 1 bold renders bold weight", () => {
    expect(["bold", "700"]).toContain(styleAt(ROW.bold).fontWeight);
  });

  it("SGR 3 italic renders italic style", () => {
    expect(styleAt(ROW.italic).fontStyle).toBe("italic");
  });

  it("SGR 4 underline renders an underline", () => {
    expect(styleAt(ROW.underline).textDecoration).toContain("underline");
  });

  it("SGR 9 strikethrough renders a line-through", () => {
    expect(styleAt(ROW.strikethrough).textDecoration).toContain("line-through");
  });

  it("SGR 53 overline renders an overline", () => {
    expect(styleAt(ROW.overline).textDecoration).toContain("overline");
  });

  it("SGR 38;5;196 (256-color cube) resolves to the standard red RGB", () => {
    // Spec cube value for index 196 == #ff0000. Exercises Go color256RGB.
    expect(styleAt(ROW.color256Red).color).toBe(cssColor(standard256(196)));
  });

  it("SGR 38;5;21 (256-color cube) resolves to the standard blue RGB", () => {
    expect(styleAt(ROW.color256Blue).color).toBe(cssColor(standard256(21)));
  });

  it("SGR 38;5;244 (256-color grayscale) resolves to the standard gray RGB", () => {
    expect(styleAt(ROW.color256Gray).color).toBe(cssColor(standard256(244)));
  });

  it("SGR 38;2;255;128;0 (truecolor fg) renders the exact RGB", () => {
    expect(styleAt(ROW.truecolorFg).color).toBe(cssColor(rgb(255, 128, 0)));
  });

  it("SGR 48;2;0;0;255 (truecolor bg) renders the exact RGB", () => {
    expect(styleAt(ROW.truecolorBg).background).toBe(cssColor(rgb(0, 0, 255)));
  });

  it("SGR 58 underline color colors the underline with the exact RGB", () => {
    const style = styleAt(ROW.underlineColor);
    expect(style.textDecoration).toContain("underline");
    expect(style.textDecorationColor).toBe(cssColor(rgb(0, 255, 0)));
  });

  it("SGR 7 inverse over default colors swaps to theme bg-on-fg", () => {
    const style = styleAt(ROW.inverseDefault);
    expect(style.color).toBe("var(--bg)");
    expect(style.background).toBe("var(--text)");
  });

  it("OSC 8 hyperlink renders as an anchor to the URI", () => {
    const anchor = rowSpans(output, ROW.hyperlink).find((s) => s.tagName === "A") as
      HTMLAnchorElement | undefined;
    expect(anchor, "an <a> element must be rendered").toBeDefined();
    expect(anchor!.getAttribute("href")).toBe("https://example.com/x");
  });

  it("a soft-wrapped bare URL renders BOTH rows as autolink anchors with the full href", () => {
    // The engine's wrap-aware autolinker stamped both segments server-side;
    // each row's anchor must carry the COMPLETE URL (a tap on either line
    // opens the whole link) with the persistent-underline autolink class.
    for (const row of [ROW.autolinkWrapHead, ROW.autolinkWrapTail]) {
      const anchor = rowSpans(output, row).find((s) => s.tagName === "A") as
        HTMLAnchorElement | undefined;
      expect(anchor, `row ${row} must render an anchor`).toBeDefined();
      expect(anchor!.getAttribute("href"), `row ${row} href`).toBe(WRAPPED_URL);
      expect(anchor!.classList.contains("term-autolink"), `row ${row} autolink class`).toBe(true);
    }
    // The two visible fragments reassemble the exact URL: nothing is lost or
    // duplicated at the wrap boundary.
    const headText = rowSpans(output, ROW.autolinkWrapHead)
      .filter((s) => s.tagName === "A")
      .map((s) => s.textContent)
      .join("");
    const tailText = rowSpans(output, ROW.autolinkWrapTail)
      .filter((s) => s.tagName === "A")
      .map((s) => s.textContent)
      .join("");
    expect(headText + tailText).toBe(WRAPPED_URL);
  });

  // rowText is the row exactly as it reaches the DOM — no normalizing trim,
  // because trailing blanks are what these two cases are about.
  function rowText(rowIndex: number): string {
    return rowSpans(output, rowIndex)
      .map((s) => s.textContent ?? "")
      .join("");
  }

  it("a short row carries no trailing padding into the DOM", () => {
    // The engine right-trims default-styled trailing blanks (vt's
    // trimTrailingBlanks), so a one-glyph row ships one glyph instead of the
    // 39 spaces a 40-column grid would pad it to, which would be selectable and
    // land in every copy of the line.
    expect(rowText(ROW.bold)).toBe("B");
    expect(rowText(ROW.hyperlink)).toBe("L");
    // The blank row the fixture parks below the content encodes to ZERO runs.
    // It must still occupy a line: the renderer substitutes a single nbsp
    // filler span, so a trimmed-to-nothing row keeps full line height instead
    // of collapsing the grid.
    const blank = rowSpans(output, 15);
    expect(blank.length, "a fully blank row renders the filler span").toBe(1);
    expect(blank[0]?.textContent).toBe("\u00a0");
  });

  it("a soft-wrapped row keeps its full width", () => {
    // The trim's load-bearing guard, proven through the real wire: on a row
    // that autowrapped onto the row below, trailing blanks are mid-line content
    // of one logical line, so the row stays 40 columns wide. (Here the URL
    // itself fills the row, so the assertion is the width.)
    expect(rowText(ROW.autolinkWrapHead).length).toBe(40);
  });
});
