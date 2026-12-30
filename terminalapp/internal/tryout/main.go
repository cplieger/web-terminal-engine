// Command tryout is the smallest app on terminalapp: a shell in each terminal and no page. The
// module's tests drive it from outside.
package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	c := &terminalapp.Config{
		Program: "tryout", ID: "tryout", Title: "Tryout", Version: "test",
		Ports:   terminalapp.Ports{Product: "127.0.0.1:0", Plain: "127.0.0.1:0", Ops: "127.0.0.1:0"},
		Metrics: http.NotFoundHandler(),
	}
	if code, ok := terminalapp.Command(c, args, stdout, stderr); ok {
		return code
	}
	c.Level = slogx.Setup(slogx.Options{Output: stderr})
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	a, err := terminalapp.Open(ctx, c)
	if err == nil {
		m := terminal.NewSessionManager(func(terminal.SessionID) *terminal.Handler {
			return terminal.NewHandler([]string{"/bin/sh"}, a.TerminalOptions()...)
		}, a.ManagerOptions()...)
		err = a.Run(ctx, &terminalapp.Serving{Manager: m})
	}
	if err == nil || errors.Is(err, terminalapp.ErrStopped) {
		return 0
	}
	_, _ = io.WriteString(stderr, "tryout: "+err.Error()+"\n")
	return 1
}
