# The terminals in an API of your own

This page describes the package `terminalwire`. It serves the terminals of a `SessionManager` as rows of an [`httpwire`](https://github.com/cplieger/go/tree/dev/httpwire) table, beside the calls of your own app. It is for a developer whose server has such a table, or gets one. A server without a table uses the manager's own handlers, as [Many sessions](sessions.md#many-sessions) describes.

The rows give you what your other calls have: a check of who may make each call, one form for refusals, a document of all calls and a generated client.

## The rows

| Row | Call | Right |
| --- | --- | --- |
| `terminals.all` | `GET /terminals/all` | `View` |
| `terminals.seen` | `POST /terminals/{id}/seen` | `View` |
| `terminals.create` | `POST /terminals` | `Tabs` |
| `terminals.close` | `POST /terminals/{id}/close` | `Tabs` |
| `terminals.rename` | `POST /terminals/{id}/rename` | `Tabs` |
| `terminals.hint` | `POST /terminals/{id}/hint` | `Tabs` |
| `terminals.move` | `POST /terminals/{id}/move` | `Tabs` |
| `terminals.messages` | `GET /terminals/messages` | `Screen` |
| `terminals.open` | `GET /terminals/{id}/open`, a WebSocket | `Screen` |

Each terminal is named by its [lasting id](sessions.md#terminals-with-a-lasting-id), which the caller makes. The same `terminals.create` can be sent again after a lost answer and still opens one terminal. It answers the terminal's `id` and its `alias`, the short name for the address of your page. Its title and state are in `terminals.all` alone, which takes the right `View`.

## Mounting them

```go
terminals, err := terminalwire.Adapter(terminalwire.Config{
	Manager: mgr,
	Prefix:  "/api",
	View:    httpwire.Access{Class: httpwire.Scoped, Scope: "view", Schemes: schemes},
	Tabs:    httpwire.Access{Class: httpwire.Scoped, Scope: "tabs", Schemes: schemes},
	Screen:  httpwire.Access{Class: httpwire.Scoped, Scope: "screen", Schemes: schemes},
	MayType: func(ctx context.Context) bool { return may(ctx, "commands") },
})
```

List the adapter in your table's `Adapters`, name each row in `Mount` or `Skip`, and set the table's `Lists` for the [live lists](https://github.com/cplieger/go/blob/dev/httpwire/docs/live-lists.md).

- `View` is who sees the terminals, their names and their state. A name can come from the program or from the first line somebody typed.
- `Tabs` is who opens, closes, names and moves them.
- `Screen` is who reads what a terminal shows. A program's message belongs to it, because the text is the program's own, such as the command it asks about.
- `MayType` says whether the caller of a socket may type. Whoever types runs commands, so the adapter does not start without it. It is asked once, when the socket opens. End the context of the request when the rights of a caller change, and the page connects again.

Put the API behind one of the gates of [`httpserver`](https://pkg.go.dev/github.com/cplieger/go/httpserver/v3). The gate alone decides which page a WebSocket may come from, and the row does not run without one. `WithOriginPolicy` and `WithManagerOriginPolicy` do not count here, so a page of another website that embeds a terminal has to be allowed at the gate. Call the API's `Shutdown` beside the server's own. That one leaves the sockets open, and it would wait for the open lines of the live lists.

Your generator needs the three closed lists of the rows beside your own ones:

```go
Enums: []wiregen.EnumRef{
	wiregen.StringEnum[terminalwire.TerminalStatus](),
	wiregen.StringEnum[terminalwire.TerminalActivity](),
	wiregen.StringEnum[terminalwire.TerminalEndReason](),
},
```

Two options of the engine belong to it:

- **When a sign-in ends,** your guard ends the context of the socket's request. Give each handler `WithAccessEnded`, so that the page hears that it has to sign in and does not take it for a lost connection ([Signing in](sign-in.md#when-the-sign-in-ends)).
- **With `WithIdleReaper`,** a page that shows the list keeps the terminals. A program with an API key is no page. When nobody has a page or a socket open, the terminals it opened end after the idle time.

## What a page does with them

`terminals.all` and `terminals.messages` are live lists, `terminals` and `terminal_messages`. The page reads one again when the server says that it changed, so it always shows a list it has read whole.

- While the server brings its saved terminals back, `restoring` is `true` and the list is empty. Keep what you show, and read again when the list changes.
- `limit` says how many terminals the server keeps at once, `0` for no limit. While the list has that many, the page offers no new one.
- `kept_in_browser` says whether a page may keep the last lines of a terminal in the browser for a quick start. `SetKeptInBrowser(false)` turns it off while the server runs. [The whole page](https://github.com/cplieger/web-terminal-ui/blob/dev/docs/whole-page.md) of web-terminal-ui then deletes what it has kept. A page of your own that keeps lines has to do the same.
- `terminals.messages` has the messages and sounds of the last minute. Remember `last` at your first read, and show what has a higher `number`. When `run` is another one, the server has started again and the numbers begin anew.
- `busy` and `running` say whether closing a terminal now would cut something off, and what runs in it. Ask before you close such a one. Close one that you have not asked about with `if_idle=true`: when something has begun meanwhile, the call answers `terminal_busy`, and you ask after all.
- After a socket that did not open or that ended, ask `terminals.open.check`, a `GET` at the socket's path with `/check` behind it. It answers `204` when the page may connect again, or says why not.

## Refusals

| Code | Status | Meaning |
| --- | --- | --- |
| `terminal_unknown` | 404 | The terminal is closed or never existed. For a close it means done. |
| `terminal_limit` | 409 | As many terminals are open as the server allows. |
| `terminal_busy` | 409 | Something runs in the terminal, and the close had `if_idle=true`. It goes on. |
| `terminal_order_stale` | 409 | The terminal to move in front of is gone. Nothing moved. |
| `terminal_rate_limited` | 429 | Terminals are opened too fast. |
| `terminal_not_ready` | 503 | The server cannot open one yet. Its `reason` is `starting`, `installing`, `retrying`, `settings` or `failed`. The last two do not end by waiting: with `settings` a person has to look at the settings of the server first, and with `failed` somebody has to repair it. The message says more. The list has both as `not_ready_reason` and `not_ready`. |
| `terminals_restoring` | 503 | The saved terminals are coming back. |
| `terminals_stopping` | 503 | The server is shutting down. |
| `terminal_close_unsaved` | 503 | The terminal is closed, but it may come back at the next start. |

Every `429` and `503` but the last one says in `Retry-After` when to try again. `Owner` maps the manager's errors to these codes for a row of your own.
