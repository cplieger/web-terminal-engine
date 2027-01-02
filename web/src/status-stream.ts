// Client for the server's session status stream (Server-Sent Events at
// /api/sessions/events). A thin EventSource wrapper: it parses each status event
// and fans it out to a callback. The reconnect-resync policy (re-fetching the
// session list after a gap) is the consumer's job; onOpen fires on every
// (re)open so the consumer can trigger it. Pairs with the Go
// terminal.SessionManager EventsHandler.

import { nextBackoffDelay } from "./reconnect.js";

/** KnownStatus is a status the server derives itself, one per Go terminal.Status*
 *  constant. */
export type KnownStatus =
  "working" | "idle" | "input" | "done" | "exited" | "crashed" | "ended" | "failed" | "warning";

/** KnownEndReason is an "ended" session's end, one per Go terminal.EndReason*
 *  constant: "start_failed" when its process failed to start, "input_overflow"
 *  when the input queued before it started passed 64 KiB. It is a code for the
 *  client to word, never text to show; error-codes.json lists the same set. */
export type KnownEndReason = "start_failed" | "input_overflow";

/** SessionInfo is one session's wire shape: the JSON object the session REST
 *  API (GET/POST /api/sessions) returns per session, kept in lockstep with the Go
 *  terminal.SessionInfo by hand.
 *
 *  `title` is the RESOLVED display title, `pinnedTitle` the USER's name (set and
 *  cleared only by a human action, outranking everything else), and `clientTitle`
 *  a CLIENT-DERIVED automatic title a client asked the server to remember. */
export interface SessionInfo {
  readonly id: string;
  /** the session's current status. The server derives a KnownStatus from the
   *  program's OSC 7501 report, or from OSC 9;4 progress while it has sent none
   *  since a hard reset (RIS); "exited" and "crashed" mark the process's end,
   *  "ended" a session that ended before its process started (`endReason`
   *  says why), and nothing clears them. A classified OSC 9 notification latches whatever
   *  string the server's classifier returns, and a newer server may add values,
   *  so a consumer must handle any other string: the stream forwards it
   *  unchanged. The engine's docs/sessions.md gives every mapping. */
  readonly status: KnownStatus | (string & {});
  readonly title: string;
  /** on an "ended" session, why it ended before its process started: a
   *  KnownEndReason, the same code its sockets' 4001 close carries as the
   *  reason, so the list alone tells the consumer. A newer server may add
   *  codes, so a consumer handles any other string as an unknown end. Absent
   *  for every other status. A server before 6.6 lists no such session: it
   *  starts the process at create, so a failed start fails the create. */
  readonly endReason?: KnownEndReason | (string & {});
  /** the session's short public name, safe to put in a URL: 1 to 64 characters
   *  of `[A-Za-z0-9_-]`, unique among live sessions, and NOT a capability
   *  (nothing attaches with it; only `id` does). The server mints a random one
   *  and a host may replace it (for example with its program's own session id).
   *  Absent from a server before 6.2 and from a status event carrying
   *  `removed`. Untrusted wire text: validate it before use. */
  readonly alias?: string;
  /** the raw client-derived automatic title (before the precedence baked into
   *  `title`); a consumer that treats the program's OSC window title as
   *  unreliable reads this instead of `title`. */
  readonly clientTitle?: string;
  /** the user's pinned name, set through PUT /api/sessions/{id}/pinned-title and
   *  cleared through DELETE on the same path. It outranks every automatic source
   *  in `title`; it is carried raw so a UI can tell that a pin EXISTS (to offer
   *  the automatic name again) rather than only seeing its effect. Absent or
   *  empty means the session has no user-set name. */
  readonly pinnedTitle?: string;
  readonly createdAt: string;
  /** the session's 0-based, dense, unique position in the display order every
   *  viewer shares. Sort by this field, not by arrival: a consumer merging the list
   *  and the stream sees neither sequence intact. A reorder arrives as one event per
   *  moved session, so ranks can repeat until the whole tick is applied. Absent on a
   *  `removed` event (drop the session) and from a server before 3.10.0 (no shared
   *  order: fall back to `createdAt`). `PUT /api/sessions/order` takes every live id
   *  once and accepts any complete list: build it from a fresh session list. */
  readonly order?: number;
  /** true once the session has emitted a genuine activity signal — an OSC 7501
   *  report, OSC 9;4 progress or a classified OSC 9 notification.
   *  Sticky for the session's life, a hard reset (RIS) included. Consumers
   *  reveal the per-tab activity dot only when this is set; a program that
   *  emits none of the three (a plain shell) keeps its tab dot hidden. */
  readonly reportsActivity?: boolean;
  /** the session's SECONDARY activity: a host-reported background activity that
   *  OUTLIVES the turn, carried beside `status` and never merged into it. The
   *  closed set is `"working"` (a background task is running), `"waiting"`
   *  (stopped and resumable, nobody is being asked) and `"input"` (a background
   *  task is blocked on the user); absent or an empty string means no secondary
   *  activity, and a consumer must tolerate an UNKNOWN value from a newer server
   *  by rendering nothing for it. Absent from a server that reports none. */
  readonly activity?: string;
  /** how many sources produced `activity`: >= 1 whenever `activity` is non-empty,
   *  0 when it is empty or the host does not count them. */
  readonly activityCount?: number;
  /** numbers the occurrence of the session's status. A sweep raises it by one
   *  when it emits a changed status, a status a classified notification latched
   *  since the last sweep, or an input, done or failed status after an OSC 7501
   *  report since then created a record, changed one's state or kind, or
   *  cleared one, and so changed which record the status came from, or its
   *  state or kind, at that report. A report keeping a record's state and kind
   *  raises it only by changing the status. It never falls for one id; 0,
   *  absent on the wire, means nothing numbered yet. */
  readonly statusSeq?: number;
  /** the highest `statusSeq` any reader acknowledged through
   *  `PUT /api/sessions/{id}/seen`. Never falls for one id and never exceeds
   *  `statusSeq`; a status that calls for attention is unread while
   *  `statusSeq > seenSeq`. */
  readonly seenSeq?: number;
  /** whether closing the session now would cut something off: its program says
   *  that it works or waits for an answer, something goes on beside it, or
   *  another program runs in front of it that does not say by itself that it
   *  waits. Ask before you close it. A job in the background is not seen.
   *  Absent from a server that does not say it. */
  readonly busy?: boolean;
  /** the name of the program that runs in front, such as `make` in a shell,
   *  while `busy` is true because of it; absent when it has none that can be
   *  read. It is untrusted text. */
  readonly running?: string;
}

/** SessionStatus is one session's current status as carried on the status
 *  stream (SSE): the REST wire shape plus the stream-only removal marker. It
 *  mirrors the server's status event. */
export interface SessionStatus extends SessionInfo {
  /** true when the session is gone (closed or reaped); the consumer drops it. */
  readonly removed?: boolean;
  /** the session's percentage: the OSC 7501 report's `progress` when it
   *  carries one, else the OSC 9;4 percentage. -1 when absent or unknown (no
   *  sequence seen, or a state that carries none — clear/indeterminate), else
   *  0-100. Paired with `status` to render a determinate bar. */
  readonly progressValue?: number;
  /** the OSC 9 notification message, delivered to EVERY subscriber whether or
   *  not the server has a status classifier installed. A notification is an
   *  EVENT, not a state: it does not latch a status, so a consumer that wants a
   *  status out of it decides that itself. */
  readonly notification?: string;
  /** the notification's sequence number (monotonic per session), so a repeated
   *  message is still recognised as a new event. */
  readonly notificationSeq?: number;
  /** the notes a program asked to play with DEC's Play Sound sequence (DECPS)
   *  since the last sweep, in play order, at most 16. Like a notification it is
   *  an EVENT, carried once on a live status event and never on an initial
   *  sync, the session list or a `removed` event; a subscriber not connected at
   *  that moment misses it. Untrusted wire values: validate each before use. */
  readonly sound?: readonly SessionSoundNote[];
  /** numbers each event carrying `sound` (rising per session), so a consumer
   *  can drop a doubled delivery. */
  readonly soundSeq?: number;
}

/** SessionSoundNote is one DECPS note in the sequence's own units. */
export interface SessionSoundNote {
  /** 0 (silent) to 7. */
  readonly volume: number;
  /** in 1/32 s, 0 to 255. */
  readonly duration: number;
  /** 1 to 25 are C5 to C7 in semitones; 0 is a rest of `duration`. */
  readonly note: number;
}

/** StatusStreamCallbacks are the consumer's hooks. Declared as function-typed
 *  properties (not method shorthand) so destructuring them is safe. */
export interface StatusStreamCallbacks {
  /** Called for each status event whose fields hold the types SessionStatus
   *  gives them. Any other frame is dropped with a console warning. */
  onStatus: (status: SessionStatus) => void;
  /** Called on every (re)open, including auto-reconnects, so the consumer can
   *  resync after a gap (the stream only carries future changes). */
  onOpen?: () => void;
  /** Called when the stream errors. A transient drop is auto-reconnected by
   *  EventSource; a permanent close (non-2xx / wrong content-type) is
   *  re-established by this module with capped backoff. */
  onError?: () => void;
}

/** EventSourceLike is the minimal surface used here, so the stream can be tested
 *  without a DOM EventSource (the default factory adapts a real one). */
export interface EventSourceLike {
  addEventListener: (type: string, listener: (event: MessageEvent) => void) => void;
  close: () => void;
  /** EventSource.readyState: 0 CONNECTING, 1 OPEN, 2 CLOSED. A permanent close
   *  (non-2xx response / wrong content-type / auth failure) sets CLOSED and
   *  native auto-reconnect never fires; the module re-establishes on CLOSED. */
  readonly readyState: number;
}

/** EventSourceFactory builds an EventSourceLike for a URL. */
export type EventSourceFactory = (url: string) => EventSourceLike;

/** StatusStream is the handle connectStatusStream returns: the consumer's only
 *  hold on a live stream, and close is the whole of it — everything else the
 *  stream does is reported through the callbacks. Closing is final and there is
 *  no reopen; it cancels a scheduled reconnect as well as the current stream, so
 *  a consumer that wants status back calls connectStatusStream again. */
export interface StatusStream {
  /** Closes the stream and stops reconnection. */
  close: () => void;
}

const defaultFactory: EventSourceFactory = (url) => {
  const es = new EventSource(url);
  return {
    addEventListener: (type, listener) => {
      es.addEventListener(type, listener as unknown as EventListener);
    },
    close: () => {
      es.close();
    },
    get readyState() {
      return es.readyState;
    },
  };
};

type FieldCheck = (value: unknown) => boolean;

const isString: FieldCheck = (v) => typeof v === "string";
const isBoolean: FieldCheck = (v) => typeof v === "boolean";
const isCount: FieldCheck = (v) => Number.isSafeInteger(v) && (v as number) >= 0;

const isSound: FieldCheck = (v) =>
  Array.isArray(v) &&
  v.every((n: unknown) => {
    if (typeof n !== "object" || n === null) {
      return false;
    }
    const note = n as Record<string, unknown>;
    return isCount(note["volume"]) && isCount(note["duration"]) && isCount(note["note"]);
  });

/** The fields every server sends. */
const REQUIRED_FIELDS: ReadonlyMap<string, FieldCheck> = new Map([
  ["id", (v: unknown) => typeof v === "string" && v !== ""],
  ["status", isString],
  ["title", isString],
  ["createdAt", isString],
]);

/** The fields a server may leave out: an older one, or one with nothing to say. */
const OPTIONAL_FIELDS: ReadonlyMap<string, FieldCheck> = new Map([
  ["endReason", isString],
  ["alias", isString],
  ["clientTitle", isString],
  ["pinnedTitle", isString],
  ["order", isCount],
  ["reportsActivity", isBoolean],
  ["activity", isString],
  ["activityCount", isCount],
  ["statusSeq", isCount],
  ["seenSeq", isCount],
  ["busy", isBoolean],
  ["running", isString],
  ["removed", isBoolean],
  ["progressValue", (v: unknown) => v === -1 || (isCount(v) && (v as number) <= 100)],
  ["notification", isString],
  ["notificationSeq", isCount],
  ["sound", isSound],
  ["soundSeq", isCount],
]);

/** Reads one frame, or undefined when it is not JSON or a field SessionStatus
 *  names holds another type than it says. A field it does not name passes, so a
 *  newer server's frame still arrives. */
function parseStatus(raw: string): SessionStatus | undefined {
  let value: unknown;
  try {
    value = JSON.parse(raw);
  } catch {
    return undefined;
  }
  if (typeof value !== "object" || value === null) {
    return undefined;
  }
  const frame = value as Record<string, unknown>;
  for (const [name, ok] of REQUIRED_FIELDS) {
    if (!ok(frame[name])) {
      return undefined;
    }
  }
  for (const [name, ok] of OPTIONAL_FIELDS) {
    if (frame[name] !== undefined && !ok(frame[name])) {
      return undefined;
    }
  }
  return value as SessionStatus;
}

/** connectStatusStream opens the status stream at path and fans events out to
 *  cb. make defaults to a real EventSource; tests inject a fake. */
export function connectStatusStream(
  path: string,
  cb: StatusStreamCallbacks,
  make: EventSourceFactory = defaultFactory,
): StatusStream {
  let es: EventSourceLike;
  let closed = false;
  let reconnectTimer: ReturnType<typeof setTimeout> | undefined;
  let backoffMs = 500;
  const { onOpen, onError } = cb;
  const open = (): void => {
    es = make(path);
    es.addEventListener("open", () => {
      backoffMs = 500; // reset backoff on a successful (re)open
      if (onOpen) {
        onOpen();
      }
    });
    es.addEventListener("message", (event) => {
      const raw: unknown = event.data;
      if (typeof raw !== "string") {
        return; // non-text frame, ignore
      }
      const status = parseStatus(raw);
      if (status === undefined) {
        console.warn("web-terminal-engine: dropped malformed status-stream frame");
        return; // skip a malformed frame, keep the stream
      }
      cb.onStatus(status);
    });
    es.addEventListener("error", () => {
      if (onError) {
        onError();
      }
      // Native EventSource auto-reconnect covers a transient drop but NOT a
      // permanent close (server restart -> proxy 502/non-2xx, auth 401/403,
      // wrong content-type), which sets readyState CLOSED and never retries.
      // Re-establish so per-tab status doesn't freeze until a page reload while
      // the terminal WS recovers on its own backoff. onOpen fires on the reopen,
      // so the consumer's resync still runs.
      if (es.readyState === 2 && !closed && reconnectTimer === undefined) {
        const step = nextBackoffDelay(backoffMs);
        reconnectTimer = setTimeout(() => {
          reconnectTimer = undefined;
          if (!closed) {
            open();
          }
        }, step.scheduledMs);
        backoffMs = step.nextBaseMs;
      }
    });
  };
  open();
  return {
    close: () => {
      closed = true;
      if (reconnectTimer !== undefined) {
        clearTimeout(reconnectTimer);
      }
      es.close();
    },
  };
}
