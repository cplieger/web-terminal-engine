// OSC 8 hyperlink rendering: a run carrying an OSC 8 URI is painted as an <a>.
// Spec: xterm ctlseqs OSC 8 (`OSC 8 ; params ; URI ST`), the URI in the sequence
// is what the link points at; anchors open safely (target=_blank, rel=noopener
// against reverse-tabnabbing). Which URIs go live is @cplieger/ui/link's rule
// (its docs/content/link.md): a refused URI renders as plain text, an admitted
// one carries the checked URL's `href`. The adversarial scheme sweep lives in
// hyperlink-safety.fuzz.test.ts. Expectations derive from those two documents,
// not from reading render.ts.

import { describe, it, expect, beforeEach } from "vitest";
import type { Renderer } from "./render.js";
import { createEngineFixture } from "./test-helpers/engine-fixture.js";
import type { ScreenMessage, WireRun } from "./types.js";

let render: Renderer;

interface FakeCtx {
  font: string;
  measureText: (t: string) => { width: number };
}
HTMLCanvasElement.prototype.getContext = function fakeGetContext(): unknown {
  const ctx: FakeCtx = {
    font: "",
    measureText: (text: string) => ({ width: text.length * 8 }),
  };
  return ctx;
} as typeof HTMLCanvasElement.prototype.getContext;

function frame(rowsByIdx: Record<number, WireRun[]>, cursor: [number, number]): ScreenMessage {
  const screenH = 5;
  const rows: WireRun[][] = new Array(screenH);
  const changed: number[] = [];
  for (const k of Object.keys(rowsByIdx)) {
    const idx = Number(k);
    rows[idx] = rowsByIdx[idx]!;
    changed.push(idx);
  }
  return {
    type: "screen",
    base: 0,
    rows,
    cursor,
    changed,
    cursorHidden: true,
    cursorStyle: 0,
    cursorBlink: true,
  };
}

async function flushFrame(msg: ScreenMessage): Promise<void> {
  render.handleScreen(msg);
  // Wait for the frame render.ts scheduled, not for a duration: a sleep races
  // real frames in both directions. Two deep because the first callback can run
  // in the frame the flush was queued in.
  await new Promise<void>((resolve) => {
    requestAnimationFrame(() => {
      requestAnimationFrame(() => {
        resolve();
      });
    });
  });
}

describe("OSC 8 hyperlink rendering", () => {
  let output: HTMLDivElement;

  beforeEach(() => {
    const fx = createEngineFixture();
    output = fx.output;
    output.contentEditable = "true";
    render = fx.engine.renderer;
    render.updateFontMetrics();
  });

  it("renders a run with URL as an <a> element with correct attributes", async () => {
    const runs: WireRun[] = [
      { t: "click ", f: -1, b: -1, a: 0, uc: -1 },
      { t: "here", f: -1, b: -1, a: 0, uc: -1, u: "http://example.com" },
      { t: " end", f: -1, b: -1, a: 0, uc: -1 },
    ];
    const msg = frame({ 0: runs }, [0, 10]);
    await flushFrame(msg);

    const anchors = output.querySelectorAll("a.term-link");
    expect(anchors.length).toBeGreaterThanOrEqual(1);
    const a = anchors[0] as HTMLAnchorElement;
    // The attribute is the URL the link rule checked, in the URL Standard's
    // serialization, so the empty path becomes "/".
    expect(a.getAttribute("href")).toBe("http://example.com/");
    expect(a.href).toBe("http://example.com/");
    // Opened safely: a new context with no window.opener handle back, and
    // no Referer leak of the terminal URL to an attacker-controlled OSC 8 URI.
    expect(a.target).toBe("_blank");
    expect(a.rel).toBe("noopener noreferrer");
    expect(a.textContent).toBe("here");
  });

  it("does not render <a> for runs without URL", async () => {
    const runs: WireRun[] = [{ t: "plain text", f: -1, b: -1, a: 0, uc: -1 }];
    const msg = frame({ 0: runs }, [0, 10]);
    await flushFrame(msg);

    const anchors = output.querySelectorAll("a.term-link");
    expect(anchors.length).toBe(0);
  });

  it("keeps the OSC 8 href when the visible text is itself a URL fragment", async () => {
    // First row of a URL that wraps across lines: the visible text is only
    // a fragment, but the full target is carried in `u`, never the visible text.
    const full = "http://example.com/very/long/path/that/wraps/here";
    const runs: WireRun[] = [
      { t: "http://example.com/very/long/pa", f: -1, b: -1, a: 0, uc: -1, u: full },
    ];
    const msg = frame({ 0: runs }, [0, 0]);
    await flushFrame(msg);

    const anchors = output.querySelectorAll("a.term-link");
    expect(anchors.length).toBe(1);
    const a = anchors[0] as HTMLAnchorElement;
    // Raw attribute is the OSC 8 target, not the truncated visible fragment.
    expect(a.getAttribute("href")).toBe(full);
    expect(a.textContent).toBe("http://example.com/very/long/pa");
  });

  it("renders a server-stamped autolink run (attr bit 1024) with the persistent-underline class", async () => {
    // The server's wrap-aware autolinker (vt.AttrAutolink) stamps bare URLs
    // with the full href and bit 1024. Unlike an app OSC 8 link (hover-only
    // underline), the anchor hugs exactly the URL text, so it keeps the
    // persistent `.term-autolink` underline — this is what makes the SECOND
    // line of a wrapped URL visibly a link on a phone.
    const full = "https://example.com/docs/guide/install?step=12#on-linux-x64";
    const runs: WireRun[] = [
      { t: "install?step=12#on-linux-x64", f: -1, b: -1, a: 1024, uc: -1, u: full },
    ];
    const msg = frame({ 0: runs }, [0, 0]);
    await flushFrame(msg);

    const anchors = output.querySelectorAll("a.term-link.term-autolink");
    expect(anchors.length).toBe(1);
    const a = anchors[0] as HTMLAnchorElement;
    // The tail row's anchor carries the FULL joined href, not the visible
    // fragment (the truncated-tap bug), and opens safely.
    expect(a.getAttribute("href")).toBe(full);
    expect(a.textContent).toBe("install?step=12#on-linux-x64");
    expect(a.target).toBe("_blank");
    expect(a.rel).toBe("noopener noreferrer");
  });

  it("renders both rows of a server-stamped wrapped URL as anchors with the same full href", async () => {
    const full = "https://ex.example/aaaaaaaaaa/bbbbbbbbbb";
    const row0: WireRun[] = [
      { t: "Open: ", f: -1, b: -1, a: 0, uc: -1 },
      { t: "https://ex.example/aaaa", f: -1, b: -1, a: 1024, uc: -1, u: full },
    ];
    const row1: WireRun[] = [
      { t: "aaaaaa/bbbbbbbbbb", f: -1, b: -1, a: 1024, uc: -1, u: full },
      { t: " done", f: -1, b: -1, a: 0, uc: -1 },
    ];
    const msg = frame({ 0: row0, 1: row1 }, [1, 20]);
    await flushFrame(msg);

    const anchors = [...output.querySelectorAll("a.term-link.term-autolink")];
    expect(anchors.length).toBe(2);
    for (const el of anchors) {
      expect(el.getAttribute("href")).toBe(full);
    }
  });

  it("does not linkify a non-http(s) OSC 8 scheme (renders as inert text)", async () => {
    // The link rule admits only http: and https: unless a caller opts into
    // mailto:, so even a benign mailto: is not a live anchor and the text
    // renders inert. (Dangerous schemes are swept in the fuzz file.)
    const runs: WireRun[] = [{ t: "mail me", f: -1, b: -1, a: 0, uc: -1, u: "mailto:a@b.example" }];
    const msg = frame({ 0: runs }, [0, 0]);
    await flushFrame(msg);

    expect(output.querySelectorAll("a").length).toBe(0);
    expect(output.textContent).toContain("mail me");
  });

  it("renders a bare URL in a run the server did not mark as plain text", async () => {
    const runs: WireRun[] = [{ t: "see https://example.com/x now", f: -1, b: -1, a: 0, uc: -1 }];
    await flushFrame(frame({ 0: runs }, [0, 0]));
    expect(output.querySelectorAll("a").length).toBe(0);
    expect(output.textContent).toContain("see https://example.com/x now");
  });

  it("distinguishes OSC 8 hyperlinks from auto-detected URLs by class", async () => {
    // Regression guard for the table-link underline bleed: an OSC 8 hyperlink
    // may cover a whole padded/bordered region (e.g. a URL wrapping inside a
    // table cell keeps the link open across cell padding + borders), so it must
    // carry ONLY `term-link` (the UI underlines it on hover, never persistently).
    // A heuristically auto-detected bare URL is tightly scoped to the matched
    // text and cannot bleed, so it additionally gets `term-autolink` (the UI
    // keeps a persistent underline). Both keep `term-link` so shared styling and
    // the safe-open attributes still apply.
    const osc8: WireRun[] = [
      { t: "click", f: -1, b: -1, a: 0, uc: -1, u: "https://example.com/x" },
    ];
    const bare: WireRun[] = [
      { t: "see ", f: -1, b: -1, a: 0, uc: -1 },
      { t: "https://example.com/y", f: -1, b: -1, a: 1024, uc: -1, u: "https://example.com/y" },
      { t: " here", f: -1, b: -1, a: 0, uc: -1 },
    ];
    await flushFrame(frame({ 0: osc8, 1: bare }, [2, 0]));

    const anchors = [...output.querySelectorAll("a.term-link")] as HTMLAnchorElement[];
    const osc8Anchors = anchors.filter((a) => !a.classList.contains("term-autolink"));
    const autoAnchors = anchors.filter((a) => a.classList.contains("term-autolink"));

    expect(osc8Anchors.length).toBe(1);
    expect(osc8Anchors[0]?.getAttribute("href")).toBe("https://example.com/x");
    expect(autoAnchors.length).toBe(1);
    expect(autoAnchors[0]?.getAttribute("href")).toBe("https://example.com/y");
  });

  it("does not anchor whitespace/border cells an OSC 8 link stayed open across", async () => {
    // Reproduces a link wrapping inside a table cell: a TUI keeps the OSC 8
    // hyperlink open across the link text, then the trailing cell padding, the
    // right border `│` and the empty adjacent column — every cell shares the same
    // URI. Only the run with real text must become an <a>; the decorative runs
    // must render as plain (non-anchored) spans so the link's underline can only
    // ever hug the text, never bleed across the cell/row (at rest or on hover).
    const url = "https://example.com/wrapped";
    const runs: WireRun[] = [
      { t: "docs", f: -1, b: -1, a: 0, uc: -1, u: url }, // link text
      { t: "      ", f: -1, b: -1, a: 0, uc: -1, u: url }, // trailing cell padding
      { t: "│", f: -1, b: -1, a: 32, uc: -1, u: url }, // right border (dim), same link
      { t: "        ", f: -1, b: -1, a: 0, uc: -1, u: url }, // empty adjacent column
    ];
    await flushFrame(frame({ 0: runs }, [1, 0]));

    const anchors = [...output.querySelectorAll("a.term-link")] as HTMLAnchorElement[];
    expect(anchors.length).toBe(1);
    expect(anchors[0]?.textContent).toBe("docs");
    expect(anchors[0]?.getAttribute("href")).toBe(url);
    // the border still renders (as plain text) but is NOT inside any anchor
    expect(output.textContent).toContain("│");
    const anchoredText = anchors.map((a) => a.textContent ?? "").join("");
    expect(anchoredText).toBe("docs");
  });

  // Each destination below reads as one place and opens another, or names a
  // scheme other than http(s), so the link rule refuses it.
  it.each([
    ["a user name before the host", "https://github.com@evil.example"],
    ["an empty user info before the host", "https://@evil.example/"],
    ["a tab inside the host", "https://git\thub.com/"],
    ["a newline inside the host", "https://exam\nple.com/"],
    ["a backslash authority", "https:\\\\evil.example/"],
    ["a non-http scheme", "javascript:alert(1)"],
  ])("renders an OSC 8 link with %s as plain text", async (_name, uri) => {
    const runs: WireRun[] = [
      { t: "before ", f: -1, b: -1, a: 0, uc: -1 },
      { t: "github.com", f: -1, b: -1, a: 0, uc: -1, u: uri },
    ];
    await flushFrame(frame({ 0: runs }, [0, 0]));

    expect(output.querySelectorAll("a").length).toBe(0);
    expect(output.textContent).toContain("before github.com");
  });

  // An ordinary absolute URL is already in the URL Standard's serialization,
  // so the checked href equals the URI the program sent.
  it.each(["https://example.com/path", "http://host:8080/"])(
    "keeps %s a live link with that href",
    async (uri) => {
      await flushFrame(frame({ 0: [{ t: "open", f: -1, b: -1, a: 0, uc: -1, u: uri }] }, [0, 0]));

      const anchors = [...output.querySelectorAll("a.term-link")] as HTMLAnchorElement[];
      expect(anchors.length).toBe(1);
      expect(anchors[0]?.getAttribute("href")).toBe(uri);
      expect(anchors[0]?.textContent).toBe("open");
    },
  );

  // @cplieger/ui link.md: the gate reads `//host/x` as `https:`.
  it("opens a scheme-relative OSC 8 link over https", async () => {
    const runs: WireRun[] = [{ t: "open", f: -1, b: -1, a: 0, uc: -1, u: "//example.com/x" }];
    await flushFrame(frame({ 0: runs }, [0, 0]));

    const anchors = [...output.querySelectorAll("a.term-link")] as HTMLAnchorElement[];
    expect(anchors.length).toBe(1);
    expect(anchors[0]?.getAttribute("href")).toBe("https://example.com/x");
  });
});
