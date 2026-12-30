# @cplieger/web-terminal-engine

[![npm](https://img.shields.io/npm/v/@cplieger/web-terminal-engine)](https://www.npmjs.com/package/@cplieger/web-terminal-engine)
[![JSR](https://jsr.io/badges/@cplieger/web-terminal-engine)](https://jsr.io/@cplieger/web-terminal-engine)

> Browser virtual terminal renderer for the [`cplieger/web-terminal-engine`](https://github.com/cplieger/web-terminal-engine) Go module: DOM-based VT500 screen with OSC 8 hyperlink support, scrollback, keyboard mapper, mouse encoder, and binary wire decoder. Its one peer dependency is `@cplieger/ui`, whose link check decides which hyperlinks go live.

The browser half of the web-terminal-engine cross-language terminal library. Pairs with the Go server-side packages (`vt`, `terminal`) over a versioned WebSocket protocol; see the [project README](https://github.com/cplieger/web-terminal-engine#readme) for the full story.

## Install

```sh
npx jsr add @cplieger/web-terminal-engine                         # JSR (preferred)
npm i @cplieger/web-terminal-engine @cplieger/ui@~1.3.0-dev.106    # NPM
```

`@cplieger/ui` is a required peer at 1.3.0-dev.106 or later in 1.3. The renderer imports its `@cplieger/ui/link` export, so a bundler or import map must resolve that specifier.

Both npm packages hold TypeScript source and no compiled JavaScript, so your bundler has to read TypeScript, as esbuild and Vite do. Node.js does not run TypeScript inside `node_modules`. Your own `tsc` checks these files with your compiler options.

## Usage

One engine per terminal. `createTerminalEngine` builds a renderer, a scroll controller, a mouse controller, a mode state and a connection over your two elements, routes `screen`, `scroll` and `modes` frames to the renderer for you, and returns the five parts plus one `dispose()`:

```typescript
import { createTerminalEngine, keyboard } from "@cplieger/web-terminal-engine";

const termWrap = document.getElementById("term") as HTMLElement; // the scroll container
const output = document.getElementById("term-output") as HTMLElement; // receives the rows

const engine = createTerminalEngine({
  output,
  termWrap,
  wsPath: "/ws",
  maxLines: 5000, // optional retained-line cap for the renderer's store
  callbacks: {
    onMessage: (msg) => {
      if (msg.type === "title") document.title = msg.title;
    },
    onOpen: () => {},
    onClose: () => {},
    onConnecting: () => {},
    onServerRestart: () => {},
    onProcessExit: () => {},
    computeSize: () => engine.renderer.computeSize(),
    initialSize: () => engine.renderer.computeSize(),
  },
});

document.fonts.ready.then(() => {
  engine.renderer.updateFontMetrics(); // measure the real font before announcing a size
  engine.connection.connect();
});

const onKeydown = (ev: KeyboardEvent): void => {
  const r = keyboard.mapKeyboardEvent(ev, engine.modes);
  if (r.kind === "send") {
    engine.connection.sendBinary(new TextEncoder().encode(r.bytes));
    ev.preventDefault();
  }
  if (r.kind === "scroll-up" || r.kind === "scroll-down") ev.preventDefault();
};
document.addEventListener("keydown", onKeydown);

// Called when the terminal leaves the page (a route change, a panel close):
function unmountTerminal(): void {
  document.removeEventListener("keydown", onKeydown);
  engine.dispose();
}
```

The five factories are also available on their own. Composing them by hand means passing every state dependency explicitly (there is no default instance to fall back to) and routing frames to the renderer yourself:

```typescript
import {
  createConnection,
  createModeState,
  createMouseController,
  createRenderer,
  createScrollController,
} from "@cplieger/web-terminal-engine";

const modes = createModeState();
const scroll = createScrollController({
  scrollEl: termWrap,
  onScrollPosition: () => renderer.handleScrollPosition(),
});
const renderer = createRenderer({
  output,
  termWrap,
  scroll,
  modes,
  requestHistory: (from, max) => connection.requestHistory(from, max),
  historyBudget: () => connection.historyBudget(),
});
const mouse = createMouseController({
  modes,
  termElement: () => termWrap,
  gridElement: () => output, // the rows' own box: no padding, no scrollbar gutter
  cellSize: () => renderer.cellSize(),
  gridSize: () => renderer.gridSize(), // the RENDERED grid, not the size this client would like
  sendReport: (data) => connection.sendEphemeral(data),
  sendReportBatch: (data) => connection.sendEphemeralOnly(data), // touch-wheel runs, one payload, never typed input
  layoutRevision: () => renderer.layoutRevision(), // a grid change and its reversal still end a touch scroll
  scrollHistory: (deltaPx) => scroll.scrollBy(deltaPx), // two-finger drag under tracking
});
const connection = createConnection({
  renderer,
  modes,
  mouse,
  scroll, // a session switch drops a native press's pin hold
  callbacks: {
    onMessage: (msg) => {
      if (msg.type === "screen") renderer.handleScreen(msg);
      else if (msg.type === "scroll") renderer.handleScroll(msg);
      else if (msg.type === "grid") renderer.handleGrid(msg);
    },
    onOpen: () => {},
    onClose: () => {},
    computeSize: () => renderer.computeSize(),
  },
});
connection.connect();
```

### Two engines on one page

Two engines share nothing: each holds its own DOM handles, timers, listeners, socket and mode state, and the `--char-w` custom property is written on each engine's own `termWrap`, not on `document.documentElement`. The one thing two engines can collide on is the unmanaged session id, which lives in `sessionStorage` per browser tab: two engines that both run without a session manager (`connect()` with no `setSession`) and share the default `sessionIdKey` attach to the same session. Pass a distinct `sessionIdKey` to each (`"vterm-session-id"` and `"vterm-session-id:2"`, say). A managed engine (`setSession(id)`) never mints that id and needs no key.

### `dispose()`

`engine.dispose()` disposes the five parts in reverse build order: the connection closes its socket with code 1000 (no `onClose` fires), stops its heartbeat, history and reconnect timers, drops every session's queued bytes and detaches your callbacks; the mouse controller detaches its listeners, cancels its pending motion frame and stops a touch fling; the renderer cancels its pending frame and blink interval, removes its `visibilitychange` listener, empties `output`, removes its overlays and the `--char-w`, `cursor-blink-off` and `term-reverse-video` marks from `termWrap`, and drops every element reference; the scroll controller removes its `scroll` listener; the mode state resets to `POWER_ON_MODES`. A callback may call `dispose()` on the engine that invoked it; the connection stops after the callback returns. Every method stays callable afterwards and answers an empty value rather than throwing:

| Part | Method | After `dispose()` |
| --- | --- | --- |
| `renderer` | `boundStore()` | a new, empty `LineStore` on every call |
| `renderer` | `getHighestIndex()`, `getReplayBoundary()` | `-1` |
| `renderer` | `lastBrowseActivityMs()`, `browseCacheSize()`, `pendingRowCount()` | `0` |
| `renderer` | `replayMaxForResume()` | `5000` |
| `renderer` | `applyResumeTransition()` | `false` |
| `renderer` | `captureViewMemory()`, `pendingRestoreAbs()` | `null` |
| `renderer` | `computeSize()`, `gridSize()` | `{ cols: 0, rows: 0 }` |
| `renderer` | `cellSize()` | `{ width: 0, height: 0 }` |
| `renderer` | `getCursorPx()` | `{ left: 0, top: 0, cellH: 0 }` |
| `scroll` | `isUserScrolledUp()` | `false` |
| `scroll` | `currentScrollTop()` | `0` |
| `connection` | `sendBinary()`, `sendEphemeral()`, `sendEphemeralOnly()`, `requestHistory()`, `cancelPendingInput()`, `inputReady()` | `false` |
| `connection` | `historyBudget()`, `pendingInputBytes()` | `0` |
| `connection` | `lastAnnouncedSize()` | `null` |
| `connection` | `currentSessionId()` | `""` |
| `modes` | the nine readers, `snapshot()` | the `POWER_ON_MODES` values; `applySnapshot` and `setKnown` are no-ops, `subscribe` returns a no-op |

`createTerminalEngine` and each factory throw when a listener or timer cannot be acquired, and a throw leaves nothing behind: the parts built before it are disposed in reverse order, so there is no partially built engine to dispose.

## API

- `createTerminalEngine(options)` builds the five parts below over `output` and `termWrap` and wires them together. It routes `screen`, `scroll` and `grid` frames to the renderer, and the connection applies `modes` and `supersede` frames, before your `onMessage` sees them. It returns a `TerminalEngine`, whose members are `renderer`, `scroll`, `connection`, `mouse`, `modes` and `dispose`. The options are `callbacks`, which is a `ConnectionCallbacks`, plus `wsPath`, `sessionIdKey`, `maxLines`, `onCursorMove`, `onUserScrollChange` and `initialModes`. It neither connects nor measures fonts. Call `renderer.updateFontMetrics()` when your font is ready and `connection.connect()` to start.
- `createRenderer(options)` returns a `Renderer`, the DOM renderer driven by `ScreenMessage` / `ScrollMessage` frames over `output` inside `termWrap`, with an injected `scroll` controller and `modes` state. `maxLines` is the retained-line cap of its store. Memory-constrained consumers pass a smaller budget. History above the cap is evicted from the top in batches, and the live screen is never evicted, so a cap at or below the terminal height keeps the full screen with no scrollback. Its methods are `handleScreen`, `handleScroll`, `handleSupersede`, `handleScrollPosition`, `updateFontMetrics`, `computeSize`, `cellSize`, `gridSize`, `getCursorPx`, `setPredictedCursor`, `bind`, `boundStore`, `captureViewMemory`, `resetScreen`, `resetScrollback`, `getHighestIndex`, `getReplayBoundary`, `noteResumeBounds`, `handleGrid`, `clearGrid`, `setShown`, `layoutRevision` and `dispose`; the last two before `dispose` are optional on the `Renderer` interface and always on `createRenderer`'s. Call `setShown(false)` before the terminal leaves the screen, for example when its panel closes, and `setShown(true)` once it is back. In between output draws nothing and measures nothing, the store keeps lines up to its cap as always, and `computeSize()` answers the last measured size, or `{cols: 0, rows: 0}` when there is none yet. The reader's line is held. After `setShown(true)`, call the connection's `sendResize()`. The size may have changed meanwhile, and a socket opened before the first measurement holds its input until a size is sent. A hidden document needs no call. `getReplayBoundary()` is the resume's `haveThrough`; `getHighestIndex()` also counts rows the application drew that the server has not committed, and sending it leaves a stale copy of the last screen in scrollback ([the resume control](../docs/wire-protocol.md#the-resume-control)). `gridSize()` answers the server screen's grid: the columns and rows of the current attachment's last grid frame. Before one arrives (a server that sends none, or a new socket whose frame has not come yet) it answers the measured columns and the last frame's rows. The connection calls `clearGrid()` as each socket starts, so a session switch never reads the previous session's grid. A consumer that writes into `boundStore()` itself calls `rebuild()` after, which is where `layoutRevision` first sees the new height. It subscribes to its `modes`, so the `term-reverse-video` class on `termWrap` always matches `isReverseVideo()`.
- `keyboard` translates `KeyboardEvent` to terminal byte sequences. `mapKeyboardEvent(ev, modes)`, `keyActionBeforeModes(ev)` (what a caller does with a key at keydown before the modes are known: a key every mode state treats alike gets that action, an unmodified key some state sends is the terminal's, and a Ctrl, Alt or Meta chord some state leaves unsent stays the browser's), `bracketPaste(text, modes)` (the paste as a `body` a sender may cut short and a `tail` that must follow it), `bracketTextForPaste(text, modes)` (the two joined), `isInterruptInput(text)` (an unmodified Escape or a Ctrl+C as the toolbar and sticky Ctrl encode them), `kittyDisambiguateActive(modes)`, `prepareTextForTerminal`, `ctrlByteFor`, plus the shared logical-key encodings `plainCursorKeySeq` and `plainEscapeSeq` that the toolbar module reuses. Every mode-dependent function takes the mode state as an argument, and an engine's `modes` satisfies it.
- `toolbar` is the on-screen mobile toolbar widget. `bindMobileToolbar({toolbar, send, ids?})` wires `pointerdown` handlers for an on-screen Ctrl/arrows/Tab/Enter/Esc toolbar, with sticky-Ctrl semantics and kitty/DECCKM-aware arrows byte-identical to the physical-key path. `send` receives each press as a `KeyEncoder`, `send(encode)`, and `encode(modes)` answers the bytes under the mode state it is given, so a consumer encodes a press under the modes known when it sends it. It returns a `MobileToolbarController` exposing `applyStickyCtrl`, `setCtrlArmed`, `isCtrlArmed` and `dispose`. `applyStickyCtrl(text)` consumes an armed Ctrl when the text is typed and returns the encoder of its Ctrl chord, or null when the text goes out unchanged.
- `createMouseController(options)` returns a `MouseController`, and `encodeSGR` is the SGR 1006 mouse encoder it uses, attached to `termElement()`. The options are a `MouseInputHandler` plus `modes`. When `modes` has `subscribe`, the controller follows it to add its cancelling `touchmove` listener only while tracking is on; without it the controller handles the mouse and wheel only. The controller exposes `resyncGesture`, `disarmGesture`, `touchClaimed`, `touchOwned`, `interruptGesture` and `dispose`, and is active only while the program has a mouse mode on with SGR (1006) or SGR-pixels (1016) encoding. `MouseInputHandler` carries two optional members, both defaulting to today's behaviour. `gridElement` names the element whose box IS the grid. The scroll container's own box includes its padding and scrollbar gutter, so it is not that box. `gridSize` supplies the dimensions of the grid ON SCREEN, from `renderer.gridSize` rather than the size this client measured. Every report is clamped into it, and rows are measured up from the bottom edge, because the screen window is the tail of the content. Its required `sendReport(data)` returns whether the report reached a live socket, so wire it to `connection.sendEphemeral`. `data` is always one report. The optional `sendReportBatch(data)` takes a run of identical touch wheel reports of at most 64 bytes as one payload, under the same contract, and is called as a method of the handler; `createTerminalEngine` wires it to `connection.sendEphemeralOnly`, and without it a one-finger swipe stays the browser's. The optional `layoutRevision()` answers a number that changes with every grid or cell size change, `renderer.layoutRevision`, so a touch scroll built on one layout ends even when the layout changes and changes back between two reads. Mouse input is best-effort, with four consequences. A release is emitted only for a press that was DELIVERED, because a release whose press never arrived is its own desync and the application never learned the button went down. A drag reports a held button only while the application believes that button is down, so motion for an undelivered gesture is dropped under mode 1002 and reports as no-button under 1003. `resyncGesture()` emits one release for any button the last reading says is now up, so a drag is not left pressed across a reconnect. The connection calls it once the resumeAck has declared the server's capabilities, rather than from `onOpen`. At `onOpen` the ephemeral channel is not yet known, so the release would take the reliable fallback. Motion is coalesced to one report per animation frame, latest wins, while press, release and wheel are never coalesced, because a wheel report is a notch count against a screen and coalescing loses scroll distance. `resyncGesture` shares one gate with the handlers, and each of them enforces it. A gesture stranded by the application turning tracking off is FORGOTTEN by whichever one next observes tracking off in known modes (unknown modes keep it), because a release nothing asked for reaches the PTY as keystrokes. tmux answers the same way at attach, clearing `mouse_drag_flag` as it disables the modes. `disarmGesture()` forgets a held gesture and ends a touch swipe or fling without reporting anything; a finger still down moves nothing until it lifts and is no click. `connection.setSession` and `forgetSession` of the active session call it before the socket moves, when the connection's `mouse` has it, as `createTerminalEngine`'s does, and so does a resume that finds the session's server process replaced; attaching the active session again keeps its held press for `resyncGesture()`, so a host calls neither on such a switch. Under tracking, on either screen, a one-finger vertical swipe past 8 px sends one wheel report per rendered row of travel at the cell where it started, and a fast lift coasts with a decaying fling that the next touch stops without a click; a tap stays the browser's compatibility mouse events, and with tracking off no touch is handled. `touchClaimed()` says whether the latest touch was the terminal's (a swipe it reported or scrolled, or a tap that stopped its fling), from that touch until a touch starts with no finger left down, so a host's tap-to-focus can skip it. It is optional on the `MouseController` interface, so a controller written to the earlier three-method shape still type-checks; `createMouseController`'s return type always has it, and code that takes any `MouseController` reads it as `touchClaimed?.()`. `touchOwned(e)`, optional the same way, says whether the touch behind a touch, pointer or mouse event is the terminal's: it stopped a fling, or was down or awaiting its mouse events when the terminal switched session or modes. It is also true for a swipe the terminal took. A host reads it at `pointerup`, `touchend` or `click` before it focuses, clears a selection or opens a menu. `interruptGesture()`, optional the same way, ends a touch swipe or fling and drops a queued hover, and leaves a tap already lifted the program's; the host calls it whenever focus moves to another control in the same window, from the terminal or not (a capture `focusin` on the document); where focus already rests is no signal, because a swipe moves no focus. `setClientFocus` does not call it. The optional `scrollHistory(deltaPx)` member, positive toward later lines, makes a two-finger vertical drag under tracking scroll the history and returns the pixels the history can still move that way; wire it to the scroll controller's `scrollBy`, as `createTerminalEngine` does. The host's `touch-action` over the terminal must disallow double-tap zoom, as `pan-x pan-y` does, or every tap's mouse events wait about 300 ms. [Touch](../docs/rendering.md#touch) has the rules. Focus reporting is NOT here. It is transport state, and it lives in `connection.setClientFocus`.
- `createScrollController(options)` returns a `HistoryScrollController`, the auto-follow tracker for the scroll container `scrollEl`, with optional `onUserScrollChange` and `onScrollPosition` callbacks. It is a `ScrollController`, the interface the renderer takes, plus `scrollBy(deltaPx)`, which returns the pixels the view can still move that way. Its methods are `stickToBottom`, `scrollToBottom`, `scrollByPage`, `scrollBy`, `isUserScrolledUp`, `currentScrollTop`, `restoreView`, `adjustForContentShift`, `dropPress` and `dispose`, plus two renderer seams. `dropPress()`, optional on the interface, ends a press and its quiet window and forgets an owed pin without pinning; the connection calls it on a session switch. `noteContentShrink(scrollTopBefore)` says a row removal rather than a gesture caused the scroll event about to arrive. `reconcileScrollRange()` moves the offset back inside the container's range when the container did not reconcile the shrink itself. The second seam exists because clamping an offset the content shrank out from under is an implementation behaviour and not a specified one. Blink and Gecko reconcile during layout, and WebKit does not. Without the correction, an iOS viewport is left parked past the end of the content after an application clears the screen. It then shows background with the content above it until the reader scrolls.
- `createModeState(initial?)` returns a `ModeState`, and `POWER_ON_MODES` is its frozen default. The mode state is the DEC private mode state, one per terminal. The server's screen owns the modes. The connection writes them from the server's `ModesMessage`, and `isKnown()` is true only once the current socket's server has announced them: a connection marks them unknown when it is created, on every connect, close and teardown, and resets them to `POWER_ON_MODES` on `setSession`. Input encoded while they are unknown may use modes the program does not have, so a consumer hands mode-dependent input to the connection as a `DeferredInput`, which it encodes once `isKnown()` (the mouse controller sends no report meanwhile). Until then the readers answer power-on values after a switch and the previous socket's modes across a reconnect. `POWER_ON_MODES` equals what a fresh server screen announces. Its members are `isBracketedPaste`, `isApplicationCursor`, `getMouseMode`, `isMouseSGR`, `isMousePixels`, `isFocusReporting`, `isApplicationKeypad`, `isReverseVideo`, `getKeyboardFlags`, `applySnapshot`, `snapshot`, `isKnown`, `setKnown`, `subscribe(cb)` (called after every `applySnapshot` and every change of `isKnown()`, returning the unsubscribe) and `dispose`. `POWER_ON_MODES` is frozen, so copy it before changing a field, for example `{ ...POWER_ON_MODES, reverseVideo: true }`.
- `decodeWireBinary(buf)` is the top-level decoder for the binary WebSocket frames. It returns a `ServerMessage` or `null` for an invalid or truncated frame.
- The wire compatibility constants `WIRE_PROTOCOL_VERSION`, `MIN_SUPPORTED_SERVER_WIRE_VERSION`, `WIRE_INCOMPATIBLE_CLOSE_CODE` and `WIRE_COMPATIBILITY` publish this client release's directional contract. The same values ship as a language-neutral JSON artifact for non-TypeScript consumers. See [Wire compatibility manifest](#wire-compatibility-manifest).
- `createConnection(options)` returns a `Connection`, and `MAX_REPLAY_LINES` and `MAX_OUTBOX_BYTES` (the most input bytes in flight) are its exported bounds. It is the client-to-server WebSocket lifecycle. It owns the socket, exponential-backoff reconnect, and the resume/inputAck reliability layer, which is an ordered input queue plus server-restart detection. The options are the `renderer` it feeds, the `modes` it writes, the `mouse` it resyncs, the optional `scroll` whose press it drops on a session switch, your `callbacks`, and the optional `wsPath` (default `"/ws"`, or a function that gives the whole path of one session's socket) and `sessionIdKey`. Its methods are `connect`, `sendBinary(input)`, `cancelPendingInput`, `pendingInputBytes`, `holdInput`, `sendEphemeral(text)`, `sendEphemeralOnly(text)`, `setClientFocus(focused)`, `sendResize`, `lastAnnouncedSize`, `inputReady`, `reconnectNow`, `setSession`, `forgetSession`, `currentSessionId`, `historyBudget`, `requestHistory`, `disconnect` and `dispose`. `sendBinary` accepts input of any size and delivers it in order: at most `MAX_OUTBOX_BYTES` are on the wire unacknowledged, the rest waits, and only a disposed connection refuses. The input is bytes, or a `DeferredInput` whose `encode()` the connection calls once the session's modes are known, so a key press or a bracketed paste follows the modes the server announced. Every input waits in its session's queue: it stays across a session switch, and a server restart drops it, encoded or not. No input goes on a socket before that socket has announced a size, so a fresh PTY never runs a command at its default size. `holdInput()` keeps the active session's queue off the wire until the release it returns runs. A deferred input marked `paste` can be cancelled by `cancelPendingInput()`: whole while it waits for its modes, and otherwise its body's unsent rest, while its `tail` (a bracketed paste's closing bracket) is still sent and every other entry is kept. `sendResize` announces the size `computeSize()` answers, skipping a repeat on the same socket; `lastAnnouncedSize()` is the last size this connection put on any socket (the open handler's `initialSize` included), so a consumer that holds a size back compares against what the server was told, not its own copy. `inputReady()` reads true from a socket's `onInputReady` (inside that callback too) until the socket closes, is replaced, ends or is torn down by `forgetSession` of the active session or `disconnect`, which fire no callback, so a consumer deciding at any moment whether to send now or queue reads it instead of tracking callbacks. Input sent while it reads true goes out at once, unless `holdInput()` holds it. `sendEphemeral` carries best-effort input such as mouse reports. It sends only when a socket is live right now and has announced its size, returns whether it did, and never touches the input queue or the byte counters. A report is therefore forgotten rather than replayed against a screen the resume has since repainted. Against a server that declares neither capability it falls back to `sendBinary`, because an unrecognized control is dropped post-latch and total silence is a worse failure than a stale report. On that path the report rides the reliable input queue and can be retransmitted after a reconnect. `sendEphemeralOnly`, optional on the `Connection` interface and always on `createConnection`'s, is the same send without that fallback: it returns false and queues nothing unless the server declared `ephemeralInput`, for generated input such as a touch scroll's wheel runs that must never reach the program as typed input. `setClientFocus` reports the terminal widget's focus. It sends the `focus` control when the server declared it derives the DEC 1004 answer, and otherwise drops the report. The server derives that answer from attachment state, every attached client's report, and its own `terminal.WithKeepUnfocused`. The client writes no focus bytes in either case. One client cannot answer for a session two devices may be attached to, and a client-written `CSI I` would override a keep-unfocused policy it cannot see. The next resumeAck re-asserts the current value once the capabilities are known. `ConnectionCallbacks` exposes `onMessage(ServerMessage)`, `onOpen`/`onClose`/`onConnecting`/`onPendingInput`/`onServerRestart`/`onProcessExit`, `onWireVersionMismatch`, the definitive `onWireIncompatible`, `onResumeBounds`, a `computeSize()` provider, the optional `getReplayMax` and `initialSize` providers, and `onInputReady(size)`, fired once per socket when its input starts, with the size it announced. That is after the socket's first size and its resume, so a server restart has already dropped the old process's input and fired `onServerRestart`, and input sent from `onInputReady` reaches the new process. Without `initialSize`, each socket announces `computeSize()` before its resume; an `initialSize` that answers null announces nothing, and that socket's input waits for the first `sendResize`. A member may call `dispose()` on the connection that invoked it. With `onProcessExit` wired, a definitive close (4001 process exited, 4004 unknown session) ends the session: no backoff reconnect, and `reconnectNow()` (the wake path) is refused until `connect()`, `setSession()` or `forgetSession()`. The callback receives the close's `code`, `PROCESS_EXITED_CLOSE_CODE` or `SESSION_UNKNOWN_CLOSE_CODE` (both exported), and the server's `reason`, empty when it sent none. A 4001 carries a reason only for a session that ended before its process started, and it is then a `KnownEndReason` code (the `endReasons` of `error-codes.json`) for the client to word, never text to show. A 4004 carries none. An explicit below-floor server revision or close code 4002 stops automatic reconnects until `disconnect()` or a page reload. Version-silent and future-revision servers remain tolerated. The connection decodes frames internally, applies modes frames to its `modes` and supersede frames to its `renderer`, and answers the resume and history questions from its `renderer`. A consumer only needs to dispatch screen, scroll and grid frames to the renderer, which `createTerminalEngine` does for you. Prefer this over wiring `WebSocket` plus `decodeWireBinary` by hand unless you need full control.
- `controlFrame(msg)` and `wsURL(proto, host, path?)` are low-level helpers for the client-to-server protocol. `controlFrame` builds the 0x00-prefixed JSON control frames and `wsURL` builds the WebSocket URL. The `connection` uses them internally, and they are exported for advanced consumers.

Wire types (`WireRun`, `ScreenMessage`, `ScrollMessage`, `SupersedeMessage`, `ModesMessage`, `TitleMessage`, `ResumeAckMessage`, `ServerMessage`, `ControlMessage`) are re-exported from the package root and match the Go server's wire format byte-for-byte.

## Wire compatibility manifest

The same compatibility numbers are also published as a language-neutral JSON artifact, so a Dockerfile, a shell release gate or a CI script in any language can read them without parsing the source:

```sh
# npm consumer
jq -r .wireCompatibility.protocolVersion \
  node_modules/@cplieger/web-terminal-engine/wire-compatibility.json

# JSR consumer (published as an included file; JSR exports are modules only)
curl -fsSL https://jsr.io/@cplieger/web-terminal-engine/<version>/wire-compatibility.json
```

```json
{
  "schemaVersion": 1,
  "generatedBy": "web/src/test-helpers/wire-manifest.ts",
  "wireCompatibility": {
    "protocolVersion": 5,
    "minimumServerProtocolVersion": 3,
    "incompatibleCloseCode": 4002
  }
}
```

It is generated from `WIRE_COMPATIBILITY` (there is no second copy of the numbers), checked into the repo because the publish pipeline runs no build step, and guarded by a regenerate-and-diff test so it cannot go stale. Its values are pinned to both the TypeScript constants and the Go `terminal` constants, so the three surfaces cannot diverge.

**What you may rely on** (semver-governed public artifact, versioned by the package version):

- The file is present at the package root of every npm tarball and JSR publish, at path `wire-compatibility.json`, and is importable from npm as `@cplieger/web-terminal-engine/wire-compatibility.json`.
- `schemaVersion` is an integer describing this file's LAYOUT, not the wire protocol. Read it first and reject a value you do not understand.
- Within a `schemaVersion`, the fields under `wireCompatibility` keep their names, types and meanings, and equal the correspondingly named `WIRE_COMPATIBILITY` members of the same release.
- New fields may be added under either object in a MINOR release, so parse permissively (ignore unknown keys).

**What is not part of the contract**: `generatedBy` is an informational provenance note. The manifest carries no package version, because the publish step writes that into `package.json` and `jsr.json` only. Read the package version from those files.

**Breaking changes to the manifest** (MAJOR, and always release-noted): removing or renaming a field, changing a field's type or meaning, moving the file, or bumping `schemaVersion`. A change to the wire revision numbers is not a manifest break, since the file exists to report them.

## Layout shapes table

`layout-shapes.json`, at the package root beside the manifest and importable from npm as `@cplieger/web-terminal-engine/layout-shapes.json`, lists split-view layout records with whether the Go server accepts their shape. Each entry is `{ name, layout, valid }`, where `layout` has the server's `PaneLayout` fields (`left`, `right`, `selected`, `handle`, `open`). The Go tests pin the server's rule to it, so a client that checks a layout before sending it can test its check against the same entries. It covers the shape only: the server also refuses a layout that names a session that is not live.

## Error codes table

`error-codes.json`, at the package root beside the manifest and importable from npm as `@cplieger/web-terminal-engine/error-codes.json`, lists the codes a client words for its user. `refusals` holds each `{ code, status }` the session routes answer in the error envelope, the router's and the cross-origin refusal included. `endReasons` holds each `endReason` an `ended` session carries, which is also its sockets' 4001 close reason (`KnownEndReason`). The Go tests pin both lists to the server, so a client can test that its own words cover every code. A newer server may add codes, so a client still needs a fallback for one it does not know.

## Browser-only

This package depends on `document`, `HTMLElement`, `MessageChannel`, and other DOM APIs, so it only runs in browser-like environments. The companion Go server builds and runs on Linux only.

## License

MPL-2.0. See [LICENSE](LICENSE).

Third-party attributions are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
