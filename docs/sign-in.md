# Signing in

The engine knows no accounts. This page shows how your server's sign-in decides who is connected, who may only read, and what counts as use. It is for a developer who puts a login in front of a terminal.

## Before the connection

Put your login in front of every route the engine serves, as [Security for embedders](security-model.md) says. A WebSocket is a `GET`, so the login has to check it too, and the page's origin with it.

## When the sign-in ends

A terminal can stay open for days, so checking the login once is not enough. A connection lives as long as the context of the request that opened it. When your middleware ends that context, for example because the person was signed out on another device, the engine cuts the client off at once:

1. It takes no more input from the client, and drops what still waited for the program.
2. It begins no more frames for the client.
3. It closes the socket.

A key that the program was already being given at that moment still reaches it. So does what somebody typed over a connection that closed before their sign-in ended: it belongs to the session. The session and its program run on for everybody else. The status stream at `/api/sessions/events` ends the same way.

Mount the middleware around the engine's routes, so that every one of them is held. Name the cause that means "signed out", so that the page can tell it from a lost connection:

```go
var errSignedOut = errors.New("signed out")

func gate(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        ctx, cancel := context.WithCancelCause(r.Context())
        defer cancel(nil)
        stop := login.OnSignOut(r, func() { cancel(errSignedOut) }) // your sign-in library's call
        defer stop()
        next.ServeHTTP(w, r.WithContext(ctx))
    })
}

h := terminal.NewHandler(cmd, terminal.WithAccessEnded(func(cause error) bool {
    return errors.Is(cause, errSignedOut)
}))
routes := http.NewServeMux()
h.RegisterRoutes(routes)
http.Handle("/", gate(routes))
```

The client then gets the close code `4401`. Without the option, or with another cause, it sees a lost connection and tries to connect again. It is cut off either way.

In the page, two callbacks belong to it:

- `onAccessEnded()` is called after a `4401`. The client stays away until you call `connect()`, so sign the person in first. What they typed in any session and the server had not taken yet is gone, because the next person at the device can be another one. What the terminal shows stays on the page, so cover it with your login.
- `beforeReconnect()` is asked before a new try whenever the last one did not open. A browser does not say why a server refused a WebSocket, so check there whether the person is still signed in. Answer `true` to try again. Answer `false` to stop as after a `4401`, then sign the person in and call `connect()`.

```ts
const signInAgain = () => {
  void signIn().then(() => engine.connection.connect());
};

const engine = createTerminalEngine({
  // ...
  callbacks: {
    // ...
    onAccessEnded: signInAgain,
    beforeReconnect: async () => {
      if ((await fetch("/api/me")).status !== 401) {
        return true;
      }
      signInAgain();
      return false;
    },
  },
});
```

## A connection that may only read

Mark the request's context, and the connection gets every frame and changes nothing:

```go
if !person.May("type") {
    ctx = terminal.WithReadOnly(ctx)
}
next.ServeHTTP(w, r.WithContext(ctx))
```

Its input, mouse reports, focus and size are dropped. The page hears it through `onReadOnly(true)`, so it can hide the keyboard. A connection keeps its kind while it is open. When a person's rights change, end the context, and the page connects again.

## What counts as use

A login that ends after a time without use needs to know what use is. `WithUse` calls you once a minute for each open connection, and at once when use begins after a minute without any:

```go
terminal.WithUse(func(r *http.Request, use terminal.Use) {
    if use.Typed || use.Visible || use.Working {
        login.KeepAlive(r.Context())
    }
})
```

- `Typed`: the server took input from the connection since the last call.
- `Visible`: the page was in front. The page says so itself.
- `Working`: the program reports that it works, over OSC 7501 or OSC 9;4.

All three are `false` for a page that is only open. Whether that counts is your decision.
