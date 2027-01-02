package terminalapp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"regexp"

	"github.com/cplieger/access/account"
	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/settingsapi"
)

// Config is what an app says about itself.
type Config struct {
	// Program is what a person types on the server, "example-terminal". The admin socket's
	// folder has its name too, and so has the container in the app's compose file, which the
	// log names in the command for the first account.
	Program string
	// ID is the app's name in what is stored and sent: the file of the store, the cookie and
	// the beginning of an API key. It never changes again: a to z, digits and _, at most 15.
	ID string
	// Title is what a person calls the app, "Example".
	Title string
	// Version is the build that runs.
	Version string
	// Ports are what the app listens on while the environment says nothing.
	Ports Ports
	// Page is the built page, and PageStyle its stylesheet's name for the page that says why
	// the app does not start. A nil Page is an app without one.
	Page      fs.FS
	PageStyle string
	// PageCSP is what the page needs beside httpserver's own policy.
	PageCSP map[string][]string
	// Health is what the app adds to /healthz, nil for nothing: checks of what it needs beside
	// the server, and members that say more and decide nothing. /readyz is about the server
	// alone. It is asked for each request, from the moment the operations port is open.
	Health func() (checks []health.Check, more map[string]any)
	// Codes are what can be wrong with this app alone, and Conditions answers what of them is
	// wrong now, for status.get and /metrics. It is asked for each time. One without a Since
	// stands since it was first answered. Status is StatusAs of the app's own type for all that
	// can be wrong with it, nil for an app without Codes.
	Codes      health.Codes
	Conditions func(context.Context) []health.Condition
	Status     StatusForm
	// Refusals are the codes that the app's own settings and calls answer with. They are here
	// and not in Rows, since the settings are served also while the app's own file is damaged.
	Refusals map[errcode.Code]httpwire.Spec
	// Parts are the app's own tables, in the file ID of the store.
	Parts []sqlitestore.Part
	// Read reads what the app needs of its own file before it serves, nil for nothing. Where the
	// file turns out to be damaged there, the app serves as with one that does not open: the
	// sign-in and the backups.
	Read func(ctx context.Context, own *sqlitestore.DB) error
	// Sections and Rows are the app's own settings, a row for each section, and Landed puts
	// in force what is saved, before the save is answered.
	Sections []settings.Definition
	Rows     []settingsapi.Row
	Landed   func(context.Context) error
	// HasData says whether the app has data outside of the store that is older than its
	// settings, as after an update from a version that kept these elsewhere. What a row's
	// Effects name then waits for App.Confirmed. It is asked once at the start, nil for no.
	HasData func() bool
	// Rights are what an API key may do in this app alone, after those of every terminal.
	Rights []account.Right
	// Gone are variables that this version no longer reads, since a setting has taken their
	// place. The log names those that are set.
	Gone []string
	// Logger is slog.Default() while nil, and Level what it writes at least, which the
	// settings move.
	Logger *slog.Logger
	Level  *slog.LevelVar
	// Form is that of a line, which the settings change too.
	Form   *slogx.FormatVar
	errors *measure.ErrorsLogged // what was logged at ERROR, nil without SetUpLog
	// Schema and Reference are the built documents of the API.
	Schema    []byte
	Reference []byte
}

// SetUpLog sends what the whole program logs to out, and counts its lines at ERROR for /metrics,
// so that one alert hears each that has none of its own. It is called once, before Open.
func (c *Config) SetUpLog(out io.Writer) {
	c.errors = measure.NewErrorsLogged()
	c.Level, c.Form = slogx.Setup(slogx.Options{Output: out, Errors: c.errors.Inc})
}

var goodID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,14}$`)

func (c *Config) check() error {
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Level == nil {
		c.Level = new(slog.LevelVar)
	}
	if c.Form == nil {
		c.Form = new(slogx.FormatVar)
	}
	if c.Status == nil {
		c.Status = StatusAs[ConditionCode]()
	}
	switch {
	case c.Program == "" || c.Title == "":
		return errors.New("terminalapp: Config needs a Program and a Title")
	case !goodID.MatchString(c.ID) || c.ID == accountsFile:
		return errors.New("terminalapp: Config.ID is no name for a file and a cookie")
	}
	return nil
}
