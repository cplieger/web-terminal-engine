package terminal

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/cplieger/go/httpserver/v3"
)

const attachLogMsg = "terminal attach attempt"

// AttachLog returns middleware that logs one Info line, "terminal attach
// attempt", for every request to WSPath carrying the upgrade headers, then
// calls next. Mount it outside every gate that can refuse the request, so a
// refused attach is recorded too. The line holds session (the requested id
// through LogID), client_ip (clientIP's answer, or the peer address when
// clientIP is nil) and request_id (httpserver's id from the request context,
// "" without its Logging middleware). A nil logger returns next unchanged.
func AttachLog(l *slog.Logger, clientIP func(*http.Request) string) func(http.Handler) http.Handler {
	if l == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	if clientIP == nil {
		clientIP = func(r *http.Request) string { return httpserver.ClientIP(r) }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == WSPath && isUpgradeAttempt(r.Header) {
				l.Info(attachLogMsg,
					"session", LogID(SessionID(r.URL.Query().Get("session"))),
					"client_ip", clientIP(r),
					"request_id", httpserver.RequestIDFromContext(r.Context()))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// isUpgradeAttempt matches the two header tokens coder/websocket's Accept
// requires the way its headerContainsTokenIgnoreCase does (v1.8.16
// accept.go): every field line, split on commas, trimmed, case-insensitive.
// Accept's other checks (HTTP/1.1, GET, version, key, origin) are left out on
// purpose: a request failing only those still presented the session id.
func isUpgradeAttempt(h http.Header) bool {
	return headerHasToken(h, "Connection", "upgrade") && headerHasToken(h, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}
