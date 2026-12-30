# Scrollback and reconnect

This page covers how far back a session's history reaches, how a browser fetches old history on demand, and how a page can restore its scrollback after a reload. It is for a developer who sets the history depth or wires the TypeScript client by hand.

## Retained history

Each session keeps the lines that scroll off its screen in an in-memory ring, addressed by absolute line index. That depth is how far back a user can scroll, and it is what a reconnect can replay.

`WithScrollbackCapacity(n)` sets the depth. The default is `terminal.DefaultScrollbackCapacity`, 100000 lines. `0` turns retention off. The live screen still works, and nothing survives scrolling off it.

The memory cost depends on what the session printed. Measured on this ring, a full 100000 lines is about 7 MB of short lines, 21 MB of ordinary 80-column lines and 64 MB of dense 200-column styled output. The buffer grows as history arrives rather than being allocated at the ceiling, so a large capacity costs a short-lived session nothing. For the same reason there is no "unlimited" value. A number larger than any session will reach means unlimited.

`(*Handler).ScrollbackBounds()` returns `committed`, one past the newest line in scrollback, and `oldest`, the oldest index a resume can still ask for. The lines from `oldest` up to `committed - 1` are retained, and both are 0 before the first line scrolls off. A width change that re-wraps retained lines moves both ([When the width changes](#when-the-width-changes)).

## Choosing a depth

| Symbol | Purpose |
| --- | --- |
| `ScrollbackEnvVar` | `SCROLLBACK`, the variable name to read. The engine does not read it. Your server reads it and passes the option. |
| `DefaultScrollbackCapacity` | The default, so your server can log the depth in effect without hard-coding it. |
| `MinPagingCapacity` | The depth at or above which the handler offers demand-paged scrollback to the client. |
| `ClampScrollbackCapacity(n)` | Turns an operator's number into the one to configure, plus a reason when it changed it. The reason names the variable and never the number, so you can log it as is. |

`ClampScrollbackCapacity` exists because one range does the opposite of what the operator wants. A depth between 1 and `MinPagingCapacity` is kept by the ring but is too shallow for the server to offer paged history. A client that can page then holds its whole older buffer in memory instead. Lowering the server number to save memory would spend more of it in the browser, so the function raises that range to `MinPagingCapacity` and says why. A negative number becomes 0. There is no upper limit. The server uses memory only for the lines it holds, and a million lines of dense styled text take several hundred MB in one session. To keep everything, set a number that no session reaches. `0` passes through, because a client cannot page against a server that holds no history.

## Demand-paged scrollback

With paging, a deep server history stays reachable without the browser holding all of it. The server announces the capability when the client resumes, limits how much each reconnect replays, and answers `history` requests for the ranges the client asks for. Each socket may send 4 `history` requests in a row, then one every 1.5 seconds, and the server drops a request past that limit without an answer. The client keeps a resident tail of the newest lines, plus a cache of the pages a reader actually visited.

`createTerminalEngine` wires paging for you. If you compose the parts by hand, wire all of it, because a half-wired setup fails without an error:

- Pass `requestHistory` and `historyBudget`, taken from the connection, to `createRenderer`.
- Pass `onScrollPosition: () => renderer.handleScrollPosition()` to `createScrollController`. It is the only signal that triggers a fetch, because `onUserScrollChange` fires only when the view switches between following and holding.
- Pass the renderer to `createConnection`, which reads its resume and history answers from it.

Your code owns the cache's inactivity timeout, because the engine has no idea of a page or a tab. The renderer exposes `browseCacheSize()`, `lastBrowseActivityMs()` and `dropBrowseCache()` for it. [web-terminal-ui](https://github.com/cplieger/web-terminal-ui) wires all of this.

## How a reconnect resumes

On reconnect, the client sends a resume control ([fields](wire-protocol.md#the-resume-control)). It names the session, the input bytes the client has sent, and its replay boundary, which is the last line it holds as committed history. The server's reply carries its epoch, which identifies one server process.

- When the epoch differs from the one the client's content came from, the server is a new process, and the client discards that content and repaints.
- Otherwise the server sends the current modes and screen and replays the retained lines after the boundary. One replay carries at most `replayMax` lines, never more than 2000, so a client far behind gets the newest lines, and paging fetches the older ones on demand. The client then drops the rows of its old screen that the replay does not reach, because the program may have changed them before they scrolled into the history.
- When the server has already dropped some of the lines the client needs, it says so, and the client shows that earlier output was trimmed.

## When the width changes

A width change re-wraps the retained history together with the screen ([Sessions and processes](sessions.md#the-processes-a-session-starts) gives the layout rule). Line indices only grow, so the server does not renumber the lines a client holds. It commits the re-wrapped history again at fresh indices above every index it has sent to any client, and everything below the first of them is superseded. `ScrollbackBounds()` moves with it.

The first frame after the resize settles carries the change, so a window being dragged sends it once:

- A client whose resume declared `supersedeFrames` gets a [supersede (11)](wire-protocol.md#supersede-11) frame first. It drops every line below the frame's `below` index, then takes the screen and the newest re-wrapped history rows, at most 2000. Older rows stay on the server, and paging fetches them when a reader scrolls up to them.
- A client that does not declare it gets the screen frame with `scrollbackCleared` set, as it does after an ED3, then the same rows. It drops its old history and keeps the new.
- Every client attached to the session gets the same change, whichever client's size caused it.

A reader at the bottom stays at the bottom. A reader scrolled into history keeps the line they were reading at the same place on screen: the supersede frame maps each old index to the row that now starts with that line's text, and the renderer holds that row. When that row is older than the rows the frame carried, the renderer fetches the page around it first and moves the reader there when it arrives.

A client that was disconnected during a width change, or during an ED3, still holds lines from before it. When its resume declared `supersedeFrames`, the server sends a supersede frame with no translation before the screen, so the client drops the stale lines, and the replay then brings it the lines from after it. The reading position is not kept across a missed width change: a reader scrolled into history comes back unanchored, as after an ED3. A page restored from a `LineStore` snapshot taken before the change is handled the same way.

A width change does not make earlier output look trimmed. When the server had dropped nothing, the supersede frame says so, and a client that reaches the first re-wrapped line shows no "earlier output trimmed" marker above it. A `LineStore` snapshot keeps that fact when it holds that line.

The server re-wraps once per width change, under the session's lock. The cost grows with the number of retained rows plus the cells of the lines whose layout changes. A one-row line that still fits is kept as it is. A full 100000-row history of 80-column text, half of it wrapped, took about 25 ms to widen and 20 ms to narrow in the package benchmark (`BenchmarkResizeHistory`). A resize that changes only the height re-wraps nothing and copies no history, and a width change that moves no line sends no supersede frame. On the wire, each client gets one supersede frame, the screen repaint it already got, and at most 2000 history rows. The supersede frame holds at most one point per row of the history and screen before the change, at the start and end of each line whose row count changed, and a point takes about 2 bytes, so a 100000-row history needs at most about 200 KB. In practice it is far less: widening a 6000-line history from 100 to 150 columns, 2088 lines changing, takes 7.7 KB.

With `WithScrollbackCapacity(0)` the server holds no history, so only the screen is re-wrapped and the lines a browser already holds keep the width they had.

## Restoring scrollback after a reload

A browser can discard a background page. `LineStore` lets the page resume with only the missing lines instead of refilling its whole buffer over the network.

- `LineStore.snapshot(maxLines?)` returns the newest retained lines as plain data that `structuredClone` can copy, filed under the store's server epoch. It returns `null` for an empty store, so a caller cannot overwrite a good snapshot with an empty one, and for a store that has not yet heard a server report its epoch.
- `LineStore.fromSnapshot(snap, maxLines?)` rebuilds a store. It returns `null` instead of throwing, and it never restores half a snapshot or one without an epoch. Every failure has the same correct handling, which is to start empty and take a full resume.

A restored store asks only for what came after it. Two snapshots cannot vouch for that, and a store restored from one of them asks for the whole history again: one that holds nothing but the screen, as after a connection that broke off in the middle of a replay, and one that left lines out while the server does not page, since nothing could fetch those later.

Storage is yours. The engine only supplies the data.

Line indices only mean something within one server process, so each store records the epoch of the server process its content came from (`LineStore.serverEpoch()`), and a snapshot carries it. Bind a restored store to the renderer before its session connects. The first resume answer either confirms the epoch, or the store discards the content and the connection fires `onServerRestart`. A server that reports no epoch cannot confirm one, so restored content is discarded there too. The epoch travels with the store, so a store moved to another renderer or connection keeps it.

`connection.currentSessionId()` returns the id of an unmanaged single terminal. That id is stored per browser tab in `sessionStorage`, and it is the key to save the snapshot under.
