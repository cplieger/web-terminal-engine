package terminalwire

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// Config is a manager and who may do what with its terminals.
type Config struct {
	Manager *terminal.SessionManager
	// MayType says whether the caller of a socket may type, which runs commands. It is
	// needed, also where the answer is always yes. It is asked once, as the socket opens:
	// end the context of the request when a caller's rights change, and the page connects
	// again.
	MayType func(ctx context.Context) bool
	// Prefix is the table's, for the address of a new terminal.
	Prefix string
	// View is who sees the terminals with their names and their state. A name can come
	// from the program or from the first line somebody typed.
	View httpwire.Access
	// Tabs is who opens, closes, names and moves terminals.
	Tabs httpwire.Access
	// Screen is who reads a terminal: its socket, and what its program says.
	Screen httpwire.Access
}

// The live lists of the reads terminals.all and terminals.messages.
const (
	ListTerminals = "terminals"
	ListMessages  = "terminal_messages"
)

const adapterName = "terminals"

// Adapter serves the terminals of cfg.Manager, for the Adapters of a table. Mount the
// table's API behind one of httpserver's gates: the socket checks no origin itself.
func Adapter(cfg Config) (*httpwire.Adapter, error) {
	switch {
	case cfg.Manager == nil:
		return nil, errors.New("terminalwire: Config needs a Manager")
	case cfg.MayType == nil:
		return nil, errors.New("terminalwire: Config needs MayType: whoever opens a socket and may type runs commands")
	case cfg.Prefix != "" && (cfg.Prefix[0] != '/' || strings.HasSuffix(cfg.Prefix, "/")):
		return nil, errors.New("terminalwire: Config.Prefix is the table's, such as /api")
	}
	s := &service{m: cfg.Manager, mayType: cfg.MayType, prefix: cfg.Prefix}
	view, tabs, screen := cfg.View, cfg.Tabs, cfg.Screen
	params := reflect.TypeFor[TerminalParams]()
	// A page tells what it saw by itself, so that is no sign of the person.
	seen := view
	seen.Passive = view.Class != httpwire.Public
	rows := []httpwire.Endpoint{
		{
			Name: "terminals.all", Method: http.MethodGet, Path: "/terminals/all", Access: view, Response: reflect.TypeFor[TerminalList](), Changes: []string{ListTerminals}, Codes: []errcode.Code{CodeStopping},
			Summary:     "List all terminals",
			Description: "Answers every terminal in the order each page shows. While the server brings its saved terminals back, `restoring` is `true` and the list is empty.",
		},
		{
			Name: "terminals.messages", Method: http.MethodGet, Path: "/terminals/messages", Access: screen, Response: reflect.TypeFor[TerminalMessages](), Changes: []string{ListMessages}, Codes: []errcode.Code{CodeStopping},
			Summary:     "List what programs said",
			Description: "Answers the messages and sounds of the last minute, at most the newest 100. Each has a number: show those above the last one you know.",
		},
		{
			Name: "terminals.create", Method: http.MethodPost, Path: "/terminals", Access: tabs, Status: http.StatusCreated,
			Request: reflect.TypeFor[NewTerminal](), Response: reflect.TypeFor[CreatedTerminal](),
			Codes:       []errcode.Code{CodeUnknown, CodeLimit, CodeRateLimited, CodeNotReady, CodeRestoring, CodeStopping},
			Reasons:     map[errcode.Code]httpwire.ReasonSet{CodeNotReady: {Listed: NotReadyReason("").Values()}},
			Summary:     "Open a terminal",
			Description: "The caller makes the `id`, and the answer has the terminal's short name beside it. The same call again answers the same terminal, so it can be sent again after a lost answer. An `id` that was closed in the last 10 minutes answers `terminal_unknown`. With `if_none` it opens one only when none lives, and answers the first living one otherwise.",
		},
		{
			Name: "terminals.close", Method: http.MethodPost, Path: "/terminals/{id}/close", Access: tabs, Params: params, Query: reflect.TypeFor[TerminalClosing](),
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeBusy, CodeCloseUnsaved, CodeStopping},
			Summary:     "Close a terminal",
			Description: "Ends the program and everything it started. `terminal_unknown` means that the terminal is gone, so after a repeat it means done. With `if_idle` it closes only a terminal that is not `busy` and answers `terminal_busy` otherwise. A page sends that for a close it has not asked a person about.",
		},
		{
			Name: "terminals.rename", Method: http.MethodPost, Path: "/terminals/{id}/rename", Access: tabs, Params: params, Request: reflect.TypeFor[TerminalName](),
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeStopping},
			Summary:     "Give a terminal a name",
			Description: "The name goes before the title of the program. An empty one gives the automatic title back.",
		},
		{
			Name: "terminals.hint", Method: http.MethodPost, Path: "/terminals/{id}/hint", Access: tabs, Params: params, Request: reflect.TypeFor[TerminalHint](),
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeStopping},
			Summary:     "Guess a title for a terminal",
			Description: "Shown while the terminal has no name and its program sets no title.",
		},
		{
			Name: "terminals.move", Method: http.MethodPost, Path: "/terminals/{id}/move", Access: tabs, Params: params, Request: reflect.TypeFor[TerminalMove](),
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeOrderStale, CodeStopping},
			Summary:     "Move a terminal",
			Description: "Puts it in front of the terminal `before`, or last without one. It moves one terminal, so two moves on two devices both count.",
		},
		{
			Name: "terminals.seen", Method: http.MethodPost, Path: "/terminals/{id}/seen", Access: seen, Params: params, Request: reflect.TypeFor[TerminalSeen](),
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeStopping},
			Summary:     "Say that a terminal was seen",
			Description: "Marks its state as seen up to `status_seq`, for all devices. For a `program` that is no longer there it changes nothing.",
		},
		{
			Name: "terminals.open", Kind: httpwire.Socket, Method: http.MethodGet, Path: "/terminals/{id}/open", Access: screen, Params: params,
			Codes:       []errcode.Code{CodeUnknown, CodeRestoring, CodeStopping},
			Summary:     "Connect to a terminal",
			Description: "A WebSocket that carries the screen and what is typed. The engine's page describes [the messages](https://github.com/cplieger/web-terminal-engine/blob/dev/docs/wire-protocol.md).",
		},
	}
	for i := range rows {
		rows[i].Adapter = adapterName
	}
	return &httpwire.Adapter{
		Name: adapterName, Specs: codeSpecs(), Endpoints: rows, Owners: []*httpwire.Owner{Owner()},
		Areas: []httpwire.Area{{Name: "terminals", Description: "The terminals of this server: programs that run on while no page is open."}},
		Bindings: []httpwire.Binding{
			httpwire.Bind("terminals.all", s.all),
			httpwire.Bind("terminals.messages", s.messages),
			httpwire.Bind("terminals.create", s.create),
			httpwire.Bind("terminals.close", s.close),
			httpwire.Bind("terminals.rename", s.rename),
			httpwire.Bind("terminals.hint", s.hint),
			httpwire.Bind("terminals.move", s.move),
			httpwire.Bind("terminals.seen", s.seen),
			httpwire.BindSocket("terminals.open", s.mayOpen, s.open),
		},
		Watch: func(moved func(string, ...string)) (stop func()) {
			return cfg.Manager.OnTerminals(func(list, messages bool) {
				if list {
					moved(ListTerminals)
				}
				if messages {
					moved(ListMessages)
				}
			})
		},
		// A page that shows the list keeps the terminals from the idle reaper, also with
		// no socket open. A key is no page.
		PageOpen: func(string) (end func()) { return cfg.Manager.PageOpen() },
	}, nil
}

type service struct {
	m       *terminal.SessionManager
	mayType func(context.Context) bool
	prefix  string
}

// The calls of rows with an id in the path, by their body.
type (
	noBody          = httpwire.Call[TerminalParams, httpwire.None, httpwire.None, httpwire.None]
	closing         = httpwire.Call[TerminalParams, TerminalClosing, httpwire.None, httpwire.None]
	withBody[B any] = httpwire.Call[TerminalParams, httpwire.None, B, httpwire.None]
)

func (s *service) all(context.Context, httpwire.NoParts) (TerminalList, error) {
	list, err := s.m.Terminals()
	if refusal, ok := errors.AsType[*terminal.RetryError](err); ok {
		return TerminalList{
			Restoring: true, NotReady: refusal.Message, NotReadyReason: oneOf(string(refusal.Reason), NotReadyReason("")),
			Terminals: []Terminal{},
		}, nil
	}
	if err != nil {
		return TerminalList{}, err
	}
	out := TerminalList{
		NotReady: list.NotReady, NotReadyReason: oneOf(string(list.NotReadyReason), NotReadyReason("")),
		Terminals: make([]Terminal, len(list.Terminals)), Limit: countOf(uint64(max(list.Limit, 0))),
		KeptInBrowser: list.KeptInBrowser,
	}
	for i := range list.Terminals {
		out.Terminals[i] = terminalOf(&list.Terminals[i])
	}
	return out, nil
}

func (s *service) messages(context.Context, httpwire.NoParts) (TerminalMessages, error) {
	said, err := s.m.TerminalMessages()
	if err != nil {
		return TerminalMessages{}, err
	}
	out := TerminalMessages{Run: said.Run, Last: countOf(said.Last), Messages: make([]TerminalMessage, len(said.Messages))}
	for i := range said.Messages {
		out.Messages[i] = messageOf(&said.Messages[i])
	}
	return out, nil
}

func (s *service) create(ctx context.Context, c httpwire.Call[httpwire.None, httpwire.None, NewTerminal, httpwire.None]) (httpwire.Status[CreatedTerminal], error) {
	t, err := s.m.OpenTerminal(ctx, terminal.TerminalID(c.Body.ID), c.Body.IfNone)
	if err != nil {
		return httpwire.Status[CreatedTerminal]{}, err
	}
	return httpwire.Status[CreatedTerminal]{Location: s.prefix + "/terminals/" + string(t.ID), Body: CreatedTerminal{ID: ID(t.ID), Alias: t.Alias}}, nil
}

func (s *service) close(ctx context.Context, c closing) (httpwire.None, error) {
	end := s.m.CloseTerminal
	if c.Query.IfIdle {
		end = s.m.CloseIdleTerminal
	}
	saved, err := end(ctx, c.Params.id())
	if err == nil && !saved {
		err = &httpwire.Error{Code: CodeCloseUnsaved, Message: "the terminal is closed, but it may come back at the next start: the saved list could not be written"}
	}
	return httpwire.None{}, err
}

func (s *service) rename(_ context.Context, c withBody[TerminalName]) (httpwire.None, error) {
	return httpwire.None{}, s.m.NameTerminal(c.Params.id(), string(c.Body.Name))
}

func (s *service) hint(_ context.Context, c withBody[TerminalHint]) (httpwire.None, error) {
	return httpwire.None{}, s.m.HintTerminal(c.Params.id(), string(c.Body.Title))
}

func (s *service) move(_ context.Context, c withBody[TerminalMove]) (httpwire.None, error) {
	var before terminal.TerminalID
	if c.Body.Before != nil {
		before = terminal.TerminalID(*c.Body.Before)
	}
	return httpwire.None{}, s.m.MoveTerminal(c.Params.id(), before)
}

func (s *service) seen(_ context.Context, c withBody[TerminalSeen]) (httpwire.None, error) {
	return httpwire.None{}, s.m.SeenTerminal(c.Params.id(), string(c.Body.Program), uint64(max(c.Body.StatusSeq, 0)))
}

func (s *service) mayOpen(_ context.Context, c noBody) error { return s.m.CheckTerminal(c.Params.id()) }

func (s *service) open(w http.ResponseWriter, r *http.Request, c noBody) {
	if !s.mayType(r.Context()) {
		r = r.WithContext(terminal.WithReadOnly(r.Context()))
	}
	s.m.ServeTerminal(w, r, c.Params.id())
}

// oneOf is word where the engine has it, else fallback. A server's own word can hold what
// a program wrote, which whoever only sees the terminals must not read.
func oneOf[W interface {
	~string
	Values() []string
}](word string, fallback W) W {
	if slices.Contains(fallback.Values(), word) {
		return W(word)
	}
	return fallback
}
