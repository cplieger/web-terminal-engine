package terminalapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
)

// Each way an app ends has its code for Docker, and at most one line at ERROR.
func TestHowAnAppEnds(t *testing.T) {
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	taken := at("ports", errors.New("the address is taken"))
	stopped := func(ctx context.Context) {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
	}
	for name, c := range map[string]struct {
		serve func(context.Context) error
		code  int
		says  string
	}{
		"a stop while it serves":               {func(ctx context.Context) error { stopped(ctx); return nil }, 0, ""},
		"a stop while it opens its store":      {func(context.Context) error { return ErrStopped }, 0, `"level":"INFO","msg":"app.start.cancelled"`},
		"a stop while it reads":                {func(ctx context.Context) error { stopped(ctx); return fmt.Errorf("the tabs: %w", ctx.Err()) }, 0, `"level":"INFO","msg":"app.start.cancelled"`},
		"a stop while it opens its ports":      {func(ctx context.Context) error { stopped(ctx); return at("ports", context.Cause(ctx)) }, 0, `"level":"INFO","msg":"app.start.cancelled"`},
		"a port is taken, and then a stop":     {func(ctx context.Context) error { stopped(ctx); return taken }, 1, `"level":"ERROR","msg":"app.start.failed","stage":"ports"`},
		"the app's own start fails":            {func(context.Context) error { return errors.New("no folder") }, 1, `"level":"ERROR","msg":"app.start.failed","stage":"app"`},
		"a part gives up":                      {func(context.Context) error { return &runError{errStoreStopped} }, 1, `"level":"ERROR","msg":"app.run.failed"`},
		"a part gives up by a deadline of its": {func(ctx context.Context) error { stopped(ctx); return &runError{context.Canceled} }, 1, `"level":"ERROR","msg":"app.run.failed"`},
		"it is to be started anew":             {func(context.Context) error { return errAgain }, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			code := (&Config{Program: "trial", Version: "test"}).Main(&log, c.serve)
			_, after, _ := strings.Cut(log.String(), "\n") // the first line names the app
			lines := strings.Count(after, "\n")
			if code != c.code || !strings.Contains(after, c.says) || c.says == "" && lines != 0 || c.says != "" && lines != 1 {
				t.Errorf("it ends with %d, want %d, and says %q, want one line with %s", code, c.code, after, c.says)
			}
		})
	}
}
