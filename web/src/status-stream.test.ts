import { describe, it, expect, vi } from "vitest";

import {
  connectStatusStream,
  type EventSourceLike,
  type KnownStatus,
  type SessionInfo,
  type SessionStatus,
} from "./status-stream.js";

// FakeEventSource records registered listeners and lets a test dispatch events
// synchronously. It mirrors only the surface connectStatusStream uses.
class FakeEventSource implements EventSourceLike {
  readonly url: string;
  closed = 0;
  readyState = 0; // 0 CONNECTING, 1 OPEN, 2 CLOSED; a test sets 2 to drive reconnect
  private readonly listeners = new Map<string, ((event: MessageEvent) => void)[]>();

  constructor(url: string) {
    this.url = url;
  }

  addEventListener(type: string, listener: (event: MessageEvent) => void): void {
    const list = this.listeners.get(type) ?? [];
    list.push(listener);
    this.listeners.set(type, list);
  }

  close(): void {
    this.closed++;
  }

  // emit dispatches a MessageEvent-shaped payload to every listener for `type`.
  emit(type: string, data?: string): void {
    for (const l of this.listeners.get(type) ?? []) {
      l({ data } as MessageEvent);
    }
  }

  hasListener(type: string): boolean {
    return (this.listeners.get(type)?.length ?? 0) > 0;
  }
}

// mountFake wires a FakeEventSource into connectStatusStream and returns both so
// a test can drive events and assert on the wrapper.
function mountFake(cb: Parameters<typeof connectStatusStream>[1]) {
  let fake: FakeEventSource | undefined;
  const stream = connectStatusStream("/api/sessions/events", cb, (url) => {
    fake = new FakeEventSource(url);
    return fake;
  });
  if (!fake) {
    throw new Error("factory not invoked");
  }
  return { fake, stream };
}

const sample: SessionStatus = {
  id: "abc123",
  status: "input",
  title: "agent",
  createdAt: "2026-07-01T12:00:00Z",
  removed: false,
};

describe("connectStatusStream", () => {
  it("parses a well-formed message and fans out every field", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });

    fake.emit("message", JSON.stringify(sample));

    expect(onStatus).toHaveBeenCalledTimes(1);
    expect(onStatus).toHaveBeenCalledWith(sample);
  });

  it("passes the factory the requested path", () => {
    const { fake } = mountFake({ onStatus: vi.fn() });
    expect(fake.url).toBe("/api/sessions/events");
  });

  it("skips a malformed frame without throwing, then delivers the next valid one", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });

    expect(() => fake.emit("message", "{not json")).not.toThrow();
    expect(onStatus).not.toHaveBeenCalled();

    fake.emit("message", JSON.stringify(sample));
    expect(onStatus).toHaveBeenCalledTimes(1);
    expect(onStatus).toHaveBeenCalledWith(sample);
  });

  // Every field of the Go status event, with one value of another type each.
  const wrong: readonly (readonly [string, unknown])[] = [
    ["id", 7],
    ["id", ""],
    ["id", undefined],
    ["status", null],
    ["status", undefined],
    ["title", 3],
    ["title", undefined],
    ["createdAt", 1790000000],
    ["createdAt", undefined],
    ["endReason", {}],
    ["alias", 4],
    ["clientTitle", []],
    ["pinnedTitle", false],
    ["order", "1"],
    ["order", -1],
    ["order", 1.5],
    ["reportsActivity", "yes"],
    ["activity", 1],
    ["activityCount", -2],
    ["statusSeq", "9"],
    ["seenSeq", null],
    ["removed", 1],
    ["progressValue", "50"],
    ["progressValue", 101],
    ["progressValue", -2],
    ["notification", { text: "x" }],
    ["notificationSeq", 0.5],
    ["sound", "beep"],
    ["sound", [null]],
    ["sound", [{ volume: 3, duration: 8 }]],
    ["sound", [{ volume: "3", duration: 8, note: 1 }]],
    ["soundSeq", true],
  ];
  it.each(wrong)("drops a frame whose %s is %j", (field, value) => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => undefined);
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });

    fake.emit("message", JSON.stringify({ ...sample, [field]: value }));

    expect(onStatus).not.toHaveBeenCalled();
    expect(warn).toHaveBeenCalledTimes(1);
    warn.mockRestore();
  });

  it.each(["null", "7", '"text"', "[]", "[{}]"])("drops the frame %s", (raw) => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => undefined);
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });

    fake.emit("message", raw);

    expect(onStatus).not.toHaveBeenCalled();
    warn.mockRestore();
  });

  it("takes an older server's frame, which has only the first four fields", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });
    const old = { id: "a", status: "idle", title: "", createdAt: "2026-07-01T12:00:00Z" };

    fake.emit("message", JSON.stringify(old));

    expect(onStatus).toHaveBeenCalledWith(old);
  });

  it("takes a frame with notes to play", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });
    const loud = { ...sample, sound: [{ volume: 3, duration: 8, note: 1 }], soundSeq: 2 };

    fake.emit("message", JSON.stringify(loud));

    expect(onStatus).toHaveBeenCalledWith(loud);
  });

  it("takes a newer server's frame, with a field and a status it does not know", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });
    const newer = { ...sample, status: "resting", mood: { of: ["the", "session"] } };

    fake.emit("message", JSON.stringify(newer));

    expect(onStatus).toHaveBeenCalledWith(newer);
  });

  it("takes the frame a Go server writes for a session with nothing to report", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });

    fake.emit(
      "message",
      '{"order":0,"createdAt":"0001-01-01T00:00:00Z","id":"a","status":"exited","title":"","clientTitle":"","pinnedTitle":"","activity":"","progressValue":-1,"activityCount":0,"reportsActivity":false,"removed":true}',
    );

    expect(onStatus).toHaveBeenCalledTimes(1);
  });

  it("fires onOpen on every open event (connect and each reconnect)", () => {
    const onOpen = vi.fn();
    const { fake } = mountFake({ onStatus: vi.fn(), onOpen });

    fake.emit("open");
    fake.emit("open");

    expect(onOpen).toHaveBeenCalledTimes(2);
  });

  it("fires onError on an error event", () => {
    const onError = vi.fn();
    const { fake } = mountFake({ onStatus: vi.fn(), onError });

    fake.emit("error");

    expect(onError).toHaveBeenCalledTimes(1);
  });

  it("close() closes the underlying EventSource", () => {
    const { fake, stream } = mountFake({ onStatus: vi.fn() });

    stream.close();

    expect(fake.closed).toBe(1);
  });

  it("always registers open+error listeners; gates only the onOpen callback", () => {
    const { fake } = mountFake({ onStatus: vi.fn() });

    // The open listener is ALWAYS registered so it can reset the reconnect
    // backoff on every successful (re)open; only the onOpen callback inside it
    // is gated on the consumer supplying one.
    expect(fake.hasListener("open")).toBe(true);
    // The module always listens for errors so it can re-establish a permanent
    // close even when the consumer supplies no onError callback.
    expect(fake.hasListener("error")).toBe(true);
    // A stray open/error event must not throw with no consumer callback set;
    // readyState stays CONNECTING (0), so no reconnect is scheduled either.
    expect(() => fake.emit("open")).not.toThrow();
    expect(() => fake.emit("error")).not.toThrow();
  });

  it("re-establishes the stream on a permanent close and cancels reconnect on close()", () => {
    vi.useFakeTimers();
    // The reconnect delay is base + Math.random()*250; pinning Math.random to 0.5
    // makes the first attempt's delay exactly 500 + 0.5*250 = 625ms.
    const randomSpy = vi.spyOn(Math, "random").mockReturnValue(0.5);
    const onOpen = vi.fn();
    const fakes: FakeEventSource[] = [];
    const stream = connectStatusStream(
      "/api/sessions/events",
      { onStatus: vi.fn(), onOpen },
      (url) => {
        const f = new FakeEventSource(url);
        fakes.push(f);
        return f;
      },
    );

    // Initial connect opens exactly one source.
    expect(fakes).toHaveLength(1);
    fakes[0]!.emit("open");
    expect(onOpen).toHaveBeenCalledTimes(1);

    // A permanent close (readyState CLOSED) schedules a reconnect after the
    // jittered backoff (625ms with Math.random pinned to 0.5).
    fakes[0]!.readyState = 2;
    fakes[0]!.emit("error");
    expect(fakes).toHaveLength(1); // not yet: waits for the backoff delay
    vi.advanceTimersByTime(625);
    expect(fakes).toHaveLength(2); // re-established

    // The reopen fires onOpen again so the consumer resyncs after the gap.
    fakes[1]!.emit("open");
    expect(onOpen).toHaveBeenCalledTimes(2);

    // close() cancels any pending reconnect and does not reopen.
    fakes[1]!.readyState = 2;
    fakes[1]!.emit("error");
    stream.close();
    vi.advanceTimersByTime(10_000);
    expect(fakes).toHaveLength(2);
    expect(fakes[1]!.closed).toBe(1);

    randomSpy.mockRestore();
    vi.useRealTimers();
  });

  // OSC 9 wire-floor cases. Two things are the client's problem. (1) Progress
  // state 2 is an error and state 4 (paused) reports warning, so "failed" and "warning" are
  // statuses the server can send and the union has to admit; the percentage
  // rides along, with -1 meaning absent (which is NOT 0%). (2) A notification is
  // an EVENT, so it arrives as event data rather than as a status, and a consumer
  // with no server-side classifier still sees it.
  describe("OSC 9 progress and notification fields", () => {
    const cases: { name: string; status: SessionStatus["status"]; progressValue: number }[] = [
      { name: "failed with a percentage", status: "failed", progressValue: 75 },
      { name: "failed indeterminate", status: "failed", progressValue: -1 },
      { name: "warning with a percentage", status: "warning", progressValue: 25 },
      { name: "working with a percentage", status: "working", progressValue: 50 },
      { name: "idle with no percentage", status: "idle", progressValue: -1 },
    ];
    for (const tc of cases) {
      it(`parses ${tc.name}`, () => {
        const onStatus = vi.fn();
        const { fake } = mountFake({ onStatus });
        const ev: SessionStatus = { ...sample, status: tc.status, progressValue: tc.progressValue };

        fake.emit("message", JSON.stringify(ev));

        expect(onStatus).toHaveBeenCalledTimes(1);
        expect(onStatus).toHaveBeenCalledWith(ev);
        const got = onStatus.mock.calls[0]![0] as SessionStatus;
        expect(got.status).toBe(tc.status);
        expect(got.progressValue).toBe(tc.progressValue);
      });
    }

    it("delivers a notification and its sequence without it being a status", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      const ev: SessionStatus = {
        ...sample,
        status: "idle",
        notification: "Task finished",
        notificationSeq: 7,
        progressValue: -1,
      };

      fake.emit("message", JSON.stringify(ev));

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.notification).toBe("Task finished");
      expect(got.notificationSeq).toBe(7);
      // An event, not a state: the status is whatever the session's state is.
      expect(got.status).toBe("idle");
    });

    it("delivers a sound and its sequence unchanged", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      const wire =
        '{"id":"abc123","status":"idle","title":"agent","createdAt":"2026-07-01T12:00:00Z",' +
        '"sound":[{"volume":3,"duration":5,"note":13},{"volume":3,"duration":13,"note":20}],"soundSeq":4}';

      fake.emit("message", wire);

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.sound).toEqual([
        { volume: 3, duration: 5, note: 13 },
        { volume: 3, duration: 13, note: 20 },
      ]);
      expect(got.soundSeq).toBe(4);
      expect(got.status).toBe("idle");
    });

    it("forwards an UNKNOWN status from a newer server without throwing", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      // A server one release ahead adds a status this client has never heard of.
      // The stream is parsed, not validated: dropping the frame would lose the
      // session's title and removal signal too, so the value is forwarded as-is
      // and the consumer falls back on its own default rendering. The typed
      // binding fails typecheck if SessionInfo.status closes to KnownStatus.
      const unknownStatus: SessionStatus["status"] = "throttled";
      const raw = JSON.stringify({
        id: "abc123",
        status: unknownStatus,
        title: "agent",
        createdAt: "2026-07-01T12:00:00Z",
        progressValue: 40,
        futureField: { nested: true },
      });

      expect(() => {
        fake.emit("message", raw);
      }).not.toThrow();

      expect(onStatus).toHaveBeenCalledTimes(1);
      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.status).toBe(unknownStatus);
      expect(got.id).toBe("abc123");
      expect(got.progressValue).toBe(40);
    });
  });

  // The secondary activity pair. It is a SECOND channel, not a second spelling
  // of `status`: the server derives it from whatever the host reports about a
  // background task, so it can say "input" on a session whose turn is done. The
  // client's only job is to carry it through unchanged.
  describe("secondary activity fields", () => {
    it("carries the state and its count through the parse", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      // A finished turn with a background task still blocked on the user: the two
      // channels disagree, which is the whole reason there are two.
      const ev: SessionStatus = { ...sample, status: "done", activity: "input", activityCount: 3 };

      fake.emit("message", JSON.stringify(ev));

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.activity).toBe("input");
      expect(got.activityCount).toBe(3);
      expect(got.status).toBe("done");
    });

    it("reports an absent pair as undefined rather than as a state", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      // A server that reports no secondary activity at all (or one predating the
      // field). Neither key is present, so neither may read as a live value.
      fake.emit("message", JSON.stringify(sample));

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.activity).toBeUndefined();
      expect(got.activityCount).toBeUndefined();
    });

    it("forwards an UNKNOWN activity state from a newer server", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      // The set is closed for this release, not for every release. Dropping the
      // frame would lose the session's title and removal signal with it, so the
      // value is forwarded and the consumer renders nothing for what it cannot
      // name.
      const raw = JSON.stringify({ ...sample, activity: "queued", activityCount: 1 });

      expect(() => {
        fake.emit("message", raw);
      }).not.toThrow();

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.activity).toBe("queued");
      expect(got.activityCount).toBe(1);
    });
  });

  it("carries the session alias through the parse", () => {
    const onStatus = vi.fn();
    const { fake } = mountFake({ onStatus });
    fake.emit("message", JSON.stringify({ ...sample, alias: "host_alias" }));

    const got = onStatus.mock.calls[0]![0] as SessionStatus;
    expect(got.alias).toBe("host_alias");
  });

  // The session-end split. The server reports "exited" for an ordinary end —
  // status 0, or any exit the server itself caused (a closed session, the idle
  // reaper, a shutdown) — and "crashed" only for a non-zero or signalled exit,
  // so a routine restart never arrives as a failure. Both are terminal: no
  // progress state or notification latch outranks them.
  describe("session-end statuses", () => {
    const cases: SessionStatus["status"][] = ["exited", "crashed"];
    for (const status of cases) {
      it(`accepts and parses "${status}"`, () => {
        const onStatus = vi.fn();
        const { fake } = mountFake({ onStatus });
        // Typed as SessionStatus, so this is also the type-level assertion that
        // the union admits the value: tsc fails the build if it does not.
        const ev: SessionStatus = { ...sample, status, progressValue: -1 };

        fake.emit("message", JSON.stringify(ev));

        expect(onStatus).toHaveBeenCalledTimes(1);
        const got = onStatus.mock.calls[0]![0] as SessionStatus;
        expect(got.status).toBe(status);
      });
    }

    it("carries a crashed session's removal marker like any other status", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      const ev: SessionStatus = { ...sample, status: "crashed", removed: true };

      fake.emit("message", JSON.stringify(ev));

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.status).toBe("crashed");
      expect(got.removed).toBe(true);
    });

    it("carries a session that ended before its process started as listed and ended, with the reason", () => {
      const onStatus = vi.fn();
      const { fake } = mountFake({ onStatus });
      // Typed as KnownStatus and SessionInfo: tsc fails the build if the union
      // or the listed shape lacks them.
      const ended: KnownStatus = "ended";
      const info: SessionInfo = {
        ...sample,
        status: ended,
        endReason: "start_failed",
      };

      fake.emit("message", JSON.stringify(info));

      const got = onStatus.mock.calls[0]![0] as SessionStatus;
      expect(got.status).toBe("ended");
      expect(got.endReason).toBe("start_failed");
      expect(got.removed).not.toBe(true);
    });
  });
});
