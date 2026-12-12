import { afterEach, beforeEach, describe, expect, it, type MockInstance, vi } from "vitest";
import { createConnection } from "./connection.js";
import { bracketTextForPaste } from "./keyboard.js";
import { createModeState, POWER_ON_MODES } from "./modes.js";
import { LineStore } from "./store.js";
import { createTerminalEngine, type TerminalEngineOptions } from "./terminal.js";
import {
  appendTerminalElements,
  createEngineFixture,
  type EngineFixture,
  noopCallbacks,
} from "./test-helpers/engine-fixture.js";
import type { ScreenMessage, ScrollMessage, ServerMessage, WireRun } from "./types.js";
import { WIRE_PROTOCOL_VERSION } from "./wire-compatibility.js";

// Spies that call through: the rollback cases make `createConnection` throw and
// reach the mode state a failed build made through `createModeState`'s results.
vi.mock("./connection.js", { spy: true });
vi.mock("./modes.js", { spy: true });

interface MockWS {
  url: string;
  binaryType: string;
  readyState: number;
  closeArgs: unknown[][];
  sent: unknown[];
  listeners: Map<string, ((ev: unknown) => void)[]>;
  send: (data: unknown) => void;
  close: (...args: unknown[]) => void;
  addEventListener: (
    type: string,
    handler: (ev: unknown) => void,
    opts?: { signal?: AbortSignal },
  ) => void;
  fireOpen: () => void;
  fireMessage: (data: ArrayBuffer | Blob) => void;
  fireClose: (code: number) => void;
}

const sockets: MockWS[] = [];

function makeMockWebSocket(): typeof WebSocket {
  const ctor = function (url: string): MockWS {
    const sock: MockWS = {
      url,
      binaryType: "blob",
      readyState: 0,
      closeArgs: [],
      sent: [],
      listeners: new Map(),
      send(this: MockWS, data: unknown) {
        this.sent.push(data);
      },
      close(this: MockWS, ...args: unknown[]) {
        this.readyState = 3;
        this.closeArgs.push(args);
      },
      addEventListener(
        this: MockWS,
        type: string,
        handler: (ev: unknown) => void,
        opts?: { signal?: AbortSignal },
      ) {
        const list = this.listeners.get(type) ?? [];
        this.listeners.set(type, list);
        list.push(handler);
        opts?.signal?.addEventListener("abort", () => {
          const idx = list.indexOf(handler);
          if (idx >= 0) {
            list.splice(idx, 1);
          }
        });
      },
      fireOpen(this: MockWS) {
        this.readyState = 1;
        for (const fn of [...(this.listeners.get("open") ?? [])]) {
          fn({});
        }
      },
      fireMessage(this: MockWS, data: ArrayBuffer | Blob) {
        for (const fn of [...(this.listeners.get("message") ?? [])]) {
          fn({ data });
        }
      },
      fireClose(this: MockWS, code: number) {
        this.readyState = 3;
        for (const fn of [...(this.listeners.get("close") ?? [])]) {
          fn({ code, reason: "" });
        }
      },
    };
    Object.setPrototypeOf(sock, Mock.prototype);
    sockets.push(sock);
    return sock;
  } as unknown as typeof WebSocket;
  class Mock {}
  ctor.prototype = Mock.prototype as unknown as WebSocket;
  return ctor;
}

function latest(): MockWS {
  const sock = sockets[sockets.length - 1];
  if (sock === undefined) {
    throw new Error("no socket was created");
  }
  return sock;
}

/** Control messages the socket was asked to send, from either encoding. */
function controls(sock: MockWS): Record<string, unknown>[] {
  const out: Record<string, unknown>[] = [];
  for (const a of sock.sent) {
    if (typeof a === "string") {
      out.push(JSON.parse(a) as Record<string, unknown>);
    } else if (a instanceof Uint8Array && a.length > 0 && a[0] === 0x00) {
      out.push(JSON.parse(new TextDecoder().decode(a.subarray(1))) as Record<string, unknown>);
    }
  }
  return out;
}

function controlsOfType(sock: MockWS, type: string): Record<string, unknown>[] {
  return controls(sock).filter((m) => m["type"] === type);
}

/** PTY input frames; input is always an ArrayBuffer. */
function inputFrames(sock: MockWS): ArrayBuffer[] {
  return sock.sent.filter((a): a is ArrayBuffer => a instanceof ArrayBuffer);
}

/** A 35-byte resumeAck as `wire_binary.go` writes it: the form with the version byte and the flags. */
function resumeAckFrame(
  opts: {
    received?: number;
    serverEpoch?: number;
    committed?: number;
    oldestIndex?: number;
    paging?: boolean;
    /** The server's capability bits beside paging (ackFlags bit3 is `ephemeralInput`). */
    flags?: number;
    /** The server's declared wire revision (default this client's). */
    wireVersion?: number;
  } = {},
): ArrayBuffer {
  const buf = new ArrayBuffer(35);
  const v = new DataView(buf);
  v.setUint8(0, 2);
  v.setBigUint64(1, BigInt(opts.received ?? 0), true);
  v.setBigUint64(9, BigInt(opts.serverEpoch ?? 0), true);
  v.setBigUint64(17, BigInt(opts.committed ?? 0), true);
  v.setBigUint64(25, BigInt(opts.oldestIndex ?? 0), true);
  v.setUint8(33, opts.wireVersion ?? WIRE_PROTOCOL_VERSION);
  v.setUint8(34, (opts.paging === true ? 2 : 0) | (opts.flags ?? 0));
  return buf;
}

/** MSG_SCREEN with `rowCount` changed rows, each one run holding one ASCII `glyph` (default "x"). */
function screenFrame(rowCount: number, glyph = 0x78): ArrayBuffer {
  const rowBytes = 2 + 2 + (2 + 1 + 4 + 4 + 2 + 4 + 2);
  const buf = new ArrayBuffer(27 + rowCount * rowBytes);
  const v = new DataView(buf);
  v.setUint8(0, 0);
  v.setBigUint64(1, 0n, true);
  v.setBigUint64(9, 0n, true);
  v.setUint16(17, 0, true);
  v.setUint16(19, 0, true);
  v.setUint16(21, rowCount, true);
  v.setUint16(23, rowCount, true);
  v.setUint8(25, 0);
  v.setUint8(26, 1);
  let off = 27;
  for (let i = 0; i < rowCount; i++) {
    v.setUint16(off, i, true);
    v.setUint16(off + 2, 1, true);
    v.setUint16(off + 4, 1, true);
    v.setUint8(off + 6, glyph);
    v.setInt32(off + 7, -1, true);
    v.setInt32(off + 11, -1, true);
    v.setUint16(off + 15, 0, true);
    v.setInt32(off + 17, -1, true);
    v.setUint16(off + 21, 0, true);
    off += rowBytes;
  }
  return buf;
}

/** MSG_SCROLL of `count` history lines from `firstIndex`, each one run holding "h". */
function scrollFrame(firstIndex: number, count: number): ArrayBuffer {
  const lineBytes = 2 + (2 + 1 + 4 + 4 + 2 + 4 + 2);
  const buf = new ArrayBuffer(19 + count * lineBytes);
  const v = new DataView(buf);
  v.setUint8(0, 1);
  v.setBigUint64(1, 0n, true);
  v.setBigUint64(9, BigInt(firstIndex), true);
  v.setUint16(17, count, true);
  let off = 19;
  for (let i = 0; i < count; i++) {
    v.setUint16(off, 1, true);
    v.setUint16(off + 2, 1, true);
    v.setUint8(off + 4, 0x68);
    v.setInt32(off + 5, -1, true);
    v.setInt32(off + 9, -1, true);
    v.setUint16(off + 13, 0, true);
    v.setInt32(off + 15, -1, true);
    v.setUint16(off + 19, 0, true);
    off += lineBytes;
  }
  return buf;
}

// The modes frame flag for SGR 1006 (wire_binary.go).
const MODES_MOUSE_SGR = 4;

/** MSG_MODES with the given flags byte, mouse mode and input ack, and no kitty flags. */
function modesFrame(flags: number, mouseMode = 0, inputAck = 0): ArrayBuffer {
  const buf = new ArrayBuffer(13);
  const v = new DataView(buf);
  v.setUint8(0, 3);
  v.setBigUint64(1, BigInt(inputAck), true);
  v.setUint8(9, flags);
  v.setUint16(10, mouseMode, true);
  v.setUint8(12, 0);
  return buf;
}

/** A rows-less MSG_SCREEN at `base` carrying ED3 and an input ack. */
function clearingScreenFrame(base: number, inputAck: number): ArrayBuffer {
  const buf = new ArrayBuffer(27);
  const v = new DataView(buf);
  v.setUint8(0, 0);
  v.setBigUint64(1, BigInt(inputAck), true);
  v.setBigUint64(9, BigInt(base), true);
  v.setUint8(26, 16); // cursorFlags bit4: ED3
  return buf;
}

/** MSG_GRID announcing a `cols` x `rows` server screen. */
function gridFrame(cols: number, rows: number): ArrayBuffer {
  const buf = new ArrayBuffer(13);
  const v = new DataView(buf);
  v.setUint8(0, 8);
  v.setBigUint64(1, 0n, true);
  v.setUint16(9, cols, true);
  v.setUint16(11, rows, true);
  return buf;
}

/** A decoded screen message of `rowCount` rows, for the renderer's own entry point. */
function screenMessage(rowCount: number): ScreenMessage {
  const row: WireRun[] = [{ t: "x", f: -1, b: -1, a: 0, uc: -1 }];
  return {
    type: "screen",
    base: 0,
    rows: Array.from({ length: rowCount }, () => row),
    cursor: [0, 0],
    changed: Array.from({ length: rowCount }, (_, i) => i),
    cursorHidden: true,
    cursorStyle: 0,
    cursorBlink: true,
  };
}

/** A decoded scroll message of `count` history lines from index 0, each one "h" run. */
function scrollMessage(count: number): ScrollMessage {
  const line: WireRun[] = [{ t: "h", f: -1, b: -1, a: 0, uc: -1 }];
  return { type: "scroll", firstIndex: 0, lines: Array.from({ length: count }, () => line) };
}

/** Two frames deep: the first callback can run in the frame the flush was queued in. */
async function nextFrames(): Promise<void> {
  await new Promise<void>((resolve) => {
    requestAnimationFrame(() => {
      requestAnimationFrame(() => {
        resolve();
      });
    });
  });
}

function rows(output: HTMLElement): number {
  return output.querySelectorAll(".term-row").length;
}

function rowTexts(output: HTMLElement): string[] {
  return [...output.querySelectorAll(".term-row")].map((el) => el.textContent ?? "");
}

/** A managed session on `fx`, open and acked, so content frames are admitted. */
function openSession(
  fx: EngineFixture,
  id: string,
  ack: Parameters<typeof resumeAckFrame>[0] = {},
): MockWS {
  fx.engine.connection.setSession(id);
  const sock = latest();
  sock.fireOpen();
  sock.fireMessage(resumeAckFrame(ack));
  return sock;
}

function mouseEvent(type: string, el: HTMLElement, init: MouseEventInit = {}): MouseEvent {
  const r = el.getBoundingClientRect();
  return new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    clientX: r.left + 4,
    clientY: r.bottom - 4,
    button: 0,
    buttons: 1,
    detail: 1,
    ...init,
  });
}

beforeEach(() => {
  sockets.length = 0;
  vi.stubGlobal("WebSocket", makeMockWebSocket());
});

describe("the reverse-video class follows the mode state", () => {
  it("drops on a session switch, before the next session's modes frame", () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "reverse-on");
    sock.fireMessage(modesFrame(32)); // DECSCNM on
    expect(fx.termWrap.classList.contains("term-reverse-video")).toBe(true);

    fx.engine.connection.setSession("reverse-off");

    expect(fx.engine.modes.isReverseVideo()).toBe(false);
    expect(fx.termWrap.classList.contains("term-reverse-video")).toBe(false);
  });
});

describe("the server's grid reaches the renderer", () => {
  it("routes a grid frame, so gridSize answers the server's columns", () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "grid");
    sock.fireMessage(screenFrame(4));
    const grid = new ArrayBuffer(13);
    const v = new DataView(grid);
    v.setUint8(0, 8); // MSG_GRID
    v.setUint16(9, 40, true);
    v.setUint16(11, 4, true);
    sock.fireMessage(grid);

    expect(fx.engine.renderer.gridSize().cols).toBe(40);
  });
});

describe("two engines on one page", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("a screen frame on each engine paints its own output and touches nothing of the other's", async () => {
    // Both engines paint the SAME absolute rows: a row map or a render queue
    // shared at module scope would hand B's frame A's elements, so A's rows
    // would change glyph and B's output would stay empty.
    vi.useRealTimers();
    const a = createEngineFixture();
    const b = createEngineFixture();
    const sockA = openSession(a, "a");
    const sockB = openSession(b, "b");

    sockA.fireMessage(screenFrame(3, 0x61)); // "a"
    await nextFrames();
    expect(rowTexts(a.output)).toEqual(["a", "a", "a"]);
    expect(rows(b.output)).toBe(0);
    expect(b.engine.renderer.getHighestIndex()).toBe(-1);

    sockB.fireMessage(screenFrame(2, 0x62)); // "b"
    await nextFrames();
    expect(rowTexts(b.output)).toEqual(["b", "b"]);
    expect(rowTexts(a.output)).toEqual(["a", "a", "a"]);
    expect(a.engine.renderer.getHighestIndex()).toBe(2);
    expect(b.engine.renderer.getHighestIndex()).toBe(1);
  });

  it("a frame on A leaves B's row backlog for B to build", async () => {
    // A backlog past the per-frame budget is the one state a flush drains from
    // its QUEUE rather than its store, so a queue shared at module scope would
    // let A's flush consume B's owed rows: B's count drops to zero and the rows
    // are never built.
    vi.useRealTimers();
    const a = createEngineFixture();
    const b = createEngineFixture();

    b.engine.renderer.handleScroll(scrollMessage(400));
    a.engine.renderer.handleScreen(screenMessage(1));
    await nextFrames();
    await nextFrames();

    expect(rows(b.output)).toBe(400);
    expect(b.engine.renderer.pendingRowCount()).toBe(0);
    expect(rows(a.output)).toBe(1);
  });

  it("a modes frame decoded on A leaves B's mode state at power-on", () => {
    const a = createEngineFixture();
    const b = createEngineFixture();
    const sock = openSession(a, "a");

    sock.fireMessage(modesFrame(1)); // bracketed paste on

    expect(a.engine.modes.isBracketedPaste()).toBe(true);
    expect(b.engine.modes.isBracketedPaste()).toBe(false);
    expect(bracketTextForPaste("x", a.engine.modes)).toBe("\x1b[200~x\x1b[201~");
    expect(bracketTextForPaste("x", b.engine.modes)).toBe("x");
  });

  it("a mousedown on A's terminal reports through A's connection only", async () => {
    vi.useRealTimers();
    const a = createEngineFixture();
    const b = createEngineFixture();
    for (const fx of [a, b]) {
      fx.termWrap.style.width = "400px";
      fx.termWrap.style.height = "100px";
      fx.engine.renderer.handleScreen(screenMessage(3));
      fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000, mouseSGR: true });
      fx.engine.modes.setKnown(true); // as the socket's modes frame would
    }
    await nextFrames();
    const sentA = vi.spyOn(a.engine.connection, "sendEphemeral");
    const sentB = vi.spyOn(b.engine.connection, "sendEphemeral");

    a.termWrap.dispatchEvent(mouseEvent("mousedown", a.termWrap));

    expect(sentA).toHaveBeenCalledTimes(1);
    expect(sentA.mock.calls[0]![0]).toBe("\x1b[<0;1;3M"); // left press at cell (1,3), the grid's bottom-left
    expect(sentB).not.toHaveBeenCalled();
  });

  it("managed sessions open one socket each, and closing A's reaches A's onClose only", () => {
    const closedA = vi.fn();
    const closedB = vi.fn();
    const a = createEngineFixture({ callbacks: { onClose: closedA } });
    const b = createEngineFixture({ callbacks: { onClose: closedB } });

    a.engine.connection.setSession("a");
    b.engine.connection.setSession("b");

    expect(sockets).toHaveLength(2);
    expect(new URL(sockets[0]!.url).searchParams.get("session")).toBe("a");
    expect(new URL(sockets[1]!.url).searchParams.get("session")).toBe("b");

    sockets[0]!.fireOpen();
    sockets[1]!.fireOpen();
    sockets[0]!.fireClose(1006);

    expect(closedA).toHaveBeenCalledTimes(1);
    expect(closedB).not.toHaveBeenCalled();
  });

  it("unmanaged engines under distinct sessionIdKeys mint distinct ids on the same bare URL", () => {
    sessionStorage.clear();
    const a = createEngineFixture({ sessionIdKey: "k1" });
    const b = createEngineFixture({ sessionIdKey: "k2" });

    a.engine.connection.connect();
    b.engine.connection.connect();
    const [sockA, sockB] = [sockets[0]!, sockets[1]!];
    sockA.fireOpen();
    sockB.fireOpen();

    expect(sockA.url).toBe(sockB.url);
    expect(sockA.url).not.toContain("session=");
    const resumeA = controls(sockA).find((c) => c["type"] === "resume")!;
    const resumeB = controls(sockB).find((c) => c["type"] === "resume")!;
    expect(resumeA["type"]).toBe("resume");
    expect(resumeB["type"]).toBe("resume");
    expect(resumeA["sessionId"]).not.toBe(resumeB["sessionId"]);
    expect(String(resumeA["sessionId"]).split("#")[0]).toBe(sessionStorage.getItem("k1"));
    expect(String(resumeB["sessionId"]).split("#")[0]).toBe(sessionStorage.getItem("k2"));
  });
});

describe("a session's server epoch travels with its store", () => {
  // Split view: two engines (panes) show one session's store in turn, and each
  // connection keeps resume state for every session it ever showed.
  function splitView(): {
    a: EngineFixture;
    b: EngineFixture;
    s: LineStore;
    restartsA: ReturnType<typeof vi.fn>;
    restartsB: ReturnType<typeof vi.fn>;
  } {
    const restartsA = vi.fn();
    const restartsB = vi.fn();
    const a = createEngineFixture({ callbacks: { onServerRestart: restartsA } });
    const b = createEngineFixture({ callbacks: { onServerRestart: restartsB } });
    const s = new LineStore();
    // A shows s under process 1, then moves on to another session.
    a.engine.renderer.bind(s);
    openSession(a, "s", { serverEpoch: 1 }).fireMessage(scrollFrame(0, 2));
    a.engine.renderer.bind(new LineStore());
    openSession(a, "t", { serverEpoch: 1 });
    // The server restarts as process 2, and B shows s.
    b.engine.renderer.bind(s);
    openSession(b, "s", { serverEpoch: 2 }).fireMessage(scrollFrame(0, 3));
    return { a, b, s, restartsA, restartsB };
  }

  it("detects the restart in an engine that never saw the session", () => {
    const { s, restartsB } = splitView();

    expect(restartsB).toHaveBeenCalledTimes(1);
    expect(s.highestIndex()).toBe(2);
  });

  it("keeps the newer process's content when the store moves back to an engine that saw the older one", () => {
    const { a, b, s, restartsA } = splitView();
    b.engine.renderer.bind(new LineStore());
    b.engine.connection.forgetSession("s");

    a.engine.renderer.bind(s);
    openSession(a, "s", { serverEpoch: 2 });

    expect(restartsA).not.toHaveBeenCalled();
    expect(s.highestIndex()).toBe(2);
    expect(s.getLine(2)?.[0]?.t).toBe("h");
  });

  it("drops input typed at restored content once the server turns out to have restarted", () => {
    const { s } = splitView();
    const restored = LineStore.fromSnapshot(s.snapshot());
    const restarts = vi.fn();
    const c = createEngineFixture({ callbacks: { onServerRestart: restarts } });
    c.engine.renderer.bind(restored!);
    c.engine.connection.setSession("s");
    const sock = latest();
    c.engine.connection.sendBinary(new Uint8Array([120]));
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ serverEpoch: 3 }));

    expect(inputFrames(sock)).toEqual([]);
    expect(restarts).toHaveBeenCalledTimes(1);
  });

  it("files a save under the process the content came from, whichever engine learned it", () => {
    const { s } = splitView();

    expect(s.snapshot()?.serverEpoch).toBe(2);
  });
});

describe("the grid a modes subscriber reads is this attachment's", () => {
  /** Session "a" on a 97x24 screen, then a switch to "b"; returns b's socket, acked. */
  function switchFromWideSession(fx: EngineFixture): MockWS {
    const a = openSession(fx, "a");
    a.fireMessage(gridFrame(97, 24));
    a.fireMessage(modesFrame(0));
    a.fireMessage(screenFrame(24));
    fx.engine.connection.setSession("b");
    const b = latest();
    b.fireOpen();
    b.fireMessage(resumeAckFrame());
    return b;
  }

  it("is the new session's columns and rows when its modes become known", () => {
    const fx = createEngineFixture();
    const b = switchFromWideSession(fx);
    const seen: { cols: number; rows: number }[] = [];
    fx.engine.modes.subscribe(() => {
      if (fx.engine.modes.isKnown()) {
        seen.push(fx.engine.renderer.gridSize());
      }
    });
    b.fireMessage(gridFrame(40, 10));
    b.fireMessage(modesFrame(0));

    expect(seen).toEqual([{ cols: 40, rows: 10 }]);
  });

  it("is the measured fallback, not the previous session's, until the new grid frame comes", () => {
    const fx = createEngineFixture();
    const b = switchFromWideSession(fx);
    b.fireMessage(modesFrame(0));

    expect(fx.engine.renderer.gridSize().cols).toBe(fx.engine.renderer.computeSize().cols);
    expect(fx.engine.renderer.gridSize().cols).not.toBe(97);
  });
});

describe("--char-w", () => {
  it("is written on the terminal element, not on the document root", () => {
    const fx = createEngineFixture();
    fx.engine.renderer.updateFontMetrics();

    expect(fx.termWrap.style.getPropertyValue("--char-w")).toMatch(/^\d+(\.\d+)?px$/);
    expect(document.documentElement.style.getPropertyValue("--char-w")).toBe("");
  });
});

describe("injected collaborators are read at call time", () => {
  it("a spy installed on the scroll controller after construction sees the next paint", async () => {
    const fx = createEngineFixture();
    const read = vi.spyOn(fx.engine.scroll, "currentScrollTop");

    fx.engine.renderer.handleScreen(screenMessage(2));
    await nextFrames();

    expect(read).toHaveBeenCalled();
  });
});

describe("what the engine wires between its parts", () => {
  /** A 100px viewport over 1000px of content, so a scrollTop write is a real scroll. */
  function makeScrollable(fx: EngineFixture): void {
    fx.termWrap.style.height = "100px";
    fx.termWrap.style.overflowY = "auto";
    fx.output.style.height = "1000px";
  }

  it("a screen frame reaches the consumer's onMessage after the renderer has taken it", () => {
    const highestWhenSeen: number[] = [];
    const fx = createEngineFixture({
      callbacks: {
        onMessage: (msg) => {
          if (msg.type === "screen") {
            highestWhenSeen.push(fx.engine.renderer.getHighestIndex());
          }
        },
      },
    });
    const sock = openSession(fx, "s");

    sock.fireMessage(screenFrame(3));

    expect(highestWhenSeen).toEqual([2]);
  });

  it("a scroll frame from the socket paints history rows", async () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "s");

    sock.fireMessage(scrollFrame(0, 2));
    await nextFrames();

    expect(rowTexts(fx.output)).toEqual(["h", "h"]);
  });

  it("a supersede frame from the socket removes the rows below it", async () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "s");
    sock.fireMessage(scrollFrame(0, 3));
    await nextFrames();

    const supersede = new ArrayBuffer(19);
    const v = new DataView(supersede);
    v.setUint8(0, 11); // MSG_SUPERSEDE, no points
    v.setBigUint64(9, 2n, true); // below
    sock.fireMessage(supersede);
    await nextFrames();

    expect(
      [...fx.output.querySelectorAll<HTMLElement>(".term-row")].map((el) => el.dataset["abs"]),
    ).toEqual(["2"]);
  });

  it("a supersede frame is applied to the renderer once and still reaches onMessage", () => {
    const seen: string[] = [];
    const fx = createEngineFixture({
      callbacks: {
        onMessage: (msg) => {
          seen.push(msg.type);
        },
      },
    });
    const applied = vi.spyOn(fx.engine.renderer, "handleSupersede");
    const sock = openSession(fx, "s");

    const supersede = new ArrayBuffer(19);
    const v = new DataView(supersede);
    v.setUint8(0, 11); // MSG_SUPERSEDE, no points
    v.setBigUint64(9, 5n, true); // below
    sock.fireMessage(supersede);

    expect(applied).toHaveBeenCalledTimes(1);
    expect(applied.mock.calls[0]?.[0]).toMatchObject({ type: "supersede", below: 5, points: [] });
    expect(seen.filter((t) => t === "supersede")).toEqual(["supersede"]);
  });

  it("wsPath names the socket endpoint", () => {
    const fx = createEngineFixture({ wsPath: "/pane/ws" });

    fx.engine.connection.connect();

    expect(new URL(latest().url).pathname).toBe("/pane/ws");
  });

  it("a user scroll away from the bottom reaches onUserScrollChange", () => {
    const changes: boolean[] = [];
    const fx = createEngineFixture({
      onUserScrollChange: (scrolledUp) => {
        changes.push(scrolledUp);
      },
    });
    makeScrollable(fx);

    fx.termWrap.scrollTop = 900;
    fx.termWrap.dispatchEvent(new Event("scroll"));
    fx.termWrap.scrollTop = 500;
    fx.termWrap.dispatchEvent(new Event("scroll"));
    fx.termWrap.scrollTop = 900;
    fx.termWrap.dispatchEvent(new Event("scroll"));

    expect(changes).toEqual([true, false]);
    expect(fx.engine.scroll.isUserScrolledUp()).toBe(false);
  });

  it("a scroll event on the terminal element reaches the renderer's scroll handler", () => {
    const fx = createEngineFixture();
    makeScrollable(fx);
    const handled = vi.spyOn(fx.engine.renderer, "handleScrollPosition");

    fx.termWrap.scrollTop = 500;
    fx.termWrap.dispatchEvent(new Event("scroll"));

    expect(handled).toHaveBeenCalledTimes(1);
  });
});

describe("dispose()", () => {
  it("releases every listener, timer, frame and the socket it holds", () => {
    let frameId = 0;
    const raf = vi.spyOn(globalThis, "requestAnimationFrame").mockImplementation(() => ++frameId);
    const caf = vi.spyOn(globalThis, "cancelAnimationFrame").mockImplementation(() => undefined);
    const setIv = vi.spyOn(globalThis, "setInterval");
    const clearIv = vi.spyOn(globalThis, "clearInterval");
    const removeDoc = vi.spyOn(document, "removeEventListener");
    const fx = createEngineFixture();
    const sock = openSession(fx, "s");
    sock.fireMessage(screenFrame(3));
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1003, mouseSGR: true });
    // Mode 1003 reports buttonless motion, so this arms the coalescing frame.
    fx.termWrap.dispatchEvent(mouseEvent("mousemove", fx.termWrap, { buttons: 0 }));
    expect(raf).toHaveBeenCalledTimes(2);
    expect(setIv).toHaveBeenCalledTimes(2); // the blink interval and the heartbeat

    fx.engine.dispose();

    const requested = raf.mock.results.map((r) => r.value as number);
    const cancelled = caf.mock.calls.map((c) => c[0]);
    expect(cancelled).toEqual(expect.arrayContaining(requested));
    const started = setIv.mock.results.map((r) => r.value as unknown);
    const cleared = clearIv.mock.calls.map((c) => c[0]);
    expect(cleared).toEqual(expect.arrayContaining(started));
    expect(removeDoc.mock.calls.map((c) => c[0])).toContain("visibilitychange");
    expect(sock.closeArgs[0]).toEqual([1000]);
  });

  it("clears the DOM it wrote and leaves the elements inert", async () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "s");
    fx.engine.renderer.updateFontMetrics();
    sock.fireMessage(screenFrame(3));
    sock.fireMessage(modesFrame(32)); // DECSCNM on
    await nextFrames();
    expect(rows(fx.output)).toBe(3);
    expect(fx.termWrap.classList.contains("term-reverse-video")).toBe(true);
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000, mouseSGR: true });
    const sentBefore = sock.sent.length;

    fx.engine.dispose();

    expect(fx.output.childElementCount).toBe(0);
    expect(fx.termWrap.style.getPropertyValue("--char-w")).toBe("");
    expect(fx.termWrap.classList.contains("cursor-blink-off")).toBe(false);
    expect(fx.termWrap.classList.contains("term-reverse-video")).toBe(false);
    fx.termWrap.scrollTop = 40;
    fx.termWrap.dispatchEvent(new Event("scroll"));
    fx.termWrap.dispatchEvent(mouseEvent("mousedown", fx.termWrap));
    await nextFrames();
    expect(fx.engine.scroll.isUserScrolledUp()).toBe(false);
    expect(sock.sent).toHaveLength(sentBefore);
    expect(fx.output.childElementCount).toBe(0);
  });

  it("is idempotent, and the post-dispose mutators return without effect", () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "s");
    const sent = vi.spyOn(fx.engine.connection, "sendEphemeral");
    fx.engine.dispose();
    const closes = sock.closeArgs.length;

    fx.engine.dispose();
    fx.engine.scroll.restoreView({ top: 40, following: false });
    fx.engine.mouse.resyncGesture();
    fx.engine.mouse.disarmGesture();
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, bracketedPaste: true });
    fx.engine.connection.connect();
    fx.engine.connection.setSession("t");

    expect(sock.closeArgs).toHaveLength(closes);
    expect(fx.termWrap.scrollTop).toBe(0);
    expect(fx.engine.scroll.isUserScrolledUp()).toBe(false);
    expect(sent).not.toHaveBeenCalled();
    expect(fx.engine.modes.isBracketedPaste()).toBe(false);
    expect(sockets).toHaveLength(1);
  });

  it("answers the typed empty value from every non-void method", () => {
    const fx = createEngineFixture({ maxLines: 500 });
    const sock = openSession(fx, "s", { serverEpoch: 7, committed: 10, oldestIndex: 2 });
    sock.fireMessage(screenFrame(3));
    sock.fireMessage(modesFrame(0));
    expect(fx.engine.modes.isBracketedPaste()).toBe(false);
    fx.engine.dispose();
    const { renderer, scroll, connection, modes } = fx.engine;

    expect(renderer.getHighestIndex()).toBe(-1);
    expect(renderer.getReplayBoundary()).toBe(-1);
    expect(renderer.lastBrowseActivityMs()).toBe(0);
    expect(renderer.browseCacheSize()).toBe(0);
    expect(renderer.pendingRowCount()).toBe(0);
    expect(renderer.replayMaxForResume()).toBe(5000);
    expect(renderer.captureViewMemory()).toBeNull();
    expect(renderer.pendingRestoreAbs()).toBeNull();
    expect(renderer.computeSize()).toEqual({ cols: 0, rows: 0 });
    expect(renderer.gridSize()).toEqual({ cols: 0, rows: 0 });
    expect(renderer.cellSize()).toEqual({ width: 0, height: 0 });
    expect(renderer.getCursorPx()).toEqual({ left: 0, top: 0, cellH: 0 });
    expect(scroll.isUserScrolledUp()).toBe(false);
    expect(scroll.currentScrollTop()).toBe(0);
    expect(connection.sendBinary(new Uint8Array([65]))).toBe(false);
    expect(connection.sendEphemeral("x")).toBe(false);
    expect(connection.requestHistory(0, 10)).toBe(false);
    expect(connection.historyBudget()).toBe(0);
    expect(connection.cancelPendingInput()).toBe(false);
    expect(connection.pendingInputBytes()).toBe(0);
    expect(connection.lastAnnouncedSize()).toBeNull();
    expect(
      renderer.applyResumeTransition({
        serverEpoch: 9,
        committed: null,
        serverOldest: null,
        paging: false,
        sentHaveThrough: -1,
        sentReplayMax: null,
      }),
    ).toBe(false);
    expect(connection.currentSessionId()).toBe("");
    expect(modes.snapshot()).toEqual(POWER_ON_MODES);
  });

  it("mints a detached store on every boundStore() call", () => {
    const fx = createEngineFixture();
    fx.engine.renderer.handleScreen(screenMessage(3));
    fx.engine.dispose();

    const first = fx.engine.renderer.boundStore();
    first.applyScreen(screenMessage(2));
    const second = fx.engine.renderer.boundStore();

    expect(second).not.toBe(first);
    expect(first.highestIndex()).toBe(1);
    expect(second.highestIndex()).toBe(-1);
    expect(fx.engine.renderer.getHighestIndex()).toBe(-1);
  });
});

describe("construction rollback", () => {
  const injected = new Error("injected");
  let termWrap: HTMLDivElement;
  let output: HTMLDivElement;
  let addWrap: MockInstance<HTMLElement["addEventListener"]>;
  let removeWrap: MockInstance<HTMLElement["removeEventListener"]>;
  let addDoc: MockInstance<Document["addEventListener"]>;
  let removeDoc: MockInstance<Document["removeEventListener"]>;
  let setIv: MockInstance<typeof setInterval>;
  let clearIv: MockInstance<typeof clearInterval>;
  let raf: MockInstance<typeof requestAnimationFrame>;
  let caf: MockInstance<typeof cancelAnimationFrame>;

  beforeEach(() => {
    ({ termWrap, output } = appendTerminalElements());
    addWrap = vi.spyOn(termWrap, "addEventListener");
    removeWrap = vi.spyOn(termWrap, "removeEventListener");
    addDoc = vi.spyOn(document, "addEventListener");
    removeDoc = vi.spyOn(document, "removeEventListener");
    setIv = vi.spyOn(globalThis, "setInterval");
    clearIv = vi.spyOn(globalThis, "clearInterval");
    raf = vi.spyOn(globalThis, "requestAnimationFrame");
    caf = vi.spyOn(globalThis, "cancelAnimationFrame");
  });

  afterEach(() => {
    termWrap.remove();
  });

  // The scroll controller's own listeners on the container, in order.
  const SCROLL_LISTENERS = ["scroll", "wheel", "keydown", "touchstart", "touchmove", "pointerdown"];

  function build(
    opts: TerminalEngineOptions = { output, termWrap, callbacks: noopCallbacks() },
  ): unknown {
    try {
      createTerminalEngine(opts);
    } catch (err) {
      return err;
    }
    throw new Error("createTerminalEngine did not throw");
  }

  /** Every acquisition the spies saw succeed has a matching release. */
  function expectEverythingReleased(): void {
    const added = addWrap.mock.calls.map((c) => c[0]);
    const removed = removeWrap.mock.calls.map((c) => c[0]);
    expect(removed).toEqual(expect.arrayContaining(added));
    const addedDoc = addDoc.mock.calls.map((c) => c[0]).filter((t) => t === "visibilitychange");
    const removedDoc = removeDoc.mock.calls.map((c) => c[0]);
    expect(removedDoc).toEqual(expect.arrayContaining(addedDoc));
    const started = setIv.mock.results.map((r) => r.value as unknown);
    const cleared = clearIv.mock.calls.map((c) => c[0]);
    expect(cleared).toEqual(expect.arrayContaining(started));
    const requested = raf.mock.results.map((r) => r.value as unknown);
    const cancelled = caf.mock.calls.map((c) => c[0]);
    expect(cancelled).toEqual(expect.arrayContaining(requested));
    expect(output.childElementCount).toBe(0);
    expect(termWrap.style.getPropertyValue("--char-w")).toBe("");
  }

  it("a renderer that cannot register its visibility listener leaves no scroll listener behind and disposes the mode state", () => {
    addDoc.mockImplementation((...args: unknown[]) => {
      if (args[0] === "visibilitychange") {
        throw injected;
      }
      return (EventTarget.prototype.addEventListener as (...a: unknown[]) => void).apply(
        document,
        args,
      );
    });

    const caught = build({
      output,
      termWrap,
      callbacks: noopCallbacks(),
      initialModes: { ...POWER_ON_MODES, bracketedPaste: true },
    });

    expect(caught).toBe(injected);
    expect(addWrap.mock.calls.map((c) => c[0])).toEqual(SCROLL_LISTENERS);
    expect(removeWrap.mock.calls.map((c) => c[0])).toEqual(SCROLL_LISTENERS);
    expectEverythingReleased();
    const modes = vi.mocked(createModeState).mock.results[0]!.value;
    modes.applySnapshot({ ...POWER_ON_MODES, bracketedPaste: true });
    expect(modes.isBracketedPaste()).toBe(false);
  });

  it("a mouse controller that cannot register its wheel listener unwinds the three before it and the renderer", () => {
    addWrap.mockImplementation((...args: unknown[]) => {
      // The mouse controller's wheel listener is the one that may cancel.
      if (args[0] === "wheel" && (args[2] as AddEventListenerOptions).passive === false) {
        throw injected;
      }
      return (EventTarget.prototype.addEventListener as (...a: unknown[]) => void).apply(
        termWrap,
        args,
      );
    });

    const caught = build();

    expect(caught).toBe(injected);
    expect(addWrap.mock.calls.map((c) => c[0])).toEqual([
      ...SCROLL_LISTENERS,
      "mousedown",
      "mouseup",
      "mousemove",
      "wheel",
    ]);
    expect(setIv).toHaveBeenCalledTimes(1); // the blink interval was live
    expect(addDoc.mock.calls.map((c) => c[0])).toContain("visibilitychange");
    expectEverythingReleased();
  });

  it("a connection factory that throws unwinds all four earlier instances and opens no socket", () => {
    vi.mocked(createConnection).mockImplementationOnce(() => {
      throw injected;
    });

    const caught = build();

    expect(caught).toBe(injected);
    expect(createConnection).toHaveBeenCalledTimes(1);
    expect(addWrap.mock.calls.map((c) => c[0])).toEqual([
      ...SCROLL_LISTENERS,
      "mousedown",
      "mouseup",
      "mousemove",
      "wheel",
      "pointerdown",
      "pointermove",
      "pointerup",
      "pointercancel",
      "lostpointercapture",
      "click",
      "mousedown",
      "mouseup",
      "touchstart",
      "touchend",
      "touchcancel",
    ]);
    // Reverse build order: the mouse controller unwinds before the scroll controller.
    expect(removeWrap.mock.calls.map((c) => c[0])).toEqual([
      "mousedown",
      "mouseup",
      "mousemove",
      "wheel",
      "pointerdown",
      "pointermove",
      "pointerup",
      "pointercancel",
      "lostpointercapture",
      "click",
      "mousedown",
      "mouseup",
      "touchstart",
      "touchend",
      "touchcancel",
      ...SCROLL_LISTENERS,
    ]);
    expectEverythingReleased();
    expect(sockets).toHaveLength(0);
  });
});

describe("POWER_ON_MODES", () => {
  it("is frozen, so a stray assignment throws and changes nothing", () => {
    expect(Object.isFrozen(POWER_ON_MODES)).toBe(true);
    expect(() => {
      (POWER_ON_MODES as { bracketedPaste: boolean }).bracketedPaste = true;
    }).toThrow(TypeError);
    expect(POWER_ON_MODES.bracketedPaste).toBe(false);
    expect(createModeState().isBracketedPaste()).toBe(false);
  });
});

describe("maxLines", () => {
  it.each([
    [0, 5000, true],
    [-1, 5000, true],
    [1.5, 5000, true],
    [NaN, 5000, true],
    [Infinity, 5000, true],
    [500, 500, false],
  ])("%s gives a tail cap of %s (warns: %s)", (maxLines, cap, warns) => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => undefined);
    const fx = createEngineFixture({ maxLines });

    expect(fx.engine.renderer.boundStore().tailCap()).toBe(cap);
    if (warns) {
      expect(warn).toHaveBeenCalledWith(`vterm: ignoring invalid maxLines ${String(maxLines)}`);
    } else {
      expect(warn).not.toHaveBeenCalled();
    }
  });

  it("absent means the compatibility cap with no warning", () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => undefined);
    const fx = createEngineFixture();

    expect(fx.engine.renderer.boundStore().tailCap()).toBe(5000);
    expect(warn).not.toHaveBeenCalled();
  });
});

describe("dispose during a reconnect wait", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("control: the schedule is live, so a closed socket is replaced within 9 seconds", () => {
    const onClose = vi.fn();
    const fx = createEngineFixture({ callbacks: { onClose } });
    fx.engine.connection.connect();
    latest().fireOpen();
    latest().fireClose(1006);
    expect(onClose).toHaveBeenCalledTimes(1);

    vi.advanceTimersByTime(9_000);

    expect(sockets).toHaveLength(2);
  });

  it("disposing during the wait cancels the timer and no socket is ever opened", () => {
    const onClose = vi.fn();
    const fx = createEngineFixture({ callbacks: { onClose } });
    fx.engine.connection.connect();
    latest().fireOpen();
    latest().fireClose(1006);
    expect(onClose).toHaveBeenCalledTimes(1);

    fx.engine.dispose();
    vi.advanceTimersByTime(9_000);

    expect(sockets).toHaveLength(1);
  });
});

describe("dispose with a history request in flight", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("closes the solicited window and lets the data timer fire nothing", () => {
    const fx = createEngineFixture();
    const sock = openSession(fx, "s", { paging: true });
    expect(fx.engine.connection.requestHistory(500, 10)).toBe(true);
    const cleared = vi.spyOn(fx.engine.renderer, "clearSolicited");
    const retried = vi.spyOn(fx.engine.renderer, "maybeFetchHistory");

    fx.engine.dispose();
    vi.advanceTimersByTime(9_000);

    expect(cleared).toHaveBeenCalled();
    expect(retried).not.toHaveBeenCalled();
    expect(controlsOfType(sock, "history")).toHaveLength(1);
  });
});

describe("dispose from inside a callback", () => {
  let fx: EngineFixture;

  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("onConnecting: connect() opens no socket", () => {
    fx = createEngineFixture({ callbacks: { onConnecting: () => fx.engine.dispose() } });

    fx.engine.connection.connect();

    expect(sockets).toHaveLength(0);
  });

  it("onOpen: no heartbeat starts, the socket closes with 1000 and no ping ever leaves", () => {
    fx = createEngineFixture({ callbacks: { onOpen: () => fx.engine.dispose() } });
    fx.engine.connection.connect();
    const sock = latest();

    sock.fireOpen();

    expect(vi.getTimerCount()).toBe(0); // no heartbeat, no blink, no connect timeout
    expect(sock.closeArgs[0]).toEqual([1000]);
    vi.advanceTimersByTime(60_000);
    expect(controlsOfType(sock, "ping")).toEqual([]);
  });

  it("onClose from the socket's close: no reconnect is scheduled", () => {
    fx = createEngineFixture({ callbacks: { onClose: () => fx.engine.dispose() } });
    fx.engine.connection.connect();
    latest().fireOpen();

    latest().fireClose(1006);
    vi.advanceTimersByTime(9_000);

    expect(sockets).toHaveLength(1);
  });

  it("onClose from the connect timeout: no reconnect is scheduled", () => {
    fx = createEngineFixture({ callbacks: { onClose: () => fx.engine.dispose() } });
    fx.engine.connection.connect();

    vi.advanceTimersByTime(10_000);
    vi.advanceTimersByTime(9_000);

    expect(sockets).toHaveLength(1);
  });

  it("getReplayMax: the open handler sends no resume frame", () => {
    fx = createEngineFixture({
      callbacks: {
        getReplayMax: () => {
          fx.engine.dispose();
          return 500;
        },
      },
    });
    fx.engine.connection.connect();
    const sock = latest();

    sock.fireOpen();

    expect(controlsOfType(sock, "resume")).toEqual([]);
  });

  it("computeSize: sendResize() sends no resize frame and the socket closes with 1000", () => {
    fx = createEngineFixture({
      callbacks: {
        computeSize: () => {
          fx.engine.dispose();
          return { cols: 100, rows: 40 };
        },
      },
    });
    const sock = openSession(fx, "s");

    fx.engine.connection.sendResize();

    expect(controlsOfType(sock, "resize")).toEqual([]);
    expect(sock.closeArgs[0]).toEqual([1000]);
  });

  it("onServerRestart: the ack handler does none of the work that follows it", () => {
    const onResumeBounds = vi.fn();
    fx = createEngineFixture({
      callbacks: { onResumeBounds, onServerRestart: () => fx.engine.dispose() },
    });
    const sock = openSession(fx, "s", { serverEpoch: 1, committed: 10, oldestIndex: 0 });
    expect(fx.engine.connection.sendBinary(new Uint8Array([65, 66]))).toBe(true);
    expect(onResumeBounds).toHaveBeenCalledTimes(1);
    const inputsBefore = inputFrames(sock).length;
    const textsBefore = sock.sent.filter((a) => typeof a === "string").length;
    const resync = vi.spyOn(fx.engine.mouse, "resyncGesture");
    const applied = vi.spyOn(fx.engine.modes, "applySnapshot");

    sock.fireMessage(
      resumeAckFrame({ serverEpoch: 2, received: 0, committed: 12, oldestIndex: 0 }),
    );
    sock.fireMessage(modesFrame(0));

    expect(onResumeBounds).toHaveBeenCalledTimes(1);
    expect(inputFrames(sock)).toHaveLength(inputsBefore);
    expect(sock.sent.filter((a) => typeof a === "string")).toHaveLength(textsBefore);
    expect(controlsOfType(sock, "history")).toEqual([]);
    expect(resync).not.toHaveBeenCalled();
    expect(applied).not.toHaveBeenCalled();
  });
});

describe("a Blob frame resolving after dispose", () => {
  it("reaches neither the consumer nor the renderer", async () => {
    const onMessage = vi.fn();
    const fx = createEngineFixture({ callbacks: { onMessage } });
    const sock = openSession(fx, "s");
    const painted = vi.spyOn(fx.engine.renderer, "handleScreen");

    sock.fireMessage(new Blob([new Uint8Array(screenFrame(2))]));
    fx.engine.dispose();
    await new Promise((r) => setTimeout(r, 50));

    expect(onMessage).not.toHaveBeenCalled();
    expect(painted).not.toHaveBeenCalled();
  });
});

describe("a touch on the outgoing session, through connection.setSession and forgetSession", () => {
  function tracked(): { fx: EngineFixture; sends: MockInstance } {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    openSession(fx, "a");
    fx.engine.renderer.handleScreen(screenMessage(3));
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000, mouseSGR: true });
    fx.engine.modes.setKnown(true);
    return { fx, sends: vi.spyOn(fx.engine.connection, "sendEphemeral") };
  }
  function touch(type: "touchstart" | "touchend", el: HTMLElement, cancelable: boolean): void {
    const r = el.getBoundingClientRect();
    const t = new Touch({ identifier: 1, target: el, clientX: r.left + 4, clientY: r.bottom - 4 });
    const down = type === "touchstart" ? [t] : [];
    el.dispatchEvent(
      new TouchEvent(type, { bubbles: true, cancelable, touches: down, changedTouches: [t] }),
    );
  }
  // The incoming session's modes, as its modes frame would set them.
  function incoming(fx: EngineFixture): void {
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1000, mouseSGR: true });
    fx.engine.modes.setKnown(true);
  }
  function compat(el: HTMLElement): void {
    for (const type of ["mousedown", "mouseup", "click"]) {
      el.dispatchEvent(mouseEvent(type, el, { buttons: type === "mousedown" ? 1 : 0 }));
    }
  }

  it("a finger down at setSession sends its press and release to neither session", () => {
    const { fx, sends } = tracked();
    touch("touchstart", fx.termWrap, true);
    fx.engine.connection.setSession("b");
    incoming(fx);
    touch("touchend", fx.termWrap, false);
    compat(fx.termWrap);
    expect(sends).not.toHaveBeenCalled();
  });

  it("a tap lifted just before setSession sends its press and release to neither session", () => {
    const { fx, sends } = tracked();
    touch("touchstart", fx.termWrap, true);
    touch("touchend", fx.termWrap, true);
    fx.engine.connection.setSession("b");
    incoming(fx);
    compat(fx.termWrap);
    expect(sends).not.toHaveBeenCalled();
  });

  it("a finger down when the active session is forgotten sends its press and release nowhere", () => {
    const { fx, sends } = tracked();
    touch("touchstart", fx.termWrap, true);
    fx.engine.connection.forgetSession("a");
    incoming(fx);
    touch("touchend", fx.termWrap, false);
    compat(fx.termWrap);
    expect(sends).not.toHaveBeenCalled();
  });
});

describe("a delivered press when its own session is attached again", () => {
  it.each([
    ["before", "a release lost offline"],
    ["after", "a release while the reattached modes are unknown"],
  ])("is released once the session's modes are known, released %s setSession: %s", (order) => {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    const first = openSession(fx, "a");
    fx.engine.renderer.handleScreen(screenMessage(3));
    first.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));
    const delivered: string[] = [];
    const real = fx.engine.connection.sendEphemeral.bind(fx.engine.connection);
    vi.spyOn(fx.engine.connection, "sendEphemeral").mockImplementation((data) => {
      const ok = real(data);
      if (ok) {
        delivered.push(data);
      }
      return ok;
    });
    const lift = (): void => {
      fx.termWrap.dispatchEvent(mouseEvent("mouseup", fx.termWrap, { buttons: 0 }));
    };
    fx.termWrap.dispatchEvent(mouseEvent("mousedown", fx.termWrap));
    first.fireClose(1006);
    if (order === "before") {
      lift();
    }

    fx.engine.connection.setSession("a");
    if (order === "after") {
      lift();
    }
    const second = latest();
    second.fireOpen();
    second.fireMessage(resumeAckFrame());
    second.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));

    expect(delivered).toHaveLength(2);
    expect(delivered[0]?.endsWith("M")).toBe(true);
    expect(delivered[1]).toBe(`${delivered[0]?.slice(0, -1) ?? ""}m`);
  });

  it("is forgotten when the reattached session runs a new server process", () => {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    const first = openSession(fx, "a", { serverEpoch: 1 });
    fx.engine.renderer.handleScreen(screenMessage(3));
    first.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));
    fx.termWrap.dispatchEvent(mouseEvent("mousedown", fx.termWrap));
    first.fireClose(1006);
    fx.engine.connection.setSession("a");
    fx.termWrap.dispatchEvent(mouseEvent("mouseup", fx.termWrap, { buttons: 0 }));
    const sends = vi.spyOn(fx.engine.connection, "sendEphemeral");
    const second = latest();
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ serverEpoch: 2 }));
    second.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));

    expect(sends).not.toHaveBeenCalled();
  });

  it("is forgotten once the reattached session's modes say it is not tracking", () => {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    const first = openSession(fx, "a");
    fx.engine.renderer.handleScreen(screenMessage(3));
    first.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));
    fx.termWrap.dispatchEvent(mouseEvent("mousedown", fx.termWrap));
    first.fireClose(1006);
    fx.engine.connection.setSession("a");
    fx.termWrap.dispatchEvent(mouseEvent("mouseup", fx.termWrap, { buttons: 0 }));
    const second = latest();
    second.fireOpen();
    second.fireMessage(resumeAckFrame());
    second.fireMessage(modesFrame(0, 0));
    const sends = vi.spyOn(fx.engine.connection, "sendEphemeral");
    second.fireMessage(modesFrame(MODES_MOUSE_SGR, 1000));
    fx.engine.mouse.resyncGesture();

    expect(sends).not.toHaveBeenCalled();
  });
});

describe("a frame whose input ack lets the session switch", () => {
  const MiB = 1 << 20;
  // B's store holds ten history lines, and the drain of A's last pending bytes
  // binds it and switches to B.
  function switchingOnDrain(): { a: MockWS; b: LineStore; afterSwitch: ServerMessage[] } {
    const b = new LineStore();
    b.applyScroll(scrollMessage(10));
    const afterSwitch: ServerMessage[] = [];
    let armed = false;
    let switched = false;
    const fx: EngineFixture = createEngineFixture({
      callbacks: {
        onMessage: (msg) => {
          if (switched) {
            afterSwitch.push(msg);
          }
        },
        onPendingInput: (bytes) => {
          if (armed && bytes === 0 && !switched) {
            switched = true;
            fx.engine.renderer.bind(b);
            fx.engine.connection.setSession("b");
          }
        },
      },
    });
    const a = openSession(fx, "a");
    fx.engine.connection.sendBinary(new Uint8Array(MiB + 10).fill(0x61));
    armed = true;
    return { a, b, afterSwitch };
  }

  it("keeps the outgoing screen frame's clear out of the incoming session", () => {
    const { a, b, afterSwitch } = switchingOnDrain();

    a.fireMessage(clearingScreenFrame(5, MiB));

    expect(b.oldestIndex()).toBe(0);
    expect(b.highestIndex()).toBe(9);
    expect(afterSwitch).toEqual([]);
  });

  it("keeps the outgoing modes frame from the host's callback", () => {
    const { a, afterSwitch } = switchingOnDrain();

    a.fireMessage(modesFrame(0, 0, MiB));

    expect(afterSwitch).toEqual([]);
  });
});

describe("a host callback that switches the session while a socket opens", () => {
  // B is attached under process 5 with ten rows, then A is attached; A's ack
  // reports process 9 and bounds, and `onSwitch` binds B's store and switches.
  function switchingOnAck(hook: "onWireVersionMismatch" | "onServerRestart"): {
    a: MockWS;
    b: LineStore;
    bounds: [number, number][];
  } {
    const b = new LineStore();
    const bounds: [number, number][] = [];
    let switched = false;
    const onSwitch = (): void => {
      if (!switched) {
        switched = true;
        fx.engine.renderer.bind(b);
        fx.engine.connection.setSession("b");
      }
    };
    const fx: EngineFixture = createEngineFixture({
      callbacks: {
        [hook]: onSwitch,
        onResumeBounds: (committed: number, oldest: number) => {
          if (switched) {
            bounds.push([committed, oldest]);
          }
        },
      },
    });
    fx.engine.renderer.bind(b);
    openSession(fx, "b", { serverEpoch: 5 }).fireMessage(scrollFrame(0, 10));
    fx.engine.renderer.bind(new LineStore());
    const a = openSession(fx, "a", { serverEpoch: 8 });
    return { a, b, bounds };
  }

  it("onConnecting: a switch from the callback leaves one live socket, the incoming session's", () => {
    let switched = false;
    const fx: EngineFixture = createEngineFixture({
      callbacks: {
        onConnecting: () => {
          if (!switched) {
            switched = true;
            fx.engine.connection.setSession("b");
          }
        },
      },
    });
    const before = sockets.length;

    fx.engine.connection.setSession("a");

    const live = sockets.slice(before).filter((s) => (s.listeners.get("open") ?? []).length > 0);
    expect(live.map((s) => s.url)).toEqual([expect.stringContaining("session=b")]);
  });

  it("onConnecting: a disconnect from the callback leaves no live socket", () => {
    let disconnected = false;
    const fx: EngineFixture = createEngineFixture({
      callbacks: {
        onConnecting: () => {
          if (!disconnected) {
            disconnected = true;
            fx.engine.connection.disconnect();
          }
        },
      },
    });
    const before = sockets.length;

    fx.engine.connection.setSession("a");

    const live = sockets.slice(before).filter((s) => (s.listeners.get("open") ?? []).length > 0);
    expect(live).toEqual([]);
  });

  it("onWireVersionMismatch: leaves the incoming session's rows and process alone", () => {
    const { a, b, bounds } = switchingOnAck("onWireVersionMismatch");

    a.fireMessage(
      resumeAckFrame({
        serverEpoch: 9,
        committed: 40,
        oldestIndex: 30,
        wireVersion: WIRE_PROTOCOL_VERSION + 1,
      }),
    );

    expect(b.highestIndex()).toBe(9);
    expect(b.serverEpoch()).toBe(5);
    expect(b.serverOldestIndex()).toBe(0);
    expect(bounds).toEqual([]);
  });

  it("onServerRestart: writes none of the outgoing ack's bounds into the incoming session", () => {
    const { a, b, bounds } = switchingOnAck("onServerRestart");

    a.fireMessage(resumeAckFrame({ serverEpoch: 9, committed: 40, oldestIndex: 30 }));

    expect(b.highestIndex()).toBe(9);
    expect(b.serverEpoch()).toBe(5);
    expect(b.serverOldestIndex()).toBe(0);
    expect(bounds).toEqual([]);
  });
});

const ACK_FLAG_EPHEMERAL_INPUT = 8;

describe("a touch swipe's wheel reports in the composed engine", () => {
  const decoder = new TextDecoder();
  const wheelReport = new RegExp(`${"\x1b"}\\[<6[45];`);
  function tracked(ack: Parameters<typeof resumeAckFrame>[0]): {
    fx: EngineFixture;
    sock: MockWS;
  } {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "200px";
    const sock = openSession(fx, "a", ack);
    fx.engine.renderer.handleScreen(screenMessage(3));
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES, mouseMode: 1002, mouseSGR: true });
    fx.engine.modes.setKnown(true);
    return { fx, sock };
  }
  // Four rows of upward travel in four cancelable moves, then the lift.
  function swipe(fx: EngineFixture): void {
    const el = fx.termWrap;
    const r = el.getBoundingClientRect();
    const row = fx.engine.renderer.cellSize().height;
    const at = (y: number): Touch =>
      new Touch({ identifier: 1, target: el, clientX: r.left + 4, clientY: y });
    const y0 = r.bottom - 4;
    const fire = (type: string, t: Touch, down: boolean): void => {
      el.dispatchEvent(
        new TouchEvent(type, {
          bubbles: true,
          cancelable: true,
          touches: down ? [t] : [],
          changedTouches: [t],
        }),
      );
    };
    fire("touchstart", at(y0), true);
    for (let k = 1; k <= 4; k++) {
      fire("touchmove", at(y0 - k * row), true);
    }
    fire("touchend", at(y0 - 4 * row), false);
  }
  const typedWheel = (sock: MockWS): string[] =>
    inputFrames(sock)
      .map((b) => decoder.decode(b))
      .filter((d) => wheelReport.test(d));
  const controlWheel = (sock: MockWS): unknown[] =>
    controlsOfType(sock, "ephemeralInput").filter((c) => wheelReport.test(String(c["data"])));

  it("go out as best-effort controls where the server takes them", () => {
    const { fx, sock } = tracked({ flags: ACK_FLAG_EPHEMERAL_INPUT });
    swipe(fx);
    expect(controlWheel(sock)).not.toEqual([]);
    expect(typedWheel(sock)).toEqual([]);
  });

  it("are never typed input where the server takes no best-effort input", () => {
    const { fx, sock } = tracked({});
    swipe(fx);
    expect(typedWheel(sock)).toEqual([]);
  });

  it("are not replayed to the session after a reconnect", () => {
    const { fx } = tracked({});
    swipe(fx);
    fx.engine.connection.reconnectNow();
    const next = latest();
    next.fireOpen();
    next.fireMessage(resumeAckFrame());
    expect(typedWheel(next)).toEqual([]);
  });

  it("held with the input, reach no program that stopped tracking before the release", () => {
    const { fx, sock } = tracked({});
    const release = fx.engine.connection.holdInput();
    swipe(fx);
    fx.engine.modes.applySnapshot({ ...POWER_ON_MODES });
    release();
    expect(typedWheel(sock)).toEqual([]);
  });
});

describe("native touch paths on output rows in the composed engine", () => {
  it("two contacts started in one event on output rows leave no listener on the rows once the page hides", async () => {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    openSession(fx, "a");
    fx.engine.renderer.handleScreen(screenMessage(3));
    await nextFrames();
    const [r0, r1] = [...fx.output.querySelectorAll<HTMLElement>(".term-row")];
    if (r0 === undefined || r1 === undefined) {
      throw new Error("the screen rendered fewer than two rows");
    }
    const spies = [r0, r1].map((r) => ({
      on: vi.spyOn(r, "addEventListener"),
      off: vi.spyOn(r, "removeEventListener"),
    }));
    const t0 = new Touch({ identifier: 1, target: r0, clientX: 4, clientY: 4 });
    const t1 = new Touch({ identifier: 2, target: r1, clientX: 40, clientY: 20 });
    r0.dispatchEvent(
      new TouchEvent("touchstart", { bubbles: true, touches: [t0, t1], changedTouches: [t0, t1] }),
    );
    const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    vis.mockRestore();
    const touchTypes = (calls: unknown[][]): string[] =>
      calls.map((c) => String(c[0])).filter((t) => t.startsWith("touch"));
    for (const { on, off } of spies) {
      expect(touchTypes(on.mock.calls)).not.toEqual([]);
      expect(touchTypes(off.mock.calls).toSorted()).toEqual(touchTypes(on.mock.calls).toSorted());
    }
  });
});

describe("a native touch on the outgoing session, through connection.setSession", () => {
  it("holds no bottom pin of the incoming session", () => {
    const fx = createEngineFixture();
    Object.assign(fx.termWrap.style, { height: "100px", overflowY: "auto" });
    const filler = document.createElement("div");
    filler.style.height = "1000px";
    fx.output.append(filler);
    openSession(fx, "a");
    fx.engine.scroll.scrollToBottom();
    const t = new Touch({ identifier: 1, target: fx.output, clientX: 4, clientY: 50 });
    fx.output.dispatchEvent(
      new TouchEvent("touchstart", { bubbles: true, touches: [t], changedTouches: [t] }),
    );
    fx.engine.connection.setSession("b");
    filler.style.height = "1500px";
    fx.engine.scroll.stickToBottom();
    const w = fx.termWrap;
    expect(w.scrollHeight - w.clientHeight - w.scrollTop).toBeLessThanOrEqual(1);
  });
});

describe("a tap on the outgoing session with tracking off on both sides of connection.setSession", () => {
  it("opens no link of the incoming session with its late click", () => {
    const fx = createEngineFixture();
    fx.termWrap.style.width = "400px";
    fx.termWrap.style.height = "100px";
    openSession(fx, "a");
    fx.engine.modes.setKnown(true);
    let opened = 0;
    fx.termWrap.addEventListener("click", (e) => {
      if (!e.defaultPrevented) {
        opened++;
      }
    });
    const r = fx.termWrap.getBoundingClientRect();
    const t = new Touch({
      identifier: 1,
      target: fx.termWrap,
      clientX: r.left + 4,
      clientY: r.bottom - 4,
    });
    for (const [type, down] of [
      ["touchstart", [t]],
      ["touchend", []],
    ] as const) {
      fx.termWrap.dispatchEvent(
        new TouchEvent(type, {
          bubbles: true,
          cancelable: true,
          touches: [...down],
          changedTouches: [t],
        }),
      );
    }
    fx.engine.connection.setSession("b");
    fx.engine.modes.setKnown(true);
    for (const type of ["mousedown", "mouseup", "click"]) {
      fx.termWrap.dispatchEvent(
        mouseEvent(type, fx.termWrap, { buttons: type === "mousedown" ? 1 : 0 }),
      );
    }
    expect(opened).toBe(0);
  });
});
