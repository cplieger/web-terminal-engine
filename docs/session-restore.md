# Restoring sessions

This page covers how a Go server built on the `terminal` package brings its sessions back after a restart. It is for a developer whose host should reopen the same tabs, in the same order and layout, when the process starts again.

## What the host owns

Sessions end when the server stops. A host that wants them back after a restart saves the session set and restores it at the next start. The engine gives you the snapshot and the restore. You choose where the bytes live and how often they are written.

## Capturing the set

`(*SessionManager).CaptureSessionSet(resume)` returns a `SessionSet`. It holds the display order, each session's alias and pinned title, and the pane layout by position. It also holds each session's [program resume record](program-resume.md), the command a program reported over `OSC 7577`, without its process id. It holds no session id, because a session id lets anyone who has it attach to that terminal. Its `uid` is the process's effective user id at capture; on Windows, which has none, it is left out and the set holds no records.

The `resume` callback returns a token per session, for example the conversation id of the program running in it. The engine stores the token and never reads it. The callback gets its own copy of the record, and `plan` below gets its own copy of the entry's record, so either may change it. Pass `nil` to store no tokens. The callback runs outside the manager lock, so it may call `List`.

The sessions, their order and the layout come from one moment, so a tab opened during the capture is either fully in the set or fully out of it. A session that exited normally, or ended before its process started, is left out, unless it still holds a record inside the one-second exit grace, and a crashed one is kept. An exit counts from the moment the engine reaps the process, before the rest of its output has drained, and an exit the engine had not yet seen when the session was closed counts as one before the close. A record kept inside the grace carries its end in `expires`, and the entry of a cleanly exited session is marked `exited`. `ParseSessionSet` and `RestoreSessionSet` drop a record past its `expires`, and `RestoreSessionSet` skips an `exited` entry left without a record, so a set saved inside the grace brings nothing back once the grace has passed, even when the save that ended the record never reached the disk. Only the first 512 sessions in the display order are kept. A token over 1024 bytes or not valid UTF-8 is dropped. When the set would still encode to more than 1 MiB, tokens are dropped from the last session backwards until it fits, then records the same way.

## Saving the set

A host that keeps the set saved passes `WithSessionSetSave(save, resume)` to `NewSessionManager`. One worker goroutine captures the set, as `CaptureSessionSet(resume)` would, after each change and calls `save` with it, one call at a time. A change is a session created, closed or reaped, a new order, layout, alias or pinned title, a session's process exiting, and a record stored, removed or ending at its grace. The worker never runs on a session's reader, so a slow or stuck `save` delays no terminal output.

A record change is published only once a save holding it returned nil: until then `ProgramResume`, `List` and `CaptureSessionSet` show the record as last saved. What is published is the record the saved set holds for the session, so a record the set left out (past the 512-session cap, dropped by the size fit, or withheld from a busy reader at `Shutdown`) reads as none. A session created with `WithRestoredProgram` shows no record until a save holds it; one `RestoreSessionSet` created shows its stored entry's record, `expires` included, until then. A failed save is logged and retried every second, and since a failed save may still have written its bytes, the retry writes even a set equal to the last one saved. `save` gets a context the manager cancels when `Shutdown` returns.

While `RestoreSessionSet` runs, and after it stopped early, the saved set keeps every stored entry it has not yet created at its stored position, record included, under the stored layout unless a client set its own. An entry whose create failed is kept the same way while the restore runs, and after it when no entry could be created, so a failure that is gone at the next start costs no tab. A host that reads a set before the manager exists passes it as `WithPendingRestore(&set)` too, and every save made before `RestoreSessionSet` starts keeps it whole. A host therefore saves from the start, during the restore too, and a crash in the middle of a restore loses no tab.

`DELETE /api/sessions/{id}` closes the session at once and answers 204 once a set without the session is saved. When no such save returns nil within five seconds, or the client hangs up first, it answers 503 with the code `session_close_unsaved`: the session is closed, but the stored set still holds it, so it comes back at the next start unless a later save succeeds. The worker keeps retrying that save.

`Shutdown` makes the last save: the set as it stood at the call, with each session's record once every PTY read begun before its close has applied, so a clear the reader had already read is in it. It waits at most one second for the readers. A session whose reader is still busy then keeps its tab and its place in the layout, without its record, since that read may hold a clear. A `ctx` already done when `Shutdown` is called starts no last save, so the set last saved stays as it is: no reader was waited for, and a clear not yet saved was never published. When the last save fails, outlasts `ctx` or never starts, `Shutdown`'s error wraps `ErrSaveUnfinished`. When a session's teardown outlasts `ctx`, it wraps `ErrTeardownUnfinished`. Both can come in one error, so a caller tells them apart with `errors.Is`. A successful `Shutdown` makes no save call after it returns.

## Reading it back

Marshal the set with `encoding/json` and store it. A set that holds records is as sensitive as a shell startup file. Write it atomically with owner-only permissions: write a temporary file, sync it, rename it over the old file, then sync the directory. A crash then leaves the old set or the new one, never a partial file. Read it back with a bounded read, refusing a file over `MaxSessionSetBytes` before reading it whole. `ParseSessionSet(data)` reads it back and refuses the whole set, wrapping `ErrInvalidSessionSet`, when any of these rules fails:

- The data is at most 1 MiB and is one JSON object with nothing after it. Unknown fields are ignored.
- Each alias, pinned title and resume token is a JSON string of valid UTF-8 with no unpaired surrogate escape such as `\ud800`. A record's text is checked only when the record is read, as below.
- `version` is 1.
- `uid` is absent or not negative.
- There are at most 512 sessions.
- Each alias is empty or valid, and no two are equal.
- Each pinned title is already clean, as `SetSessionPinnedTitle` would store it.
- Each resume token is at most 1024 bytes.
- Each record's `argv` elements and `cwd` are JSON strings of valid UTF-8, with no `null` and no unpaired surrogate escape. Each record has 1 to 256 `argv` elements and at most 4091 bytes in all, with no control character. Its first element is an absolute path or a bare name that does not start with `-`, and its `cwd` is empty or an absolute path.
- The layout's indices are in range and distinct, and its shape follows the [pane layout rules](sessions.md#pane-layout).

The record rules apply only to a set whose `uid` is this process's effective user id. In any other set, including one with no `uid`, no record would be handed to `plan`, so `ParseSessionSet` drops every record unread, and a record nobody may resume cannot cost the tabs. `ParseUntrustedSessionSet(data)` does the same for bytes whose records the host does not trust, for example a file another account could have written; it keeps the tabs, their names and the layout.

## Restoring

`(*SessionManager).RestoreSessionSet(ctx, set, plan)` creates the sessions in order. For each entry, `plan` returns the `CreateSpec` to use, or `false` to skip it. A spec with `Defer` set creates nothing and keeps the stored entry, record included, at its place in every save until `Shutdown`, so the next start offers it to `plan` again; a host defers an entry it cannot decide yet, such as one whose resume target it could not check. `RestoreResult.Deferred` counts them, and `CreateWith` refuses a spec with `Defer` set. When the set's `uid` is missing or is not this process's effective user id, every entry reaches `plan` without its record, so a record never runs as a user other than the one who accepted it. The tabs, their names and the layout still come back, and an entry saved as exited, kept only for its record, reaches `plan` as a fresh entry. A host uses `plan` to turn its token or the entry's record back into a command, for example a program's resume flag. Build a session that resumes a record with `WithRestoredProgram(*entry.ProgramResume)`, so it holds the record before its program reports again. [Program resume](program-resume.md#resuming-a-record) lists what a host that runs a record must do.

The restore then puts the restored sessions first in the order and shows the stored layout over them. A client that set its own order or layout while the restore ran keeps it. One create that fails is logged and counted in `Failed`, and the rest continue. A cancelled `ctx` or a `Shutdown` stops the restore early, and the sessions already restored are still arranged. A manager restores one set: a second call while one runs returns `ErrRestoreRunning`, and a call after one has run returns `ErrRestoreDone`, so the first restore's deferred and unreached entries stay in every save until `Shutdown`.

While the restore runs, `POST /api/sessions` and `GET /api/sessions/layout` answer 503, as [Pane layout](sessions.md#pane-layout) describes, so a page that waits for the layout read lists the whole restored set. A host that serves requests before it calls `RestoreSessionSet` holds both routes itself until the call starts. A middleware passed through `WithCreateGate` can do it, answering 503 with `Retry-After: 1`, the code `terminal.ErrorCodeRestoring` and the message `RestoringMessage`, as the engine's own refusal does. Otherwise a layout read in that window answers 200, and the page opens a new session beside the restored ones.

`ExampleSessionManager_CaptureSessionSet` in the package documentation shows the whole loop around a host's own load and save functions.
