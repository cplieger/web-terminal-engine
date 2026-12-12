// The connection's socket lifecycle, starting from duplicate output on reconnect:
// `visibilitychange` and `pageshow` both fire on an iPad wake, each calls
// reconnectNow(), and a closed socket whose message listener is still attached
// processes the frames delivered during the close handshake beside the new
// socket, so every frame paints twice. One AbortController per socket, its
// signal on every addEventListener, is what detaches the old listeners.

import { describe, it, expect, beforeEach, vi, afterEach } from "vitest";
import { type Connection, createConnection } from "./connection.js";
import { createModeState, type ModeState, POWER_ON_MODES } from "./modes.js";
import { LineStore } from "./store.js";
import { mapKeyboardEvent } from "./keyboard.js";
import { connectionDeps } from "./test-helpers/connection-fakes.js";
import { createEngineFixture, registerForDispose } from "./test-helpers/engine-fixture.js";
import type { ServerMessage } from "./types.js";
import { WIRE_INCOMPATIBLE_CLOSE_CODE, WIRE_PROTOCOL_VERSION } from "./wire-compatibility.js";

let conn: Connection;

// A managed session id no earlier test in this file has used.
let sessionCounter = 0;
function freshSessionId(): string {
  sessionCounter += 1;
  return `session-${String(sessionCounter)}`;
}

interface MockWS {
  url: string;
  binaryType: string;
  readyState: number;
  closed: boolean;
  listeners: Map<string, ((ev: unknown) => void)[]>;
  signals: Map<string, AbortSignal | undefined>;
  send: (...args: unknown[]) => unknown;
  close: (...args: unknown[]) => unknown;
  addEventListener: (
    type: string,
    handler: (ev: unknown) => void,
    opts?: { signal?: AbortSignal },
  ) => void;
  // Test helpers:
  fireOpen: () => void;
  fireMessage: (data: ArrayBuffer | Blob | string) => void;
  fireClose: (code?: number, reason?: string) => void;
}

const allMockWebSockets: MockWS[] = [];

function makeMockWebSocket(): typeof WebSocket {
  // Constructor returning MockWS; we type it as `unknown as typeof WebSocket`
  // so it can stand in for the global.
  const ctor = function (url: string): MockWS {
    const sock: MockWS = {
      url,
      binaryType: "blob",
      readyState: 0, // CONNECTING
      closed: false,
      listeners: new Map(),
      signals: new Map(),
      send: vi.fn(),
      close: vi.fn(function (this: MockWS) {
        this.closed = true;
        this.readyState = 3; // CLOSED
      }) as unknown as ReturnType<typeof vi.fn>,
      addEventListener(
        this: MockWS,
        type: string,
        handler: (ev: unknown) => void,
        opts?: { signal?: AbortSignal },
      ): void {
        if (!this.listeners.has(type)) {
          this.listeners.set(type, []);
        }
        this.listeners.get(type)!.push(handler);
        // Honor signal: when aborted, remove this listener.
        if (opts?.signal) {
          const list = this.listeners.get(type)!;
          opts.signal.addEventListener("abort", () => {
            const idx = list.indexOf(handler);
            if (idx >= 0) {
              list.splice(idx, 1);
            }
          });
        }
      },
      fireOpen(this: MockWS) {
        this.readyState = 1;
        for (const fn of this.listeners.get("open") ?? []) {
          fn({});
        }
      },
      fireMessage(this: MockWS, data: ArrayBuffer | Blob | string) {
        for (const fn of this.listeners.get("message") ?? []) {
          fn({ data });
        }
      },
      fireClose(this: MockWS, code = 1000, reason = "") {
        this.readyState = 3;
        for (const fn of this.listeners.get("close") ?? []) {
          fn({ code, reason });
        }
      },
    } as unknown as MockWS;
    Object.setPrototypeOf(sock, MockWebSocket.prototype);
    allMockWebSockets.push(sock);
    return sock;
  } as unknown as typeof WebSocket;

  // Stamp a prototype so `instanceof` checks work if any. Not used here
  // but keeps TS happy.
  class MockWebSocket {}
  ctor.prototype = MockWebSocket.prototype as unknown as WebSocket;
  return ctor;
}

// Decode a 0x00-prefixed control frame (the JSON the client sends for
// resume/resize) back to an object. Returns null for raw-input frames or
// non-frame sends, so callers can filter the send log down to control frames.
interface DecodedControlFrame {
  type?: string;
  haveThrough?: number;
  sentBytes?: number;
  sessionId?: string;
  cols?: number;
  rows?: number;
  gridFrames?: boolean;
  supersedeFrames?: boolean;
}

function decodeControlFrame(arg: unknown): DecodedControlFrame | null {
  let bytes: Uint8Array | null = null;
  if (arg instanceof Uint8Array) {
    bytes = arg;
  } else if (arg instanceof ArrayBuffer) {
    bytes = new Uint8Array(arg);
  }
  if (!bytes || bytes.length === 0 || bytes[0] !== 0x00) {
    return null;
  }
  return JSON.parse(new TextDecoder().decode(bytes.subarray(1))) as DecodedControlFrame;
}

// Every control frame the mock socket was asked to send, decoded, in order.
function controlFramesSent(sock: MockWS): DecodedControlFrame[] {
  const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
  return calls
    .map((c) => decodeControlFrame(c[0]))
    .filter((m): m is DecodedControlFrame => m !== null);
}

// A binary pong frame as the server sends it: [1B type=5 pong][8B ack=0].
// Mirrors encodePongMsg (Go) / MSG_PONG (wire-binary.ts). Decodes to null —
// the client treats its mere arrival as proof of liveness.
function pongFrame(): ArrayBuffer {
  return new Uint8Array([5, 0, 0, 0, 0, 0, 0, 0, 0]).buffer;
}

describe("connection: a socket superseded by a reconnect delivers no duplicate messages", () => {
  // Drives the REAL connection module (init + connect + reconnectNow) with
  // a fake global WebSocket, asserting the observable contract: once a
  // socket is superseded, frames still arriving on it never reach the
  // onMessage callback. This is the duplicate-output-on-iPad-wake bug —
  // the fix is the AbortController-per-socket whose signal detaches every
  // listener when the replacement socket is created.
  let onMessage: ReturnType<typeof vi.fn<(msg: ServerMessage) => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers(); // neutralize the 10s connect-timeout / reconnect backoff
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onMessage = vi.fn<(msg: ServerMessage) => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  // Binary title frame ([1B type=4][8B ack][2B len][utf8 title]) as
  // encodeTitleMsg writes it; the server has no text-JSON title form.
  function titleFrame(title: string): ArrayBuffer {
    const body = new TextEncoder().encode(title);
    const buf = new ArrayBuffer(11 + body.length);
    const v = new DataView(buf);
    v.setUint8(0, 4); // MSG_TITLE
    v.setBigUint64(1, 0n, true);
    v.setUint16(9, body.length, true);
    new Uint8Array(buf).set(body, 11);
    return buf;
  }

  it("reconnecting while still connecting orphans the first socket so its late frames are ignored", () => {
    conn.connect();
    const first = allMockWebSockets[0]!;

    // iPad wake fires visibilitychange + pageshow almost together; the
    // second reconnect supersedes `first` before it ever opened.
    conn.reconnectNow();
    const second = allMockWebSockets[1]!;
    expect(second).toBeDefined();
    expect(second).not.toBe(first);

    // A frame the server already had in flight is delivered to the
    // orphaned socket after it was superseded — it must NOT propagate.
    first.fireOpen();
    first.fireMessage(titleFrame("ghost"));
    expect(onMessage).not.toHaveBeenCalled();

    // The live socket delivers normally.
    second.fireOpen();
    second.fireMessage(titleFrame("live"));
    expect(onMessage).toHaveBeenCalledTimes(1);
  });

  it("a frame in flight on the previous socket is not double-delivered after a fresh connect", () => {
    conn.connect();
    const first = allMockWebSockets[0]!;
    first.fireOpen();
    first.fireMessage(titleFrame("one"));
    expect(onMessage).toHaveBeenCalledTimes(1);

    // A new connect() while connected supersedes `first` (its double-call
    // guard aborts the existing socket before creating the replacement).
    conn.connect();
    const second = allMockWebSockets[1]!;
    expect(second).not.toBe(first);

    first.fireMessage(titleFrame("dup"));
    expect(onMessage).toHaveBeenCalledTimes(1); // orphan can't re-deliver

    second.fireOpen();
    second.fireMessage(titleFrame("two"));
    expect(onMessage).toHaveBeenCalledTimes(2);
  });
});

describe("connection: wake reconnect resumes from the held index (bug 2)", () => {
  // Bug 2: on iOS wake the socket is frequently a zombie that still reads
  // OPEN, so the old reconnectNow() early-returned on "connected" and never
  // resynced — anything printed during sleep stayed missing until a manual
  // refresh. These pin the two halves of the fix: (a) reconnectNow()
  // unconditionally tears down a healthy socket and opens a fresh one, and
  // (b) the resume frame carries the highest absolute line index the client
  // holds (getHaveThrough), so the server backfills exactly the missed lines.
  let onMessage: ReturnType<typeof vi.fn<(msg: ServerMessage) => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onMessage = vi.fn<(msg: ServerMessage) => void>();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function baseCallbacks() {
    return {
      onMessage,
      onOpen: () => undefined,
      onClose: () => undefined,
      computeSize: () => ({ cols: 80, rows: 24 }),
    };
  }

  it("tears down a healthy connected socket and opens a fresh one", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const first = allMockWebSockets[0]!;
    first.fireOpen(); // status === "connected": the zombie-looking-but-healthy state
    expect(first.closed).toBe(false);

    // Simulate iOS wake. The old code returned early here (status was
    // "connected") and never resynced — the exact bug-2 smoking gun.
    conn.reconnectNow();

    expect(first.closed).toBe(true); // the (possibly zombie) socket is torn down ...
    expect(allMockWebSockets.length).toBe(2); // ... and a fresh socket is opened
    expect(allMockWebSockets[1]!).not.toBe(first);
  });

  it("sends a resume frame carrying the haveThrough the renderer reports", () => {
    conn = registerForDispose(
      createConnection({
        ...connectionDeps({ getReplayBoundary: () => 42 }),
        callbacks: baseCallbacks(),
      }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const resume = controlFramesSent(sock).find((m) => m.type === "resume");
    expect(resume).toBeDefined();
    expect(resume!.haveThrough).toBe(42); // server replays only lines after 42
  });

  it("declares on every resume that it decodes grid frames", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    allMockWebSockets[0]!.fireOpen();

    expect(
      controlFramesSent(allMockWebSockets[0]!).find((m) => m.type === "resume")?.gridFrames,
    ).toBe(true);
  });

  it("declares on every resume that it decodes supersede frames", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    allMockWebSockets[0]!.fireOpen();

    expect(
      controlFramesSent(allMockWebSockets[0]!).find((m) => m.type === "resume")?.supersedeFrames,
    ).toBe(true);
  });

  it("sends -1 when the renderer holds nothing, because that is the boundary", () => {
    // A renderer holding an empty store answers -1: nothing is held, so nothing
    // can be claimed. The next test is the one that distinguishes the two.
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const resume = controlFramesSent(sock).find((m) => m.type === "resume");
    expect(resume).toBeDefined();
    expect(resume!.haveThrough).toBe(-1);
  });

  it("claims the engine's own boundary when the consumer wires nothing", () => {
    // The engine's connection reads the boundary from its own renderer: a
    // consumer cannot ask for a full bounded replay on every attach by omission,
    // nor claim rows the application had merely drawn through a wrong accessor.
    const { engine } = createEngineFixture();
    const render = engine.renderer;

    const store = new LineStore();
    store.applyScroll({
      type: "scroll",
      firstIndex: 0,
      lines: Array.from({ length: 100 }, (_, i) => [
        { t: `h${String(i)}`, f: -1, b: -1, a: 0, uc: -1 },
      ]),
    });
    render.bind(store);

    engine.connection.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const resume = controlFramesSent(sock).find((m) => m.type === "resume");
    expect(resume).toBeDefined();
    expect(resume!.haveThrough).toBe(99);
  });

  it("announces the initial size BEFORE the resume so the snapshot comes back at it", () => {
    // Order is the point: the server applies a resize the moment it decodes it,
    // so a resize preceding the resume makes the resume's window snapshot and
    // history replay arrive at this client's geometry. If it arrives afterwards,
    // the client is answered at whatever size the session last held and a
    // program that redraws on SIGWINCH then reprints INTO the replay it just
    // applied (measured: the restore's row count collapsed mid-flight).
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: { ...baseCallbacks(), initialSize: () => ({ cols: 100, rows: 40 }) },
      }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const frames = controlFramesSent(sock);
    const resizeAt = frames.findIndex((m) => m.type === "resize");
    const resumeAt = frames.findIndex((m) => m.type === "resume");
    expect(resizeAt).toBeGreaterThanOrEqual(0);
    expect(resumeAt).toBeGreaterThanOrEqual(0);
    expect(resizeAt).toBeLessThan(resumeAt);
    expect(frames[resizeAt]!.cols).toBe(100);
    expect(frames[resizeAt]!.rows).toBe(40);
  });

  it("announces nothing when the consumer cannot measure yet, leaving the resume first", () => {
    // null is the explicit "not yet" answer (fonts still loading, viewport mid
    // transition). Announcing an untrustworthy measurement is worse than
    // announcing none: it costs a second resize and therefore a second redraw.
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: { ...baseCallbacks(), initialSize: () => null },
      }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const frames = controlFramesSent(sock);
    expect(frames.some((m) => m.type === "resize")).toBe(false);
    expect(frames[0]!.type).toBe("resume");
  });

  it("announces computeSize's answer before the resume when no initialSize is wired", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const frames = controlFramesSent(sock);
    expect(frames[0]).toEqual({ type: "resize", cols: 80, rows: 24 });
    expect(frames[1]!.type).toBe("resume");
  });

  it("refuses a malformed announced size rather than putting it on the wire", () => {
    // The server floors an out-of-range resize rather than dropping it, so a 0
    // or a fraction would silently resize the session to the minimum instead of
    // being ignored. Validate at the boundary that owns the frame.
    for (const bad of [
      { cols: 0, rows: 24 },
      { cols: 80, rows: 0 },
      { cols: -80, rows: 24 },
      { cols: 80.5, rows: 24 },
      { cols: Number.NaN, rows: 24 },
    ]) {
      allMockWebSockets.length = 0;
      conn = registerForDispose(
        createConnection({
          ...connectionDeps(),
          callbacks: { ...baseCallbacks(), initialSize: () => bad },
        }),
      );
      conn.connect();
      const sock = allMockWebSockets[0]!;
      sock.fireOpen();
      expect(controlFramesSent(sock).some((m) => m.type === "resize")).toBe(false);
    }
  });

  it("survives a provider that throws, still sending the resume", () => {
    // The provider runs inside the open handler, after the connect timeout has
    // been cleared and before the resume is sent, so a throw that escaped would
    // leave the resume unsent and the connection stuck at "connecting" with no
    // timeout left to rescue it: a permanently dead socket from a consumer bug.
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          ...baseCallbacks(),
          initialSize: () => {
            throw new Error("consumer bug");
          },
        },
      }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    const frames = controlFramesSent(sock);
    expect(frames.some((m) => m.type === "resize")).toBe(false);
    expect(frames[0]!.type).toBe("resume");
    // And the socket is live enough to carry input afterwards.
    conn.sendResize();
    expect(controlFramesSent(sock).some((m) => m.type === "resize")).toBe(true);
  });

  it("does not re-send the announced size when the consumer calls sendResize at the same size", () => {
    // The announce seeds the deduplication baseline, so a consumer that also
    // measures on open (the usual shape) costs one resize, not two.
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: { ...baseCallbacks(), initialSize: () => ({ cols: 100, rows: 40 }) },
      }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();
    conn.sendResize(); // computeSize reports 80x24 in baseCallbacks, so this one lands
    const resizes = controlFramesSent(sock).filter((m) => m.type === "resize");
    expect(resizes.length).toBe(2);

    conn.sendResize(); // same size again: deduplicated
    expect(controlFramesSent(sock).filter((m) => m.type === "resize").length).toBe(2);
  });

  it("re-announces on a new socket the size an earlier socket already sent", () => {
    // The server records a size per socket, so the new socket has none until it announces.
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const first = allMockWebSockets[0]!;
    first.fireOpen();
    conn.sendResize();
    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    conn.sendResize();

    const resizes = controlFramesSent(second).filter((m) => m.type === "resize");
    expect(resizes).toEqual([{ type: "resize", cols: 80, rows: 24 }]);
  });

  it("lastAnnouncedSize is the last size sent on any socket, kept across a reconnect", () => {
    let measured = { cols: 80, rows: 24 };
    let initial: { cols: number; rows: number } | null = { cols: 100, rows: 40 };
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: { ...baseCallbacks(), computeSize: () => measured, initialSize: () => initial },
      }),
    );
    expect(conn.lastAnnouncedSize()).toBeNull();

    conn.connect();
    allMockWebSockets[0]!.fireOpen();
    expect(conn.lastAnnouncedSize()).toEqual({ cols: 100, rows: 40 });
    conn.sendResize();
    expect(conn.lastAnnouncedSize()).toEqual({ cols: 80, rows: 24 });

    // Measured but never sent: no socket is connected.
    conn.disconnect();
    measured = { cols: 120, rows: 50 };
    conn.sendResize();
    expect(conn.lastAnnouncedSize()).toEqual({ cols: 80, rows: 24 });

    // A socket that opens without announcing leaves the record as it was.
    initial = null;
    conn.connect();
    allMockWebSockets.at(-1)!.fireOpen();
    expect(conn.lastAnnouncedSize()).toEqual({ cols: 80, rows: 24 });

    conn.dispose();
    expect(conn.lastAnnouncedSize()).toBeNull();
  });

  it("lastAnnouncedSize hands out a copy the caller cannot use to move the record", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();
    conn.sendResize();
    const seen = conn.lastAnnouncedSize()!;
    seen.cols = 1;

    expect(conn.lastAnnouncedSize()).toEqual({ cols: 80, rows: 24 });
    conn.sendResize(); // 80x24 is still this socket's announced size
    expect(controlFramesSent(sock).filter((m) => m.type === "resize").length).toBe(1);
  });

  it("probes a silent socket with a ping and reconnects when the probe goes unanswered", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const first = allMockWebSockets[0]!;
    first.fireOpen();

    // No inbound frames at all. After IDLE_BEFORE_PROBE_MS of silence the
    // heartbeat actively probes with a ping (10s; one tick lands at 10s).
    vi.advanceTimersByTime(10_000);
    expect(controlFramesSent(first).some((m) => m.type === "ping")).toBe(true);

    // The probe draws no pong (nor any other frame): the socket is stale.
    // Past the grace window the heartbeat tears it down and opens a fresh one.
    vi.advanceTimersByTime(11_000);
    expect(first.closed).toBe(true);
    expect(allMockWebSockets.length).toBe(2);
    expect(allMockWebSockets[1]!).not.toBe(first);
  });

  it("keeps a socket whose probe is answered by a pong (and the pong stays out of the UI)", () => {
    conn = registerForDispose(
      createConnection({ ...connectionDeps(), callbacks: baseCallbacks() }),
    );
    conn.connect();
    const first = allMockWebSockets[0]!;
    first.fireOpen();

    vi.advanceTimersByTime(10_000); // triggers a probe ping
    expect(controlFramesSent(first).some((m) => m.type === "ping")).toBe(true);

    // The pong arrives. It refreshes the liveness clock (so the socket is not
    // declared stale) and decodes to null (so it never reaches onMessage).
    first.fireMessage(pongFrame());
    expect(onMessage).not.toHaveBeenCalled();

    // Advance past the point where an unanswered probe WOULD have reconnected:
    // because the pong reset the clock, the socket is kept.
    vi.advanceTimersByTime(11_000);
    expect(first.closed).toBe(false);
    expect(allMockWebSockets.length).toBe(1);
  });
});

describe("connection: per-session resume state (tab switch)", () => {
  // The reconnect-on-switch model runs N server sessions but one live socket,
  // swapped on switch. Each session owns its resume state (outbox, byte
  // counters, boot-epoch), so a switch must not replay one tab's unacked bytes
  // onto another or fire a false server-restart reset.
  let onMessage: ReturnType<typeof vi.fn<(msg: ServerMessage) => void>>;
  let onServerRestart: ReturnType<typeof vi.fn<() => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onMessage = vi.fn<(msg: ServerMessage) => void>();
    onServerRestart = vi.fn<() => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onOpen: () => undefined,
          onClose: () => undefined,
          onServerRestart,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect(); // drop the live socket so state doesn't leak into later tests
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function resumeAckFrame(fields: {
    received: number;
    serverEpoch?: number;
    committed?: number;
    oldestIndex?: number;
  }): ArrayBuffer {
    // Binary resumeAck (33-byte pre-tail form) as encodeResumeAck writes it; the
    // server has no text-JSON form. serverEpoch 0 = "absent" (skips restart
    // detection), matching the epoch gating in handleDecoded.
    const buf = new ArrayBuffer(33);
    const v = new DataView(buf);
    v.setUint8(0, 2); // MSG_RESUME_ACK
    v.setBigUint64(1, BigInt(fields.received), true);
    v.setBigUint64(9, BigInt(fields.serverEpoch ?? 0), true);
    v.setBigUint64(17, BigInt(fields.committed ?? 0), true);
    v.setBigUint64(25, BigInt(fields.oldestIndex ?? 0), true);
    return buf;
  }

  // The non-control (raw input) frames a socket was asked to send.
  function rawInputSends(sock: MockWS): unknown[] {
    const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
    return calls.map((c) => c[0]).filter((arg) => decodeControlFrame(arg) === null);
  }

  // Module state (the `sessions` map, activeId, managed) persists across tests
  // in this file (vitest isolate:false), so each test uses its own session ids
  // to stay isolated rather than relying on a reset that the module does not
  // expose.

  it("does NOT treat a session whose epoch it LEARNED as restarted by a silent ack", () => {
    // The other half, and the reason the seeded/learned distinction exists: an
    // epoch learned from an earlier ack is an observation, and a server that reports
    // none is ordinary operation for it. Resetting live sessions here would be a
    // catastrophic false positive.
    conn.setSession("epoch-learned");
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 222 }));
    expect(onServerRestart).not.toHaveBeenCalled();

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 0 })); // silent this time

    expect(onServerRestart).not.toHaveBeenCalled();
  });

  it("resolves a stable unmanaged session id, so the untabbed path has a key", () => {
    // The unmanaged single-terminal path's identity is minted inside this module
    // from sessionStorage. A consumer keying persisted scrollback by session has
    // nothing else to key it by, and it must be resolvable BEFORE connecting.
    // Module state persists across tests in this file, so drop the active
    // session first: "unmanaged" is defined by there being no session set.
    conn.forgetSession(conn.currentSessionId());
    const first = conn.currentSessionId();
    expect(first).not.toBe("");
    expect(first).toBe(sessionStorage.getItem("vterm-session-id"));
    // Stable within the page: a second read must not mint a second id, or every
    // reader would key its storage differently.
    expect(conn.currentSessionId()).toBe(first);
  });

  it("reports the MANAGED session once one is set, not the unmanaged id", () => {
    conn.setSession("managed-id-read");
    expect(conn.currentSessionId()).toBe("managed-id-read");
  });

  it("routes the socket to ?session=<id> and resumes with a per-sender key derived from it", () => {
    conn.setSession("route-A");
    const sock = allMockWebSockets[0]!;
    // The URL carries the BARE routing id (the server routes on it)...
    expect(sock.url).toContain("session=route-A");
    expect(sock.url).not.toContain("#");

    sock.fireOpen();
    const resume = controlFramesSent(sock).find((m) => m.type === "resume");
    expect(resume).toBeDefined();
    // ...while the resume frame carries the per-sender ledger key:
    // routing id + "#" + a crypto-random per-client instance id, so two
    // devices on one session never share a server-side bytesReceived ledger
    // (a shared ledger acked device B's bytes to device A, whose applyAck
    // then trimmed unacked bytes the server never got from A).
    expect(resume!.sessionId).toMatch(/^route-A#[0-9a-f-]{16,}$/);
    expect(resume!.sessionId).not.toBe("route-A");
    expect(resume!.sentBytes).toBe(0);
  });

  it("keeps ONE instance id for the page lifetime (stable across sessions and reconnects)", () => {
    conn.setSession("stable-A");
    allMockWebSockets.at(-1)!.fireOpen();
    const keyA = controlFramesSent(allMockWebSockets.at(-1)!).find((m) => m.type === "resume")!
      .sessionId as string;

    conn.setSession("stable-B");
    allMockWebSockets.at(-1)!.fireOpen();
    const keyB = controlFramesSent(allMockWebSockets.at(-1)!).find((m) => m.type === "resume")!
      .sessionId as string;

    conn.reconnectNow();
    allMockWebSockets.at(-1)!.fireOpen();
    const keyB2 = controlFramesSent(allMockWebSockets.at(-1)!).find((m) => m.type === "resume")!
      .sessionId as string;

    const instanceOf = (k: string): string => k.slice(k.indexOf("#") + 1);
    // Same page = same sender: the instance suffix is identical everywhere
    // (the server-side ledger key changes only with the session), and a
    // reconnect resumes the SAME ledger rather than minting a new one.
    expect(instanceOf(keyA)).toBe(instanceOf(keyB));
    expect(keyB2).toBe(keyB);
    expect(keyA.startsWith("stable-A#")).toBe(true);
    expect(keyB.startsWith("stable-B#")).toBe(true);
  });

  it("does not replay session A's unacked bytes onto session B after a switch", () => {
    conn.setSession("noreplay-A");
    const a = allMockWebSockets[0]!;
    a.fireOpen();
    a.fireMessage(resumeAckFrame({ received: 0 }));
    // Type into A while connected: the bytes go out on A and stay in flight.
    conn.sendBinary(new Uint8Array([104, 105])); // "hi"
    expect(rawInputSends(a).length).toBe(1);

    // Switch to B. A's socket is torn down; B connects fresh.
    conn.setSession("noreplay-B");
    const b = allMockWebSockets[1]!;
    expect(b).not.toBe(a);
    b.fireOpen();

    // B resumes with ITS OWN counters (0 sent), and its socket never receives
    // A's queued input — no cross-tab replay.
    const resumeB = controlFramesSent(b).find((m) => m.type === "resume");
    expect(resumeB!.sessionId).toMatch(/^noreplay-B#/); // per-sender key
    expect(resumeB!.sentBytes).toBe(0);
    expect(rawInputSends(b).length).toBe(0);
  });

  it("replays a session's own unacked outbox when switched back to it", () => {
    conn.setSession("own-A");
    const a1 = allMockWebSockets[0]!;
    a1.fireOpen();
    a1.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([120])); // "x" into A, sent, never acked

    conn.setSession("own-B"); // leave A with an unacked byte
    allMockWebSockets[1]!.fireOpen();

    conn.setSession("own-A"); // back to A: its outbox must replay on the fresh socket
    const a2 = allMockWebSockets[2]!;
    expect(a2).not.toBe(a1);
    a2.fireOpen();
    a2.fireMessage(resumeAckFrame({ received: 0 })); // server acked nothing yet
    // The unacked "x" is retransmitted on A's new socket.
    expect(rawInputSends(a2).length).toBe(1);
    const resumeA = controlFramesSent(a2).find((m) => m.type === "resume");
    expect(resumeA!.sentBytes).toBe(1);
  });

  it("compares each session's boot-epoch only against its own (no false restart on switch)", () => {
    conn.setSession("epoch-A");
    const a = allMockWebSockets[0]!;
    a.fireOpen();
    a.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));

    // B is a different session with a different process epoch. Switching to it
    // must not read A's epoch and declare a restart.
    conn.setSession("epoch-B");
    const b = allMockWebSockets[1]!;
    b.fireOpen();
    b.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 222 }));
    expect(onServerRestart).not.toHaveBeenCalled();

    // Back to A: A's epoch is unchanged (111), so still no restart.
    conn.setSession("epoch-A");
    const a2 = allMockWebSockets[2]!;
    a2.fireOpen();
    a2.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));
    expect(onServerRestart).not.toHaveBeenCalled();
  });

  it("drops and reports input queued for a process that a new epoch replaced", () => {
    conn.setSession("restart-A");
    const a1 = allMockWebSockets[0]!;
    a1.fireOpen();
    a1.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));
    conn.sendBinary(new Uint8Array([120])); // sent, never acked

    conn.reconnectNow();
    const a2 = allMockWebSockets[1]!;
    a2.fireOpen();
    a2.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 999 }));

    expect(onServerRestart).toHaveBeenCalledTimes(1);
    expect(rawInputSends(a2)).toEqual([]);
  });

  function connectionWithContent(contentLost: (epoch: number | null) => boolean): {
    c: Connection;
    epochs: (number | null)[];
    restarts: ReturnType<typeof vi.fn<() => void>>;
  } {
    const epochs: (number | null)[] = [];
    const restarts = vi.fn<() => void>();
    const c = registerForDispose(
      createConnection({
        ...connectionDeps({
          applyResumeTransition: (ack) => {
            epochs.push(ack.serverEpoch);
            return contentLost(ack.serverEpoch);
          },
        }),
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          onServerRestart: restarts,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    return { c, epochs, restarts };
  }

  it("hands the bound store the ack's epoch, null for a server that reports none", () => {
    const { c, epochs } = connectionWithContent(() => false);
    c.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));
    c.reconnectNow();
    allMockWebSockets.at(-1)!.fireOpen();
    allMockWebSockets.at(-1)!.fireMessage(resumeAckFrame({ received: 0 }));

    expect(epochs).toEqual([111, null]);
    c.dispose();
  });

  it("reports a restart when only the bound store's content was another process's", () => {
    // A fresh connection has no epoch of its own for the session: the content's
    // epoch, which travels with the store, is what detects this restart.
    const { c, restarts } = connectionWithContent((epoch) => epoch === 222);
    c.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 222 }));

    expect(restarts).toHaveBeenCalledTimes(1);
    c.dispose();
  });

  it("drops input typed before the first ack at content the store discards", () => {
    const { c, restarts } = connectionWithContent((epoch) => epoch === 222);
    c.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    c.sendBinary(new Uint8Array([120]));
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 222 }));

    expect(rawInputSends(sock)).toEqual([]);
    expect(c.pendingInputBytes()).toBe(0);
    expect(restarts).toHaveBeenCalledTimes(1);
    c.dispose();
  });

  it("drops input typed before the first ack at restored content a silent ack cannot confirm", () => {
    const { c, restarts } = connectionWithContent((epoch) => epoch === null);
    c.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    c.sendBinary(new Uint8Array([120]));
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ received: 0 }));

    expect(rawInputSends(sock)).toEqual([]);
    expect(restarts).toHaveBeenCalledTimes(1);
    c.dispose();
  });

  it("sends input typed before the first ack when the store keeps its content", () => {
    const { c, restarts } = connectionWithContent(() => false);
    c.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    c.sendBinary(new Uint8Array([120]));
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 222 }));

    expect(rawInputSends(sock)).toHaveLength(1);
    expect(restarts).not.toHaveBeenCalled();
    c.dispose();
  });

  it("keeps input meant for the process the session last acked, whatever the store held", () => {
    // A store moved in from another connection may be discarded while this
    // session's own process is unchanged: its input still belongs there.
    let acks = 0;
    const { c, restarts } = connectionWithContent(() => ++acks === 2);
    c.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));
    c.sendBinary(new Uint8Array([120])); // sent, never acked

    c.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));

    expect(rawInputSends(second)).toHaveLength(1);
    expect(restarts).toHaveBeenCalledTimes(1); // the content loss alone
    c.dispose();
  });

  it("reports once when the same ack loses both the content and the queued input", () => {
    const { c, restarts } = connectionWithContent((epoch) => epoch === 999);
    c.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));
    c.sendBinary(new Uint8Array([120]));

    c.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    // ledgerLost too (ackFlags bit 0), as a new process reports it.
    const ack = new Uint8Array(35);
    ack.set(new Uint8Array(resumeAckFrame({ received: 0, serverEpoch: 999 })));
    ack[33] = WIRE_PROTOCOL_VERSION;
    ack[34] = 1;
    second.fireMessage(ack.buffer);

    expect(restarts).toHaveBeenCalledTimes(1);
    c.dispose();
  });

  it("does not report an epoch change that dropped no input and no content", () => {
    // The renderer owns the content's epoch (this suite's renderer holds none),
    // so a new process with nothing queued for the old one lost nothing here.
    conn.setSession("restart-empty");
    const a1 = allMockWebSockets[0]!;
    a1.fireOpen();
    a1.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 111 }));

    conn.reconnectNow();
    const a2 = allMockWebSockets[1]!;
    a2.fireOpen();
    a2.fireMessage(resumeAckFrame({ received: 0, serverEpoch: 999 }));

    expect(onServerRestart).not.toHaveBeenCalled();
  });

  it("forgetSession drops the active session and tears down its socket", () => {
    conn.setSession("forget-A");
    const a = allMockWebSockets[0]!;
    a.fireOpen();
    expect(a.closed).toBe(false);

    conn.forgetSession("forget-A");
    expect(a.closed).toBe(true);
    // No reconnect is scheduled for a forgotten session.
    vi.advanceTimersByTime(20_000);
    expect(allMockWebSockets.length).toBe(1);
  });
});

describe("the unmanaged session token is cryptographically random", () => {
  // The connection mints the id the first time `currentSessionId()` is read on
  // an unmanaged instance, under its own sessionStorage key.
  const KEY = "vterm-session-id:token-test";

  function mint(key = KEY): string {
    sessionStorage.removeItem(key);
    return registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
        sessionIdKey: key,
      }),
    ).currentSessionId();
  }

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    sessionStorage.removeItem(KEY);
    sessionStorage.removeItem(`${KEY}:b`);
  });

  it("delegates to crypto.randomUUID when available", () => {
    vi.stubGlobal("crypto", {
      randomUUID: () => "11111111-2222-3333-4444-555555555555",
      getRandomValues: () => {
        throw new Error("should not be called when randomUUID exists");
      },
    });
    expect(mint()).toBe("11111111-2222-3333-4444-555555555555");
  });

  it("falls back to crypto.getRandomValues (a CSPRNG) when randomUUID is absent", () => {
    // randomUUID requires a secure context; getRandomValues does not, so
    // this is the path taken on a plain-HTTP origin.
    const getRandomValues = vi.fn((arr: Uint8Array) => {
      for (let i = 0; i < arr.length; i++) {
        arr[i] = i;
      }
      return arr;
    });
    vi.stubGlobal("crypto", { getRandomValues });

    const id = mint();

    // The output IS the CSPRNG bytes rendered as hex, so it proves the fallback
    // consulted getRandomValues (asserting the exact call count would pin an
    // internal detail — reading 16 bytes in one call vs several is not part of
    // the contract). 16 bytes -> 32 lowercase hex chars; deterministic here.
    expect(getRandomValues).toHaveBeenCalled();
    expect(id).toBe("000102030405060708090a0b0c0d0e0f");
  });

  it("produces a 128-bit lowercase-hex token via the getRandomValues fallback", () => {
    // Use the environment's real CSPRNG, asserting only on shape so the
    // test stays deterministic without pinning the bytes.
    const realGet = globalThis.crypto.getRandomValues.bind(globalThis.crypto);
    vi.stubGlobal("crypto", { getRandomValues: realGet });

    const a = mint();
    const b = mint(`${KEY}:b`);

    expect(a).toMatch(/^[0-9a-f]{32}$/);
    expect(b).toMatch(/^[0-9a-f]{32}$/);
    expect(a).not.toBe(b);
  });

  it("never falls back to Math.random", () => {
    const mathRandom = vi.spyOn(Math, "random");
    vi.stubGlobal("crypto", {
      getRandomValues: (arr: Uint8Array) => arr,
    });

    mint();

    expect(mathRandom).not.toHaveBeenCalled();
  });

  it("fails closed when no Web Crypto RNG is available (no guessable token)", () => {
    // crypto present but without either method, e.g. a stripped global.
    vi.stubGlobal("crypto", {});
    expect(() => mint()).toThrow(/secure RNG/);
  });
});

describe("connection: an unmanaged connection's resume key", () => {
  const KEY = "vterm-session-id:resume-key-test";

  beforeEach(() => {
    allMockWebSockets.length = 0;
    sessionStorage.removeItem(KEY);
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
  });

  afterEach(() => {
    sessionStorage.removeItem(KEY);
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function openUnmanaged(): { conn: Connection; key: string | undefined } {
    const c = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
        sessionIdKey: KEY,
      }),
    );
    c.connect();
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    const resumes = controlFramesSent(sock).filter((m) => m.type === "resume");
    expect(resumes).toHaveLength(1);
    return { conn: c, key: resumes[0]!.sessionId };
  }

  it("suffixes the sessionStorage id with the page instance", () => {
    const { conn: c, key } = openUnmanaged();
    expect(key).toMatch(new RegExp(`^${c.currentSessionId()}#[0-9a-f-]{16,}$`));
  });

  it("gives two pages sharing one sessionStorage id distinct keys", () => {
    // A duplicated tab copies sessionStorage, so both pages read the same id.
    const first = openUnmanaged();
    const second = openUnmanaged();
    expect(second.conn.currentSessionId()).toBe(first.conn.currentSessionId());
    expect(second.key).not.toBe(first.key);
  });
});

describe("connection: a process-exited close (4001) is definitive, not transient", () => {
  // The server closes with the application code 4001 (statusProcessExited)
  // when the session's child process has ended. Reconnecting such a session
  // can only replay its final screen and earn another 4001, so when the
  // consumer wires onProcessExit the module must treat the close as an END —
  // no onClose, no backoff reconnect. Without the callback, the legacy
  // transient treatment must be preserved bit-for-bit (existing consumers).
  let onClose: ReturnType<typeof vi.fn<() => void>>;
  let onProcessExit: ReturnType<
    typeof vi.fn<(close: { readonly code: number; readonly reason: string }) => void>
  >;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onClose = vi.fn<() => void>();
    onProcessExit = vi.fn<(close: { readonly code: number; readonly reason: string }) => void>();
  });

  afterEach(() => {
    conn.disconnect(); // drop any live socket so state doesn't leak into later tests
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function initWith(cb: { withProcessExit: boolean }): void {
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage: vi.fn(),
          onOpen: () => undefined,
          onClose,
          ...(cb.withProcessExit ? { onProcessExit } : {}),
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  }

  it("routes a 4001 close to onProcessExit and schedules no reconnect", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-A");
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    sock.fireClose(4001);

    expect(onProcessExit).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();
    // No backoff reconnect for a definitive close: even far past the maximum
    // backoff (8s + jitter), no replacement socket is created.
    vi.advanceTimersByTime(60_000);
    expect(allMockWebSockets.length).toBe(1);
  });

  it("passes a 4001's reason to onProcessExit and drops a 4004's server text", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-R");
    allMockWebSockets[0]!.fireOpen();
    allMockWebSockets[0]!.fireClose(4001, "start_failed");
    conn.connect();
    allMockWebSockets[1]!.fireOpen();
    allMockWebSockets[1]!.fireClose(4004, "unknown session");
    conn.connect();
    allMockWebSockets[2]!.fireOpen();
    allMockWebSockets[2]!.fireClose(4001);

    expect(onProcessExit.mock.calls).toEqual([
      [{ code: 4001, reason: "start_failed" }],
      [{ code: 4004, reason: "" }],
      [{ code: 4001, reason: "" }],
    ]);
  });

  it("keeps the legacy transient treatment for 4001 when onProcessExit is not wired", () => {
    initWith({ withProcessExit: false });
    conn.setSession("procexit-B");
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    sock.fireClose(4001);

    expect(onClose).toHaveBeenCalledTimes(1);
    // The backoff reconnect fires (500ms initial + <250ms jitter).
    vi.advanceTimersByTime(10_000);
    expect(allMockWebSockets.length).toBe(2);
  });

  it("keeps the transient treatment for a non-4001 close even with onProcessExit wired", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-C");
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    sock.fireClose(1006); // abnormal closure: a genuine transient drop

    expect(onProcessExit).not.toHaveBeenCalled();
    expect(onClose).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(10_000);
    expect(allMockWebSockets.length).toBe(2);
  });

  it("refuses the wake path after a 4001, so an ended session opens no socket", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-D");
    allMockWebSockets[0]!.fireOpen();
    allMockWebSockets[0]!.fireClose(4001);

    conn.reconnectNow();

    expect(allMockWebSockets.length).toBe(1);
  });

  it("reconnects an ended session on an explicit connect, or a setSession back onto it", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-E");
    allMockWebSockets[0]!.fireOpen();
    allMockWebSockets[0]!.fireClose(4001);

    conn.connect();
    expect(allMockWebSockets.length).toBe(2);
    expect(allMockWebSockets[1]!.url).toContain("session=procexit-E");

    allMockWebSockets[1]!.fireOpen();
    allMockWebSockets[1]!.fireClose(4001);
    conn.setSession("procexit-E");
    expect(allMockWebSockets.length).toBe(3);
  });

  it("leaves the ended state when another session is shown or the session is forgotten", () => {
    initWith({ withProcessExit: true });
    conn.setSession("procexit-F");
    allMockWebSockets[0]!.fireOpen();
    allMockWebSockets[0]!.fireClose(4004);

    conn.forgetSession("procexit-F");
    conn.setSession("procexit-G");
    allMockWebSockets[1]!.fireOpen();
    conn.reconnectNow();

    expect(allMockWebSockets.length).toBe(3);
  });

  it("routes an unknown-session close (4004) to the same definitive path as 4001", () => {
    // The server accepts a WS to an id it does not know and closes 4004
    // (statusUnknownSession) precisely so the client can READ the reason (a
    // pre-upgrade 404 is an opaque 1006). Reconnecting can only earn another
    // 4004, so it must take the ended path, never the backoff loop.
    initWith({ withProcessExit: true });
    conn.setSession("unknown-A");
    const sock = allMockWebSockets[0]!;
    sock.fireOpen();

    sock.fireClose(4004);

    expect(onProcessExit).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();
    vi.advanceTimersByTime(60_000);
    expect(allMockWebSockets.length).toBe(1);
  });
});

describe("connection: ledger-loss signal, ackOnly trimming, wire-version surface", () => {
  // The resumeAck's ledgerLost flag decides the bytesAcked === 0 duplicate-replay
  // branch (drop and notify, never replay), a bare ackOnly frame trims the outbox
  // when input produced no output frame, and the resumeAck's serverWireVersion
  // tail surfaces a protocol skew through onWireVersionMismatch. Frames are
  // hand-built byte mirrors of the Go encoders (wire-golden.node.test.ts pins
  // the exact cross-language bytes).
  let onMessage: ReturnType<typeof vi.fn<(msg: ServerMessage) => void>>;
  let onServerRestart: ReturnType<typeof vi.fn<() => void>>;
  let onWireVersionMismatch: ReturnType<typeof vi.fn<(server: number, client: number) => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onMessage = vi.fn<(msg: ServerMessage) => void>();
    onServerRestart = vi.fn<() => void>();
    onWireVersionMismatch = vi.fn<(server: number, client: number) => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onServerRestart,
          onWireVersionMismatch,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  // resumeAck frame bytes, mirroring encodeResumeAck (wire_binary.go).
  // 33-byte form = pre-tail server; 35-byte form adds serverWireVersion +
  // ackFlags (bit0 = ledgerLost). epoch defaults to 0 so the restart
  // detector stays out of these tests' way.
  function resumeAckFrame(opts: {
    received: number;
    version?: number;
    ledgerLost?: boolean;
    legacy33?: boolean;
  }): ArrayBuffer {
    const len = opts.legacy33 ? 33 : 35;
    const buf = new ArrayBuffer(len);
    const v = new DataView(buf);
    v.setUint8(0, 2); // MSG_RESUME_ACK
    v.setBigUint64(1, BigInt(opts.received), true);
    v.setBigUint64(9, 0n, true); // serverEpoch: 0 = skip restart detection
    v.setBigUint64(17, 0n, true); // committed
    v.setBigUint64(25, 0n, true); // oldestIndex
    if (!opts.legacy33) {
      v.setUint8(33, opts.version ?? 3);
      v.setUint8(34, opts.ledgerLost ? 1 : 0);
    }
    return buf;
  }

  // ackOnly frame bytes, mirroring encodeAckOnly: [1B type=7][8B ack].
  function ackOnlyFrame(ack: number): ArrayBuffer {
    const buf = new ArrayBuffer(9);
    const v = new DataView(buf);
    v.setUint8(0, 7); // MSG_ACK_ONLY
    v.setBigUint64(1, BigInt(ack), true);
    return buf;
  }

  // Raw (non-control) frames handed to sock.send — i.e. PTY input bytes,
  // including retransmitOutbox replays. Control frames start with 0x00.
  function rawInputSends(sock: MockWS): Uint8Array[] {
    const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
    const out: Uint8Array[] = [];
    for (const c of calls) {
      const a = c[0];
      const bytes =
        a instanceof Uint8Array ? a : a instanceof ArrayBuffer ? new Uint8Array(a) : null;
      if (bytes && bytes.length > 0 && bytes[0] !== 0x00) {
        out.push(bytes);
      }
    }
    return out;
  }

  it("ledgerLost resumeAck drops the unacked outbox (no duplicate replay) and notifies", () => {
    conn.setSession(freshSessionId()); // opens a socket via reconnectNow
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([1, 2, 3])); // applied by the server, never acked

    // Reconnect: the resume claims sentBytes=3; the server's ledger is gone
    // (idle GC) and says so explicitly.
    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    expect(second).not.toBe(first);
    second.fireOpen();
    expect(controlFramesSent(second).at(-1)?.sentBytes).toBe(3);

    second.fireMessage(resumeAckFrame({ received: 0, ledgerLost: true }));

    expect(rawInputSends(second)).toEqual([]); // outbox dropped, NOT replayed
    expect(onServerRestart).toHaveBeenCalledTimes(1); // drop-and-notify
  });

  it("ledgerLost resumeAck with a fully-acked outbox resets silently (no false restart banner)", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([1, 2, 3]));
    first.fireMessage(ackOnlyFrame(3)); // the server received and acked all 3

    // The socket drops (a phone screen sleeping), the server's idle GC reclaims
    // the ledger, and the reconnect's resume key misses. sentBytes === the GC'd
    // ledger's bytes_received, so nothing was ever at risk.
    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 0, ledgerLost: true }));

    expect(rawInputSends(second)).toEqual([]); // nothing to replay
    expect(onServerRestart).not.toHaveBeenCalled(); // nothing lost, so nothing to announce
  });

  it("resets the byte counters on a forgotten ledger so later acks still trim", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([1, 2, 3]));
    first.fireMessage(ackOnlyFrame(3));

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 0, ledgerLost: true }));

    // The server's replacement ledger counts from zero. If the client had kept
    // bytesAcked=3, this ack would read as stale in applyAck and the outbox
    // would never trim again.
    conn.sendBinary(new Uint8Array([9]));
    second.fireMessage(ackOnlyFrame(1));
    conn.reconnectNow();
    const third = allMockWebSockets.at(-1)!;
    third.fireOpen();
    expect(controlFramesSent(third).at(-1)?.sentBytes).toBe(1);
    third.fireMessage(resumeAckFrame({ received: 1 }));
    expect(rawInputSends(third)).toEqual([]); // acked, so nothing replayed
  });

  it("a clear ledgerLost flag keeps the legacy in-transit-loss replay (received=0, bytesAcked=0)", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([1, 2, 3])); // lost in transit, never applied

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 0, ledgerLost: false }));

    // Key hit with a genuinely-zero ledger: replay is CORRECT and must survive.
    expect(rawInputSends(second).map((b) => Array.from(b))).toEqual([[1, 2, 3]]);
    expect(onServerRestart).not.toHaveBeenCalled();
  });

  it("ackOnly trims the outbox so a later reconnect retransmits nothing", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame({ received: 0 }));
    conn.sendBinary(new Uint8Array([1, 2, 3]));

    first.fireMessage(ackOnlyFrame(3)); // quiet-input ack (no content frame)
    expect(onMessage).not.toHaveBeenCalled(); // transport-internal, not forwarded

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame({ received: 3 }));

    expect(rawInputSends(second)).toEqual([]); // nothing unacked to replay
    expect(onServerRestart).not.toHaveBeenCalled();
  });

  it("warns on a future server revision but keeps the socket usable", () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {
      /* silence */
    });
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();

    sock.fireMessage(resumeAckFrame({ received: 0, version: 99 }));
    expect(onWireVersionMismatch).toHaveBeenCalledWith(99, WIRE_PROTOCOL_VERSION);
    expect(warn).toHaveBeenCalled();
    expect(sock.close).not.toHaveBeenCalled();

    // Supported-range servers (v3 sentinel peer, v4 current) are normal
    // pairings and produce no mismatch noise.
    onWireVersionMismatch.mockClear();
    sock.fireMessage(resumeAckFrame({ received: 0, version: 3 }));
    expect(onWireVersionMismatch).not.toHaveBeenCalled();
    sock.fireMessage(resumeAckFrame({ received: 0, version: 4 }));
    expect(onWireVersionMismatch).not.toHaveBeenCalled();

    // Version-silent old server (33-byte resumeAck, no tail): tolerated.
    sock.fireMessage(resumeAckFrame({ received: 0, legacy33: true }));
    expect(onWireVersionMismatch).not.toHaveBeenCalled();
    warn.mockRestore();
  });

  it("refuses an explicit below-floor server revision and blocks reconnects", () => {
    const onWireIncompatible = vi.fn();
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {
      /* silence */
    });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onServerRestart,
          onWireVersionMismatch,
          onWireIncompatible,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();

    sock.fireMessage(resumeAckFrame({ received: 0, version: 2 }));

    expect(onWireVersionMismatch).toHaveBeenCalledWith(2, WIRE_PROTOCOL_VERSION);
    expect(onWireIncompatible).toHaveBeenCalledWith(
      expect.objectContaining({
        source: "server-version",
        serverVersion: 2,
        clientVersion: WIRE_PROTOCOL_VERSION,
        minimumServerVersion: 3,
      }),
    );
    expect(sock.close).toHaveBeenCalledWith(4002, expect.stringContaining("upgrade the server"));
    vi.advanceTimersByTime(60_000);
    conn.reconnectNow(); // wake/manual reconnect cannot bypass the terminal state
    expect(allMockWebSockets).toHaveLength(1);
    warn.mockRestore();
  });

  it("treats a server 4002 rejection as definitive and surfaces incompatibility", () => {
    const onClose = vi.fn();
    const onWireIncompatible = vi.fn();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onOpen: () => undefined,
          onClose,
          onWireIncompatible,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();

    sock.fireClose(4002);

    expect(onWireIncompatible).toHaveBeenCalledWith(
      expect.objectContaining({ source: "server-close", clientVersion: WIRE_PROTOCOL_VERSION }),
    );
    expect(onClose).not.toHaveBeenCalled();
    vi.advanceTimersByTime(60_000);
    conn.reconnectNow();
    expect(allMockWebSockets).toHaveLength(1);
  });
});

describe("connection: v4 typed-framing negotiation (see WIRE_PROTOCOL_VERSION in wire-compatibility.ts)", () => {
  // The client half of the handshake: binary bootstrap resume first on every
  // socket, text `upgrade` as the FIRST message after proof and before any
  // retransmit, text controls only after upgrade, v3 mode against old servers,
  // per-socket state (fresh sockets re-bootstrap), the stale-Blob guard, and the
  // single input encoder (v3-mode leading-NUL split against v4 verbatim).
  let onMessage: ReturnType<typeof vi.fn<(msg: ServerMessage) => void>>;
  let onServerRestart: ReturnType<typeof vi.fn<() => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    onMessage = vi.fn<(msg: ServerMessage) => void>();
    onServerRestart = vi.fn<() => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onServerRestart,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function resumeAckV4(received = 0): ArrayBuffer {
    const buf = new ArrayBuffer(35);
    const v = new DataView(buf);
    v.setUint8(0, 2);
    v.setBigUint64(1, BigInt(received), true);
    v.setBigUint64(9, 0n, true);
    v.setBigUint64(17, 0n, true);
    v.setBigUint64(25, 0n, true);
    v.setUint8(33, 4); // serverWireVersion = 4 (proof)
    v.setUint8(34, 0);
    return buf;
  }

  function resumeAckV3(received = 0): ArrayBuffer {
    const buf = new ArrayBuffer(33); // tail-absent old server
    const v = new DataView(buf);
    v.setUint8(0, 2);
    v.setBigUint64(1, BigInt(received), true);
    v.setBigUint64(9, 0n, true);
    v.setBigUint64(17, 0n, true);
    v.setBigUint64(25, 0n, true);
    return buf;
  }

  // All sends on a socket, classified: "text" (string), "control" (binary
  // 0x00-sentinel), or "input" (other binary).
  function sendLog(sock: MockWS): { kind: string; text?: string; bytes?: number[] }[] {
    const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
    return calls.map((c) => {
      const a = c[0];
      if (typeof a === "string") {
        return { kind: "text", text: a };
      }
      const bytes =
        a instanceof Uint8Array ? a : a instanceof ArrayBuffer ? new Uint8Array(a) : null;
      if (!bytes) {
        return { kind: "other" };
      }
      // A binary frame is a v3 control iff 0x00 + valid control JSON; the first
      // byte alone cannot distinguish it from v4 full-alphabet input (the
      // ambiguity typed framing exists to remove), so classify by parseability
      // like the server's fallback does.
      if (bytes.length > 1 && bytes[0] === 0x00) {
        try {
          JSON.parse(new TextDecoder().decode(bytes.subarray(1)));
          return { kind: "control", bytes: Array.from(bytes) };
        } catch {
          // fall through: 0x00-leading input
        }
      }
      return { kind: "input", bytes: Array.from(bytes) };
    });
  }

  it("bootstrap resume is message one even when onOpen sends immediately", () => {
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onOpen: () => {
            conn.sendResize();
            conn.sendBinary(new Uint8Array([65]));
          },
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();

    const types = controlFramesSent(sock).map((m) => m.type);
    expect(types.slice(0, 2)).toEqual(["resize", "resume"]);
    const log = sendLog(sock);
    expect(log.slice(0, 2).map((e) => e.kind)).toEqual(["control", "control"]);
    expect(log.some((e) => e.kind === "input")).toBe(false); // input waits for the resumeAck
  });

  it("upgrades on v4 proof: text upgrade precedes the retransmit, later controls are text", () => {
    let cols = 80;
    conn.dispose();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols, rows: 24 }),
        },
      }),
    );
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    conn.sendBinary(new Uint8Array([1, 2, 3])); // unacked at proof time

    const sendsBefore = sendLog(sock).length;
    sock.fireMessage(resumeAckV4(0));

    const after = sendLog(sock).slice(sendsBefore);
    expect(after[0]?.kind).toBe("text"); // the upgrade transition, FIRST
    expect(JSON.parse(after[0]!.text!)).toEqual({ type: "upgrade" });
    expect(after[1]?.kind).toBe("input"); // retransmit follows the latch
    expect(after[1]?.bytes).toEqual([1, 2, 3]);

    cols = 100;
    conn.sendResize();
    const last = sendLog(sock).at(-1)!;
    expect(last.kind).toBe("text");
    expect((JSON.parse(last.text!) as { type: string }).type).toBe("resize");
  });

  it("stays in v3 mode against old servers (tail-absent resumeAck)", () => {
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckV3(0));

    conn.sendResize();
    const last = sendLog(sock).at(-1)!;
    expect(last.kind).toBe("control"); // still binary sentinel
    expect(sendLog(sock).some((s) => s.kind === "text")).toBe(false);
  });

  it("a fresh socket re-bootstraps in v3 mode after an upgraded one", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckV4(0));
    expect(sendLog(first).some((s) => s.kind === "text")).toBe(true); // upgraded

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    const log = sendLog(second);
    expect(log[0]?.kind).toBe("control"); // binary bootstrap again
    conn.sendResize();
    expect(sendLog(second).at(-1)?.kind).toBe("control"); // no proof yet → binary
  });

  it("v3-mode input splits leading NULs; upgraded input goes verbatim", () => {
    conn.setSession(freshSessionId());
    const v3 = allMockWebSockets.at(-1)!;
    v3.fireOpen();
    v3.fireMessage(resumeAckV3(0)); // an old server: no proof, no upgrade

    // v3 mode: leading NULs go out as solitary frames.
    conn.sendBinary(new Uint8Array([0, 0, 65]));
    expect(
      sendLog(v3)
        .filter((s) => s.kind === "input")
        .map((s) => s.bytes),
    ).toEqual([[0], [0], [65]]);

    // Upgraded, the same shape goes out as ONE full-alphabet frame.
    conn.reconnectNow();
    const v4 = allMockWebSockets.at(-1)!;
    v4.fireOpen();
    v4.fireMessage(resumeAckV4(3)); // acks the 3 bytes already sent
    conn.sendBinary(new Uint8Array([0, 66]));
    expect(
      sendLog(v4)
        .filter((s) => s.kind === "input")
        .at(-1)?.bytes,
    ).toEqual([0, 66]);
  });

  it("v3 reconnect replay splits a leading-NUL chunk (the F5 regression)", () => {
    // The defect class: a replay bypassing the live-send encoder.
    // A leading-NUL chunk left unacked across a reconnect to a v3 server
    // (tail-absent resumeAck) must be retransmitted SPLIT — solitary [0]
    // then [65] — with no text frame anywhere on the socket.
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckV3(0));
    conn.sendBinary(new Uint8Array([0, 65]));

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckV3(0)); // old server: no proof, no upgrade

    const log = sendLog(second);
    expect(log.some((s) => s.kind === "text")).toBe(false);
    expect(log.filter((s) => s.kind === "input").map((s) => s.bytes)).toEqual([[0], [65]]);
  });

  it("retransmit uses the socket's framing mode (split in v3, verbatim after upgrade)", () => {
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckV3(0));
    conn.sendBinary(new Uint8Array([0, 65])); // v3 mode live send: split into [0],[65]

    // Reconnect to a v4 server with the chunk still unacked: the retransmit
    // happens AFTER the upgrade, so it goes out verbatim as one frame.
    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckV4(0));
    const log = sendLog(second);
    const firstText = log.findIndex((s) => s.kind === "text");
    const firstInput = log.findIndex((s) => s.kind === "input");
    expect(firstText).toBeGreaterThanOrEqual(0);
    expect(firstInput).toBeGreaterThan(firstText); // latch precedes retransmit
    expect(log[firstInput]?.bytes).toEqual([0, 65]); // verbatim, not split
  });

  it("a stale Blob resumeAck from a superseded socket cannot upgrade or retransmit on the new one", async () => {
    vi.useRealTimers(); // Blob.arrayBuffer() is a real microtask hop
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    conn.sendBinary(new Uint8Array([1, 2, 3]));

    // Deliver the proof as a Blob (iOS path) and supersede the socket before
    // the async conversion resolves.
    first.fireMessage(new Blob([new Uint8Array(resumeAckV4(0))]));
    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();

    await new Promise((r) => setTimeout(r, 10)); // let the Blob chain drain

    // The stale proof must not have upgraded the NEW socket…
    conn.sendResize();
    expect(sendLog(second).at(-1)?.kind).toBe("control");
    // …nor triggered a retransmit on it (only the bootstrap resume + resize).
    expect(sendLog(second).filter((s) => s.kind === "input")).toEqual([]);
    expect(onServerRestart).not.toHaveBeenCalled();
  });
});

describe("connection: the DEC modes are the current socket's server's", () => {
  // The server's screen owns the modes, and a client may encode input only under
  // modes the current socket's server announced. Every other moment (creation,
  // a connect, a close, a session switch) leaves them unknown, and a switch
  // resets them to power-on, never to a snapshot the server may have changed
  // since (a shell that turned bracketed paste back on while another tab showed).
  let modes: ModeState;
  let resyncGesture: ReturnType<typeof vi.fn<() => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState();
    resyncGesture = vi.fn<() => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        mouse: { resyncGesture },
        callbacks: {
          onMessage: vi.fn(),
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  // Binary MSG_MODES frame mirroring wire_binary.go: type(1) + inputAck(8) +
  // flags(1) + mouseMode(2) + kbdFlags(1).
  function modesFrame(fields: {
    bracketed?: boolean;
    appCursor?: boolean;
    kbdFlags?: number;
    mouseMode?: number;
  }): ArrayBuffer {
    const buf = new ArrayBuffer(13);
    const v = new DataView(buf);
    v.setUint8(0, 3); // MSG_MODES
    v.setBigUint64(1, 0n, true);
    let flags = 0;
    if (fields.bracketed ?? false) {
      flags |= 1;
    }
    if (fields.appCursor ?? false) {
      flags |= 2;
    }
    v.setUint8(9, flags);
    v.setUint16(10, fields.mouseMode ?? 0, true);
    v.setUint8(12, fields.kbdFlags ?? 0);
    return buf;
  }

  it("a switch restores power-on modes, not a cached snapshot, and stays unknown until the modes frame", () => {
    conn.setSession("modes-A");
    const a = allMockWebSockets.at(-1)!;
    a.fireOpen();
    a.fireMessage(modesFrame({ bracketed: true, appCursor: true, kbdFlags: 1 }));
    expect(modes.isKnown()).toBe(true);

    conn.setSession("modes-B");
    allMockWebSockets.at(-1)!.fireOpen();
    allMockWebSockets.at(-1)!.fireMessage(modesFrame({ mouseMode: 1000 }));
    conn.setSession("modes-A");

    expect(modes.isKnown()).toBe(false);
    expect(modes.snapshot()).toEqual(POWER_ON_MODES);
    const a2 = allMockWebSockets.at(-1)!;
    a2.fireOpen();
    a2.fireMessage(modesFrame({ bracketed: false, appCursor: true }));
    expect(modes.isKnown()).toBe(true);
    expect(modes.isApplicationCursor()).toBe(true);
    expect(mapKeyboardEvent(new KeyboardEvent("keydown", { key: "ArrowUp" }), modes)).toEqual({
      kind: "send",
      bytes: "\x1bOA",
    });
  });

  it("is unknown from creation, and again on every reconnect and close", () => {
    expect(modes.isKnown()).toBe(false);
    conn.setSession("modes-C");
    const c = allMockWebSockets.at(-1)!;
    c.fireOpen();
    expect(modes.isKnown()).toBe(false);
    c.fireMessage(modesFrame({}));
    expect(modes.isKnown()).toBe(true);

    conn.reconnectNow();
    expect(modes.isKnown()).toBe(false);
    const c2 = allMockWebSockets.at(-1)!;
    c2.fireOpen();
    c2.fireMessage(modesFrame({}));
    c2.fireClose(1006);
    expect(modes.isKnown()).toBe(false);
  });

  function resumeAckFrame(): ArrayBuffer {
    const ack = new ArrayBuffer(33); // received 0, no epoch, no tail
    new DataView(ack).setUint8(0, 2);
    return ack;
  }

  it("resyncs the mouse gesture once, at the resumeAck, when the modes frame came first", () => {
    conn.setSession("modes-D");
    const d = allMockWebSockets.at(-1)!;
    d.fireOpen();
    d.fireMessage(modesFrame({ mouseMode: 1002 }));
    expect(resyncGesture).not.toHaveBeenCalled();

    d.fireMessage(resumeAckFrame());
    d.fireMessage(modesFrame({ mouseMode: 1000 }));

    expect(resyncGesture).toHaveBeenCalledTimes(1);
  });

  it("resyncs the mouse gesture once, at the modes frame, when the resumeAck came first", () => {
    conn.setSession("modes-D2");
    const d = allMockWebSockets.at(-1)!;
    d.fireOpen();
    d.fireMessage(resumeAckFrame());
    expect(resyncGesture).not.toHaveBeenCalled();

    d.fireMessage(modesFrame({ mouseMode: 1002 }));
    d.fireMessage(modesFrame({ mouseMode: 1000 }));
    expect(resyncGesture).toHaveBeenCalledTimes(1);

    conn.reconnectNow();
    const d2 = allMockWebSockets.at(-1)!;
    d2.fireOpen();
    d2.fireMessage(resumeAckFrame());
    d2.fireMessage(modesFrame({ mouseMode: 1000 }));
    expect(resyncGesture).toHaveBeenCalledTimes(2);
  });

  it("takes a resumed socket's first screen frame as known, from a server that sends no modes frame", () => {
    conn.setSession("modes-E");
    const e = allMockWebSockets.at(-1)!;
    e.fireOpen();
    e.fireMessage(resumeAckFrame());
    expect(modes.isKnown()).toBe(false);

    const screen = new ArrayBuffer(27); // a screen frame with no changed rows
    new DataView(screen).setUint8(0, 0);
    e.fireMessage(screen);

    expect(modes.isKnown()).toBe(true);
  });
});

describe("connection: a socket's input waits for its first size", () => {
  // The server resizes a fresh PTY only when a size arrives, so a byte that
  // reaches it first runs at the PTY's default size: a command typed at a
  // brand-new session would see a 20-column terminal.
  let size: { cols: number; rows: number } | null;
  let onInputReady: ReturnType<typeof vi.fn<(s: { cols: number; rows: number }) => void>>;
  let onServerRestart: ReturnType<typeof vi.fn<() => void>>;

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    size = null;
    onInputReady = vi.fn<(s: { cols: number; rows: number }) => void>();
    onServerRestart = vi.fn<() => void>();
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage: vi.fn(),
          onOpen: () => undefined,
          onClose: () => undefined,
          onInputReady,
          onServerRestart,
          computeSize: () => ({ cols: 120, rows: 40 }),
          initialSize: () => size,
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function resumeAckFrame(serverEpoch = 0): ArrayBuffer {
    const ack = new ArrayBuffer(33); // received 0, no tail; epoch 0 is "none"
    const v = new DataView(ack);
    v.setUint8(0, 2);
    v.setBigUint64(9, BigInt(serverEpoch), true);
    return ack;
  }

  // Each send in order: "resize", "resume" or the input bytes as text.
  function wireLog(sock: MockWS): string[] {
    const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
    return calls.map((c) => {
      const frame = decodeControlFrame(c[0]);
      if (frame !== null) {
        return frame.type ?? "control";
      }
      const a = c[0];
      const bytes = a instanceof ArrayBuffer ? new Uint8Array(a) : (a as Uint8Array);
      return new TextDecoder().decode(bytes);
    });
  }

  it("holds input typed before the socket could measure itself until its first resize", () => {
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame());
    conn.sendBinary(new TextEncoder().encode("ls\r"));
    expect(wireLog(sock)).toEqual(["resume"]);

    conn.sendResize();

    expect(wireLog(sock)).toEqual(["resume", "resize", "ls\r"]);
    expect(onInputReady).toHaveBeenCalledExactlyOnceWith({ cols: 120, rows: 40 });
  });

  it("sends a mouse report only once the socket announced its size", () => {
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame());

    expect(conn.sendEphemeral("\x1b[<0;10;5M")).toBe(false);
    conn.sendResize();
    expect(conn.sendEphemeral("\x1b[<0;10;5M")).toBe(true);
  });

  it("reports input ready once per socket, at its resume, with the size it announced", () => {
    size = { cols: 100, rows: 30 };
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    expect(onInputReady).not.toHaveBeenCalled();
    first.fireMessage(resumeAckFrame());
    expect(onInputReady).toHaveBeenCalledExactlyOnceWith({ cols: 100, rows: 30 });

    conn.sendResize(); // a new size on the same socket starts nothing new
    expect(onInputReady).toHaveBeenCalledTimes(1);

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame());
    expect(onInputReady).toHaveBeenCalledTimes(2);
    expect(onInputReady).toHaveBeenLastCalledWith({ cols: 100, rows: 30 });
  });

  it("delivers a command sent on input ready to the shell a server restart replaced", () => {
    size = { cols: 100, rows: 30 };
    conn.setSession(freshSessionId());
    const first = allMockWebSockets.at(-1)!;
    first.fireOpen();
    first.fireMessage(resumeAckFrame(111));
    conn.sendBinary(new TextEncoder().encode("x")); // sent to the old shell, never acked
    onInputReady.mockImplementation(() => {
      conn.sendBinary(new TextEncoder().encode("make\r"));
    });

    conn.reconnectNow();
    const second = allMockWebSockets.at(-1)!;
    second.fireOpen();
    second.fireMessage(resumeAckFrame(999));

    expect(onServerRestart).toHaveBeenCalledTimes(1);
    expect(wireLog(second)).toEqual(["resize", "resume", "make\r"]);
  });

  it("puts input queued before the open after the open's size and the resume", () => {
    size = { cols: 100, rows: 30 };
    conn.setSession(freshSessionId());
    conn.sendBinary(new TextEncoder().encode("a"));
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame());

    expect(wireLog(sock)).toEqual(["resize", "resume", "a"]);
  });
});

describe("connection: whether input sent now goes out", () => {
  // A host deciding at an arbitrary moment whether to send or queue reads this;
  // every socket end must read false at once, the ones that fire no callback too.
  let readAtReady: boolean[];

  beforeEach(() => {
    allMockWebSockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    readAtReady = [];
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        callbacks: {
          onMessage: vi.fn(),
          onOpen: () => undefined,
          onClose: () => undefined,
          onProcessExit: () => undefined,
          onWireIncompatible: () => undefined,
          onInputReady: () => {
            readAtReady.push(conn.inputReady());
          },
          computeSize: () => ({ cols: 120, rows: 40 }),
          initialSize: () => ({ cols: 120, rows: 40 }),
        },
      }),
    );
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function resumeAckFrame(): ArrayBuffer {
    const ack = new ArrayBuffer(33); // received 0, no tail, epoch 0
    new DataView(ack).setUint8(0, 2);
    return ack;
  }

  function ready(id = freshSessionId()): MockWS {
    conn.setSession(id);
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    sock.fireMessage(resumeAckFrame());
    return sock;
  }

  it("reads false until the socket's input starts, and true inside onInputReady", () => {
    expect(conn.inputReady()).toBe(false);
    conn.setSession(freshSessionId());
    const sock = allMockWebSockets.at(-1)!;
    sock.fireOpen();
    expect(conn.inputReady()).toBe(false);

    sock.fireMessage(resumeAckFrame());

    expect(readAtReady).toEqual([true]);
    expect(conn.inputReady()).toBe(true);
  });

  it("reads false from a server close", () => {
    ready().fireClose(1006);
    expect(conn.inputReady()).toBe(false);
  });

  it("reads false from a process exit", () => {
    ready().fireClose(4001);
    expect(conn.inputReady()).toBe(false);
  });

  it("reads false from an incompatible server's close", () => {
    ready().fireClose(WIRE_INCOMPATIBLE_CLOSE_CODE);
    expect(conn.inputReady()).toBe(false);
  });

  it("reads false from a reconnect until the new socket's input starts", () => {
    ready();
    conn.reconnectNow();
    expect(conn.inputReady()).toBe(false);

    const next = allMockWebSockets.at(-1)!;
    next.fireOpen();
    expect(conn.inputReady()).toBe(false);
    next.fireMessage(resumeAckFrame());
    expect(conn.inputReady()).toBe(true);
  });

  it("reads false from a switch to another session", () => {
    ready();
    conn.setSession(freshSessionId());
    expect(conn.inputReady()).toBe(false);
  });

  it("keeps reading true for a setSession of the session it serves", () => {
    const id = freshSessionId();
    ready(id);
    conn.setSession(id);
    expect(conn.inputReady()).toBe(true);
  });

  it("reads false once the shown session is forgotten, which fires no callback", () => {
    const id = freshSessionId();
    ready(id);
    conn.forgetSession(id);
    expect(conn.inputReady()).toBe(false);
  });

  it("keeps reading true when another session is forgotten", () => {
    ready();
    conn.forgetSession("not-shown");
    expect(conn.inputReady()).toBe(true);
  });

  it("reads false after disconnect, which fires no callback", () => {
    ready();
    conn.disconnect();
    expect(conn.inputReady()).toBe(false);
  });

  it("reads false once disposed", () => {
    ready();
    conn.dispose();
    expect(conn.inputReady()).toBe(false);
  });
});
