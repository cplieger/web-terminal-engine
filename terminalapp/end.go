package terminalapp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/cplieger/go/core/lifecycle"
)

// errAgain ends an app that is to be started anew, as for a backup that the next start brings
// back.
var errAgain = errors.New("terminalapp: to be started anew")

// Main is an app without a command. It runs serve, which opens the app and runs it, until that
// ends or Docker asks for a stop, and answers the exit code. An end that nobody asked for has one
// line in the log that says why.
func (c *Config) Main(out io.Writer, serve func(context.Context) error) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	c.SetUpLog(out)
	lifecycle.Begin(slog.Default(), c.Program, c.Version)
	err := serve(ctx)
	switch ran := (*runError)(nil); {
	case err == nil:
		return 0
	case errors.Is(err, errAgain): // not 0, so that `restart: on-failure` starts it too
	case errors.As(err, &ran):
		slog.Error("app.run.failed", "stage", lifecycle.Stage(ran.error), "error", err)
	case errors.Is(err, ErrStopped), ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.Cause(ctx))):
		slog.Info("app.start.cancelled", "detail", "Somebody has stopped the app before it served.")
		return 0
	default:
		slog.Error("app.start.failed", "stage", stageOf(err), "error", err)
	}
	return 1
}

// runError is why an app ended that had served.
type runError struct{ error }

func (e *runError) Unwrap() error { return e.error }

// startError is why an app did not get to serve, and at which step.
type startError struct {
	error
	stage string
}

func (e *startError) Unwrap() error { return e.error }

// at names the step of a start that err has ended, nil for none.
func at(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &startError{err, stage}
}

func stageOf(err error) string {
	if e := (*startError)(nil); errors.As(err, &e) {
		return e.stage
	}
	return "app"
}
