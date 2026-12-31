package terminalapp

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/core/sealed"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/settings"
	"github.com/cplieger/go/storewire/backupapi"
	"github.com/cplieger/go/storewire/settingsapi"
)

// LogLevel is what the log writes at least.
type LogLevel string

// Values are those of the setting.
func (LogLevel) Values() []string { return []string{"debug", "info", "warn", "error"} }

// Zone is a time zone by its name, "Europe/Paris", or empty for that of the container.
type Zone string

// Bytes bounds a Zone.
func (Zone) Bytes() (lo, hi int) { return 0, 64 }

// General is the section "general".
type General struct {
	TimeZone Zone `json:"time_zone"`
}

func (g General) check(f settings.Findings) {
	if _, err := g.zone(); err != nil {
		f.Refuse("time_zone", errcode.FieldPattern, "time_zone")
	}
}

// zone is nil for that of the container.
func (g General) zone() (*time.Location, error) {
	if g.TimeZone == "" || g.TimeZone == "Local" {
		return nil, nil //nolint:nilnil // nil is a zone of its own here
	}
	return time.LoadLocation(string(g.TimeZone))
}

// Log is the section "log".
type Log struct {
	Level LogLevel `json:"level"`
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
	general   *settings.Section[General]
	log       *settings.Section[Log]
	terminals *settings.Section[Terminals]
	backups   *settings.Section[backupapi.Settings]
	level     *slog.LevelVar
	now       atomic.Pointer[Terminals]
	zone      atomic.Pointer[time.Location]
	// changed is called with what is in force now, nil until there are terminals.
	changed atomic.Pointer[func(Terminals)]
}

func newSettings(c *Config, sealer *sealed.Sealer) (*appSettings, error) {
	s := &appSettings{
		level:   c.Level,
		general: &settings.Section[General]{Name: "general", Check: func(f settings.Findings, g General) { g.check(f) }},
		log:     &settings.Section[Log]{Name: "log", Local: true, Default: func() Log { return Log{Level: "info"} }},
		terminals: &settings.Section[Terminals]{Name: "terminals", Default: func() Terminals {
			return Terminals{MaxOpen: 50, KeptLines: 100_000}
		}},
		backups: backupapi.Section(),
	}
	var err error
	s.all, err = settings.New(c.ID, sealer, append([]settings.Definition{s.general, s.log, s.terminals, s.backups}, c.Sections...)...)
	return s, err
}

func (s *appSettings) rows() []settingsapi.Row {
	return []settingsapi.Row{
		&settingsapi.Section[Terminals, settingsapi.NoSecrets]{Section: s.terminals, Title: "Terminals"},
		&settingsapi.Section[General, settingsapi.NoSecrets]{Section: s.general, Title: "General"},
		&settingsapi.Section[Log, settingsapi.NoSecrets]{Section: s.log, Title: "Log"},
	}
}

// follow puts in force what db says.
func (s *appSettings) follow(ctx context.Context, db *sqlitestore.DB) error {
	return db.Read(ctx, func(ctx context.Context, t *sqlitestore.Tx) error {
		logs, err := s.log.Get(ctx, t)
		if err != nil {
			return err
		}
		general, err := s.general.Get(ctx, t)
		if err != nil {
			return err
		}
		terminals, err := s.terminals.Get(ctx, t)
		if err != nil {
			return err
		}
		var level slog.Level
		if level.UnmarshalText([]byte(logs.Value.Level)) == nil {
			s.level.Set(level)
		}
		if zone, err := general.Value.zone(); err == nil {
			s.zone.Store(zone)
		}
		s.now.Store(&terminals.Value)
		if changed := s.changed.Load(); changed != nil {
			(*changed)(terminals.Value)
		}
		return nil
	})
}
