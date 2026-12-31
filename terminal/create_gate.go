package terminal

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"
)

// The create route's rate without WithCreateRate: a person opens several tabs at once,
// and a page or a script gone wrong starts one a second.
const (
	defaultCreateBurst = 6
	defaultCreateEvery = time.Second
)

// notReadyRetry is the Retry-After of a NotReady that names none: short, since a cheap
// new try beats a guess of how long an installation takes.
const notReadyRetry = 5 * time.Second

// restoringRetry is the same while a restore runs.
const restoringRetry = time.Second

// notReadyMessage is the text of a NotReady without one.
const notReadyMessage = "the server cannot start a session yet"

// NoCreateRate is the burst that lifts WithCreateRate's limit.
const NoCreateRate = -1

// WithCreateRate sets how fast POST /api/sessions creates sessions: burst at once, then
// one more each every. A burst of 0 is the default, 6, and an every of 0 or less a
// second; NoCreateRate, or any burst below 0, means no limit. Past it the route answers
// 429 session_rate_limited with Retry-After. A create that is refused for another reason
// does not count, and Create, CreateWith and a restore are not limited.
func WithCreateRate(burst int, every time.Duration) ManagerOption {
	return func(c *managerConfig) {
		c.createBurst, c.createEvery = cmp.Or(burst, defaultCreateBurst), defaultCreateEvery
		if every > 0 {
			c.createEvery = every
		}
	}
}

// NotReadyReason says what a server that is not ready waits for, for a page that has
// words of its own.
type NotReadyReason string

const (
	// NotReadyStarting is the reason of a NotReady that names none.
	NotReadyStarting NotReadyReason = "starting"
	// NotReadyInstalling is a program or tool that is still being installed.
	NotReadyInstalling NotReadyReason = "installing"
	// NotReadyRetrying is an installation that failed and is tried again.
	NotReadyRetrying NotReadyReason = "retrying"
	// NotReadySettings is a person who has to look at the settings of the host first, such
	// as after a backup was brought back.
	NotReadySettings NotReadyReason = "settings"
	// NotReadyFailed does not end by waiting: somebody has to repair the server. Log why,
	// since a page sends people to the log.
	NotReadyFailed NotReadyReason = "failed"
)

// NotReady says why no session may start yet (WithReady).
type NotReady struct {
	// Reason is one of the constants; OpenTerminal and Terminals answer with it.
	Reason NotReadyReason
	// Message is what the page shows while it waits, such as "tools installing".
	Message string
	// RetryAfter is when to ask again; 0 means 5 seconds, or 1 for a bare Restoring.
	RetryAfter time.Duration
	// Restoring says that the host has yet to call RestoreSessionSet: GET
	// /api/sessions/layout and Terminals wait too, or a page would take the sessions there
	// are for all.
	// Without a Message the answer is the one of a running restore.
	Restoring bool
}

// WithReady asks check before each POST /api/sessions and each OpenTerminal. While it
// answers non-nil they start nothing and answer with the reason, the route with 503;
// everything else goes on, so the sessions there are stay in reach. The status sweep asks
// it too, four times a second, so that the list says when it is over: check has to be
// cheap, and one that blocks holds up the status of every session.
func WithReady(check func() *NotReady) ManagerOption {
	return func(c *managerConfig) { c.ready = check }
}

// createSource says who creates a session; the gate holds only the route's.
type createSource int

const (
	createByHost createSource = iota
	createByRoute
	createByRestore
)

// The gate's refusals of a create by the route that no caller of the Go API meets.
var (
	errRestoring  = errors.New("terminal: the saved sessions are being restored")
	errCreateRate = errors.New("terminal: sessions are created too fast")
)

// gateLocked is the one gate before a new session. Under m.mu, so a restore that begins
// meanwhile or a create beside this one cannot pass it by.
func (m *SessionManager) gateLocked(from createSource) error {
	if m.closed {
		return ErrManagerClosed
	}
	if from == createByRestore {
		return nil
	}
	if from == createByRoute && m.restoring {
		return errRestoring
	}
	if m.maxSessions > 0 && len(m.sessions)+len(m.ending) >= m.maxSessions {
		return ErrSessionLimit
	}
	if from == createByRoute && m.creates != nil && !m.creates.Take(time.Now()) {
		return errCreateRate
	}
	return nil
}

// refuseUnready answers 503 while the host is not ready, and reports whether it did. The
// layout read waits only for a restore.
func (m *SessionManager) refuseUnready(w http.ResponseWriter, r *http.Request, layoutRead bool) bool {
	if m.ready == nil {
		return false
	}
	why := m.ready()
	if why == nil || (layoutRead && !why.Restoring) {
		return false
	}
	if why.Restoring && why.Message == "" {
		m.refuseRestoring(w, r, why.RetryAfter)
		return true
	}
	setRetryAfter(w, cmp.Or(why.RetryAfter, notReadyRetry))
	m.errs(w, r, http.StatusServiceUnavailable, codeSessionNotReady, cmp.Or(why.Message, notReadyMessage))
	return true
}

// refuseRestoring answers a request that has to wait for the restore, a second unless
// retry says otherwise. The body's message is for the page to show while it waits.
func (m *SessionManager) refuseRestoring(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	setRetryAfter(w, cmp.Or(retry, restoringRetry))
	m.errs(w, r, http.StatusServiceUnavailable, ErrorCodeRestoring, RestoringMessage)
}

// refuseCreate answers a create by the route that failed with err.
func (m *SessionManager) refuseCreate(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errRestoring):
		m.refuseRestoring(w, r, 0)
	case errors.Is(err, ErrSessionLimit):
		n := m.limit()
		m.logger.Warn("terminal.create.limit_reached", "detail", "As many terminals are open as may be.", "max_sessions", n)
		message := "the server kept as many sessions open as it may"
		if n > 0 { // else SetMaxSessions has just taken the limit away
			message = fmt.Sprintf("the server keeps at most %d sessions open", n)
		}
		m.errs(w, r, http.StatusConflict, codeSessionLimit, message)
	case errors.Is(err, errCreateRate):
		setRetryAfter(w, m.createEvery)
		m.errs(w, r, http.StatusTooManyRequests, codeSessionRateLimited, "sessions are created too fast")
	default:
		// The route's create starts no process, so ErrManagerClosed is what is left.
		m.errs(w, r, http.StatusServiceUnavailable, codeSessionShuttingDown, "server shutting down")
	}
}

// setRetryAfter states d in whole seconds, at least one.
func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(d.Seconds())))))
}
