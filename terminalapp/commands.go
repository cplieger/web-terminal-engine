package terminalapp

import (
	"context"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/cplieger/access/accessadmin"
	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/access/accesswire/signin"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/health/v2/probe"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/sqlitestore/storecmd"
	"github.com/cplieger/go/storewire/reachapi"
	"github.com/cplieger/go/storewire/settingsapi"
)

// The commands every app has, by the word after its name.
const (
	CommandHealth  = "health"
	CommandAdmin   = "admin"
	CommandStore   = "store"
	CommandVersion = "version"
)

// Command runs one of them and answers the exit code. ok is false for any other word.
func Command(c *Config, args []string, stdout, stderr io.Writer) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	switch args[0] {
	case CommandHealth:
		stdlog.SetOutput(io.Discard) // net/http writes there what it cannot read
		return probe.CheckSetting(stderr, probe.Budget, varOps, opsAddr(c.Ports), "/healthz"), true
	case CommandAdmin:
		return admin(ctx, c, args[1:], stdout, stderr), true
	case CommandStore:
		return storeCommand(ctx, c, args[1:], stdout, stderr), true
	case CommandVersion:
		_, _ = fmt.Fprintln(stdout, c.Version)
		return 0, true
	}
	return 0, false
}

func admin(ctx context.Context, c *Config, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && accessadmin.Has(args[0]) {
		socket, _ := adminSocket()
		return accessadmin.Run(ctx, accessadmin.Command{Program: c.Program, Socket: socket, Args: args, Stdout: stdout, Stderr: stderr})
	}
	var b strings.Builder
	b.WriteString("usage:\n")
	for _, v := range accessadmin.Verbs() {
		b.WriteString(strings.TrimRight("  "+c.Program+" admin "+v.Name+" "+v.Args, " ") + "\n    " + v.Help + "\n")
	}
	_, _ = io.WriteString(stderr, b.String())
	return 2
}

func storeCommand(ctx context.Context, c *Config, args []string, stdout, stderr io.Writer) int {
	own := *c
	// The command says itself what it does, and the log only what it cannot.
	own.Logger = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	run, err := func() (func() int, error) {
		if err := own.check(); err != nil {
			return nil, err
		}
		env, err := LoadEnv(own.Ports)
		if err != nil {
			return nil, err
		}
		reach, err := reachapi.New(&reachapi.Config{Logger: own.Logger, Save: accesswire.SignInAccess(), File: func() (*sqlitestore.DB, error) { return nil, sqlitestore.ErrMissing }})
		if err != nil {
			return nil, err
		}
		none := sealed.NewEphemeral() // the command moves what is sealed, and opens none of it
		signIn, err := signin.New(signin.Config{App: own.ID, Title: own.Title, ReadRight: "settings", Sealer: none, Logger: own.Logger, Sections: []settings.Definition{reach.Definition()}, Rows: []settingsapi.Row{reach.Row()}})
		if err != nil {
			return nil, err
		}
		sections, err := newSettings(&own, none)
		if err != nil {
			return nil, err
		}
		store := storeConfig(&own, env, []sqlitestore.Part{signIn.Part()}, []sqlitestore.Part{sections.all.Part(), settingsapi.Part()})
		b := backupConfig(&own, env.DataDir, &store, sections.all, signIn)
		b.KeyGone = func() bool { // while the app runs, which alone has the key then
			_, err := readKeyFile(env.KeyPath)
			return err != nil
		}
		return func() int { return storecmd.Run(ctx, b, args, stdout, stderr) }, nil
	}()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, c.Program+" store:", err)
		return storecmd.Failed
	}
	return run()
}
