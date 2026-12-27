# Security for embedders

This page covers what the engine protects on its own and what your server must add. It is for a developer who exposes a terminal socket, which is an interactive shell for whoever opens it.

## What your server must add

The engine authenticates no one. It checks that a WebSocket comes from an allowed page origin, and nothing else. Put your own login in front of every route it serves, or keep the server on a private network.

`WithCreateGate(mw)` wraps the whole session REST handler in your own middleware, so the middleware must pick out the create request itself. Each `POST /api/sessions` starts a process, so a rate limit on that request is worth having.

## Cross-origin access

The engine allows same-origin connections only, by default. That default matters. A WebSocket handshake is a `GET`, and `net/http.CrossOriginProtection`, the standard library's CSRF middleware, lets `GET`, `HEAD` and `OPTIONS` through as safe methods. It therefore never checks the upgrade. An app-level cross-origin middleware does not protect this socket, and the engine's own check is the only gate.

To embed a terminal in a page served from another origin, build one policy and pass it to both the handler and the manager:

```go
policy, invalid := terminal.NewOriginPolicy("https://embed.example.com")
if len(invalid) > 0 {
    log.Printf("ignoring malformed allowed origins: %v", invalid)
}

h := terminal.NewHandler(cmd, terminal.WithOriginPolicy(policy))
mgr := terminal.NewSessionManager(factory, terminal.WithManagerOriginPolicy(policy))
```

Each entry is a complete origin, with a scheme, a host and an optional port and nothing else. Matching is exact and ignores case. The scheme's default port is dropped, the way a browser's own `Origin` header drops it.

`NewOriginPolicy` reports a malformed entry instead of storing it, so a typo cannot widen or narrow the policy without notice. A list where every entry is malformed leaves same-origin only.

The policy has no wildcards, accepts no `Origin: null`, and cannot be switched off. A wildcard pattern would make `*` mean "allow everything". A sandboxed iframe and a `file://` page both send `null`.

`(*OriginPolicy).Allows(r)` applies the same decision to your own routes. `Active()` reports whether the policy allows anything beyond same-origin, for a startup log line.

## Session ids are credentials

A session id lets whoever holds it attach to the session and resume it. The engine treats it as a secret in two places.

In logs, pass every session id through `LogID(id)`. It keeps the first 8 bytes, cut back to a whole UTF-8 character, and adds an ellipsis. A client can send any bytes as a resume id, so `LogID` also replaces line breaks, control characters and bidirectional-text controls with spaces, and invalid UTF-8 with U+FFFD. A hostile id cannot start a fake log line or reorder the text around it.

In caches, the engine sets `Cache-Control: no-store` on the whole session surface:

- The session JSON bodies and the status stream carry an id in full.
- Every other REST response carries the id in its URL. That includes the responses no handler writes, which are the router's 404, its 405 and its path-cleaning redirect.
- A refusal from your `WithCreateGate` middleware carries the header too.

A `Cache-Control` header your own outer middleware already set stays as it is. That is how you state a stricter policy, or deliberately cache one of these routes. The JSON bodies are the exception and always say `no-store`, because the id is in the body.

## Command lines in logs

The engine logs one line when a session's process starts, and its `command` attribute holds the child's arguments. It is the only log line that carries them. When your arguments can contain a secret, such as a flag filled in from a setting, pass `WithCommandLogValue("[redacted]")`. The line then records that fixed value instead. An empty value is ignored and keeps the default.

## Replies that write into the PTY

A terminal answers a program's queries by writing into the program's input. Text that is only shown, such as a file read with `cat`, can hold the same queries, and at a shell prompt the answer stands where a typed command would.

The engine keeps the answers to these queries off for that reason:

- The window title report (XTWINOPS 21) and the icon label report (XTWINOPS 20) repeat a text that the shown text can set just before.
- The color answers (OSC 4, 5 and 10 to 19) hold digits that the shown text can set just before. They also hold slashes, so a shell takes the answer for the path of a program in the current directory.
- Every answer in DCS form starts and ends with bytes that a shell reads as keys. The start recalls the last command in zsh and pastes text in vi mode. The end completes a file name in bash's vi mode. Several such answers in a row can run a program from the current directory or write to a file there. These are the answers to XTVERSION, XTGETTCAP, DECRQSS, the tertiary device attributes and the macro checksum report.
- The secondary device attributes hold a `>`. In a shell without a line editor, such as `sh` in Debian, pressing Enter sends output into a file whose name is a number, or into the file a link of that name points to.
- The macro space report holds a star, which completes file names in bash's vi mode as well.
- The OSC 52 read-back returns the session's clipboard selection in base64.
- The DECRQCRA report returns a checksum of a part of the screen, from which its content can be worked out.

They are answered only when `Screen.AllowScreenReport` is on, and it is off by default. Sessions of the `terminal` package never turn it on and have no option for it. A program that asks for its window title gets no answer, as in xterm's default setup. A program that asks for the background color to choose a light or a dark theme gets no answer either. It can read `COLORFGBG` instead, which every session has in its environment. A program that asks for the terminal's name or for a capability finds `TERM`, `TERM_PROGRAM` and `COLORTERM` there.

Every other answer consists of fixed text and numbers, and shown text can choose some of those numbers. No other answer holds a slash, a redirection, a pipe, a line feed, a carriage return or the `ESC \` that completes a file name in vi mode. An answer can still leave characters at a prompt, and pressing Enter then shows an error message of the shell.
