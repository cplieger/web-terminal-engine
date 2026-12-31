// Command tryout is the smallest app on terminalapp: a shell in each terminal and no page. With
// TRYOUT_WAITS_FOR it is one that keeps its terminals over a restart and has work to do before
// it opens them. The module's tests drive it from outside.
package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	const local = "127.0.0.1:0"
	c := &terminalapp.Config{
		Program: "tryout", ID: "tryout", Title: "Tryout", Version: "test",
		Ports:   terminalapp.Ports{Product: local, Plain: local, Ops: local},
		Metrics: http.NotFoundHandler(),
	}
	if code, ok := terminalapp.Command(c, args, stdout, stderr); ok {
		return code
	}
	c.Level = slogx.Setup(slogx.Options{Output: stderr})
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err := serve(ctx, c, os.Getenv("TRYOUT_WAITS_FOR"))
	if err == nil || errors.Is(err, terminalapp.ErrStopped) {
		return 0
	}
	_, _ = io.WriteString(stderr, "tryout: "+err.Error()+"\n")
	return 1
}

// serve runs the app. With a file to wait for, it is one that keeps its terminals.
func serve(ctx context.Context, c *terminalapp.Config, file string) error {
	c.Parts = []sqlitestore.Part{keptPart}
	a, err := terminalapp.Open(ctx, c)
	if err != nil {
		return err
	}
	k, err := newKeeper(ctx, a, file)
	if err != nil {
		return errors.Join(err, a.Close(ctx))
	}
	options, serving := a.ManagerOptions(), &terminalapp.Serving{}
	if file != "" {
		options = append(options, k.options()...)
		serving.Parts, serving.Drain = []lifecycle.Part{k.part()}, k.drain
	}
	k.m = terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler { return k.shell() }, options...)
	serving.Manager = k.m
	return a.Run(ctx, serving)
}
