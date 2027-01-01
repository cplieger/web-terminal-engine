# Migrating

To find the steps between two pins, run `git diff <old tag>..<new tag> -- docs/migrating.md`; the lines it adds are the sections to apply.

Each section below names one change a consumer has to act on, newest first, and lists the edits in the order to make them. The sections cover every such change since the last stable release, v6.5.0. A section applies to the Go module, the npm package `@cplieger/web-terminal-engine`, or both, as it says.

## Each log line has a name

This applies to the Go module. The message of a log line was a sentence. Now it is a name, such as `terminal.program.started`, and a sentence for a person stands in the field `detail`. [Log lines](logs.md) lists them all.

1. If an alert, a search or a test of yours looks for one of the sentences on the left, look for the name.
2. A test that wants an old sentence to be absent passes without proving anything, so change it too.
3. A change of the size says who asked for it in `asked_by`, and an unknown sequence says in `intermediate` what stood before its last letter. A callback that panicked has the type of the panic in `panic_type`, no longer its value in `panic`.

| Before | Now |
| --- | --- |
| `session restore: create failed` | `terminal.restore.create_failed` |
| `session restore: done` | `terminal.restore.done` |
| `session restore: the set was saved under another user; no record is resumed` | `terminal.restore.other_user` |
| `session: closed` | `terminal.session.closed` |
| `session: create refused at the limit` | `terminal.create.limit_reached` |
| `session: created` | `terminal.session.created` |
| `session: reaped (no client for idle window)` | `terminal.session.expired` |
| `terminal attach attempt` | `terminal.attach.asked` |
| `terminal: a callback panicked` | `terminal.callback.panicked` |
| `terminal: a connection's access ended` | `terminal.access.ended` |
| `terminal: a page fell too far behind; it reconnects` | `terminal.page.too_slow` |
| `terminal: automatic session title unavailable, using the command name` | `terminal.title.unavailable` |
| `terminal: bad control frame` | `terminal.control.malformed` |
| `terminal: client wire-protocol version is newer than server` | `terminal.page.newer` |
| `terminal: closing on invalid UTF-8 text frame` | `terminal.message.not_utf8` |
| `terminal: closing on unexpected text frame` | `terminal.message.unexpected` |
| `terminal: closing on unparseable text control` | `terminal.message.unreadable` |
| `terminal: closing on unrecognized text control before upgrade` | `terminal.message.unknown` |
| `terminal: containment cgroup not removed` | `terminal.containment.group_not_removed` |
| `terminal: containment could not restore subtree_control` | `terminal.containment.restore_failed` |
| `terminal: containment enabled` | `terminal.containment.enabled` |
| `terminal: containment kill failed` | `terminal.containment.kill_failed` |
| `terminal: containment reclaimed escaped processes` | `terminal.leftovers.ended` |
| `terminal: containment swept leftover session cgroups` | `terminal.containment.leftovers_removed` |
| `terminal: containment unavailable for session` | `terminal.containment.not_used` |
| `terminal: containment vacated cgroup root` | `terminal.containment.root_cleared` |
| `terminal: ephemeral input before process start; dropping` | `terminal.ephemeral_input.too_early` |
| `terminal: ephemeral input not taken` | `terminal.ephemeral_input.not_taken` |
| `terminal: ephemeral input payload out of range` | `terminal.ephemeral_input.out_of_range` |
| `terminal: ephemeral input throttled` | `terminal.ephemeral_input.throttled` |
| `terminal: flush` | `terminal.frame.sent` |
| `terminal: gc'd idle session with received bytes` | `terminal.page.forgotten` |
| `terminal: history control before resume; ignoring` | `terminal.history.too_early` |
| `terminal: history control but paging not declared` | `terminal.history.not_declared` |
| `terminal: history fromAbs out of range` | `terminal.history.out_of_range` |
| `terminal: history maxLines out of range` | `terminal.history.out_of_range` |
| `terminal: history throttled` | `terminal.history.throttled` |
| `terminal: input before the process started passed its cap; session ended` | `terminal.input.overflowed` |
| `terminal: onProcessExit callback panicked` | `terminal.callback.panicked` |
| `terminal: process exited` | `terminal.program.ended` |
| `terminal: process start failed` | `terminal.program.start_failed` |
| `terminal: process started` | `terminal.program.started` |
| `terminal: program resume report not accepted` | `terminal.program_resume.refused` |
| `terminal: pty write` | `terminal.program.write_failed` |
| `terminal: redraw-settle hold released` | `terminal.redraw.released` |
| `terminal: refusing client below wire-protocol compatibility floor` | `terminal.page.too_old` |
| `terminal: resize received` | `terminal.size.changed` |
| `terminal: resize received not applied` | `terminal.size.not_applied` |
| `terminal: resume key missed with claimed sent bytes; signaling ledger loss` | `terminal.resume.input_unknown` |
| `terminal: resume superseded the ledger's previous socket` | `terminal.resume.taken_over` |
| `terminal: resume throttled` | `terminal.resume.throttled` |
| `terminal: session cost` | `terminal.cost.measured` |
| `terminal: session reader still busy at shutdown; its record is not saved` | `terminal.session.record_not_saved` |
| `terminal: session reap could not end escaped processes` | `terminal.leftovers.remain` |
| `terminal: session reap could not look at every process` | `terminal.leftovers.search_incomplete` |
| `terminal: session reap reclaimed escaped processes` | `terminal.leftovers.ended` |
| `terminal: session reaping unavailable for session` | `terminal.leftovers.not_searched` |
| `terminal: session set save failed; retrying` | `terminal.list.save_failed` |
| `terminal: session set saved again` | `terminal.list.save_recovered` |
| `terminal: size owner …` | `terminal.size.changed` |
| `terminal: size owner … not applied` | `terminal.size.not_applied` |
| `terminal: start refused after close` | `terminal.program.start_too_late` |
| `terminal: status subscriber dropped (buffer full)` | `terminal.status_stream.dropped` |
| `terminal: status subscriber rejected (at cap)` | `terminal.status_stream.refused` |
| `terminal: the program reads no input; dropping ephemeral input` | `terminal.ephemeral_input.not_read` |
| `terminal: the session set's last save failed` | `terminal.list.last_save_failed` |
| `terminal: unrecognized control type` | `terminal.control.unknown` |
| `terminal: ws accept` | `terminal.connection.refused` |
| `terminal: ws ping failed; closing connection` | `terminal.ping.failed` |
| `terminal: ws ping miss; backoff` | `terminal.ping.missed` |
| `terminal: ws ping timeout at cap` | `terminal.ping.wait_capped` |
| `vt: unhandled CSI …` | `vt.sequence.unhandled` |

## A new terminal is answered with its short name

This applies to the Go module. `terminals.create` of the package `terminalwire` answers the `alias` beside the `id`, and `SessionManager.OpenTerminal` returns a `Terminal`, where it returned the id. `POST /api/sessions` stays as it is.

1. Generate your client and your document again.
2. Go code that calls `OpenTerminal` reads the `ID` of what it returns.

## The Go module requires core

The Go module now requires `github.com/cplieger/go/core` v1.0.0-dev.4, one module that holds what `errcode`, `jsonx`, `ratelimit`, `textsafe` and eleven more were on their own. `WithErrors` takes an `httpserver.ErrorResponder`, whose code is core's `errcode.Code`, so your own code has to use core's packages too.

1. In the same change, raise `github.com/cplieger/go/httpserver/v3` to v3.0.0-dev.89 or later, and every other library of yours that stands on the single modules to a version that stands on core.
2. Change your imports of the single modules, as [core's upgrading page](https://github.com/cplieger/go/blob/dev/core/docs/migrating.md) describes.

## The session routes refuse pages of other origins

The Go module's REST routes and status stream now answer a request from a page of another origin with `403` and the code `cross_origin_refused`, as the WebSocket always did. [Cross-origin access](security-model.md#cross-origin-access) says which requests pass. A page that could open the terminal's WebSocket passes here too, and so does a program that is no browser.

1. If a page of another origin calls these routes, add that origin to the policy you pass to `WithManagerOriginPolicy`.
2. If a proxy in front of your server changes the `Host` header, let it pass the original one on. The WebSocket already needs that.

## The manager limits how fast sessions are created

This applies to the Go module. `POST /api/sessions` creates at most 6 sessions at once and one more a second, and answers `429` with the code `session_rate_limited` past that.

1. If you passed `WithCreateGate` a rate limit of your own, delete it. Pass `WithCreateRate(burst, every)` if you want other numbers than the default.
2. If a middleware of yours answered `503` until your server was ready or its restore had run, replace it with `WithReady`. The code is `session_not_ready` then, or `session_restoring`.
3. A client that shows its own words for the codes gets two new ones, `session_rate_limited` and `session_not_ready`. It waits for as long as `Retry-After` says after both.

## Color queries and answers in DCS form need a program that reads keys

A `vt.Screen` now answers color queries (OSC 4, 5 and 10 to 19 with `?`), XTVERSION, XTGETTCAP, DECRQSS, the secondary and tertiary device attributes and the two macro reports only where the answer cannot stand at a shell's prompt: while `Screen.ProgramReads` says that the program in front takes every key for itself, or `Screen.AllowScreenReport` is on. The first is unset and the second off by default. [Replies that write into the PTY](security-model.md#replies-that-write-into-the-pty) says why. Setting a color works as before. Sessions of the `terminal` package ask the kernel and answer an editor or an agent in front, but no prompt, no `ssh`, no `sudo` and no `tmux`. They get `COLORFGBG` in their environment, `15;0` for a dark theme and `0;15` for a light one, so that programs can still choose a theme. The answer to a bare OSC 7501 query now ends with BEL instead of `ESC \`.

1. Go code that uses `vt` directly and needs these answers sets `screen.ProgramReads` to a function that knows when no prompt can get them. `screen.AllowScreenReport = true` answers always. The same switch turns on the title reports, the OSC 52 read-back and DECRQCRA, so set it only for trusted output. If you have it on already, any text the screen shows can now get these answers too, so check that you still want that.
2. A program in a session that asks for exact colors, the terminal's name, a capability or a setting gets an answer only once it has switched the terminal to read every key, `Ctrl+C` included. If a program of yours asks before that, let it ask after, and give the wait a time limit. If you pass your own `COLORFGBG` with `WithEnv`, your value wins over the engine's. One in the server's own environment does not.
3. Code that reads the answer to a bare OSC 7501 query accepts BEL as its end.

## The title reports need `AllowScreenReport`

A `vt.Screen` now answers the icon label and window title reports (XTWINOPS 20 and 21) only when `Screen.AllowScreenReport` is on, and it is off by default. [Replies that write into the PTY](security-model.md#replies-that-write-into-the-pty) says why. A program in a session of the `terminal` package that asks for its title gets no answer.

1. Go code that uses `vt` directly and needs these reports sets `screen.AllowScreenReport = true`. The same switch turns on the OSC 52 read-back and DECRQCRA, so set it only for trusted output.

## The Go module builds for Linux only

The Go module now builds only for Linux: the code that let it compile on other systems is gone, along with its tests. Nothing changes on Linux. The npm package, which runs in the browser, is unchanged.

1. Build your server for Linux (`GOOS=linux` when you build on another system), and run it, and every test that starts a session, on Linux.

## The Go module requires httpserver v3.0.0-dev.59 and jsonx/v2

The Go module now requires `github.com/cplieger/go/httpserver/v3` v3.0.0-dev.59 and `github.com/cplieger/go/jsonx/v2` v2.0.0-dev.2, and no longer requires `github.com/cplieger/go/jsonx`. When you take this release, Go selects that httpserver or a later one for your whole build. A session route's refused body still answers 400 `session_body_invalid` with the same messages.

1. Raise `github.com/cplieger/go/httpserver/v3` to v3.0.0-dev.59 or later in the same change, and make your own code build against it: apply the sections of httpserver's [migrating guide](https://github.com/cplieger/go/blob/dev/httpserver/docs/migrating.md) between your old pin and the new one, oldest first. `ErrTrailingData` and `ErrUnknownField` are gone, and `DecodeJSONInto` reports why it refused a body with `*httpserver.DecodeRefusalError`.
2. If your code checks an httpserver error against a `jsonx` value, move that check to the refusal's `Reason()`, and move your jsonx imports to `github.com/cplieger/go/jsonx/v2` ([jsonx's migrating guide](https://github.com/cplieger/go/blob/d12e417cade2d5e29315a85f962c821bd83e2f06/jsonx/docs/migrating.md)).
3. A dependency of yours that still names `httpserver.ErrTrailingData` or `httpserver.ErrUnknownField` stops your build until it takes httpserver v3.0.0-dev.59 too, so take its release that does first, or in the same change.

## `@cplieger/ui` is a required peer, and terminal links pass its link gate

The npm package now has a required peer, `@cplieger/ui` at `~1.3.0-dev.106`, and the renderer imports `gate` from `@cplieger/ui/link`. A link, whether a program set it with OSC 8 or the server found a bare URL, becomes a live anchor only when that gate admits it: an `http:` or `https:` URL with no user info, no control or bidirectional-text character, no backslash, that parses. Any other link renders as plain text. A scheme-relative link (`//host/x`) opens over `https:`, and the anchor's `href` is the normalized URL, so `http://example.com` becomes `http://example.com/`.

1. In `package.json`, raise the engine and add the peer in the same change:

   ```json
   "@cplieger/web-terminal-engine": "^6.6.0-dev.69",
   "@cplieger/ui": "~1.3.0-dev.106"
   ```

2. A page that loads its modules through an import map adds an entry for the link module, pointing at wherever the page serves the compiled `./link` export of `@cplieger/ui`:

   ```json
   "@cplieger/ui/link": "/vendor/cplieger-ui/content/link/link.js"
   ```

   A bundler resolves the specifier from the dependency, and a JSR install needs no edit, because the package's `jsr.json` maps it.

3. A test that asserts a link's `href`, OSC 8 or automatic, expects the normalized URL, and expects plain text for a link the gate refuses.

## Session routes always send `Cache-Control: no-store`

The session REST routes now replace a `Cache-Control` header that an outer middleware set with `no-store`. Before, an outer value stayed on every response but the JSON bodies, so a host could state a stricter policy or cache one of these routes ([Security for embedders](security-model.md)). The status stream is unchanged.

1. A host that set `Cache-Control` on these routes from an outer middleware sets it on a refusal its `WithCreateGate` middleware writes instead, which runs after the engine sets the header. No other response on these routes can carry another value.

## Scrollback re-wraps on a width change

When the width changes, the server now re-wraps the retained history and sends a `supersede` frame that replaces the rows a client holds ([When the width changes](scrollback.md#when-the-width-changes)). `ServerMessage` gains `SupersedeMessage` (`type: "supersede"`), the `Renderer` interface gains a required `handleSupersede(msg)`, and `createConnection` applies the frame to its renderer itself before it passes the frame to `onMessage`. In the Go module, `vt.(*Screen).DrainScrollback` returns `[]vt.HistoryRow`, `Screen.Drained` is a `[]vt.HistoryRow`, and `DrainedWrapped` is gone, replaced by each row's `Wrapped` field.

1. An object passed as `renderer` to `createConnection` that `createRenderer` did not make, such as a test fake, adds the method:

   ```ts
   handleSupersede(msg: SupersedeMessage): void {}
   ```

2. An `onMessage` switch that is exhaustive over `ServerMessage["type"]` adds a case that does nothing, because the connection has already applied the frame:

   ```ts
   case "supersede":
     break;
   ```

3. Go code that reads `vt` directly takes rows instead of runs: after `rows := screen.DrainScrollback()`, read `row.Runs` where it read the old `[]vt.WireRun`, and `row.Wrapped` where it read `screen.DrainedWrapped()[i]`. Code that reads `screen.Drained` changes the same way.

## Session-route bodies are decoded strictly

A REST body on the session routes that holds invalid UTF-8, an unpaired surrogate escape, a repeated or unknown member, or anything after the JSON object is refused with `400 session_body_invalid`. A `null` body counts as an empty body and is refused too. `PUT /api/sessions/{id}/title` with `null`, which used to clear the client-set title, is now refused, and `PUT /api/sessions/{id}/pinned-title` with `null`, which was refused as an empty title, is now refused with `session_body_invalid`.

1. A client sends one JSON object per request, with only the members the route documents ([The REST routes](sessions.md#the-rest-routes)), and nothing after it.
2. A client that clears the client-set title by sending a `null` body sends an empty title instead:

   ```json
   {"title": ""}
   ```

## Session-route refusals use a JSON error envelope

Every refusal on the session REST routes, their router's 404 and 405, the status stream and the WebSocket route's cross-origin refusal used to be plain text. Each is now a JSON body:

```json
{"code": "session_unknown", "message": "…", "remediation": "…", "request_id": "…"}
```

The npm package exports the code list as `@cplieger/web-terminal-engine/error-codes.json`: `refusals` holds each code with its HTTP status, and `endReasons` the session end reasons. The Go module adds `terminal.CodeSpecs()`, `terminal.ErrorResponder`, `terminal.WithErrors` and `terminal.ErrorCodeRestoring` ([Refusals](sessions.md#refusals)).

1. A client that shows or matches the refusal text parses the JSON body and keys on `code`, using the `refusals` list in `error-codes.json`, with a fallback for a code it does not know.

## A session that fails to start is listed as `ended`

`POST /api/sessions` now starts the process at the first client's size, or at 80x24 after 5 seconds. A session whose process fails to start, or whose input queued before the start passes 64 KiB, stays listed with status `ended` and an `endReason` code: `start_failed` or `input_overflow`. The Go module adds `terminal.StatusEnded`, `terminal.EndReasonStartFailed` and `terminal.EndReasonInputOverflow`; the npm package adds `"ended"` to `KnownStatus`, an optional `SessionInfo.endReason`, and `KnownEndReason`. The session's sockets close with code 4001 and the end-reason code as the close reason, and `ConnectionCallbacks.onProcessExit` now receives that close as `{ code, reason }`. The close codes are exported as `PROCESS_EXITED_CLOSE_CODE` (4001) and `SESSION_UNKNOWN_CLOSE_CODE` (4004).

1. Handle the `ended` status wherever statuses are mapped: a `Record<KnownStatus, …>` gains an `ended` entry, and a Go switch over the `terminal.Status*` values gains `case terminal.StatusEnded:`.
2. Word each `endReason` for the user, `start_failed` and `input_overflow`, with a fallback for any other string. The code itself is not text to show.
3. To show why a socket ended, take the close argument:

   ```ts
   onProcessExit: (close) => {
     if (close.code === PROCESS_EXITED_CLOSE_CODE && close.reason !== "") showEnded(close.reason);
   },
   ```

## OSC 52 copies reach 1 MiB, and a refused copy sends a frame

The wire protocol moved from revision 4 to revision 5 (`terminal.WireProtocolVersion`, `WIRE_PROTOCOL_VERSION`, and `protocolVersion` in `wire-compatibility.json`); both halves still accept revision 3. A copy over 65,535 bytes travels in a new frame that only a revision 5 client decodes, and a copy over 1 MiB of base64 (`vt.MaxOSC52Len`) sends a `ClipboardRefusedMessage` (`type: "clipboardRefused"`), which carries no text ([Wire protocol](wire-protocol.md#clipboard-6-and-clipboardlong-9)).

1. Raise the Go module and the npm package in the same change, because long copies and the refusal need both halves.
2. `onMessage` handles `"clipboardRefused"` and tells the user the copy was too large, in the page's own words; an exhaustive switch needs the case either way.
3. A test or release check that pins the revision number expects `5`.

## Touch input under mouse tracking

Under mouse tracking, a one-finger swipe now sends wheel reports, a fast lift coasts, and a two-finger drag scrolls the history ([Touch](rendering.md#touch)). The server now admits 500 best-effort input payloads a second per socket, up from 125. `createTerminalEngine` wires the new members itself.

1. Give the terminal element a `touch-action` that disallows double-tap zoom, or every tap's mouse events wait about 300 ms:

   ```css
   touch-action: pan-x pan-y;
   ```

2. End a touch gesture when focus moves to another control:

   ```ts
   document.addEventListener("focusin", () => engine.mouse.interruptGesture?.(), true);
   ```

3. Only a page that composes the parts itself instead of calling `createTerminalEngine`: pass the new members to `createMouseController`, give it a `modes` that has `subscribe` (as `createModeState()` does), and pass the scroll controller to `createConnection` as `scroll`:

   ```ts
   sendReportBatch: (data) => connection.sendEphemeralOnly(data),
   layoutRevision: () => renderer.layoutRevision(),
   scrollHistory: (deltaPx) => scroll.scrollBy(deltaPx),
   ```

4. Raise the Go module with the npm package: against an older server's limit of 125 payloads a second, a fast swipe can lose steps.

## Go session structs gained fields

`terminal.SessionInfo`, `SessionSet`, `SessionSetEntry`, `CreateSpec` and `RestoreResult` gained fields, so an unkeyed composite literal of any of them no longer compiles.

1. Write each such literal with keys:

   ```go
   spec := terminal.CreateSpec{Build: build, Alias: "main"}
   ```
