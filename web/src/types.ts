// Wire types matching the Go vt package's wire format.

/**
 * A single styled run of text within a terminal row. The Go server emits these
 * as flat arrays per row; the renderer reconstructs cells from them.
 */
export interface WireRun {
  /** Text of this run, one code point per cell; U+FFFF is a wide character's second cell. */
  t: string;
  /** Combining marks by cell of this run: an accent, or the selector that makes a symbol an emoji. */
  m?: Record<number, string>;
  /** Foreground color (palette index or RGB packed); -1 means default. */
  f?: number;
  /** Background color (palette index or RGB packed); -1 means default. */
  b?: number;
  /** Underline color (palette index or RGB packed); -1 means default. */
  uc?: number;
  /**
   * Style attribute bitflags:
   * 1=bold, 2=italic, 4=underline, 8=inverse, 16=strike, 32=dim, 64=hidden,
   * 128=blink, 256=overline, 512=double-underline.
   */
  a?: number;
  /** OSC 8 hyperlink URI (empty/absent means no link). */
  u?: string;
}

/**
 * Full or incremental screen update from the server. `changed` lists row
 * indices in `rows` that actually changed since the last frame; the renderer
 * only re-paints those rows.
 */
export interface ScreenMessage {
  /** Discriminator — always `"screen"`. */
  type: "screen";
  /** All rows of the visible screen (length = screen height). */
  rows: WireRun[][];
  /**
   * Absolute line index of the top screen row (row 0). A changed row at
   * window index `y` has absolute index `base + y`. The client stores
   * every line by absolute index, so applying a row is idempotent and
   * never duplicates.
   */
  base: number;
  /** Cursor position as [row, col], zero-indexed within the window. */
  cursor: [number, number];
  /** Indices into `rows` that changed; an empty array means cursor-only update. */
  changed: number[];
  /**
   * True while the alternate screen is active. Alt-screen content is
   * ephemeral (no history accrual): the client renders it as an overlay
   * and restores the main buffer on exit. `base` is frozen while alt.
   */
  altActive?: boolean;
  /** DECSCUSR cursor style (0-6); 0 = default block. */
  cursorStyle?: number;
  /** True if the cursor is currently hidden (DECTCEM off). */
  cursorHidden?: boolean;
  /** True if the cursor is currently blinking. */
  cursorBlink?: boolean;
  /** True if the server emitted a BEL since the last screen update. */
  bell?: boolean;
  /**
   * The client drops its scrollback history, all lines below `base`: the app
   * issued ED3 (`CSI 3 J`, "erase saved lines") before this frame, or a width
   * change re-wrapped the history. A socket whose resume declared
   * `supersedeFrames` gets a `SupersedeMessage` instead.
   */
  scrollbackCleared?: boolean;
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * A batch of committed history lines, addressed by absolute index. Used both
 * for lines that scrolled off the live window and for resume replay.
 */
export interface ScrollMessage {
  /** Discriminator — always `"scroll"`. */
  type: "scroll";
  /** Absolute line index of `lines[0]`; line `i` has index `firstIndex + i`. */
  firstIndex: number;
  /** Lines in order (oldest to newest), applied by absolute index. */
  lines: WireRun[][];
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * Server acknowledgement of a client `resume` control message. Carries the
 * input-ack count (to trim the outbox) plus the absolute-index bounds of
 * retained history (to detect an eviction gap on resume).
 */
export interface ResumeAckMessage {
  /** Discriminator — always `"resumeAck"`. */
  type: "resumeAck";
  /** Bytes the server received from this session before the resume. */
  received: number;
  /**
   * The serving handler's random name, for equality checks only: each session's
   * handler has its own. An older server omits it.
   */
  serverEpoch?: number;
  /** Absolute index of the next line to commit (one past the newest retained). */
  committed?: number;
  /**
   * Absolute index of the oldest retained line. If this exceeds the client's
   * highest-held index + 1, history between them was evicted: the client
   * shows a "history trimmed" marker rather than misaligning.
   */
  oldestIndex?: number;
  /**
   * The server DECLARES that it serves demand-paged scrollback (`history`
   * controls) from a ring deep enough to back a shrunk resident tail. Absent
   * (an older server) reads as false: no paging. Declared in this ack, the
   * first frame of every resume batch, so a slow link never reads as an old
   * server, as a probe would.
   */
  historyPaging?: boolean;
  /**
   * The server DECLARES that it owns DEC 1004 focus for this session and honors
   * the `focus` control. Absent (or false), the report is dropped. The client
   * writes no focus bytes either way: it cannot answer for other attached
   * devices or a keep-unfocused policy it cannot see. Report the widget's focus
   * with `connection.setClientFocus` regardless of this bit.
   */
  serverFocus?: boolean;
  /**
   * The server DECLARES that it serves the `ephemeralInput` control: a
   * best-effort input channel it does not count against the resume ledger, for
   * input whose value expires (mouse reports). Absent (or false) means the
   * server does not, and `connection.sendEphemeral` falls back to reliable
   * input rather than dropping the report.
   */
  ephemeralInput?: boolean;
  /** This connection may read the terminal and not type into it. */
  readOnly?: boolean;
  /**
   * The server's wire-protocol revision (absent on older servers). A value
   * outside the client's supported range fires `onWireVersionMismatch`, so the
   * UI can offer a reload; a value >= 4 turns on typed framing
   * (`WIRE_PROTOCOL_VERSION` owns the range).
   */
  serverWireVersion?: number;
  /**
   * Set when the resume key missed the server's registry while this client
   * claimed sent bytes: the input ledger was reclaimed, so the server cannot
   * vouch for earlier input. The connection drops its outbox rather than
   * replay possibly-duplicate input, and fires `onServerRestart` only when
   * that outbox held unacked bytes. Absent on older servers.
   */
  ledgerLost?: boolean;
}

/**
 * Bare input-ack frame. Sent from the server's flush tick when input was
 * applied but no content frame carried the advanced ack within the tick
 * (e.g. typing into a no-echo `read -s`), so outbox trimming never depends
 * on the app producing output. Transport-internal: the connection module
 * consumes it and does not forward it to `onMessage`.
 */
export interface AckOnlyMessage {
  /** Discriminator — always `"ackOnly"`. */
  type: "ackOnly";
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck: number;
}

/**
 * The server screen's grid, sent on resume and after each size change to a
 * socket whose resume declared `gridFrames`.
 */
export interface GridMessage {
  /** Discriminator — always `"grid"`. */
  type: "grid";
  cols: number;
  rows: number;
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * A width change re-wrapped the server's history and committed it at fresh
 * indices, or the app erased its saved lines (ED3): the client drops every line
 * below `below`. Sent only to a socket whose resume declared `supersedeFrames`.
 * `points` translate an old index to the row that now holds its first cell
 * (`translateSuperseded`); an ED3, and a resume that only drops, send none.
 */
export interface SupersedeMessage {
  /** Discriminator — always `"supersede"`. */
  type: "supersede";
  /** Every line below this absolute index is superseded. */
  below: number;
  /** The server's history starts at `below` with nothing trimmed above it. */
  complete: boolean;
  /** `[old, new]` index pairs, ascending in both. */
  points: [number, number][];
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * Snapshot of the server's terminal mode flags. The client updates its input
 * encoding behavior (keyboard, mouse, paste) based on these.
 */
export interface ModesMessage {
  /** Discriminator — always `"modes"`. */
  type: "modes";
  /** DEC 2004: paste content is wrapped with ESC[200~ ... ESC[201~. */
  bracketedPaste: boolean;
  /** DECCKM: cursor keys send ESC O instead of ESC [. */
  applicationCursor: boolean;
  /** DECKPAM: keypad keys send application-mode sequences. */
  applicationKeypad: boolean;
  /** DEC 1006: mouse coordinates are encoded in SGR (CSI <) form. */
  mouseSGR: boolean;
  /** DEC 1004: focus in/out events are reported as ESC[I / ESC[O. */
  focusReporting: boolean;
  /** DEC 5: screen is in reverse-video mode. */
  reverseVideo: boolean;
  /** DEC 1016: mouse reports carry pixel coordinates instead of cell coords. */
  mousePixels: boolean;
  /** Mouse tracking: 0=off, 1000=normal, 1002=button-event, 1003=any-event. */
  mouseMode: number;
  /**
   * Kitty keyboard progressive-enhancement flags (bit0 disambiguate, bit1
   * report-event-types, bit2 report-alternate-keys); 0 means the protocol is
   * disabled and keys use legacy encoding. The keyboard encoder emits kitty
   * CSI-u sequences for the set flags.
   */
  keyboardFlags: number;
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * Window title set by the server (OSC 0/1/2). The client typically reflects
 * this into `document.title`.
 */
export interface TitleMessage {
  /** Discriminator — always `"title"`. */
  type: "title";
  /** New window title text. */
  title: string;
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * Clipboard text an app copied via OSC 52 (`OSC 52 ; c ; <base64> ST`). The
 * client writes it to the system clipboard. Set-only: the query form is
 * refused server-side, so this message never carries a read request.
 */
export interface ClipboardMessage {
  /** Discriminator — always `"clipboard"`. */
  type: "clipboard";
  /** Text to place on the system clipboard. */
  text: string;
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/**
 * An app's OSC 52 copy was over the server's clipboard limit (`vt.MaxOSC52Len`,
 * 1 MiB of base64), so the system clipboard was not written. The message is the
 * fact alone: the client words it for the user, who would otherwise paste the
 * previous clipboard contents.
 */
export interface ClipboardRefusedMessage {
  /** Discriminator — always `"clipboardRefused"`. */
  type: "clipboardRefused";
  /** Server-confirmed bytesReceived for the input ACK protocol. */
  inputAck?: number;
}

/** Discriminated union of all messages the server can send to the client. */
export type ServerMessage =
  | ScreenMessage
  | ScrollMessage
  | ResumeAckMessage
  | ModesMessage
  | TitleMessage
  | ClipboardMessage
  | ClipboardRefusedMessage
  | GridMessage
  | SupersedeMessage
  | AckOnlyMessage;

/**
 * Discriminated union of all control messages the client can send to the
 * server (multiplexed alongside raw input bytes; see the wire protocol notes).
 */
export type ControlMessage =
  | { type: "resize"; cols: number; rows: number }
  | {
      type: "resume";
      sessionId: string;
      sentBytes: number;
      haveThrough: number;
      protocolVersion: number;
      /** This client decodes grid frames (type 8); a server sends none otherwise. */
      gridFrames?: boolean;
      /** This client decodes supersede frames (type 11); a server sends none otherwise. */
      supersedeFrames?: boolean;
      /**
       * Ask for a replay smaller than the server's own bound. Clamped by BOTH
       * sides to the same constant (MAX_REPLAY_LINES) so the value sent
       * equals the value honored.
       */
      replayMax?: number;
      /**
       * The process the lines up to `haveThrough` came from (a resumeAck's
       * `serverEpoch`). Another one replays from the start,
       * within `replayMax`; an older server ignores it.
       */
      serverEpoch?: number;
    }
  /**
   * Request a page of retained scrollback: at most `maxLines` lines starting at
   * absolute index `fromAbs`. The reply is an ordinary scroll frame, made
   * correlatable by falling inside the requested window rather than by a request
   * id — within a boot epoch an absolute index is immutable, so a frame that
   * satisfies the window carries the same bytes the awaited reply would have.
   */
  | { type: "history"; fromAbs: number; maxLines: number }
  | { type: "ping" }
  /**
   * The terminal widget's focus, reported so the server can derive the DEC 1004
   * answer for the whole session (it sees every attached client, a socket dying
   * without a focus-out, and its own keep-unfocused declaration; the browser sees
   * none of that). Sent only to a server that declared `serverFocus`.
   */
  | { type: "focus"; focused: boolean }
  /**
   * Best-effort input the server does not count against the resume ledger:
   * mouse reports, whose value expires because they describe a screen that may
   * since have been repainted. Carried as a JSON string, so an ESC is \u001b.
   * Sent only to a server that declared `ephemeralInput`.
   */
  | { type: "ephemeralInput"; data: string }
  /**
   * Whether this page is in front, for a server that counts it as use. Sent after each
   * resume and at each change; a server that does not serve it ignores it.
   */
  | { type: "visible"; visible: boolean }
  /**
   * v4 typed-framing transition (see WIRE_PROTOCOL_VERSION in
   * wire-compatibility.ts): the first
   * TEXT message a client sends after the resumeAck proves the server speaks
   * wire revision >= 4. Receiving it latches the server's connection to typed
   * mode (text = control, binary = full-alphabet PTY input); otherwise a no-op.
   */
  | { type: "upgrade" };
