// Package wirespec is the wiregen registry of an app on terminalapp: the app's generator writes
// the OpenAPI document, its reference page and the TypeScript client from it. No server imports
// it.
package wirespec

import (
	"context"
	"log/slog"
	"maps"

	"github.com/cplieger/access/accesswire"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/storewire/backupapi"
	"github.com/cplieger/go/storewire/needsapi"
	"github.com/cplieger/go/storewire/settingsapi"
	"github.com/cplieger/go/wiregen/v3"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/v6/terminalwire"
)

// Own is what one app adds.
type Own struct {
	Rows    func(*terminalapp.App) *terminalapp.Rows
	TSNames map[wiregen.Type]string
	// Description is one sentence on the API, for the document.
	Description string
	Enums       []wiregen.EnumRef
}

// Registry is the registry of the app that c describes. C is the type of what can be wrong with
// it, the one of c.Status.
func Registry[C needsapi.Codes](ctx context.Context, c *terminalapp.Config, own Own) (*wiregen.Registry, error) {
	quiet := *c
	quiet.Logger = slog.New(slog.DiscardHandler)
	table, err := terminalapp.Describe(ctx, &quiet, own.Rows)
	if err != nil {
		return nil, err
	}
	names := map[wiregen.Type]string{
		wiregen.TypeRef[backupapi.Change](): "BackupChange", wiregen.TypeRef[backupapi.Condition](): "BackupCondition",
		wiregen.TypeRef[terminalapp.Status[C]](): "Status", wiregen.TypeRef[httpwire.Condition[C]](): "Condition",
		wiregen.TypeRef[needsapi.Level](): "NeedLevel", wiregen.TypeRef[needsapi.Row[C]](): "NeedRow", wiregen.TypeRef[needsapi.List[C]](): "NeedList",
	}
	maps.Copy(names, own.TSNames)
	return &wiregen.Registry{
		Table: table, TSNames: names, OpenAPI: wiregen.OpenAPIInfo{Title: c.Title, Description: own.Description},
		Enums: append([]wiregen.EnumRef{
			wiregen.StringEnum[C](), wiregen.StringEnum[needsapi.Level](), wiregen.StringEnum[health.Level](), wiregen.StringEnum[health.FactKind](),
			wiregen.StringEnum[terminalwire.TerminalStatus](), wiregen.StringEnum[terminalwire.TerminalActivity](), wiregen.StringEnum[terminalwire.TerminalEndReason](), wiregen.StringEnum[terminalwire.NotReadyReason](),
			wiregen.StringEnum[terminalapp.LogLevel](), wiregen.StringEnum[terminalapp.LogFormat](), wiregen.StringEnum[accesswire.LogOrder](), wiregen.StringEnum[settingsapi.SecretState](), wiregen.StringEnum[settingsapi.Effect](),
			wiregen.StringEnum[backupapi.Why](), wiregen.StringEnum[backupapi.Refused](), wiregen.StringEnum[backupapi.Trouble](),
			wiregen.StringEnum[backupapi.Outcome](), wiregen.StringEnum[backupapi.Condition](), wiregen.StringEnum[backupapi.Replacer](),
		}, own.Enums...),
	}, nil
}
