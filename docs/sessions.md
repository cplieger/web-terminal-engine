# Sessions and processes

This page covers the server side of the Go `terminal` package. It describes one session's handler, the session manager that runs many, the routes it serves, and what happens to the processes a session starts. It is for a developer wiring the engine into a Go server.

## One session

`NewHandler(command, ...Option)` returns a `Handler` that runs `command` in a PTY and serves one WebSocket. Mount it with `RegisterRoutes(mux)`, which serves `/ws`, or use it as an `http.Handler` directly. The handler owns the PTY lifecycle, the binary wire protocol, reconnect with scrollback replay, and an adaptive ping.

The options are `WithWorkDir`, `WithLogger`, `WithEnv`, `WithScrollbackCapacity`, `WithOriginPolicy`, `WithOnProcessExit`, `WithKeepUnfocused`, `WithTheme`, `WithMinimumContrast`, `WithCommandLogValue`, `WithContainment`, `WithContainmentSampleInterval`, `WithProgramResume` and `WithRestoredProgram`.

A handler stops in one of two ways:

- `Close()` ends the session and returns at once. The cgroup teardown, the `/proc` sweep and the client notification continue in the background. Use it from a request handler or a timer.
- `Shutdown(ctx)` does the same and then waits for all of it. It returns `ctx.Err()` when the budget runs out first. Use it when the process is about to exit, because a process that exits during an unfinished teardown loses it.

`(*Handler).ScrollbackBounds()` returns the session's retained-history bounds as one atomic pair. The first value is the committed index, one past the newest committed line. The second is the oldest index a resume can still ask for. Both follow the child's output, the configured capacity and width changes, which commit the re-wrapped history at new indices ([When the width changes](scrollback.md#when-the-width-changes)). The call is read-only.

`(*Handler).Text(maxLines)` returns the newest `maxLines` lines of the session as plain text, read from the parsed screen rather than the byte stream. It covers retained history and the main screen. A line the terminal wrapped comes back as one line, trailing blanks are dropped, and no escape sequences remain. While a full-screen program such as vim holds the alternate screen, it returns the main screen beneath it and sets `AltScreen`. A value of `0` or less returns all retained history. The second result is `false` until the process has started.

`(*Handler).ExitError()` returns the `cmd.Wait()` error the session kept, which is what decides between the `exited` and `crashed` statuses below.

## Many sessions

`NewSessionManager(factory, ...ManagerOption)` fronts any number of PTY sessions. The factory builds one `Handler` per session id. The manager serves three handlers:

- `WebSocketHandler()` attaches a browser to a session at `/ws?session=<id>`.
- `RESTHandler()` serves `/api/sessions` and the per-session routes below it.
- `EventsHandler()` serves the status stream at `/api/sessions/events` as server-sent events.

`MountSessionRoutes(mux, SessionHandlers{WS, REST, Events}, ...MountOption)` mounts exactly the route constants `WSPath`, `SessionsPath`, `SessionsSubtreePath` and `SessionEventsPath`. The REST handler needs both `SessionsPath` and `SessionsSubtreePath`. These paths match the defaults the TypeScript client exports as `WS_PATH`, `SESSIONS_PATH` and `SESSION_EVENTS_PATH`. `(*SessionManager).MountAPI(mux, opts...)` does the same for one manager.

Each `POST /api/sessions` starts a process, at its first client's size (below). The manager holds one gate before it:

- `WithCreateRate(burst, every)` limits how fast the route and `OpenTerminal` create sessions: 6 at once and one more a second, unless you say otherwise. `NoCreateRate` as the burst means no limit. `Create`, `CreateWith` and a restore are not limited.
- `WithMaxSessions(n)` limits how many there are, 50 unless you say otherwise. `SetMaxSessions` changes it while the server runs, with `0` for no limit. It closes none that is open.
- `WithReady(check)` holds the route and `OpenTerminal` while your server is not ready, for example while a program is still being installed. `check` answers a `*NotReady` with the message for the page, or `nil`. Its `Reason` is `NotReadyInstalling` or `NotReadyRetrying`, so that a page over the terminal API can say it in words of its own. Two more are for what waiting does not end: `NotReadySettings` when a person has to look at your settings first, for example after a backup was brought back, and `NotReadyFailed` when somebody has to repair the server. `POST /api/sessions` answers without it. Log why it failed, since the page sends people to the log. The engine also asks it four times a second, so it has to be cheap. Set `Restoring` in it while you have yet to call `RestoreSessionSet`. The layout read and `Terminals` wait then too.

`WithCreateGate(mw)` wraps the whole REST handler in your own middleware, for a rule of your own on who may create.

`AttachLog(logger, clientIP)` is middleware that logs each WebSocket attach attempt to `WSPath`. Mount it outside your own gates, as [Recording attach attempts](security-model.md#recording-attach-attempts) describes.

`(*SessionManager).Create()` starts a session from the factory. `(*SessionManager).CreateWith(spec)` does the same with a `CreateSpec`: `Build` replaces the factory for that one session, `Alias` names it when the alias is valid and free, and `PinnedTitle` pins its title. The alias and the title are in place before any client can list the session. After `Shutdown`, both `Create` and `CreateWith` return `ErrManagerClosed` and start nothing, and `POST /api/sessions` answers 503.

The other manager options are `WithManagerLogger`, `WithManagerOriginPolicy`, `WithIdleReaper` (`SetIdleReaper` changes its time while the server runs, and `0` switches it off; the time that has passed without a page counts, so switching it on can end every terminal at once), `WithStatusClassifier`, `WithSessionActivity` and `WithErrors`. `WithSessionSetSave` and `WithPendingRestore` keep the sessions across a restart, as [Restoring sessions](session-restore.md) describes.

`(*SessionManager).Shutdown(ctx)` signals every session before it waits on any of them, so their teardown windows overlap. It also waits for sessions that were closed or reaped shortly before, and for a create that is under way, so a nil return means that every teardown is finished. [Session reaping](#session-reaping) says what a teardown can miss. When the budget runs out, its error wraps `ErrTeardownUnfinished` and reports how many sessions were still unfinished. A manager built with `WithSessionSetSave` makes its last save of the session set first, as [Restoring sessions](session-restore.md#saving-the-set) describes. A manager is single-use. `Shutdown` stops the status sweep and the idle reaper and starts neither again.

## The REST routes

| Route | What it does |
| --- | --- |
| `GET /api/sessions` | Lists the sessions, an `ended` one included. The header `Session-Limit` says how many the server keeps at once, and is missing where `WithMaxSessions` sets no limit. |
| `POST /api/sessions` | Creates a session. Its process starts at the first client's first resize, or at 80 by 24 after 5 seconds with none. |
| `DELETE /api/sessions/{id}` | Closes a session and ends its process. |
| `PUT /api/sessions/order` | Sets the display order every viewer shares. |
| `GET` and `PUT /api/sessions/layout` | Reads and sets the pane layout every viewer shares. |
| `PUT /api/sessions/{id}/title` | Stores a title the client derived, such as the first line the user submitted. |
| `PUT` and `DELETE /api/sessions/{id}/pinned-title` | Sets and clears a name the user chose. |
| `PUT /api/sessions/{id}/seen` | Marks the session's status as read for every reader, with the body `{"seq": N}`. |

### Refusals

Every refusal the engine writes on the session routes is the JSON error envelope, `{"code":…,"message":…,"remediation":…,"request_id":…}`. That covers the REST routes, their router's `404` (`not_found`) and `405` (`method_not_allowed`, with the `Allow` header), the status stream, and the refusal of an `Origin` the policy does not allow, which every session route answers with httpserver's `cross_origin_refused` ([Cross-origin access](security-model.md#cross-origin-access)). A request to the WebSocket route that is no upgrade gets the WebSocket library's plain-text `426`. The engine's own codes are:

| Status | `code` | When |
| --- | --- | --- |
| `404` | `session_unknown` | The session id names no live session. |
| `400` | `session_body_invalid` | The body is empty or `null`, too large, or not one JSON object with the route's fields. Invalid UTF-8, an unpaired surrogate escape, a repeated or unknown member, and data after the object are refused. A Unicode noncharacter is text and is accepted. |
| `400` | `session_title_empty` | A pinned title has no visible text; `DELETE` clears it. |
| `409` | `session_order_stale` | The order does not name every live session exactly once. |
| `409` | `session_layout_stale` | A side of the layout names a session that is not live. |
| `400` | `session_layout_invalid` | The layout breaks a consistency rule; the message names it. |
| `503` | `session_restoring` | `RestoreSessionSet` is running. It comes with `Retry-After: 1`. |
| `503` | `session_shutting_down` | The manager has shut down. |
| `429` | `session_rate_limited` | Sessions are created faster than `WithCreateRate` allows. It comes with `Retry-After`. |
| `503` | `session_not_ready` | The server's `WithReady` check holds new sessions. The message says why, and `Retry-After` when to ask again. |
| `409` | `session_limit` | The server keeps as many sessions as it may, 50 unless `WithMaxSessions` says otherwise. One whose program has ended counts until it is closed. A restore brings back every saved session, also beyond the limit. |
| `503` | `session_close_unsaved` | `DELETE /api/sessions/{id}` closed the session, but no save of the set without it succeeded within five seconds, as [Restoring sessions](session-restore.md#saving-the-set) describes. Unlike the other refusals it follows a change. |
| `503` | `session_events_full` | The status stream has its 10 subscribers, a fixed cap. |
| `500` | `session_events_unsupported` | A middleware in front of the status stream cannot flush. |

`terminal.CodeSpecs()` returns these codes with their status and remediation as a `map[errcode.Code]errcode.Spec`, for an application's error catalog (lift it into an httpwire catalog with `httpwire.PlainSpecs`). The npm package's `error-codes.json` lists every code in this section with its status, for a client to test that its own words cover them. `WithErrors(responder)` makes the manager write every refusal through your `terminal.ErrorResponder`, which a catalog's responder converts to, for the session handlers it builds too. Without it, the manager writes the envelope itself with the remediations above. `terminal.ErrorCodeRestoring` is the restore refusal's code.

### Display order

`PUT /api/sessions/order` takes every live session id in the wanted order. The server refuses it with 409 unless the list names the live sessions exactly once each. That rule makes the write atomic and shows a caller that its view is stale. Each session's position comes back as `order` on the list and on the status stream, so a reorder made in one browser moves the tab in every other one.

Both the list and the status stream serve sessions in that order, then by oldest `createdAt`, then by session id. A client that builds a tab strip from whichever one arrives first gets the same strip every time.

### Pane layout

The layout record says which session each of two panes shows and which pane receives typing. Its fields are:

- `left` and `right`, each a session id or `null` for an empty pane.
- `open`, whether the split is shown.
- `handle`, the left pane's share of the row, from 0 to 1. It is fixed at 0.5 while the split is closed.
- `selected`, `"left"` or `"right"`, the pane that receives typing. Its session is the active tab.

A `PUT` must carry `open`, `handle` and `selected`. The server answers 400 `session_layout_invalid`, whose message names the first rule the record breaks. A closed split has no right pane and selects the left. One session cannot show on both sides. A selection cannot rest on an empty pane while the other pane, or any live session, has something to show. The server answers 409 when a side names a session that is not live, and a client handles it as it handles the order's 409.

The server keeps the record valid on its own. The first session of an empty layout shows on the left. A closing session leaves its pane, the selection moves to a pane that still shows something, and an empty record is refilled from the order. The idle reaper and `Shutdown` reset the record.

A client reads the layout once at load, and the status stream does not carry layout changes. When one viewer writes a new layout, another open viewer keeps its old layout until it reloads. A reload restores whatever the last writer stored, as it does for the order.

While `RestoreSessionSet` runs, `POST /api/sessions` and `GET /api/sessions/layout` answer 503 with `Retry-After: 1` and the code `session_restoring`, whose message is `RestoringMessage`. The list, the status stream and every `PUT` route keep working. A client that waits for the layout read to succeed and lists afterwards sees the whole restored set.

## Terminals with a lasting id

A host with an API of its own can use these calls of the manager in place of the REST routes and the status stream. For a table of `httpwire` they are ready as rows, in [the package `terminalwire`](terminal-api.md). They name each terminal by a `TerminalID`: 16 characters of `a` to `z` and `2` to `7`, made by whoever opens the terminal with `NewTerminalID()` or in the browser. A terminal keeps it for its whole life, also when a restart brings it back, and no other terminal ever gets it. It is no secret, unlike a session id: pages, addresses and logs may show it. So it must never be the only check in front of `ServeTerminal`.

| Call | What it does |
| --- | --- |
| `Terminals()` | Returns the whole list in the order every page shows, and why no terminal can be opened yet, if so. |
| `OpenTerminal(ctx, id, ifNone)` | Opens a terminal under `id` and returns it as the list has it. A repeat gives the same terminal, also while the first call is under way or after its program ended. With `ifNone` and a new `id` it opens one only when none lives, and returns the first living one otherwise. |
| `CloseTerminal(ctx, id)` | Ends the terminal. `saved` says whether the stored set is without it. |
| `NameTerminal(id, name)` | Sets the name a person gave it. An empty name gives the automatic title back. |
| `HintTerminal(id, hint)` | Sets a client's guess at a title, the third source under [Titles](#titles). |
| `SeenTerminal(id, program, seq)` | Says that somebody has seen the terminal up to `StatusSeq`. For a program that is no longer there it changes nothing. |
| `MoveTerminal(id, before)` | Puts it in front of another terminal, or last. It moves one terminal, so two moves on two devices both count. |
| `CheckTerminal(id)` | Says why nobody can connect to the terminal now, or `nil`. |
| `ServeTerminal(w, r, id)` | Connects the WebSocket that `r` asks for to the terminal. It checks neither who asks nor which page the request comes from, so both checks are yours ([Cross-origin access](security-model.md#cross-origin-access)). |
| `TerminalMessages()` | Returns the messages and sounds of the last minute, each with a number, and at most the newest 100. |

When a call returns, `Terminals` has its change. Each call but `TerminalMessages` returns `ErrTerminalsRestoring` until the stored set is back, because an id that is not there yet may be there a moment later. The manager has to know that a restore is coming: pass the set as `WithPendingRestore` beside `WithSessionSetSave`, or set `Restoring` in your `WithReady` check. Otherwise the list is empty until you call `RestoreSessionSet`, and a page may open a terminal of its own. An id closed in the last 10 minutes, at most the last 1,000, gives `ErrTerminalUnknown`, so a late repeat of an open does not bring a closed terminal back.

`OnTerminals(f)` calls `f` each time the list or the messages changed. Call it before your first read, so that no change falls in between. Read them again when `f` runs and send them whole, or tell your pages that they changed and let them read. A page that missed something needs no repair, because the next read has everything. Changes that come while `f` runs give one more call.

A message (`OSC 9`) or a sound (`DECPS`) is said once and belongs to no state, so it has a list of its own. Every message has the number after the one before it, and `Last` is the newest. When one program sends several within a quarter of a second, only the last one is kept. A page remembers `Last` at its first read and shows only what comes after it. `Run` changes when the server starts, and the numbers begin again with it.

`PageOpen()` counts a page as a client until you call the function it returns. Call it for a page that shows the list and holds no WebSocket, or the idle reaper ends its terminals.

## Saving and restoring the session set

Sessions end when the server stops. [Restoring sessions](session-restore.md) covers how a host saves the session set and brings it back after a restart. A session built with `WithProgramResume(true)` also keeps the command its program reports over `OSC 7577`, which a host can save with the set and resume. [Program resume](program-resume.md) covers the reports, the records and their lifetime.

## Status, activity and titles

Each session carries a status the server derives, and exactly one row of the table applies to a session at a time. "The record the status comes from" is the `OSC 7501` record [Program status](#program-status-osc-7501) folds the status from, which exists only once the program has sent a report since the last hard reset (RIS). A notification is latched as [Notifications](#notifications) describes. `TestStatusTableRowsAreExclusive` in `terminal/status_program_test.go` checks each row's condition against the server's derivation and that no two rows hold at once.

| Status | Condition |
| --- | --- |
| `ended` | The session ended before its process started: the start failed, or the input queued before it passed 64 KiB. `endReason` says which. |
| `exited` | The process ended normally, or the server ended it. |
| `crashed` | The process ended with a non-zero status or a signal, and the server did not end it. |
| The latched status | The process runs and a notification is latched: the status is whatever the classifier you install with `WithStatusClassifier` returned for it, such as `input` or `done`. |
| `working` | The process runs, no notification is latched, and the record the status comes from is `working`, or the program has sent no `OSC 7501` report since the last hard reset (RIS) and its `OSC 9;4` state is 1 or 3. |
| `failed` | The process runs, no notification is latched, and the record the status comes from is `error`, or the program has sent no `OSC 7501` report since the last hard reset (RIS) and its `OSC 9;4` state is 2. |
| `warning` | The process runs, no notification is latched, the program has sent no `OSC 7501` report since the last hard reset (RIS), and its `OSC 9;4` state is 4. |
| `input` | The process runs, no notification is latched, and the record the status comes from is `blocked`. |
| `done` | The process runs, no notification is latched, and the record the status comes from is `done`. |
| `idle` | No other row applies and no notification is latched: the program's `OSC 7501` records leave no record the status comes from, or the record the status comes from is `idle`, or it has sent no `OSC 7501` report since the last hard reset (RIS) and its `OSC 9;4` progress is cleared (state 0) or was never sent. |

`OSC 9;4` progress is read with iTerm2's state meanings. A session the server closed itself, through `Close`, the idle reaper or a shutdown, ends as `exited`. That way a routine restart never reports a failure.

### Program status (OSC 7501)

The engine implements the [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status), revision 0.4. Once a program sends an `OSC 7501` report, that report decides the status and `OSC 9;4` no longer does, as the protocol asks. The engine keeps drawing the `OSC 9;4` percentage in `progressValue`, though, unless the report carries its own `progress`. A hard reset (RIS) forgets every report and hands the status back to `OSC 9;4`. `reportsActivity` stays true.

The engine keeps up to 64 records per session, one per `id`. The status comes from the root record, the one with no `id`. A `blocked` record wins over it, because a worker waiting for the user is what the status exists to show: a `blocked` root first, otherwise the most recently reported `blocked` child. With no root record and nothing blocked, the status is `idle`. Which reports make a new occurrence of the status is stated once, under `statusSeq` in [Status event fields](#status-event-fields).

The engine reads a report pair by pair, and each pair meets the first of these rules that applies:

1. A key over 16 bytes discards the report, even with no `=`.
2. Any other pair with no `=` is skipped.
3. A value over its key's limit discards the report.
4. An `id` pair becomes the report's `id`, even one with a byte outside the protocol's value set.
5. Any other value outside the value set is skipped.
6. A `msg` or `title` discards the report when it is not base64, when its text is over the key's decoded size, or when the text holds a character the key refuses. A `msg` refuses a control character. A `title` refuses any character a tab title drops, as [Titles](#titles) lists.
7. An unknown key is skipped.

A skipped pair leaves the value an earlier pair gave that key, and a repeated key keeps its last value. The engine then discards the whole report when its state is missing or unknown, or when its `id` is not well formed, so a malformed `id` never sends a report to the root record. An unrecognised `kind`, `progress` or `app` counts as absent. The engine validates `msg` and `title` but does not store them.

A program that asks with `OSC 7501 ; ?` gets the reply `OSC 7501 ; ? : states=idle,working,done,blocked,error : kinds=permission,question,auth`. The engine never writes anything from a report back.

#### Record lifecycle

Each row is an event and each column the state of the record it reaches. A cell gives the record's next state, and "new" marks a new occurrence of the status it shows: `statusSeq` rises, so the status reads as unread again. A record the status does not show, such as a child that is not `blocked`, makes no new occurrence. The last column is `reportsActivity`, which never falls back to false. The section of revision 0.4 each event comes from is in brackets.

| Event | absent | `working` | `blocked` | `done` | `error` | `idle` | `reportsActivity` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A report for this record's `id` [Records and ids] | the reported state, new unless it is `idle` | the reported state, new unless it is `working` again | the reported state, new unless it is `blocked` with the same `kind` again | the reported state, new unless it is `done` again | the reported state, new unless it is `error` again | the reported state, new unless it is `idle` again | true |
| `clear` for this `id`, an ancestor of it, or the root [States] | absent | absent, new | absent, new | absent, new | absent, new | absent | true |
| `clear` for any other `id`, such as `a` beside `ab/c` [States] | absent | `working` | `blocked` | `done` | `error` | `idle` | true |
| A hard reset (RIS), which also hands the status back to `OSC 9;4` [Records and ids] | absent | absent, new | absent, new | absent, new | absent, new | absent | unchanged |
| A soft reset (DECSTR), or a switch between the primary and alternate screen [Records and ids] | absent | `working` | `blocked` | `done` | `error` | `idle` | unchanged |
| A shell prompt, `OSC 133 ; A` with or without parameters [States] | absent | absent, new | absent, new | `done` | `error` | `idle` | unchanged |
| Any other `OSC 133` mark | absent | `working` | `blocked` | `done` | `error` | `idle` | unchanged |
| The process exits [States] | absent | absent, new | absent, new | `done` | `error` | `idle` | unchanged |
| A `working` or `blocked` report for this `id` after the process exited [States] | absent | absent, new | absent, new | absent, new | absent, new | absent | true |
| A report for a 65th `id` while this record is the least recently reported [Limits] | not applicable | absent, new | absent, new | absent, new | absent, new | absent | true |
| A report for a 65th `id` while an older record exists [Limits] | not applicable | `working` | `blocked` | `done` | `error` | `idle` | true |
| A report that breaks a limit or a rule above, such as a 4097-byte sequence or a malformed pair whose key is over 16 bytes [Limits] | absent | `working` | `blocked` | `done` | `error` | `idle` | unchanged |

A session whose program left a `done` record and returned to the shell therefore still reports `done`, while one it left `blocked` no longer reports `input`. `TestProgramRecordLifecycle` in `terminal/status_program_lifecycle_test.go` checks every cell, and `TestOSC7501RecordSurvival` in `vt/osc7501_test.go` checks which records a prompt, an exit, a hard reset and a newer report leave at the root and below it.

### Notifications

`input` and `done` also come from an OSC 9 notification passed through the classifier you install with `WithStatusClassifier`. The engine latches whatever status the classifier returns, so a classifier can also set `working`, `failed`, `warning` or any other value, even after an `OSC 7501` report. It runs with no lock of the engine held, so it may call the manager. No session's status moves while it runs, so return quickly. For a program that has sent no `OSC 7501` report since the last hard reset (RIS), such a latch holds until a later progress state contradicts it. The active states 1 and 3 and the error state 2 contradict it. The paused state 4 does not, because it starts no work and reports no failure.

For a program that speaks `OSC 7501`, the newer signal wins. A notification the classifier maps after the newest status change sets the status until the next status change, which clears the latch. A status change is a report that changes which record the status comes from, or its state or kind, a clear that leaves no record included. A report that repeats the status, a progress update included, keeps the latch. Use it when a program announces a wait over OSC 9 that its `OSC 7501` report does not show.

Some programs notify when a wait starts and stay silent when it ends. A consumer that sees the end from its own sources reads the latch with `(*SessionManager).StatusLatch(id)`. It returns the latched status, the notification sequence that set it, and whether the session is tracked. `WithdrawStatusLatch(id, want, seq)` clears it as a compare-and-swap. It refuses an unknown session, a `want` other than `input` or `done`, a latch that no longer equals `want`, and a latch a newer notification set after `seq`. A slow poller can therefore never erase a fresh request. The next sweep recomputes the status from the program's own reports alone.

### Sounds (DECPS)

A program asks for sound with DEC's Play Sound sequence, DECPS, `CSI Pvol ; Pdur ; Pnote [; Pnote …] , ~`. It comes from the VT520, and Windows Terminal, mintty and Contour play it too. The engine reads it with the rules of Windows Terminal's implementation:

- `Pvol` is the volume, 0 (silent) to 7. An absent value is 0, and a larger one is 7.
- `Pdur` is each note's duration in 1/32 s, 0 to 255. An absent value is 0, and a larger one is 255.
- Each later parameter is a note: 1 to 25 are C5 to C7 in semitones, 0 is a rest of that duration, and a larger value is 25. Several notes play in order, each at the sequence's volume and duration.
- A sequence with no note queues one rest of its duration, so `CSI 3;5,~` keeps a pause of 5/32 s and `CSI ,~` queues a rest of length 0.
- Only a parameter's first value counts. A sub-parameter, such as mintty's `vol:tone` style extension, is ignored.

Notes queue on the session's screen until the next status sweep takes them. The queue holds at most 16 notes, the VT525's sound buffer, and a note that arrives while 16 are queued is dropped. A hard reset (RIS) leaves queued notes in place. The sweep sends the notes as `sound` on the session's next live status event, as [Status event fields](#status-event-fields) describes. The engine plays nothing itself and has no option to turn DECPS off, because any program can write it: the client decides whether to play it. A form with a private marker or a second intermediate byte, and any other `CSI … ,` sequence, is read and ignored.

Delivery is best effort. The event goes to every subscriber connected at that sweep, and nothing replays it: a new subscriber's first frame, the session list, a restored session and a `removed` event never carry sound, because a sound heard late is wrong. Each subscriber holds up to 64 undelivered events. When it is full, a sound-only event is discarded for that subscriber, and any other event replaces the oldest sound-only event it holds, so sound never costs a client its stream. A subscriber full of other events is dropped. A `Handler` served without a session manager has no status stream, and its notes are never read.

### Status event fields

Each status event also carries:

- `progressValue`, the `progress` of the `OSC 7501` report when it carries one, else the `OSC 9;4` percentage, or -1 when the program reported none. -1 is not 0%.
- `notification` and `notificationSeq` for a fresh OSC 9 message, so a consumer with no classifier still receives it.
- `sound`, on a live event only, for the DECPS notes the session queued since the last sweep: at most 16 objects in play order, each `{"volume": 0-7, "duration": 0-255, "note": 0-25}` in the sequence's own units. [Sounds (DECPS)](#sounds-decps) covers the parse and the delivery. The values are program output, so a client checks each range before it plays one.
- `soundSeq` beside `sound`, rising with each event that carries it, so a client can drop a doubled delivery.
- `endReason` on an `ended` session, the code its sockets' 4001 close carries as the reason: `start_failed` when the process failed to start, or `input_overflow` when the input queued before it started passed 64 KiB. It is a code for a client to word, never text to show, and `web/error-codes.json` lists the codes (`terminal.EndReasonStartFailed` and `terminal.EndReasonInputOverflow` in Go). The list and the status stream carry it too, on every entry and event for that session, so a client learns the end from the list alone, whichever of the list and the 4001 close it reads first. No other status carries it. Both are new in 6.6. An older server starts the process at create, so a failed start fails the `POST` and no such session is listed.
- `statusSeq` numbers the occurrence of the session's status. A sweep raises it by one when it emits a changed status, a status a classified notification latched since the last sweep, or an input, done or failed status after an OSC 7501 report since then created a record, changed one's state or kind, or cleared one, and so changed which record the status came from, or its state or kind, at that report. A report keeping a record's state and kind raises it only by changing the status. It never falls for one id; 0, absent on the wire, means nothing numbered yet. This text is the Go doc of `SessionInfo.StatusSeq`, and `TestStatusSeqDocIsQuotedWordForWord` fails when a copy drifts from it.
- `seenSeq`, the highest `statusSeq` any reader acknowledged. A status that calls for attention, such as `done` or `input`, is unread while `statusSeq` is above `seenSeq`.
- `busy` and `running`, for the question before a close, as [What a close would cut off](#what-a-close-would-cut-off) describes. The session list carries them too.

Both numbers never fall for one session, and both are absent until the first sweep numbers something. The session list carries them too.

### What a close would cut off

`busy` says whether closing the session now would cut something off, so a page can ask first. It is `true` while one of these holds:

- The status is `working`, `warning` or `input`.
- Something goes on beside the program, as in [Background activity](#background-activity).
- Another program than the session's own runs in front, such as a build in a shell. It counts from half a second on. A program in front that reports its state with `OSC 7501` counts by its report alone, so an agent that waits for its next prompt does not make a shell busy.

`running` is the name of the program in front, when it has one that can be read. It is program output, so escape it like a title. A job in the background, as `make &` starts one, is in front of nothing: the engine does not see it, and `busy` stays `false`.

The sweep finds all of this, so the list can be up to three quarters of a second late. `CloseIdleTerminal` looks again itself. It returns `ErrTerminalBusy` and closes nothing when something runs by then.

### Seen state

`PUT /api/sessions/{id}/seen` with `{"seq": N}` raises the session's `seenSeq` to N, capped at its current `statusSeq`. An ack older than the stored value changes nothing, so a lagging window or device can never hide a newer status. An N above `statusSeq` is accepted and capped, so a 204 confirms the floor reached N only for an N the client received. The route answers 204, including for a no-op, 404 for an unknown session and 400 for a body without an unsigned integer `seq`. The next sweep pushes the new `seenSeq` to every subscriber, so a status read on one device stops counting as unread on all the others. Seen state lives in memory only: a restored session is a new process with a new id and starts with nothing to have seen.

The session list and a new subscriber's first frame carry what the last sweep emitted for every field the sweep derives, so they always agree with the stream. A change such as a process exit reaches them at the next sweep, at most 250 ms later.

### Background activity

`WithSessionActivity(fn)` reports a second value beside the status, for a background task that outlives the turn that started it. `activity` is `""` for none, `working` while a background task runs, `waiting` when it is stopped and resumable with nobody being asked, and `input` when it waits for the user. `activityCount` is the number of sources in that state, 1 or more whenever `activity` is set. Both fields are always present.

The engine calls `fn` once per session on each status sweep. The session list and a new status-stream subscriber's first frame carry the value the last sweep read. `fn` must be safe for concurrent use with the host's own writers, must not block and must not do I/O. Activity never enters the status, never touches the latch, and never sets `reportsActivity`, so a background task does not light the tab's turn indicator. Without the option, every session's activity is empty.

### Titles

The server resolves each session's `title` from four sources, in this order:

1. The name the user pinned.
2. The window title the program set with OSC 0 or OSC 2.
3. A title the client asked the server to remember with `PUT /api/sessions/{id}/title`.
4. The foreground process or the working directory.

Every source is cleaned the same way before it becomes a label. The engine drops control characters (C0, DEL and C1), the bidirectional-text controls (U+061C, U+200E, U+200F, U+202A to U+202E and U+2066 to U+2069), and the line and paragraph separators U+2028 and U+2029, so no title can break a line or reorder the text around it. It then keeps at most 128 characters of a pinned name, 512 of a client title and 64 of a process, directory or command name. `PUT /api/sessions/{id}/pinned-title` refuses a title that keeps no visible text with `session_title_empty`. A title set any other way, a restored one included, is stored as cleaned, and one that keeps no characters at all pins nothing.

Every attached client shows the same label without computing it again. `pinnedTitle` travels beside it, so a client can tell a chosen name from an inferred one.

### Aliases

Each session also has an `alias`, a short public name a browser can put in a page address. It is 1 to 64 characters of letters, digits, `_` and `-`, and no two live sessions share one. The server picks a random 8-character alias when it creates the session, unless `CreateWith` names one that is valid and free. An alias grants nothing: a client attaches with the session `id`, never with the alias.

A host can give a session a better name with `(*SessionManager).SetSessionAlias(id, alias)`. It returns `false` and changes nothing for an unknown session, a value outside that alphabet or length, or a value another live session holds. `(*SessionManager).ResetSessionAlias(id)` drops a name that no longer describes what the session holds and gives the session a new random alias; it returns `false` for an unknown session. The create response, the session list and the status stream all carry the alias, and the next status sweep pushes a change to every client.

### Several clients on one session

When several clients share a session, the screen takes the size of the client that most recently sent input, typed text or a mouse report. Until anyone has, it takes the size of the client that attached first. A resize from any other client is recorded and changes nothing, so a device reconnecting after sleep does not take the size from the one in use. When the size's client leaves, it keeps the size for 3 seconds, so a quick reconnect moves nothing; then the size passes to the next client by the same rule.

## The processes a session starts

### The size at the start

A session created through `POST /api/sessions`, and a `Handler` served on its own, starts its process when its first client sends its first resize. The process gets that client's size, clamped as every resize is. A program that reads its width once at start and never redraws on `SIGWINCH` is then laid out at the client's width.

When no client resizes within 5 seconds, the process starts at 80 columns by 24 rows. The 5 seconds run from the create, or from the first attach for a handler on its own. `Create`, `CreateWith` and `StartEager` have no client to size the process, so they start it at once at 80 by 24. A later client's size reaches the process as a resize and `SIGWINCH` when it differs from the start size.

The engine queues input that arrives before the process starts, and writes it in order once the process runs. The queue holds at most 64 KiB, one client message, since a client sends no input before its first resize.

### A session whose process never started

A session ends before its process starts when that start fails or the queue passes 64 KiB. Every client socket then closes with 4001 and the reason `start_failed` or `input_overflow`, and a `WithOnProcessExit` callback receives the error.

A session manager keeps such a session listed with status `ended` and that reason as `endReason`, and a later attach closes with 4001 and the same reason. The session stays listed until `DELETE /api/sessions/{id}`, the idle reaper or `Shutdown` removes it, and the status stream sends its removal only then. An ended session holds no process, so the row that tells a user what happened is all it keeps. The idle reaper removes it together with every other session, once no browser has had a terminal socket or a status stream open for the idle window.

A session closed before its process starts never starts one.

### A new size while it runs

On every width change, the screen and its scrollback re-wrap the lines the terminal wrapped, as xterm.js does. They are laid out as one buffer, so a line that wrapped while the screen was narrow re-joins when it widens, even after it scrolled into scrollback. A line a program ended with a newline never joins the next. Text a program printed before the resize then shows at the new width, even when the program does not repaint it. The cursor and a position saved with `ESC 7` move with their text.

- When a wider width frees rows, the newest scrollback lines come back down to fill them, so no blank rows sit below the cursor while scrollback remains.
- When the screen has more rows than fit, after a narrower width or a shorter height, blank rows below the cursor go first. Rows from the top then go to scrollback until the rest fit, so no text is lost.
- When the cursor's row and the rows below it do not fit, the cursor's row goes to scrollback too, as in kitty, and the cursor moves to the top row.
- A narrower width splits scrollback lines into more rows. When that makes the history deeper than its capacity, the oldest rows go.

The alternate screen of a full-screen program is not re-wrapped, because the program redraws it on `SIGWINCH`. The main screen beneath it keeps every row while the program runs, and the same rules fit it to the screen when the program leaves the alternate screen.

With `WithScrollbackCapacity(0)`, a session has no scrollback to re-wrap, so a browser's history keeps the width it had. [When the width changes](scrollback.md#when-the-width-changes) covers what each attached browser sees.

### The environment

A session's process inherits the server's environment plus a default terminal identity: `TERM=xterm-256color`, `COLORTERM=truecolor`, `TERM_PROGRAM=iTerm.app` and `TERM_PROGRAM_VERSION=3.6.6`. This identity advertises truecolor, `OSC 9;4` progress reporting and DEC 2026 synchronized output, which the engine implements. `COLORFGBG` tells programs whether the background is dark (`15;0`) or light (`0;15`), as `WithTheme` sets it. The engine answers no color query, for the reason in [Replies that write into the PTY](security-model.md#replies-that-write-into-the-pty). `WithEnv` values come after these defaults, so your entry for the same variable wins.

With `WithProgramResume(true)`, the first process also gets the session's `OSC7577_TOKEN`. The engine removes `WT_SESSION_REAP` and `OSC7577_TOKEN` from both the inherited environment and `WithEnv`, so only its own values reach the process.

### Session reaping

When a session closes, the engine stops the processes it started, even ones that left its process group, within the limits below. A child that calls `setsid()` leaves its process group and its session, so neither `kill(-pgid)` nor the `SIGHUP` from closing the PTY reaches it. A process moved to init has no ancestry left to follow. Some agent runtimes do exactly this, and some never exit on end of input.

The engine spawns every session with one unguessable environment variable, `WT_SESSION_REAP`. `execve` copies it into every descendant, and it survives both `setsid()` and the move to init. At session end the engine finds every process that still carries it and stops them in four steps. It waits, sends `SIGTERM`, waits again, then sends `SIGKILL`. It logs one `session reap reclaimed escaped processes` line with `survivors`, `term_reclaimed`, `kill_forced` and `resident_bytes`, and only when it had to reclaim something.

This needs no capability, no cgroup, no mount and no PID namespace. In an unprivileged container, reclaiming a `setsid()` escapee took 354 ms, and a full scan of 17,547 processes took about 81 ms. Reaping is always on, with four limits:

- A descendant that `execve`s with a deliberately emptied environment escapes it.
- A process of another user, such as one started with `sudo`, or one that hides its environment, as `ssh-agent` does to protect its keys, escapes it unless the server has `CAP_SYS_PTRACE`. A session in its own cgroup, as `WithContainment` sets up, has neither of these two limits.
- A tree that forks during teardown can outrun one scan. Each step scans again rather than reusing the first list, and the `SIGKILL` step repeats its scan until it finds no session process, up to eight times. A tree that keeps forking through all eight escapes it.
- A process stuck in an uninterruptible kernel wait, shown as state `D` in `ps`, ends only when that wait does. A hung NFS or FUSE mount can cause this. Teardown stops waiting for it after the eighth scan.

In the last two cases the engine logs `session reap could not end escaped processes` with a `remaining` count.

When the engine cannot read every process, for example because the server has no file descriptor left, it logs `session reap could not look at every process` once for the session. A process the session started may then still run.

The engine's value is the only assignment to `WT_SESSION_REAP` in the child environment. It removes that key from your `WithEnv` and from the server's inherited environment before it adds its own. Setting the variable yourself therefore does nothing, and a server started inside one of these sessions does not pass its parent's value on.

`Containment` (`NewContainment`, `WithContainment`) is the stronger boundary, and it is opt-in. It puts each session in its own cgroup, which nothing can escape, and it reports per-session `memory.peak` and `pids.peak`.

`NewContainment` needs a writable cgroup v2 root that belongs to the server's own container, and Linux 6.1 or later for `pids.peak`. Docker mounts `/sys/fs/cgroup` read-only. Remount it once in the entrypoint with `mount -o remount,rw /sys/fs/cgroup`, which needs `CAP_SYS_ADMIN`; you can drop the capability afterwards, because every later step is governed by file permissions.

### Zombie processes

The engine waits on the processes it spawns, and nothing else. A server running as its container's PID 1 inherits every orphan in the container, and Go's `os/exec` waits only on the children it created, so every language server and every `git` a session started would stay behind as a zombie. Run such a server under an init process, such as Docker's `init: true` or `tini`, which collects them.

### Platforms

The Go module builds and runs on Linux only.
