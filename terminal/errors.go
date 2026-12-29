package terminal

import (
	"maps"
	"net/http"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpserver/v3"
)

// The codes the session routes refuse with. Each but httpserver's own is
// prefixed session_, so an application catalog that also owns another
// library's codes holds no two specs under one code.
const (
	codeSessionUnknown           errcode.Code = "session_unknown"
	codeSessionShuttingDown      errcode.Code = "session_shutting_down"
	codeSessionLimit             errcode.Code = "session_limit"
	codeSessionRateLimited       errcode.Code = "session_rate_limited"
	codeSessionNotReady          errcode.Code = "session_not_ready"
	codeSessionCloseUnsaved      errcode.Code = "session_close_unsaved"
	codeSessionBodyInvalid       errcode.Code = "session_body_invalid"
	codeSessionTitleEmpty        errcode.Code = "session_title_empty"
	codeSessionOrderStale        errcode.Code = "session_order_stale"
	codeSessionLayoutStale       errcode.Code = "session_layout_stale"
	codeSessionLayoutInvalid     errcode.Code = "session_layout_invalid"
	codeSessionEventsUnsupported errcode.Code = "session_events_unsupported"
	codeSessionEventsFull        errcode.Code = "session_events_full"
	codeCrossOriginRefused       errcode.Code = "cross_origin_refused"
	codeMethodNotAllowed         errcode.Code = "method_not_allowed"
	codeNotFound                 errcode.Code = "not_found"
)

// ErrorCodeRestoring is the code of the 503 the session routes answer, with
// RestoringMessage and Retry-After, while RestoreSessionSet runs, or while the
// host says that it will (NotReady.Restoring).
const ErrorCodeRestoring errcode.Code = "session_restoring"

// codeSpecs holds exactly the codes this package answers that httpserver's own
// CodeSpecs does not list; httpservertest.CheckCodeSpecs holds it to the
// source. Only session_close_unsaved follows a change, the close; every other
// refusal changes nothing and is safe to resend once fixed.
var codeSpecs = map[errcode.Code]errcode.Spec{
	codeSessionUnknown:           {Status: http.StatusNotFound, Remediation: "List the sessions again: this one was closed or never existed.", NoEffect: true},
	codeSessionShuttingDown:      {Status: http.StatusServiceUnavailable, Remediation: "Retry once the server has restarted.", NoEffect: true},
	codeSessionLimit:             {Status: http.StatusConflict, Remediation: "Close a session, then create this one again.", NoEffect: true},
	codeSessionRateLimited:       {Status: http.StatusTooManyRequests, Remediation: "Wait as long as Retry-After says, then create the session again.", NoEffect: true},
	codeSessionNotReady:          {Status: http.StatusServiceUnavailable, Remediation: "Retry after Retry-After: the message says what the server waits for.", NoEffect: true},
	codeSessionCloseUnsaved:      {Status: http.StatusServiceUnavailable, Remediation: "The session is closed, but no save of the set without it could be confirmed; the server retries it until it shuts down. Check the server's storage, or the session may return at the next start."},
	ErrorCodeRestoring:           {Status: http.StatusServiceUnavailable, Remediation: "Retry after Retry-After: the server is restoring its saved sessions.", NoEffect: true},
	codeSessionBodyInvalid:       {Status: http.StatusBadRequest, Remediation: "Send one JSON object with the fields this route documents, and nothing after it.", NoEffect: true},
	codeSessionTitleEmpty:        {Status: http.StatusBadRequest, Remediation: "Send a title with visible text, or DELETE the pinned title to clear it.", NoEffect: true},
	codeSessionOrderStale:        {Status: http.StatusConflict, Remediation: "List the sessions again, then send an order naming every live session exactly once.", NoEffect: true},
	codeSessionLayoutStale:       {Status: http.StatusConflict, Remediation: "List the sessions again, then send a layout whose sides name live sessions.", NoEffect: true},
	codeSessionLayoutInvalid:     {Status: http.StatusBadRequest, Remediation: "Fix the rule the message names, then send the layout again.", NoEffect: true},
	codeSessionEventsUnsupported: {Status: http.StatusInternalServerError, Remediation: "Report the request id to the server's operator: a middleware in front of the session events route cannot flush a stream.", NoEffect: true},
	codeSessionEventsFull:        {Status: http.StatusServiceUnavailable, Remediation: "Close another tab's session stream, or reconnect after a short wait.", NoEffect: true},
}

// CodeSpecs returns every code the session routes answer that httpserver's own
// CodeSpecs does not list, with its status and default remediation, for an
// application's error catalog. The map is the caller's own copy.
func CodeSpecs() map[errcode.Code]errcode.Spec {
	return maps.Clone(codeSpecs)
}

// ErrorResponder writes one refusal of the manager's routes: the status, the
// code and the message, as httpserver's WriteError does.
type ErrorResponder func(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string)

// WithErrors sets the ErrorResponder that writes every refusal the manager's
// routes answer: the session REST API's, its router's 404 and 405, the status
// stream's, and the WebSocket route's origin refusal, for unknown sessions and
// for each session handler the manager builds. A request to the WebSocket
// route that is no upgrade gets the WebSocket library's plain-text 426. Pass an
// application catalog's responder to give each refusal the application's
// remediation. Nil means writeError, the last WithErrors wins.
func WithErrors(r ErrorResponder) ManagerOption {
	return func(c *managerConfig) { c.errs = r }
}

// writeError is the default ErrorResponder: httpserver's envelope, which
// carries httpserver's remediation for its own codes, with this package's
// remediation for a code it owns.
func writeError(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
	body := httpserver.NewErrorResponse(r, code, msg)
	if spec, ok := codeSpecs[code]; ok {
		body.Remediation = spec.Remediation
	}
	httpserver.WriteErrorBody(w, status, body)
}
