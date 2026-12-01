//go:build unix

package terminal

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A router refusal leaves the request with no pattern, as ServeMux's own miss
// does, so an access log reading r.Pattern records the request as unmatched
// rather than as the mount the REST handler sits under.
func TestRouterRefusalClearsPattern(t *testing.T) {
	m := NewSessionManager(catFactory)
	t.Cleanup(func() { shutdownManager(t, m) })
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, SessionsSubtreePath+"a/b/c", nil),
		httptest.NewRequest(http.MethodPatch, SessionsSubtreePath+"order", nil),
	} {
		req.Pattern = SessionsSubtreePath

		m.RESTHandler().ServeHTTP(httptest.NewRecorder(), req)

		if req.Pattern != "" {
			t.Errorf("%s %s: r.Pattern = %q after the refusal, want empty", req.Method, req.URL.Path, req.Pattern)
		}
	}
}
