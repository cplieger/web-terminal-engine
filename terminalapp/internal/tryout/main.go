// Command tryout is the smallest app on terminalapp: a shell in each terminal and no page. With
// TRYOUT_WAITS_FOR it is one that keeps its terminals over a restart and has work to do before
// it opens them. The module's tests drive it from outside.
package main

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	const local = "127.0.0.1:0"
	c := &terminalapp.Config{
		Program: "tryout", ID: "tryout", Title: "Tryout", Version: "test",
		Ports: terminalapp.Ports{Product: local, Plain: local, Ops: local},
		Parts: []sqlitestore.Part{keptPart},
	}
	if code, ok := terminalapp.Command(c, args, stdout, stderr); ok {
		return code
	}
	return c.Main(stderr, func(ctx context.Context) error { return serve(ctx, c, os.Getenv("TRYOUT_WAITS_FOR")) })
}

// serve runs the app. With a file to wait for, it is one that keeps its terminals.
func serve(ctx context.Context, c *terminalapp.Config, file string) error {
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
