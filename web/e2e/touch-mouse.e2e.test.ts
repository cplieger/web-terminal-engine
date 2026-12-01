// Touch input on a phone profile across the real stack: Chromium's touch
// emulation, the engine client, the Go test server and a program on its PTY. The
// program under mouse tracking turns on the alternate screen, DEC 1002 and SGR
// 1006, then copies every byte it receives to a log file, so the oracle is what
// the program actually read. A finger moving up reports wheel down (65), the
// direction touch terminals use (Termux TerminalView.doScroll, xterm.js
// MouseService._handleTouchScrollAsWheel). Needs a Go toolchain and Chromium.
import { test, expect, devices, type Page } from "@playwright/test";
import { spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import type { TerminalEngine } from "../src/index.js";
import { bundleEngine } from "./e2e-harness.js";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const ESC = "\x1b";

let bundle = "";
const servers: ChildProcess[] = [];

test.use({ ...devices["Pixel 7"] });

test.beforeAll(async () => {
  bundle = await bundleEngine();
});

test.afterAll(() => {
  for (const s of servers) {
    s.stdin?.end();
    s.kill();
  }
});

async function startServer(script: string): Promise<string> {
  const server = spawn("go", ["run", "./internal/e2etestserver", "/bin/sh", "-c", script], {
    cwd: repoRoot,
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

function logFile(): string {
  return path.join(fs.mkdtempSync(path.join(os.tmpdir(), "wte-touch-")), "input.log");
}

const readLog = (file: string): string =>
  fs.existsSync(file) ? fs.readFileSync(file, "latin1") : "";

const count = (haystack: string, needle: string): number => haystack.split(needle).length - 1;

async function openTerminal(page: Page, baseURL: string): Promise<void> {
  await page.goto(baseURL);
  await page.addScriptTag({ content: bundle });
  await page.evaluate(() => {
    document.body.innerHTML = `<style>
      html, body { margin: 0; background: #000; color: #ddd; }
      #wrap { position: fixed; inset: 0; overflow-y: auto; touch-action: pan-x pan-y;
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
    engine.renderer.updateFontMetrics();
    engine.connection.connect();
    window.__engine = engine;
  });
}

async function swipe(page: Page, fromY: number, toY: number, steps: number): Promise<void> {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Input.dispatchTouchEvent", {
    type: "touchStart",
    touchPoints: [{ x: 200, y: fromY }],
  });
  for (let k = 1; k <= steps; k++) {
    await cdp.send("Input.dispatchTouchEvent", {
      type: "touchMove",
      touchPoints: [{ x: 200, y: fromY + ((toY - fromY) * k) / steps }],
    });
    await page.waitForTimeout(16);
  }
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
}

test.describe("a program tracking the mouse on the alternate screen", () => {
  let baseURL = "";
  let log = "";
  test.beforeAll(async () => {
    log = logFile();
    baseURL = await startServer(
      `stty raw -echo; printf '${"\\033"}[?1049h${"\\033"}[?1002h${"\\033"}[?1006h'; ` +
        `i=0; while [ $i -lt 30 ]; do printf 'row %d\\r\\n' $i; i=$((i+1)); done; ` +
        `exec cat > '${log}'`,
    );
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

  test("a one-finger swipe up reaches the program as wheel-down reports", async ({ page }) => {
    await swipe(page, 600, 200, 12);
    await expect
      .poll(() => count(readLog(log), `${ESC}[<65;`), { timeout: 3000 })
      .toBeGreaterThan(0);
    expect(count(readLog(log), `${ESC}[<64;`)).toBe(0);
  });

  test("a one-finger swipe down reaches the program as wheel-up reports", async ({ page }) => {
    await swipe(page, 200, 600, 12);
    await expect
      .poll(() => count(readLog(log), `${ESC}[<64;`), { timeout: 3000 })
      .toBeGreaterThan(0);
    expect(count(readLog(log), `${ESC}[<65;`)).toBe(0);
  });

  test("a tap reaches the program as one press and one release", async ({ page }) => {
    await page.touchscreen.tap(100, 170);
    await expect.poll(() => count(readLog(log), "m"), { timeout: 3000 }).toBeGreaterThan(0);
    const got = readLog(log);
    expect(got.match(new RegExp(`${ESC}\\[<0;\\d+;\\d+M`, "g"))).toHaveLength(1);
    expect(got.match(new RegExp(`${ESC}\\[<0;\\d+;\\d+m`, "g"))).toHaveLength(1);
  });
});

test.describe("a program tracking the mouse on the normal screen", () => {
  let baseURL = "";
  let log = "";
  test.beforeAll(async () => {
    log = logFile();
    baseURL = await startServer(
      `stty raw -echo; i=0; while [ $i -lt 200 ]; do printf 'line %d\\r\\n' $i; i=$((i+1)); done; ` +
        `printf '${"\\033"}[?1000h${"\\033"}[?1006h'; exec cat > '${log}'`,
    );
  });

  test("a one-finger swipe reaches the program as wheel reports", async ({ page }) => {
    fs.writeFileSync(log, "");
    await openTerminal(page, baseURL);
    await page.waitForFunction(
      () => window.__engine!.modes.isKnown() && window.__engine!.modes.getMouseMode() === 1000,
    );
    await swipe(page, 200, 600, 12);
    await expect
      .poll(() => count(readLog(log), `${ESC}[<64;`), { timeout: 3000 })
      .toBeGreaterThan(0);
  });
});

test.describe("a shell-like program on the normal screen without mouse tracking", () => {
  let baseURL = "";
  test.beforeAll(async () => {
    baseURL = await startServer(
      `stty -echo; i=0; while [ $i -lt 400 ]; do echo "line $i"; i=$((i+1)); done; exec cat > /dev/null`,
    );
  });

  test("a one-finger swipe down scrolls the history natively", async ({ page }) => {
    await openTerminal(page, baseURL);
    await page.waitForFunction(() => {
      const wrap = document.getElementById("wrap")!;
      return wrap.scrollHeight - wrap.clientHeight > 2000 && window.__engine!.modes.isKnown();
    });
    const before = await page.evaluate(() => document.getElementById("wrap")!.scrollTop);
    await swipe(page, 200, 600, 12);
    await page.waitForTimeout(500);
    const after = await page.evaluate(() => document.getElementById("wrap")!.scrollTop);
    expect(before - after).toBeGreaterThan(200);
  });
});

/** The esbuild IIFE global `addScriptTag` injects; see `bundleEngine`. */
declare const WTE: Pick<typeof import("../src/index.js"), "createTerminalEngine">;
declare global {
  interface Window {
    __engine?: TerminalEngine;
  }
}
