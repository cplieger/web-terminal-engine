// The connection's EPHEMERAL half: best-effort input that never enters the
// reliable ledger, and the focus state the server derives from. Both input
// classes are pinned in one file because they must stay APART: a keystroke
// survives a blip, a mouse report must not (an SGR-1006 report carries no
// sequence number, so a replay after a resume clicks different content; xterm
// ctlseqs "Mouse Tracking"). The observable is the WIRE plus the resume
// control's `sentBytes`, the only exported view of the byte counter: a counted
// byte that never left still corrupts the ack arithmetic.

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { createConnection } from "./connection.js";
import { createModeState, type ModeState, POWER_ON_MODES } from "./modes.js";
import { createMouseController } from "./mouse.js";
import { connectionDeps } from "./test-helpers/connection-fakes.js";
import { registerForDispose } from "./test-helpers/engine-fixture.js";
import { WIRE_PROTOCOL_VERSION } from "./wire-compatibility.js";

let conn: ReturnType<typeof createConnection>;
let modes: ModeState;

/** ackFlags bit2 / bit3, as the Go encoder packs them (resumeAckFlags.bits). */
const ACK_FLAG_SERVER_FOCUS = 4;
const ACK_FLAG_EPHEMERAL_INPUT = 8;

/** A press of button 0 at column 10, row 5 in the SGR-1006 encoding. */
const REPORT = "\x1b[<0;10;5M";

interface MockWS {
  readyState: number;
  listeners: Map<string, ((ev: unknown) => void)[]>;
  send: ReturnType<typeof vi.fn>;
  close: ReturnType<typeof vi.fn>;
  addEventListener: (
    type: string,
    handler: (ev: unknown) => void,
    opts?: { signal?: AbortSignal },
  ) => void;
  fireOpen: () => void;
  fireMessage: (data: ArrayBuffer) => void;
}

const sockets: MockWS[] = [];

function makeMockWebSocket(): typeof WebSocket {
  const ctor = function (): MockWS {
    const sock: MockWS = {
      readyState: 0,
      listeners: new Map(),
      send: vi.fn(),
      close: vi.fn(function (this: MockWS) {
        this.readyState = 3;
      }) as unknown as ReturnType<typeof vi.fn>,
      addEventListener(
        this: MockWS,
        type: string,
        handler: (ev: unknown) => void,
        opts?: { signal?: AbortSignal },
      ) {
        if (!this.listeners.has(type)) {
          this.listeners.set(type, []);
        }
        const list = this.listeners.get(type)!;
        list.push(handler);
        if (opts?.signal) {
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
      fireMessage(this: MockWS, data: ArrayBuffer) {
        for (const fn of this.listeners.get("message") ?? []) {
          fn({ data });
        }
      },
    } as unknown as MockWS;
    Object.setPrototypeOf(sock, Mock.prototype);
    sockets.push(sock);
    return sock;
  } as unknown as typeof WebSocket;
  class Mock {}
  ctor.prototype = Mock.prototype as unknown as WebSocket;
  return ctor;
}

/** A 35-byte resumeAck, mirroring encodeResumeAck (wire_binary.go). */
function resumeAckFrame(opts: { received?: number; flags?: number }): ArrayBuffer {
  const buf = new ArrayBuffer(35);
  const v = new DataView(buf);
  v.setUint8(0, 2); // MSG_RESUME_ACK
  v.setBigUint64(1, BigInt(opts.received ?? 0), true);
  v.setBigUint64(9, 0n, true); // serverEpoch 0: no restart detection
  v.setBigUint64(17, 0n, true); // committed
  v.setBigUint64(25, 0n, true); // oldestIndex
  v.setUint8(33, WIRE_PROTOCOL_VERSION);
  v.setUint8(34, opts.flags ?? 0);
  return buf;
}

/** A modes frame, mirroring encodeModesMsg: flags byte, mouseMode, kbdFlags. */
function modesFrame(opts: { focusReporting: boolean; mouseSGR?: boolean }): ArrayBuffer {
  const buf = new ArrayBuffer(13);
  const v = new DataView(buf);
  v.setUint8(0, 3); // MSG_MODES
  v.setBigUint64(1, 0n, true); // inputAck
  v.setUint8(9, (opts.focusReporting ? 8 : 0) | (opts.mouseSGR === true ? 4 : 0)); // bit3 = DEC 1004, bit2 = SGR
  v.setUint16(10, 1002, true); // mouseMode
  v.setUint8(12, 0); // kbdFlags
  return buf;
}

/** The PTY-input frames this socket was asked to send, decoded as text. */
function inputSent(sock: MockWS): string[] {
  const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
  const out: string[] = [];
  for (const c of calls) {
    if (c[0] instanceof ArrayBuffer) {
      out.push(new TextDecoder().decode(c[0]));
    }
  }
  return out;
}

/** Control frames of one type, decoded from either encoding, in order. */
function controlsOfType(sock: MockWS, type: string): Record<string, unknown>[] {
  const calls = (sock.send as unknown as { mock: { calls: unknown[][] } }).mock.calls;
  const out: Record<string, unknown>[] = [];
  for (const c of calls) {
    const a = c[0];
    if (typeof a === "string") {
      const msg = JSON.parse(a) as Record<string, unknown>;
      if (msg["type"] === type) {
        out.push(msg);
      }
      continue;
    }
    if (!(a instanceof Uint8Array) || a.length === 0 || a[0] !== 0x00) {
      continue;
    }
    const msg = JSON.parse(new TextDecoder().decode(a.subarray(1))) as Record<string, unknown>;
    if (msg["type"] === type) {
      out.push(msg);
    }
  }
  return out;
}

/** The `sentBytes` the socket's resume control claimed: the reliable ledger. */
function resumeSentBytes(sock: MockWS): number {
  const resumes = controlsOfType(sock, "resume");
  const last = resumes.at(-1);
  if (last === undefined) {
    throw new Error("socket sent no resume control");
  }
  return last["sentBytes"] as number;
}

const enc = new TextEncoder();
let session = 0;

/** Bring up a socket for a FRESH session and take it through its resumeAck. */
function openSession(flags: number): MockWS {
  session++;
  conn.setSession(`ephemeral-${String(session)}`);
  const sock = sockets[sockets.length - 1]!;
  sock.fireOpen();
  sock.fireMessage(resumeAckFrame({ flags }));
  return sock;
}

/** Reconnect and answer the new socket's resume with `received`. */
function reconnectAcking(received: number, flags: number): MockWS {
  conn.reconnectNow();
  const sock = sockets[sockets.length - 1]!;
  sock.fireOpen();
  sock.fireMessage(resumeAckFrame({ received, flags }));
  return sock;
}

describe("connection: ephemeral input is best-effort and uncounted", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setClientFocus(false);
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("sends nothing, queues nothing and counts nothing while the socket is down", () => {
    openSession(ACK_FLAG_EPHEMERAL_INPUT);
    conn.sendBinary(enc.encode("abc")); // a real keystroke, so the counter is observable
    conn.disconnect();

    expect(conn.sendEphemeral(REPORT)).toBe(false);

    // The COUNTER, not just the absent frame: a counted byte would push the
    // server's received count past bytesSent, whose clamp then pins bytesAcked
    // and empties the outbox — silently acking keystrokes never delivered.
    const next = reconnectAcking(0, ACK_FLAG_EPHEMERAL_INPUT);
    expect(resumeSentBytes(next)).toBe(3);
    // And nothing was queued for the new socket to replay but the keystroke.
    expect(inputSent(next)).toEqual(["abc"]);
  });

  it("does not retransmit a mouse report where it DOES retransmit a keystroke", () => {
    const sock = openSession(ACK_FLAG_EPHEMERAL_INPUT);
    conn.sendBinary(enc.encode("k"));
    expect(conn.sendEphemeral(REPORT)).toBe(true);
    expect(controlsOfType(sock, "ephemeralInput").length).toBe(1);

    const next = reconnectAcking(0, ACK_FLAG_EPHEMERAL_INPUT);

    // The two classes, pinned apart on one wire: the unacked keystroke comes
    // back, the mouse report does not.
    expect(inputSent(next)).toEqual(["k"]);
    expect(controlsOfType(next, "ephemeralInput")).toEqual([]);
  });

  it("puts the report in an ephemeralInput control when the server declared it", () => {
    const sock = openSession(ACK_FLAG_EPHEMERAL_INPUT);

    expect(conn.sendEphemeral(REPORT)).toBe(true);

    expect(controlsOfType(sock, "ephemeralInput")).toEqual([
      { type: "ephemeralInput", data: REPORT },
    ]);
    // Not through the reliable path: no input frame, and nothing to replay.
    expect(inputSent(sock)).toEqual([]);
  });

  it("falls back to reliable input when the server declared no capability", () => {
    // The documented degradation, pinned rather than left as a comment: total
    // silence would be worse than a stale report, so a server that does not
    // serve the control keeps a working mouse — and pays the retransmit for it.
    const sock = openSession(0);

    expect(conn.sendEphemeral(REPORT)).toBe(true);

    expect(controlsOfType(sock, "ephemeralInput")).toEqual([]);
    expect(inputSent(sock)).toEqual([REPORT]);
    const next = reconnectAcking(0, 0);
    expect(inputSent(next)).toEqual([REPORT]);
  });
});

describe("connection: a send that must never become typed input", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        callbacks: {
          onMessage: () => undefined,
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

  it("is refused, queueing and counting nothing, where the server declared no best-effort input", () => {
    const sock = openSession(0);
    const release = conn.holdInput();

    expect(conn.sendEphemeralOnly(REPORT)).toBe(false);

    release();
    expect(inputSent(sock)).toEqual([]);
    expect(conn.pendingInputBytes()).toBe(0);
    const next = reconnectAcking(0, 0);
    expect(resumeSentBytes(next)).toBe(0);
    expect(inputSent(next)).toEqual([]);
  });

  it("goes out as the best-effort control where the server declared it, even while input is held", () => {
    const sock = openSession(ACK_FLAG_EPHEMERAL_INPUT);
    const release = conn.holdInput();

    expect(conn.sendEphemeralOnly(REPORT)).toBe(true);

    expect(controlsOfType(sock, "ephemeralInput")).toEqual([
      { type: "ephemeralInput", data: REPORT },
    ]);
    release();
    expect(inputSent(sock)).toEqual([]);
  });

  it("is refused while the socket is down", () => {
    openSession(ACK_FLAG_EPHEMERAL_INPUT);
    conn.disconnect();
    expect(conn.sendEphemeralOnly(REPORT)).toBe(false);
  });
});

describe("connection: who reports focus", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setClientFocus(false);
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("sends a focus control when the server declared it owns focus", () => {
    const sock = openSession(ACK_FLAG_SERVER_FOCUS);

    conn.setClientFocus(true);

    // The resume re-asserts the current state first, then the change.
    expect(controlsOfType(sock, "focus")).toEqual([
      { type: "focus", focused: false },
      { type: "focus", focused: true },
    ]);
    // No DEC 1004 bytes: the server derives the answer and writes them itself.
    expect(inputSent(sock)).toEqual([]);
  });

  it("repeats nothing for the state already reported", () => {
    const sock = openSession(ACK_FLAG_SERVER_FOCUS);
    conn.setClientFocus(true);
    const before = controlsOfType(sock, "focus").length;

    conn.setClientFocus(true);

    expect(controlsOfType(sock, "focus").length).toBe(before);
  });

  it("re-reports the current focus on the new socket after a resume", () => {
    openSession(ACK_FLAG_SERVER_FOCUS);
    conn.setClientFocus(true);

    const next = reconnectAcking(0, ACK_FLAG_SERVER_FOCUS);

    // Focus is STATE, so the latest wins and a reconnect re-asserts it: without
    // this the new server derives its answer from a client it never heard from.
    expect(controlsOfType(next, "focus")).toEqual([{ type: "focus", focused: true }]);
  });

  it("writes no DEC 1004 bytes where the server declared no capability", () => {
    // A server without the `serverFocus` bit while the application has 1004
    // enabled: a client-side DEC 1004 fallback would write the bytes right here.
    const sock = openSession(0);
    sock.fireMessage(modesFrame({ focusReporting: true }));

    conn.setClientFocus(true);
    conn.setClientFocus(false);

    expect(controlsOfType(sock, "focus")).toEqual([]);
    expect(inputSent(sock)).toEqual([]);
    // The COUNTER too, not just the absent frame: a byte written here would ride
    // the RELIABLE outbox, so it would also be retransmitted after a blip.
    const next = reconnectAcking(0, 0);
    expect(resumeSentBytes(next)).toBe(0);
  });

  it("writes no DEC 1004 bytes in the window before the resumeAck lands", () => {
    // The window a MATCHED server still has: `resetForNewSocket` clears the
    // declared capabilities, and the socket is `connected` a full round trip
    // before the resumeAck restores them. The mode state is per CONNECTION rather
    // than per socket, so it still reads 1004-enabled from the previous socket
    // — which is exactly why "capability unknown" must not be read as
    // "capability absent" and answered with a byte.
    openSession(ACK_FLAG_SERVER_FOCUS);
    sockets[sockets.length - 1]!.fireMessage(modesFrame({ focusReporting: true }));
    expect(modes.isFocusReporting()).toBe(true);
    conn.reconnectNow();
    const pending = sockets[sockets.length - 1]!;
    pending.fireOpen(); // connected, and the ack has NOT arrived

    conn.setClientFocus(true);

    expect(inputSent(pending)).toEqual([]);
    expect(controlsOfType(pending, "focus")).toEqual([]);

    // And dropping it is lossless: the ack re-reports the current value once the
    // real capabilities are known.
    pending.fireMessage(resumeAckFrame({ flags: ACK_FLAG_SERVER_FOCUS }));
    expect(controlsOfType(pending, "focus")).toEqual([{ type: "focus", focused: true }]);
  });

  it("records a focus change made while the socket is down and re-asserts the latest", () => {
    // Focus is STATE, so a report with no socket to carry it is DROPPED rather
    // than held — but the VALUE is still recorded, and the next socket is told
    // the current one. Assert the value, because that is what a lost `focus`
    // control would silently invert: the new server would derive its answer from
    // the state before the user clicked away.
    openSession(ACK_FLAG_SERVER_FOCUS);
    conn.setClientFocus(true);
    conn.disconnect();

    conn.setClientFocus(false); // the user clicks away with no socket to say it on

    const next = reconnectAcking(0, ACK_FLAG_SERVER_FOCUS);
    expect(controlsOfType(next, "focus")).toEqual([{ type: "focus", focused: false }]);
    expect(inputSent(next)).toEqual([]);
  });
});

describe("connection: the transport fires the gesture resync", () => {
  // The trigger belongs here rather than in a consumer's callback, and this is the
  // test that says so: `resumeAck` is never forwarded to `onMessage`, so a kernel
  // that hooked it would hold a dead branch and the application would keep a
  // button held for the rest of the session.
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setClientFocus(false);
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("cancels a gesture recorded before the gap, once the new socket's modes are known", () => {
    const term = document.createElement("div");
    // A known box at the viewport origin, so the press below resolves to a cell
    // rather than being refused for landing above the element (body's default
    // margin puts an unstyled div's top edge at y=8).
    Object.assign(term.style, {
      position: "fixed",
      left: "0px",
      top: "0px",
      width: "400px",
      height: "320px",
    });
    document.body.appendChild(term);
    // The controller reports through the connection, and the connection resyncs
    // the controller: the pair the engine wires, built here by hand.
    const mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: (data) => conn.sendEphemeral(data),
        cellSize: () => ({ width: 8, height: 16 }),
        termElement: () => term,
      }),
    );
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        mouse,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    conn.setClientFocus(false);
    try {
      const first = openSession(ACK_FLAG_EPHEMERAL_INPUT);
      first.fireMessage(modesFrame({ focusReporting: false, mouseSGR: true }));
      term.dispatchEvent(
        new MouseEvent("mousedown", {
          bubbles: true,
          cancelable: true,
          button: 0,
          buttons: 1,
          clientX: 20,
          clientY: 40,
        }),
      );
      // The release happened while the socket was down, so the browser's next
      // reading is all that says the button is up.
      term.dispatchEvent(
        new MouseEvent("mousemove", { bubbles: true, buttons: 0, clientX: 20, clientY: 40 }),
      );

      // The press must have been DELIVERED, or the pairing rule would correctly
      // decline to release a gesture the application never learned about.
      // (20,40) over an 8x16 cell at the viewport origin is column 3, row 3.
      expect(controlsOfType(first, "ephemeralInput").map((c) => c["data"])).toEqual([
        "\x1b[<0;3;3M",
      ]);

      const sock = reconnectAcking(0, ACK_FLAG_EPHEMERAL_INPUT);
      expect(controlsOfType(sock, "ephemeralInput")).toEqual([]);
      sock.fireMessage(modesFrame({ focusReporting: false, mouseSGR: true }));

      // The release carries the PRESS's coordinates, per xterm's report grammar.
      const released = controlsOfType(sock, "ephemeralInput").map((c) => c["data"]);
      expect(released).toEqual(["\x1b[<0;3;3m"]);
    } finally {
      term.remove();
    }
  });
});

describe("connection: a session switch made inside a modes frame", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        callbacks: {
          onMessage: () => undefined,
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

  it("leaves the incoming session's queued paste unencoded until that session's own modes arrive", () => {
    const sock = openSession(ACK_FLAG_EPHEMERAL_INPUT);
    let encoded = 0;
    const off = modes.subscribe(() => {
      off();
      conn.setSession("incoming");
      conn.sendBinary({
        paste: true,
        encode: () => {
          encoded++;
          return { body: enc.encode("pasted") };
        },
      });
    });
    sock.fireMessage(modesFrame({ focusReporting: false, mouseSGR: true }));
    expect([encoded, modes.isKnown()]).toEqual([0, false]);
  });
});

describe("connection: a standalone mouse controller on a socket without best-effort input", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("puts none of a swipe's wheel reports into typed input, through a hold, a tracking stop, the release and a reconnect", () => {
    const term = document.createElement("div");
    Object.assign(term.style, {
      position: "fixed",
      left: "0px",
      top: "0px",
      width: "400px",
      height: "320px",
    });
    document.body.appendChild(term);
    const mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: (data) => conn.sendEphemeral(data),
        cellSize: () => ({ width: 8, height: 16 }),
        termElement: () => term,
      }),
    );
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        mouse,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    try {
      const sock = openSession(0);
      sock.fireMessage(modesFrame({ focusReporting: false, mouseSGR: true }));
      const release = conn.holdInput();
      const at = (y: number): Touch =>
        new Touch({ identifier: 1, target: term, clientX: 20, clientY: y });
      const fire = (type: string, y: number, down: boolean): void => {
        term.dispatchEvent(
          new TouchEvent(type, {
            bubbles: true,
            cancelable: true,
            touches: down ? [at(y)] : [],
            changedTouches: [at(y)],
          }),
        );
      };
      fire("touchstart", 300, true);
      fire("touchmove", 250, true);
      fire("touchmove", 200, true);
      fire("touchend", 200, false);
      modes.applySnapshot(POWER_ON_MODES);
      release();
      const next = reconnectAcking(0, 0);
      const wheel = new RegExp(`${"\x1b"}\\[<6[45];`);
      expect([...inputSent(sock), ...inputSent(next)].filter((d) => wheel.test(d))).toEqual([]);
    } finally {
      term.remove();
    }
  });
});

describe("connection: a focus report beside a touch swipe", () => {
  beforeEach(() => {
    sockets.length = 0;
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", makeMockWebSocket());
    modes = createModeState({ ...POWER_ON_MODES, mouseSGR: true, mouseMode: 1002 });
  });

  afterEach(() => {
    conn.disconnect();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  // A host can let go of focus inside its own press, so the focus state it
  // reports says nothing about whether the finger's gesture should end.
  it("keeps a swipe under way sending wheel reports after the terminal reports focus lost", () => {
    const frames: FrameRequestCallback[] = [];
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback): number => frames.push(cb));
    vi.stubGlobal("cancelAnimationFrame", (): void => undefined);
    const frame = (): void => {
      for (const cb of frames.splice(0)) {
        cb(performance.now());
      }
    };
    const term = document.createElement("div");
    Object.assign(term.style, {
      position: "fixed",
      left: "0px",
      top: "0px",
      width: "400px",
      height: "320px",
    });
    document.body.appendChild(term);
    const mouse = registerForDispose(
      createMouseController({
        modes,
        sendReport: (data) => conn.sendEphemeral(data),
        sendReportBatch: (data) => conn.sendEphemeralOnly(data),
        cellSize: () => ({ width: 8, height: 16 }),
        termElement: () => term,
      }),
    );
    conn = registerForDispose(
      createConnection({
        ...connectionDeps(),
        modes,
        mouse,
        callbacks: {
          onMessage: () => undefined,
          onOpen: () => undefined,
          onClose: () => undefined,
          computeSize: () => ({ cols: 80, rows: 24 }),
        },
      }),
    );
    try {
      const sock = openSession(ACK_FLAG_EPHEMERAL_INPUT | ACK_FLAG_SERVER_FOCUS);
      sock.fireMessage(modesFrame({ focusReporting: true, mouseSGR: true }));
      const move = (type: string, y: number, down: boolean): void => {
        const tp = new Touch({ identifier: 1, target: term, clientX: 20, clientY: y });
        term.dispatchEvent(
          new TouchEvent(type, {
            bubbles: true,
            cancelable: true,
            touches: down ? [tp] : [],
            changedTouches: [tp],
          }),
        );
        frame();
      };
      const wheel = new RegExp(`^${"\x1b"}\\[<6[45];`);
      const wheels = (): number =>
        controlsOfType(sock, "ephemeralInput").filter((c) => wheel.test(String(c["data"]))).length;
      move("touchstart", 300, true);
      move("touchmove", 250, true);
      expect(wheels()).toBeGreaterThan(0);
      conn.setClientFocus(true);
      conn.setClientFocus(false);
      const atReport = wheels();

      move("touchmove", 150, true);

      expect(controlsOfType(sock, "focus").at(-1)).toEqual({ type: "focus", focused: false });
      expect(wheels()).toBeGreaterThan(atReport);
      move("touchend", 150, false);
    } finally {
      term.remove();
    }
  });
});
