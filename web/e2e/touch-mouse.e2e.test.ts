// Touch input on a phone profile across the real stack: Chromium's touch
// emulation, the engine client, the Go test server and internal/e2etestprogram
// on its PTY, which logs every byte it reads and repaints every row after each
// read, so the oracle is what the program read and the rows under the finger
// are replaced mid-gesture. A finger moving up reports wheel down (65), as touch
// terminals do (Termux TerminalView.doScroll, xterm.js
// MouseService._handleTouchScrollAsWheel). Needs Go, Chromium and a host the
// fixture's build tags cover.
import { test, expect, devices, type Page } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import type { TerminalEngine } from "../src/index.js";
import { bundleEngine } from "./e2e-harness.js";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const ESC = "\x1b";
const WHEEL_UP = `${ESC}[<64;`;
const WHEEL_DOWN = `${ESC}[<65;`;

let bundle = "";
let program = "";
let serverBinary = "";
// One temp root per worker holds both binaries and every input log.
let tmpRoot = "";
const servers: ChildProcess[] = [];

// Node's names for the GOOS values internal/e2etestprogram builds for.
const fixtureHosts = ["linux", "android", "darwin", "freebsd", "netbsd", "openbsd", "sunos"];
test.skip(!fixtureHosts.includes(process.platform), "the fixture program has no build here");

test.use({ ...devices["Pixel 7"] });

test.beforeAll(async () => {
  tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), "wte-touch-"));
  bundle = await bundleEngine();
  program = path.join(tmpRoot, "e2etestprogram");
  serverBinary = path.join(tmpRoot, "e2etestserver");
  for (const [out, pkg] of [
    [program, "./internal/e2etestprogram"],
    [serverBinary, "./internal/e2etestserver"],
  ] as const) {
    execFileSync("go", ["build", "-o", out, pkg], {
      cwd: repoRoot,
      stdio: "inherit",
      timeout: 120_000,
    });
  }
});

// The root is removed only once every server has exited, so no server or
// program still has a file open in it.
test.afterAll(async () => {
  await Promise.all(servers.map(stopServer));
  if (tmpRoot !== "") {
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  }
});

// Closing stdin is the server's own shutdown (its stdin watchdog); SIGKILL
// after ten seconds is the backstop, and both wait for the exit itself.
async function stopServer(server: ChildProcess): Promise<void> {
  if (server.pid === undefined || server.exitCode !== null || server.signalCode !== null) {
    return;
  }
  const exited = new Promise<void>((resolve) => server.once("exit", () => resolve()));
  server.stdin?.end();
  const backstop = setTimeout(() => server.kill("SIGKILL"), 10_000);
  await exited;
  clearTimeout(backstop);
}

async function startServer(args: string[]): Promise<string> {
  const server = spawn(serverBinary, [program, ...args], {
    stdio: ["pipe", "pipe", "inherit"],
  });
  servers.push(server);
  return new Promise<string>((resolve, reject) => {
    const to = setTimeout(() => reject(new Error("testserver did not report LISTEN")), 60_000);
    let buf = "";
    server.stdout!.on("data", (d: Buffer) => {
      buf += d.toString();
      const m = /LISTEN (\S+)/.exec(buf);
      if (m) {
        clearTimeout(to);
        resolve(m[1]!);
      }
    });
    server.on("exit", (code) => reject(new Error(`testserver exited early (${String(code)})`)));
  });
}

let logs = 0;
function logFile(): string {
  logs++;
  return path.join(tmpRoot, `input-${String(logs)}.log`);
}

const readLog = (file: string): string =>
  fs.existsSync(file) ? fs.readFileSync(file, "latin1") : "";

const count = (haystack: string, needle: string): number => haystack.split(needle).length - 1;

/** Whether the log is nothing but wheel-down reports, all at one cell. */
function onlyWheelDownAtOneCell(log: string): boolean {
  const first = new RegExp(`^${ESC}\\[<65;\\d+;\\d+M`).exec(log)?.[0];
  return first !== undefined && log === first.repeat(log.length / first.length);
}

/** The distinct `col;row` positions the log's wheel reports carry. */
function wheelCells(log: string): Set<string> {
  return new Set(
    [...log.matchAll(new RegExp(`${ESC}\\[<6[45];(\\d+;\\d+)M`, "g"))].map((m) => m[1]!),
  );
}

// The page records the time of each wheel and button report the client sends,
// the time each "reports N" count of the program's repaint first appears in the
// output, the last touch's start time, target and end time, and how many reports animation frames
// that began after that touch's touchend sent: no touchend is dispatched inside
// a frame callback, so none of those is a send of the lift itself.
async function openTerminal(
  page: Page,
  baseURL: string,
  touchAction = "pan-x pan-y",
): Promise<void> {
  await page.goto(baseURL);
  await page.addScriptTag({ content: bundle });
  await page.evaluate((touchAction) => {
    const probe: Probe = {
      reports: [],
      buttons: [],
      paints: {},
      touchEndAt: 0,
      touchStartAt: 0,
      touchTarget: null,
      lifted: false,
      coastSends: 0,
      cancelledMoves: 0,
    };
    window.__probe = probe;
    const decode = (data: unknown): string => {
      if (typeof data === "string") {
        try {
          const parsed = JSON.parse(data) as { data?: unknown };
          return typeof parsed.data === "string" ? parsed.data : "";
        } catch {
          return data;
        }
      }
      const bytes =
        data instanceof ArrayBuffer
          ? new Uint8Array(data)
          : ArrayBuffer.isView(data)
            ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength)
            : new Uint8Array();
      return String.fromCharCode(...bytes);
    };
    let coastFrame = false;
    const raf = window.requestAnimationFrame.bind(window);
    window.requestAnimationFrame = (cb) =>
      raf((t) => {
        coastFrame = probe.lifted;
        try {
          cb(t);
        } finally {
          coastFrame = false;
        }
      });
    const send = WebSocket.prototype.send;
    WebSocket.prototype.send = function (this: WebSocket, data) {
      const now = performance.now();
      const text = decode(data);
      const reports = text.split("\x1b[<6").length - 1;
      for (const m of text.matchAll(
        new RegExp(`${String.fromCharCode(27)}\\[<0;\\d+;\\d+([Mm])`, "g"),
      )) {
        probe.buttons.push({ at: now, press: m[1] === "M" });
      }
      for (let k = 0; k < reports; k++) {
        if (coastFrame) {
          probe.coastSends++;
        }
        probe.reports.push(now);
      }
      send.call(this, data);
    };
    // The window's bubble listener runs after every element's, so it sees
    // whether any of them cancelled the move.
    window.addEventListener("touchmove", (e) => {
      if (e.defaultPrevented) {
        probe.cancelledMoves++;
      }
    });
    document.addEventListener(
      "touchstart",
      (e) => {
        probe.touchStartAt = performance.now();
        probe.touchTarget = e.target;
        probe.lifted = false;
        probe.coastSends = 0;
        // A repaint can detach the target, and then its touchend reaches it
        // alone, never the document.
        e.target?.addEventListener(
          "touchend",
          () => {
            probe.lifted = true;
            probe.touchEndAt = performance.now();
          },
          { once: true },
        );
      },
      { capture: true },
    );

    document.body.innerHTML = `<style>
      html, body { margin: 0; background: #000; color: #ddd; }
      #wrap { position: fixed; inset: 0; overflow-y: auto; touch-action: ${touchAction};
              font: 14px/17px "DejaVu Sans Mono", monospace; }
      #out { white-space: pre; position: relative; }
    </style><div id="wrap"><div id="out"></div></div>`;
    const engine: TerminalEngine = WTE.createTerminalEngine({
      output: document.getElementById("out")!,
      termWrap: document.getElementById("wrap")!,
      callbacks: {
        onMessage: () => undefined,
        onOpen: () => undefined,
        onClose: () => undefined,
        computeSize: () => engine.renderer.computeSize(),
      },
    });
    const out = document.getElementById("out")!;
    new MutationObserver(() => {
      const shown = /reports (\d+)/.exec(out.textContent)?.[1];
      if (shown !== undefined) {
        probe.paints[shown] ??= performance.now();
      }
    }).observe(out, { childList: true, subtree: true, characterData: true });
    engine.renderer.updateFontMetrics();
    engine.connection.connect();
    window.__engine = engine;
  }, touchAction);
}

interface Drag {
  fromY: number;
  toY: number;
  steps: number;
  stepMs?: number;
  /** Hold still this long before lifting, so the lift launches no fling. */
  restMs?: number;
  /** Horizontal offsets of the touch points: one finger by default. */
  fingers?: number[];
  /** Runs before the last move is sent. */
  beforeLastMove?: () => Promise<void>;
}

// Every event carries a timestamp on the drag's own clock, so the launch
// velocity and the 40 ms stopped-finger rule see the gesture as written, not
// the CDP latency of a loaded host.
async function drag(page: Page, d: Drag): Promise<void> {
  const cdp = await page.context().newCDPSession(page);
  const t0 = Date.now() / 1000;
  const stepMs = d.stepMs ?? 16;
  const points = (y: number) => (d.fingers ?? [0]).map((dx, id) => ({ x: 200 + dx, y, id }));
  const send = (type: "touchStart" | "touchMove" | "touchEnd", atMs: number, y?: number) =>
    cdp.send("Input.dispatchTouchEvent", {
      type,
      touchPoints: y === undefined ? [] : points(y),
      timestamp: t0 + atMs / 1000,
    });
  await send("touchStart", 0, d.fromY);
  for (let k = 1; k <= d.steps; k++) {
    if (k === d.steps) {
      await d.beforeLastMove?.();
    }
    await send("touchMove", k * stepMs, d.fromY + ((d.toY - d.fromY) * k) / d.steps);
    if (k < d.steps) {
      await page.waitForTimeout(stepMs);
    }
  }
  if (d.restMs !== undefined) {
    await page.waitForTimeout(d.restMs);
  }
  await send("touchEnd", d.steps * stepMs + (d.restMs ?? 4));
  await cdp.detach();
}

interface TouchPoint {
  x: number;
  y: number;
  id: number;
}

/** Two fingers at `at(0)`, moved through `at(1)` to `at(20)` 20 ms apart, then lifted. */
async function twoFingers(page: Page, at: (k: number) => TouchPoint[]): Promise<void> {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: at(0) });
  for (let k = 1; k <= 20; k++) {
    await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: at(k) });
    await page.waitForTimeout(20);
  }
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await cdp.detach();
}

// Two fingers 80 px apart spread to 280 px about a still midpoint.
const pinch = (k: number): TouchPoint[] => [
  { x: 160 - 5 * k, y: 400, id: 0 },
  { x: 240 + 5 * k, y: 400, id: 1 },
];

// The upper finger holds still while the lower one moves 100 px down.
const pinchOneStill = (k: number): TouchPoint[] => [
  { x: 200, y: 360, id: 0 },
  { x: 200, y: 440 + 5 * k, id: 1 },
];

// A vertical pair 80 px apart turns 30 degrees while its midpoint moves 10 px
// down, so both fingers travel down and the separation never changes.
const twist = (k: number): TouchPoint[] => {
  const angle = (Math.PI / 6) * (k / 20);
  const midY = 360 + k / 2;
  const dx = 40 * Math.sin(angle);
  const dy = 40 * Math.cos(angle);
  return [
    { x: 200 + dx, y: midY - dy, id: 0 },
    { x: 200 - dx, y: midY + dy, id: 1 },
  ];
};

const cellHeight = (page: Page): Promise<number> =>
  page.evaluate(() => window.__engine!.renderer.cellSize().height);

const scale = (page: Page): Promise<number> => page.evaluate(() => window.visualViewport!.scale);

const scrollTop = (page: Page): Promise<number> =>
  page.evaluate(() => document.getElementById("wrap")!.scrollTop);

/** Waits until the log has stopped growing for `quietMs`, then returns it. */
async function settledLog(file: string, quietMs = 400): Promise<string> {
  let last = readLog(file);
  for (;;) {
    await new Promise((r) => setTimeout(r, quietMs));
    const now = readLog(file);
    if (now === last) {
      return now;
    }
    last = now;
  }
}

function percentile(sorted: number[], p: number): number {
  return sorted[Math.min(sorted.length - 1, Math.floor((sorted.length * p) / 100))]!;
}

test.describe("a program tracking the mouse on the alternate screen", () => {
  let baseURL = "";
  let log = "";
  test.beforeAll(async () => {
    log = logFile();
    baseURL = await startServer(["-alt", "-mouse", "1002", "-log", log]);
  });

  test.beforeEach(async ({ page }) => {
    fs.writeFileSync(log, "");
    await openTerminal(page, baseURL);
    await page.waitForFunction(
      () =>
        window.__engine!.modes.isKnown() &&
        window.__engine!.modes.getMouseMode() === 1002 &&
        window.__engine!.renderer.boundStore().isAlt() &&
        window.__engine!.renderer.gridSize().rows > 0,
    );
  });

  test("a slow swipe up sends one wheel-down report per row of travel", async ({ page }) => {
    const h = await cellHeight(page);
    await drag(page, { fromY: 600, toY: 200, steps: 25, stepMs: 20, restMs: 150 });
    const got = await settledLog(log);
    expect(count(got, WHEEL_UP)).toBe(0);
    expect(Math.abs(count(got, WHEEL_DOWN) - 400 / h)).toBeLessThanOrEqual(1);
    expect(wheelCells(got).size).toBe(1);
  });

  test("a slow swipe down sends one wheel-up report per row of travel", async ({ page }) => {
    const h = await cellHeight(page);
    await drag(page, { fromY: 200, toY: 600, steps: 25, stepMs: 20, restMs: 150 });
    const got = await settledLog(log);
    expect(count(got, WHEEL_DOWN)).toBe(0);
    expect(Math.abs(count(got, WHEEL_UP) - 400 / h)).toBeLessThanOrEqual(1);
    expect(wheelCells(got).size).toBe(1);
  });

  test("a slow swipe in 3 px steps is still taken and reported", async ({ page }) => {
    const h = await cellHeight(page);
    await drag(page, { fromY: 600, toY: 300, steps: 100, stepMs: 16, restMs: 150 });
    const got = await settledLog(log);
    expect(count(got, WHEEL_UP)).toBe(0);
    expect(Math.abs(count(got, WHEEL_DOWN) - 300 / h)).toBeLessThanOrEqual(1);
  });

  test("a fast swipe keeps sending reports after the finger lifts, and every one arrives", async ({
    page,
  }) => {
    await drag(page, {
      fromY: 700,
      toY: 300,
      steps: 5,
      stepMs: 16,
      // At x 40, on the row's text span rather than the row past its text.
      fingers: [-160],
      // The program repaints the row under the finger while it is still down.
      beforeLastMove: () =>
        expect
          .poll(() =>
            page.evaluate(() => {
              const p = window.__probe!;
              return !(p.touchTarget as Node).isConnected;
            }),
          )
          .toBe(true),
    });
    await expect
      .poll(() => page.evaluate(() => window.__probe!.coastSends), { timeout: 3000 })
      .toBeGreaterThan(0);
    const got = await settledLog(log);
    expect(onlyWheelDownAtOneCell(got)).toBe(true);
    const sent = await page.evaluate(() => window.__probe!.reports.length);
    expect(count(got, WHEEL_DOWN)).toBe(sent);
  });

  test("a tap during a fling stops it and reaches the program as nothing", async ({ page }) => {
    const dragRows = Math.trunc(400 / (await cellHeight(page)));
    await drag(page, { fromY: 700, toY: 300, steps: 5, stepMs: 16 });
    await expect
      .poll(() => count(readLog(log), WHEEL_DOWN), { timeout: 3000 })
      .toBeGreaterThan(dragRows);
    await page.touchscreen.tap(100, 170);
    const got = await settledLog(log);
    const { reports, touchStartAt } = await page.evaluate(() => window.__probe!);
    expect(touchStartAt - reports.at(-1)!).toBeLessThan(100);
    expect(reports.filter((t) => t > touchStartAt)).toEqual([]);
    expect(got.match(new RegExp(`${ESC}\\[<0;\\d+;\\d+[Mm]`, "g"))).toBeNull();
  });

  // The press leaves the client within 100 ms of the lift, so a tap that
  // waited out a 300 ms activation delay fails here, whatever the PTY's latency.
  test("a tap reaches the program as one press and one release, sent at its lift", async ({
    page,
  }) => {
    await page.touchscreen.tap(100, 170);
    await expect.poll(() => count(readLog(log), "m"), { timeout: 3000 }).toBeGreaterThan(0);
    const got = await settledLog(log);
    expect(got.match(new RegExp(`${ESC}\\[<0;\\d+;\\d+M`, "g"))).toHaveLength(1);
    expect(got.match(new RegExp(`${ESC}\\[<0;\\d+;\\d+m`, "g"))).toHaveLength(1);
    expect(count(got, WHEEL_UP) + count(got, WHEEL_DOWN)).toBe(0);
    const { buttons, touchEndAt } = await page.evaluate(() => window.__probe!);
    expect(buttons.map((b) => b.press)).toEqual([true, false]);
    expect(touchEndAt).toBeGreaterThan(0);
    const delay = buttons[0]!.at - touchEndAt;
    expect([delay >= 0, delay < 100]).toEqual([true, true]);
  });

  // One row per step, each sent only after the program's repaint showed the
  // exact report count that step makes, so every sample pairs one report with
  // its own paint. The count runs on across this block's tests.
  test("measures the round trip from a wheel report to its repaint", async ({ page }) => {
    const h = await cellHeight(page);
    await page.waitForFunction(() =>
      /reports (\d+)/.exec(document.getElementById("out")!.textContent),
    );
    const base = await page.evaluate(() =>
      Number(/reports (\d+)/.exec(document.getElementById("out")!.textContent)![1]),
    );
    const painted = (n: number): Promise<unknown> =>
      page.waitForFunction((n) => window.__probe!.paints[String(n)] !== undefined, n);
    const cdp = await page.context().newCDPSession(page);
    const at = (y: number) => [{ x: 200, y, id: 0 }];
    const t0 = Date.now() / 1000;
    let events = 0;
    const stamp = (): number => t0 + 0.016 * events++;
    await cdp.send("Input.dispatchTouchEvent", {
      type: "touchStart",
      touchPoints: at(700),
      timestamp: stamp(),
    });
    // Chromium sends no touchmove inside its own slop, so the claim moves 40 px
    // and the repaint of its last report is waited for before the first step.
    const warm = Math.trunc(40 / h);
    await cdp.send("Input.dispatchTouchEvent", {
      type: "touchMove",
      touchPoints: at(660),
      timestamp: stamp(),
    });
    await painted(base + warm);
    expect(await page.evaluate(() => window.__probe!.reports.length)).toBe(warm);
    const rtts: number[] = [];
    for (let k = 1; k <= 30; k++) {
      const sent = warm + k - 1;
      await cdp.send("Input.dispatchTouchEvent", {
        type: "touchMove",
        touchPoints: at(660 - k * h),
        timestamp: stamp(),
      });
      await painted(base + sent + 1);
      const sample = await page.evaluate(
        ({ n, sent }) => {
          const p = window.__probe!;
          return p.reports.length === sent + 1 ? p.paints[String(n)]! - p.reports[sent]! : null;
        },
        { n: base + sent + 1, sent },
      );
      expect(sample).not.toBeNull();
      expect(sample).toBeGreaterThanOrEqual(0);
      rtts.push(sample!);
    }
    // Lifted 200 ms after the last step on the gesture's clock: no fling.
    await cdp.send("Input.dispatchTouchEvent", {
      type: "touchEnd",
      touchPoints: [],
      timestamp: stamp() + 0.2,
    });
    await cdp.detach();
    rtts.sort((a, b) => a - b);
    expect(count(await settledLog(log), WHEEL_DOWN)).toBe(warm + 30);
    const line =
      `touch round trip on loopback: n=${String(rtts.length)} ` +
      `median=${percentile(rtts, 50).toFixed(1)}ms p95=${percentile(rtts, 95).toFixed(1)}ms`;
    console.log(line);
    test.info().annotations.push({ type: "round-trip", description: line });
  });
});

test.describe("a program tracking the mouse on the normal screen", () => {
  let baseURL = "";
  let log = "";
  test.beforeAll(async () => {
    log = logFile();
    baseURL = await startServer(["-lines", "200", "-mouse", "1000", "-log", log]);
  });

  // The history has arrived and the view follows it to the bottom, so a
  // test's scrollTop baseline is not taken before the output lands.
  const settled = (page: Page): Promise<unknown> =>
    page.waitForFunction(() => {
      const wrap = document.getElementById("wrap")!;
      const range = wrap.scrollHeight - wrap.clientHeight;
      return (
        window.__engine!.modes.isKnown() &&
        window.__engine!.modes.getMouseMode() === 1000 &&
        range > 1000 &&
        range - wrap.scrollTop <= 1
      );
    });

  test.beforeEach(async ({ page }) => {
    fs.writeFileSync(log, "");
    await openTerminal(page, baseURL);
    await settled(page);
  });

  test("a one-finger swipe sends wheel reports and leaves the history still", async ({ page }) => {
    const before = await scrollTop(page);
    await drag(page, { fromY: 200, toY: 600, steps: 25, stepMs: 20, restMs: 150 });
    const got = await settledLog(log);
    expect(count(got, WHEEL_UP)).toBeGreaterThan(0);
    expect(count(got, WHEEL_DOWN)).toBe(0);
    expect(await scrollTop(page)).toBe(before);
  });

  test("a two-finger drag scrolls the history by its travel and sends nothing", async ({
    page,
  }) => {
    const before = await scrollTop(page);
    await drag(page, {
      fromY: 200,
      toY: 600,
      steps: 25,
      stepMs: 20,
      restMs: 150,
      fingers: [-40, 40],
    });
    await page.waitForTimeout(300);
    expect(Math.abs(before - (await scrollTop(page)) - 400)).toBeLessThanOrEqual(2);
    expect(await page.evaluate(() => window.__engine!.scroll.isUserScrolledUp())).toBe(true);
    expect(await settledLog(log)).toBe("");
  });

  test("a two-finger drag back to the bottom follows the output again", async ({ page }) => {
    const twoFingers = { steps: 20, stepMs: 20, restMs: 150, fingers: [-40, 40] };
    await drag(page, { fromY: 200, toY: 500, ...twoFingers });
    expect(await page.evaluate(() => window.__engine!.scroll.isUserScrolledUp())).toBe(true);
    await drag(page, { fromY: 600, toY: 200, ...twoFingers });
    await page.waitForTimeout(300);
    expect(
      await page.evaluate(() => {
        const wrap = document.getElementById("wrap")!;
        return wrap.scrollHeight - wrap.clientHeight - wrap.scrollTop;
      }),
    ).toBeLessThanOrEqual(1);
    expect(await page.evaluate(() => window.__engine!.scroll.isUserScrolledUp())).toBe(false);
    expect(await settledLog(log)).toBe("");
  });

  test("a pinch moves nothing and zooms nothing", async ({ page }) => {
    const before = await scrollTop(page);
    const zoom = await scale(page);
    await twoFingers(page, pinch);
    await page.waitForTimeout(300);
    expect(Math.abs((await scrollTop(page)) - before)).toBeLessThanOrEqual(1);
    expect(await scale(page)).toBe(zoom);
    expect(await settledLog(log)).toBe("");
  });

  // Chromium's touch emulation zooms no dispatched pinch whatever touch-action
  // says, so these assert the controller's part: it cancels none of the moves,
  // which is what would suppress the zoom.
  const leftToHost = [
    ["a pinch with one finger still", pinchOneStill],
    ["a twist with its midpoint moving down", twist],
  ] as const;
  for (const touchAction of ["pan-x pan-y", "manipulation"]) {
    for (const [gesture, at] of leftToHost) {
      test(`${gesture} is left to the host (${touchAction})`, async ({ page }) => {
        await openTerminal(page, baseURL, touchAction);
        await settled(page);
        const before = await scrollTop(page);
        await twoFingers(page, at);
        await page.waitForTimeout(300);
        expect(await page.evaluate(() => window.__probe!.cancelledMoves)).toBe(0);
        if (touchAction === "pan-x pan-y") {
          expect(Math.abs((await scrollTop(page)) - before)).toBeLessThanOrEqual(1);
          expect(await page.evaluate(() => window.__engine!.scroll.isUserScrolledUp())).toBe(false);
        }
        expect(await settledLog(log)).toBe("");
      });
    }
  }
});

test.describe("a program on the normal screen without mouse tracking", () => {
  let baseURL = "";
  test.beforeAll(async () => {
    baseURL = await startServer(["-lines", "400", "-log", logFile()]);
  });

  test("a one-finger swipe down scrolls the history natively", async ({ page }) => {
    await openTerminal(page, baseURL);
    await page.waitForFunction(() => {
      const wrap = document.getElementById("wrap")!;
      return wrap.scrollHeight - wrap.clientHeight > 2000 && window.__engine!.modes.isKnown();
    });
    const before = await scrollTop(page);
    await drag(page, { fromY: 200, toY: 600, steps: 12 });
    await page.waitForTimeout(500);
    expect(before - (await scrollTop(page))).toBeGreaterThan(200);
  });
});

/** The esbuild IIFE global `addScriptTag` injects; see `bundleEngine`. */
declare const WTE: Pick<typeof import("../src/index.js"), "createTerminalEngine">;
declare global {
  interface Window {
    __engine?: TerminalEngine;
    __probe?: Probe;
  }
}

interface Probe {
  reports: number[];
  // Each button report sent, and whether it was a press.
  buttons: { at: number; press: boolean }[];
  paints: Record<string, number>;
  touchStartAt: number;
  touchEndAt: number;
  touchTarget: EventTarget | null;
  // The last touch's touchend reached its target.
  lifted: boolean;
  // Reports sent by animation frames that began after that touchend.
  coastSends: number;
  cancelledMoves: number;
}
