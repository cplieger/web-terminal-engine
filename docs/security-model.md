# Security for embedders

This page covers what the engine protects on its own and what your server must add. It is for a developer who exposes a terminal socket, which is an interactive shell for whoever opens it.

## What your server must add

The engine authenticates no one. It checks that a request comes from an allowed page origin, and nothing else. Put your own login in front of every route it serves, or keep the server on a private network. [Signing in](sign-in.md) shows how that login ends an open connection. A private network alone does not keep out a website that one of its users opens, so check the host name as well ([DNS rebinding](#dns-rebinding)).

One session manager is one trust group. Whoever may use its routes can list every session, attach to it, type into it and close it. To keep two people's terminals apart, give each their own manager, mounted behind a login that lets only that person through.

Each `POST /api/sessions` starts a process. The manager limits how many there are and how fast they start, as [Sessions](sessions.md) describes. `WithCreateGate(mw)` wraps the whole session REST handler in your own middleware, so a middleware for creates alone must pick out the create request itself.

## Cross-origin access

The engine allows same-origin connections only, by default, on the WebSocket, the REST routes and the status stream. A request whose `Origin` names another page gets `403` with the code `cross_origin_refused`, and starts, closes and changes nothing. A request without an `Origin` passes, because a program that is no browser sends none. A browser sends none either when another website shows one of these addresses as an image or in a frame. It then says so in `Sec-Fetch-Site`, and the REST routes and the status stream refuse it.

Browsers send `Sec-Fetch-Site` only to an `https` address and to your own computer, such as `localhost`. On plain `http` at any other address, a website that someone has open can hold all ten places of the status stream with frames, and your page then shows no status until that website is closed. It cannot read the stream. Serve the terminal over `https` to prevent it.

That default matters. A WebSocket handshake is a `GET`, and `net/http.CrossOriginProtection`, the standard library's CSRF middleware, lets `GET`, `HEAD` and `OPTIONS` through as safe methods. It therefore never checks the upgrade. An app-level cross-origin middleware does not protect this socket, and the engine's own check is the only gate. `ServeTerminal` is the one exception: it leaves this check to its caller, because it belongs behind a gate that already checks each WebSocket ([The terminals in an API of your own](terminal-api.md#mounting-them)).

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

The policy has no wildcards, accepts no `Origin: null`, and has no switch that turns it off. A wildcard pattern would make `*` mean "allow everything". A sandboxed iframe and a `file://` page both send `null`.

The policy decides who may send a request, not who may read the answer. A browser gives a page of another origin a REST answer or the status stream only when your own middleware adds the CORS headers for that origin.

`(*OriginPolicy).Allows(r)` applies the same decision to your own routes. `Active()` reports whether the policy allows anything beyond same-origin, for a startup log line.

## DNS rebinding

The origin check compares the page's host with the `Host` the request names. A website can make the two agree: it points its own name at your server's address after its page has loaded, and the browser then sends requests to your server that look like same-origin ones. If your server asks for no login, someone who opens that website can hand it a shell, also on a server that only `localhost` or a home network reaches. A login keeps the website out, because the browser sends your cookie or password to your own name only. So does `https`, because your certificate does not carry the website's name.

A list of the names your server is reached by stops this for every server. The engine does not know those names, so put the check in front of the whole mux. [httpserver](https://pkg.go.dev/github.com/cplieger/go/httpserver/v3), which the engine already requires, has one:

```go
mux := http.NewServeMux()
mgr.MountAPI(mux)

hosts, refused := httpserver.ParseHostSetting("ALLOWED_HOSTS", []string{"terminal.example.com"},
	httpserver.WithDirectHosts(true))
if len(refused.Setting) > 0 {
	log.Printf("ALLOWED_HOSTS: entries %v are no host names", refused.Setting)
}
err := http.ListenAndServe("127.0.0.1:7681", hosts.Middleware(httpserver.WriteError)(mux))
```

`WithDirectHosts(true)` also admits an IP address and `localhost`, which no website can point elsewhere. Any other name gets `403` with the code `host_not_allowed`, on the WebSocket, the REST routes and the status stream alike.

## Session ids are credentials

A session id lets whoever holds it attach to the session and resume it. The engine treats it as a secret in two places.

In logs, pass every session id through `LogID(id)`. It keeps the first 8 bytes, cut back to a whole UTF-8 character, and adds an ellipsis. A client can send any bytes as a resume id, so `LogID` also replaces line breaks, control characters and bidirectional-text controls with spaces, and invalid UTF-8 with U+FFFD. A hostile id cannot start a fake log line or reorder the text around it.

A `TerminalID` is not a credential, and `Terminals` returns no session id. `ServeTerminal` connects whoever calls it with one, so check the caller first, as `terminalwire` does with the right to the screen. Its rows do hold each terminal's title, which a program or the first line somebody typed can set. `TerminalMessages` holds the text a program wrote, such as the command it asks about, so give it only to someone who may read the screen.

In caches, the engine sets `Cache-Control: no-store` on the whole session surface:

- The session JSON bodies and the status stream carry an id in full.
- Every other REST response carries the id in its URL. That includes the responses no handler writes, which are the router's 404, its 405 and its path-cleaning redirect.
- A refusal from your `WithCreateGate` middleware carries the header too.

A `Cache-Control` header your own outer middleware set is replaced, so none of these routes can be cached by mistake. A middleware you pass through `WithCreateGate` runs after the engine sets the header, so a refusal it writes can state its own value.

## Recording attach attempts

A request to `/ws` presents a session id, and an access log that skips upgraded requests leaves no record of it. `AttachLog(logger, clientIP)` returns middleware that logs one Info line, `terminal attach attempt`, for every request to `WSPath` whose `Connection` header holds `upgrade` and whose `Upgrade` header holds `websocket`, matched the way the WebSocket library matches them. It then calls the next handler. The line is written before that handler runs, so a handshake refused for its origin, version or key, and an attach to an unknown session, are recorded too.

Mount it outside every gate of yours that can refuse the request, such as a host allowlist, authentication or a rate limit. An attach that such a gate refuses is then recorded as well. Mounted inside one, it records only the requests the gate lets through.

The line has three attributes. `session` is the requested id through `LogID`. `client_ip` is your `clientIP` function's answer, logged as it is. With a nil function it is the peer address, and no forwarding header is trusted. `request_id` is the id httpserver's `Logging` middleware put in the request context, empty without it. That id is the client's own `X-Request-ID` when httpserver's `ValidRequestID` accepts it, which is 1 to 64 letters, digits, `_` or `-`. No other header value reaches the line. A nil logger returns the next handler unchanged and logs nothing.

## Command lines in logs

The engine logs one line when a session's process starts, and its `command` attribute holds the child's arguments. It is the only log line that carries them. When your arguments can contain a secret, such as a flag filled in from a setting, pass `WithCommandLogValue("[redacted]")`. The line then records that fixed value instead. An empty value is ignored and keeps the default.

## Program resume tokens

A session built with `WithProgramResume(true)` accepts `OSC 7577` reports, which name a command a host may run later as the server's user. [Program resume](program-resume.md) covers the protocol.

The token in `OSC7577_TOKEN` is what keeps displayed text from creating a record. A file shown with `cat`, a log being followed or a program run over `ssh` does not know the token, so its reports fail the `mac` check and are ignored. A recording of the terminal's output holds only `mac` values, and a replayed report is ignored once its `time` is more than 60 seconds old or older than the session's last accepted report.

The token does not defend against processes of the same user or root. They can read it from `/proc/<pid>/environ`, and the protocol treats them as trusted. It also does not defend against a program that holds the token with fewer rights than the server, such as a sandboxed tool. The program that starts such a child should remove `OSC7577_TOKEN` from its environment.

The engine creates a new token for each session from a cryptographic random source and gives it only to the session's first process. It never logs the token, never puts it in an error, the wire, `SessionInfo` or the session set, and removes any inherited or `WithEnv` value.

Records never reach a client. The REST list and the status stream leave them out. A stored session set that holds records is as sensitive as a shell startup file, so keep it readable by the server's user only.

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

The window title, the icon label, the OSC 52 read-back and the DECRQCRA report are answered only when `Screen.AllowScreenReport` is on, and it is off by default. Sessions of the `terminal` package never turn it on and have no option for it. A program that asks for its window title gets no answer, as in xterm's default setup.

The colors, the DCS answers, the secondary device attributes and the macro space report are answered while the program in front has taken every key for itself, `Ctrl+C` included. An editor or an agent does that before it asks. An editor that moves the interrupt from `Ctrl+C` to `Ctrl+G` counts too. The prompts of bash, zsh and fish leave `Ctrl+C` a signal, and `cat` leaves the terminal in line mode, so a file that is only shown gets no answer. The prompt of BusyBox takes every key, so a plain `sh` gets no answer while it waits for one. The engine looks when it reads the query. If the program ends in the same moment, its answer can still reach the prompt, as in every terminal. Code that uses `vt` directly decides this in `Screen.ProgramReads`.

Some programs take every key and have a shell behind them, such as `ssh`, `sudo -i`, `docker exec` and `tmux`. The engine answers none of these queries while one of them is in front, also when a script or `make` started it. It knows the usual ones by name, and any other by the second terminal that it has opened for a shell. A file shown in a shell behind a program that the engine cannot tell in either way gets the answer to its prompt, as in every other terminal. A program that gets no answer finds `COLORFGBG`, `TERM`, `TERM_PROGRAM` and `COLORTERM` in its environment. Behind `ssh` and `sudo` some of them are missing.

Every other answer consists of fixed text and numbers, and shown text can choose some of those numbers. No other answer holds a slash, a redirection, a pipe, a line feed, a carriage return or the `ESC \` that completes a file name in vi mode. An answer can still leave characters at a prompt, and pressing Enter then shows an error message of the shell.
