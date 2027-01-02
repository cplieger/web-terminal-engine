package terminalapp

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/backupapi"
	"github.com/cplieger/go/storewire/settingsapi"
)

// LogLevel is what the log writes at least.
type LogLevel string

// Values are those of the setting.
func (LogLevel) Values() []string { return []string{"debug", "info", "warn", "error"} }

// LogFormat is the form of a line of the log.
type LogFormat string

// Values are those of the setting.
func (LogFormat) Values() []string { return []string{"json", "text"} }

// Log is the section "log".
type Log struct {
	Level  LogLevel  `json:"level"`
	Format LogFormat `json:"format"`
}

// Lines is a number of lines of a terminal's history, 0 for none.
type Lines int

// Range bounds Lines by what no machine keeps.
func (Lines) Range() (lo, hi int64) { return 0, 1_000_000_000 }

// Number is how many terminals may be open at once, 0 for no limit.
type Number int

// Range bounds Number by what no machine runs.
func (Number) Range() (lo, hi int64) { return 0, 1_000_000 }

// Terminals is the section "terminals".
type Terminals struct {
	MaxOpen   Number `json:"max_open"`
	KeptLines Lines  `json:"kept_lines"`
}

// appSettings are the settings in the app's own file.
type appSettings struct {
	all       *settings.Settings
	general   *settings.Section[settingsapi.GeneralSettings]
	log       *settings.Section[Log]
	terminals *settings.Section[Terminals]
	backups   *settings.Section[backupapi.Settings]
	level     *slog.LevelVar
	form      *slogx.FormatVar
	now       atomic.Pointer[Terminals]
	zone      atomic.Pointer[time.Location]
	// open are the effects that wait until somebody has confirmed the settings.
	open atomic.Pointer[[]settingsapi.Effect]
	// changed is called with what is in force now, nil until there are terminals.
	changed atomic.Pointer[func(Terminals)]
}

func newSettings(c *Config, sealer *sealed.Sealer) (*appSettings, error) {
	s := &appSettings{
		level:   c.Level,
		form:    c.Form,
		general: settingsapi.General(),
		log:     &settings.Section[Log]{Name: "log", Local: true, Default: func() Log { return Log{Level: "info", Format: "json"} }},
		terminals: &settings.Section[Terminals]{Name: "terminals", Default: func() Terminals {
			return Terminals{MaxOpen: 50, KeptLines: 100_000}
		}},
		backups: backupapi.Section(),
	}
	s.now.Store(new(s.terminals.Default()))
	s.zone.Store(time.UTC)
	var err error
	s.all, err = settings.New(c.ID, sealer, httpwire.FieldsRefused, append([]settings.Definition{s.general, s.log, s.terminals, s.backups}, c.Sections...)...)
	return s, err
}

func (s *appSettings) rows() []settingsapi.Row {
	return []settingsapi.Row{
		&settingsapi.Section[Terminals, settingsapi.NoSecrets]{Section: s.terminals, Title: "Terminals"},
		&settingsapi.Section[settingsapi.GeneralSettings, settingsapi.NoSecrets]{Section: s.general, Title: "General"},
		&settingsapi.Section[Log, settingsapi.NoSecrets]{Section: s.log, Title: "Log"},
	}
}

// openEffects are the effects that wait until somebody has confirmed the settings.
func openEffects(ctx context.Context, t *sqlitestore.Tx) ([]settingsapi.Effect, error) {
	open := []settingsapi.Effect{}
	for _, one := range settingsapi.Effect("").Values() {
		effect := settingsapi.Effect(one)
		yes, err := settingsapi.Confirmed(ctx, t, effect)
		if err != nil {
			return nil, err
		}
		if !yes {
			open = append(open, effect)
		}
	}
	return open, nil
}

// InForce is what section holds. Where this version does not take what is stored, as after an
// update, it is what the section begins with, and sound is false: the status names the section,
// and what cannot go by a value that nobody chose has to wait.
func InForce[T any](ctx context.Context, q sqlitestore.Queryer, section *settings.Section[T]) (v T, sound bool, err error) {
	v, err = section.Get(ctx, q)
	if !errors.Is(err, settings.ErrInvalid) {
		return v, err == nil, err
	}
	if section.Default != nil {
		v = section.Default()
	}
	return v, false, nil
}

// write has the log go on as the setting says.
func (s *appSettings) write(logs Log) {
	var level slog.Level
	if level.UnmarshalText([]byte(logs.Level)) == nil {
		s.level.Set(level)
	}
	if form, known := slogx.ParseFormat(string(logs.Format)); known {
		s.form.Set(form)
	}
}

// follow puts in force what db says.
func (s *appSettings) follow(ctx context.Context, db *sqlitestore.DB) error {
	return db.Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		logs, _, err := InForce(ctx, t, s.log)
		if err != nil {
			return err
		}
		general, _, err := InForce(ctx, t, s.general)
		if err != nil {
			return err
		}
		terminals, _, err := InForce(ctx, t, s.terminals)
		if err != nil {
			return err
		}
		s.write(logs)
		if zone, unknown := general.TimeZone.Location(); unknown == nil {
			s.zone.Store(zone)
		}
		open, err := openEffects(ctx, t)
		if err != nil {
			return err
		}
		s.open.Store(&open)
		s.now.Store(&terminals)
		if changed := s.changed.Load(); changed != nil {
			(*changed)(terminals)
		}
		return nil
	})
}
