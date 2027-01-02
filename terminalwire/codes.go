package terminalwire

import (
	"errors"
	"net/http"
	"reflect"
	"time"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// The codes of these calls, beside httpwire's own.
const (
	CodeUnknown      errcode.Code = "terminal_unknown"
	CodeLimit        errcode.Code = "terminal_limit"
	CodeRateLimited  errcode.Code = "terminal_rate_limited"
	CodeNotReady     errcode.Code = "terminal_not_ready"
	CodeRestoring    errcode.Code = "terminals_restoring"
	CodeOrderStale   errcode.Code = "terminal_order_stale"
	CodeBusy         errcode.Code = "terminal_busy"
	CodeCloseUnsaved errcode.Code = "terminal_close_unsaved"
	CodeStopping     errcode.Code = "terminals_stopping"
)

func codeSpecs() map[errcode.Code]httpwire.Spec {
	return map[errcode.Code]httpwire.Spec{
		CodeUnknown:      {Status: http.StatusNotFound, NoEffect: true, Remediation: "Read the list of terminals again: this one was closed or never existed."},
		CodeLimit:        {Status: http.StatusConflict, NoEffect: true, Remediation: "Close a terminal, then open this one again."},
		CodeRateLimited:  {Status: http.StatusTooManyRequests, NoEffect: true, RetryAfter: time.Second, Remediation: "Wait as long as Retry-After says, then open the terminal again."},
		CodeNotReady:     {Status: http.StatusServiceUnavailable, NoEffect: true, RetryAfter: 5 * time.Second, Remediation: "Read the reason. With failed somebody has to repair the server, with any other try again after Retry-After."},
		CodeRestoring:    {Status: http.StatusServiceUnavailable, NoEffect: true, RetryAfter: time.Second, Remediation: "Try again after Retry-After: the server is bringing its saved terminals back."},
		CodeOrderStale:   {Status: http.StatusConflict, NoEffect: true, Remediation: "Read the list of terminals again: the one to move in front of is gone."},
		CodeBusy:         {Status: http.StatusConflict, NoEffect: true, Remediation: "Something runs in the terminal: ask whoever closes it, then close it without if_idle."},
		CodeCloseUnsaved: {Status: http.StatusServiceUnavailable, Remediation: "The terminal is closed. Check the server's storage, or it may come back at the next start."},
		CodeStopping:     {Status: http.StatusServiceUnavailable, NoEffect: true, RetryAfter: 5 * time.Second, Remediation: "Try again once the server has started again."},
	}
}

// Owner answers the errors of a SessionManager's calls for one terminal. The adapter
// brings it into the table, where it also serves a row of your own that lists the codes.
func Owner() *httpwire.Owner {
	retry := func(code errcode.Code) func(error, time.Time) *httpwire.Error {
		return func(err error, _ time.Time) *httpwire.Error {
			out := &httpwire.Error{Code: code}
			if refusal, ok := errors.AsType[*terminal.RetryError](err); ok {
				out.Message, out.RetryAfter = refusal.Message, refusal.After
				if code == CodeNotReady {
					out.Reason = string(refusal.Reason)
				}
			}
			return out
		}
	}
	const atStart, atStop = "a server meets it as it starts", "a server meets it as it stops"
	return &httpwire.Owner{
		Name: "terminals",
		Sentinels: map[string]error{
			"ErrTerminalUnknown": terminal.ErrTerminalUnknown, "ErrTerminalOrder": terminal.ErrTerminalOrder, "ErrTerminalBusy": terminal.ErrTerminalBusy,
			"ErrTerminalsRestoring": terminal.ErrTerminalsRestoring, "ErrTerminalNotReady": terminal.ErrTerminalNotReady,
			"ErrTerminalRate": terminal.ErrTerminalRate, "ErrSessionLimit": terminal.ErrSessionLimit, "ErrManagerClosed": terminal.ErrManagerClosed,
			"ErrTerminalID": terminal.ErrTerminalID, "ErrTeardownUnfinished": terminal.ErrTeardownUnfinished, "ErrSaveUnfinished": terminal.ErrSaveUnfinished,
			"ErrInvalidSessionSet": terminal.ErrInvalidSessionSet, "ErrRestoreRunning": terminal.ErrRestoreRunning, "ErrRestoreDone": terminal.ErrRestoreDone,
			"ErrWireManifestSchema": terminal.ErrWireManifestSchema,
		},
		Types:   map[string]reflect.Type{"RetryError": reflect.TypeFor[*terminal.RetryError]()},
		Through: map[string]string{"RetryError": "it wraps the reason, whose code answers"},
		Outside: map[string]string{
			"ErrTerminalID":         "the type of a row's id refuses such a text before the call",
			"ErrTeardownUnfinished": atStop,
			"ErrSaveUnfinished":     atStop,
			"ErrInvalidSessionSet":  atStart,
			"ErrRestoreRunning":     atStart,
			"ErrRestoreDone":        atStart,
			"ErrWireManifestSchema": "a build tool meets it",
		},
		Codes: []httpwire.OwnerCode{
			{Err: terminal.ErrTerminalUnknown, Code: CodeUnknown},
			{Err: terminal.ErrTerminalOrder, Code: CodeOrderStale},
			{Err: terminal.ErrTerminalBusy, Code: CodeBusy},
			{Err: terminal.ErrSessionLimit, Code: CodeLimit},
			{Err: terminal.ErrManagerClosed, Code: CodeStopping},
			{Err: terminal.ErrTerminalsRestoring, Code: CodeRestoring, Answer: retry(CodeRestoring)},
			{Err: terminal.ErrTerminalNotReady, Code: CodeNotReady, Answer: retry(CodeNotReady)},
			{Err: terminal.ErrTerminalRate, Code: CodeRateLimited, Answer: retry(CodeRateLimited)},
		},
	}
}
