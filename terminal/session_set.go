package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// SessionSet is the persistable shape of the session set: the display order,
// each session's public name, pinned title, opaque host resume token and OSC
// 7577 record, and the pane layout by position. It holds no SessionID,
// because an id is a capability. A stored set that holds records is as
// sensitive as a shell startup file: keep it readable by its owner only.
type SessionSet struct {
	// UID is this process's user id at capture (ownUID); nil when ownUID
	// knows none, and then the set stores no record. RestoreSessionSet hands
	// plan no record unless it is this process's.
	UID      *int              `json:"uid,omitempty"`
	Sessions []SessionSetEntry `json:"sessions"`
	Layout   SessionSetLayout  `json:"layout"`
	Version  int               `json:"version"` // SessionSetVersion
}

// processUID is the effective user id this process accepts reports under.
var processUID = os.Geteuid

var processRealUID = os.Getuid

// ownUID is the user a record runs as, nil when that is unknown: when the
// real and effective ids differ, since a shell the host spawns may reset its
// effective id to the real one (dash does by default), or when the id reads
// negative, as one above MaxInt32 does in a 32-bit build, which
// ParseSessionSet would refuse.
func ownUID() *int {
	if uid := processUID(); uid >= 0 && uid == processRealUID() {
		return &uid
	}
	return nil
}

// SessionSetEntry is one session of a SessionSet, in display order.
type SessionSetEntry struct {
	// ProgramResume is the session's OSC 7577 record at capture; nil when
	// it held none. ParseSessionSet checks it against the record rules, or
	// drops it unread from another user's set; whether to resume it is the
	// host's call (WithRestoredProgram).
	ProgramResume *ProgramResume `json:"programResume,omitempty"`
	// ID is the terminal's public id, which the restored one keeps. "" in a set
	// saved before there were ids; ParseSessionSet also clears one that is broken or
	// stands twice. RestoreSessionSet then makes a new one.
	ID          TerminalID `json:"id,omitempty"`
	Alias       string     `json:"alias"`
	PinnedTitle string     `json:"pinnedTitle,omitempty"`
	Resume      string     `json:"resume,omitempty"` // host-owned; untrusted on read
	// Exited is whether the session's first process had exited cleanly at
	// capture: the entry was kept only for its record, so RestoreSessionSet
	// skips it once the record has expired. A record dropped because the set
	// is another user's clears Exited with it: the tab opens fresh.
	Exited bool `json:"exited,omitempty"`
}

// SessionSetLayout is PaneLayout with each side an index into
// SessionSet.Sessions instead of a session id.
type SessionSetLayout struct {
	Left     *int     `json:"left"` // nil is an empty pane
	Right    *int     `json:"right"`
	Selected PaneSide `json:"selected"`
	Handle   float64  `json:"handle"`
	Open     bool     `json:"open"`
}

// Session-set limits. ParseSessionSet refuses a set past any of them, and
// CaptureSessionSet never produces one.
const (
	SessionSetVersion     = 1
	MaxSessionSetBytes    = 1 << 20
	MaxSessionSetSessions = 512
	MaxResumeTokenBytes   = 1024
	// RestoringMessage is the 503 text while RestoreSessionSet runs; a host
	// gate holding creates before its restore starts reuses it.
	RestoringMessage = "restoring tabs"
)

var (
	// ErrInvalidSessionSet wraps every ParseSessionSet refusal.
	ErrInvalidSessionSet = errors.New("terminal: invalid session set")
	// ErrRestoreRunning is returned by RestoreSessionSet while another call runs.
	ErrRestoreRunning = errors.New("terminal: a session-set restore is already running")
	// ErrRestoreDone is returned by RestoreSessionSet while a saving manager
	// still saves an earlier call's deferred, failed or unreached entries.
	ErrRestoreDone = errors.New("terminal: this manager already restored a session set")
)

// CaptureSessionSet snapshots the sessions, their order, the layout and each
// session's SessionInfo.ProgramResume as one manager state. resume runs once
// per kept session outside the manager lock (it may call List); nil stores no
// tokens. A cleanly exited session without a record is left out, read live,
// and up to MaxSessionSetSessions are kept in display order. A token over
// MaxResumeTokenBytes or not valid UTF-8 is dropped; then tokens, and after
// them records, go from the last session backwards until the set fits
// MaxSessionSetBytes, so the result always passes ParseSessionSet.
func (m *SessionManager) CaptureSessionSet(resume func(SessionInfo) string) SessionSet {
	var layout PaneLayout
	var cleanExit []bool
	list := m.listSnapshot(&layout, &cleanExit)
	return captureSessionSet(list, cleanExit, layout, resume)
}

// captureSessionSet builds the set from list; cleanExit[i] drops list[i]
// unless it holds a storable record.
func captureSessionSet(list []SessionInfo, cleanExit []bool, layout PaneLayout, resume func(SessionInfo) string) SessionSet {
	set, _ := buildSessionSet(list, cleanExit, layout, resume)
	fitSessionSet(&set)
	return set
}

// buildSessionSet is captureSessionSet before the size fit; ids are the kept
// sessions' in entry order.
func buildSessionSet(list []SessionInfo, cleanExit []bool, layout PaneLayout, resume func(SessionInfo) string) (SessionSet, []SessionID) {
	own := ownUID()
	kept := make([]SessionInfo, 0, len(list))
	exited := make([]bool, 0, len(list))
	for i := range list {
		if (!cleanExit[i] || storable(list[i].ProgramResume, own)) && len(kept) < MaxSessionSetSessions {
			kept = append(kept, list[i])
			exited = append(exited, cleanExit[i])
		}
	}
	ids := make([]SessionID, len(kept))
	entries := make([]SessionSetEntry, len(kept))
	for i := range kept {
		info := &kept[i]
		ids[i] = info.ID
		var stored *ProgramResume
		if rec := info.ProgramResume; storable(rec, own) {
			copied := rec.clone()
			stored = &copied
		}
		var token string
		if resume != nil {
			token = resume(*info)
		}
		// json.Marshal would rewrite invalid UTF-8 to U+FFFD, silently handing
		// the host back a different token than it gave.
		if len(token) > MaxResumeTokenBytes || !utf8.ValidString(token) {
			token = ""
		}
		entries[i] = SessionSetEntry{ID: info.Terminal, Alias: info.Alias, PinnedTitle: info.PinnedTitle, Resume: token, ProgramResume: stored, Exited: exited[i]}
	}
	set := SessionSet{
		UID:      own,
		Version:  SessionSetVersion,
		Sessions: entries,
		Layout:   normalizeSetLayout(indexLayout(layout, ids), len(ids)),
	}
	return set, ids
}

// storable reports whether a capture under own stores rec: a set with no
// user holds no record.
func storable(rec *ProgramResume, own *int) bool {
	return rec != nil && own != nil
}

// fitSessionSet drops resume tokens, then records, from the last entry
// backwards until set marshals within MaxSessionSetBytes. Neither cap bounds
// the JSON alone: an escaped control byte in a token takes six bytes, as does
// an escaped <, > or & in a record. Without both a set at its caps (aliases,
// sanitized pinned titles) marshals well under the limit, so the loops always
// end inside it.
func fitSessionSet(set *SessionSet) {
	data, err := json.Marshal(set)
	if err != nil {
		return
	}
	size := len(data)
	for i := len(set.Sessions) - 1; i >= 0 && size > MaxSessionSetBytes; i-- {
		token := set.Sessions[i].Resume
		if token == "" {
			continue
		}
		enc, _ := json.Marshal(token)
		size -= len(`,"resume":`) + len(enc)
		set.Sessions[i].Resume = ""
	}
	for i := len(set.Sessions) - 1; i >= 0 && size > MaxSessionSetBytes; i-- {
		rec := set.Sessions[i].ProgramResume
		if rec == nil {
			continue
		}
		enc, _ := json.Marshal(rec)
		size -= len(`"programResume":,`) + len(enc)
		set.Sessions[i].ProgramResume = nil
	}
}

// ParseSessionSet decodes and validates bytes a host stored. Every refusal
// wraps ErrInvalidSessionSet with the first broken rule. Unknown fields are
// ignored, so a later version-1 field does not break a downgrade. Records are
// read and checked only when the set's UID is this process's user id
// (ownUID); otherwise RestoreSessionSet would never hand them over, so they are
// dropped unread and a record no one may resume cannot cost the tabs. A
// record past its Expires is dropped. A pinned title is cleaned as
// SetSessionPinnedTitle would store it.
func ParseSessionSet(data []byte) (SessionSet, error) {
	return parseSessionSet(data, true)
}

// ParseUntrustedSessionSet is ParseSessionSet for bytes whose records the host
// does not trust, such as a file another account could have written: every
// record is dropped unread, and the tabs, names and layout are kept.
func ParseUntrustedSessionSet(data []byte) (SessionSet, error) {
	return parseSessionSet(data, false)
}

// storedSessionSet is SessionSet with each record left undecoded until the
// set's user is known.
type storedSessionSet struct {
	UID      *int                 `json:"uid"`
	Sessions []storedSessionEntry `json:"sessions"`
	Layout   SessionSetLayout     `json:"layout"`
	Version  int                  `json:"version"`
}

type storedSessionEntry struct {
	ID            json.RawMessage `json:"id"`
	Alias         storedText      `json:"alias"`
	PinnedTitle   storedText      `json:"pinnedTitle"`
	Resume        storedText      `json:"resume"`
	ProgramResume json.RawMessage `json:"programResume"`
	Exited        bool            `json:"exited"`
}

// storedText is a kept string of a stored set: absent, or a JSON string.
// encoding/json would read bytes that are not UTF-8 as U+FFFD and hand the
// host text, a token above all, it never stored, and would read null as
// empty, so either refuses the set. A record's text is checked only when the
// record is read, so a damaged record no one may resume cannot cost the tabs.
type storedText string

func (t *storedText) UnmarshalJSON(raw []byte) error {
	s, ok := scalarJSONString(raw)
	if !ok {
		return errStoredText
	}
	*t = storedText(s)
	return nil
}

var errStoredText = errors.New("not a string of Unicode scalar values")

func parseSessionSet(data []byte, trustRecords bool) (SessionSet, error) {
	if len(data) > MaxSessionSetBytes {
		return SessionSet{}, fmt.Errorf("%w: larger than %d bytes", ErrInvalidSessionSet, MaxSessionSetBytes)
	}
	var stored storedSessionSet
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&stored); err != nil {
		return SessionSet{}, fmt.Errorf("%w: %w", ErrInvalidSessionSet, err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return SessionSet{}, fmt.Errorf("%w: unexpected data after the set", ErrInvalidSessionSet)
	}
	if stored.Version != SessionSetVersion {
		return SessionSet{}, fmt.Errorf("%w: version %d, want %d", ErrInvalidSessionSet, stored.Version, SessionSetVersion)
	}
	if stored.UID != nil && *stored.UID < 0 {
		return SessionSet{}, fmt.Errorf("%w: negative uid", ErrInvalidSessionSet)
	}
	if len(stored.Sessions) > MaxSessionSetSessions {
		return SessionSet{}, fmt.Errorf("%w: more than %d sessions", ErrInvalidSessionSet, MaxSessionSetSessions)
	}
	entries, err := stored.entries(trustRecords && ownsSet(stored.UID))
	if err != nil {
		return SessionSet{}, err
	}
	set := SessionSet{UID: stored.UID, Sessions: entries, Layout: stored.Layout, Version: stored.Version}
	if rule := invalidEntries(set.Sessions); rule != "" {
		return SessionSet{}, fmt.Errorf("%w: %s", ErrInvalidSessionSet, rule)
	}
	if rule := set.Layout.invalid(len(set.Sessions)); rule != "" {
		return SessionSet{}, fmt.Errorf("%w: layout: %s", ErrInvalidSessionSet, rule)
	}
	return set, nil
}

// entries decodes the stored entries, each record only when readRecords.
func (s *storedSessionSet) entries(readRecords bool) ([]SessionSetEntry, error) {
	now := time.Now()
	ids := make(map[TerminalID]bool, len(s.Sessions))
	out := make([]SessionSetEntry, len(s.Sessions))
	for i, e := range s.Sessions {
		// Cleaned, not refused, so a title rule that grows never costs a
		// stored set its tabs.
		pinned := sanitizeTitle(string(e.PinnedTitle), maxPinnedTitleRunes)
		out[i] = SessionSetEntry{Alias: string(e.Alias), PinnedTitle: pinned, Resume: string(e.Resume), Exited: e.Exited}
		// An id never costs a stored set its tabs either.
		if raw, _ := scalarJSONString(e.ID); TerminalID(raw).Valid() && !ids[TerminalID(raw)] {
			out[i].ID = TerminalID(raw)
			ids[out[i].ID] = true
		}
		if e.ProgramResume == nil || string(e.ProgramResume) == "null" {
			continue
		}
		if !readRecords {
			out[i].Exited = false
			continue
		}
		if err := json.Unmarshal(e.ProgramResume, &out[i].ProgramResume); err != nil {
			return nil, fmt.Errorf("%w: entry %d: %w", ErrInvalidSessionSet, i, err)
		}
		if rec := out[i].ProgramResume; rec != nil && rec.expiredAt(now) {
			out[i].ProgramResume = nil
		}
	}
	return out, nil
}

// ownsSet reports whether uid, a set's, is this process's (ownUID).
func ownsSet(uid *int) bool {
	own := ownUID()
	return uid != nil && own != nil && *uid == *own
}

// invalidEntries names the first entry rule broken, or "".
func invalidEntries(entries []SessionSetEntry) string {
	seen := make(map[string]struct{}, len(entries))
	for i := range entries {
		e := &entries[i]
		if e.Alias != "" {
			if !validSessionAlias(e.Alias) {
				return fmt.Sprintf("entry %d: alias outside [A-Za-z0-9_-]{1,64}", i)
			}
			if _, dup := seen[e.Alias]; dup {
				return fmt.Sprintf("entry %d: alias held by an earlier entry", i)
			}
			seen[e.Alias] = struct{}{}
		}
		if rule := e.invalid(); rule != "" {
			return fmt.Sprintf("entry %d: %s", i, rule)
		}
	}
	return ""
}

// invalid names the first rule e breaks on its own, or "".
func (e *SessionSetEntry) invalid() string {
	switch r := e.ProgramResume; {
	case len(e.Resume) > MaxResumeTokenBytes:
		return fmt.Sprintf("resume token longer than %d bytes", MaxResumeTokenBytes)
	case r != nil && !vt.ValidProgramResumeCommand(r.Argv, r.Cwd):
		return "program resume record breaks the argv or cwd rules"
	}
	return ""
}

// invalid names the first rule l breaks against a set of n entries, or "".
func (l SessionSetLayout) invalid(n int) string {
	for _, side := range []*int{l.Left, l.Right} {
		if side != nil && (*side < 0 || *side >= n) {
			return "index out of range"
		}
	}
	if l.Left != nil && l.Right != nil && *l.Left == *l.Right {
		return "left and right name the same entry"
	}
	shape := l.asPaneLayout()
	return shape.invalidShape()
}

// asPaneLayout carries the index form into PaneLayout so invalidShape judges
// both forms by one rule set; each index becomes a distinct stand-in id.
func (l SessionSetLayout) asPaneLayout() PaneLayout {
	stand := func(i *int) *SessionID {
		if i == nil {
			return nil
		}
		return new(SessionID(strconv.Itoa(*i)))
	}
	return PaneLayout{Left: stand(l.Left), Right: stand(l.Right), Selected: l.Selected, Handle: l.Handle, Open: l.Open}
}

// indexLayout maps l's sides to their positions in ids; a side ids does not
// hold becomes an empty pane.
func indexLayout(l PaneLayout, ids []SessionID) SessionSetLayout {
	at := func(id *SessionID) *int {
		if id == nil {
			return nil
		}
		if i := slices.Index(ids, *id); i >= 0 {
			return new(i)
		}
		return nil
	}
	return SessionSetLayout{Left: at(l.Left), Right: at(l.Right), Selected: l.Selected, Handle: l.Handle, Open: l.Open}
}

// idLayout maps l's indices back to ids; an index out of range becomes an
// empty pane.
func idLayout(l SessionSetLayout, ids []SessionID) PaneLayout {
	at := func(i *int) *SessionID {
		if i == nil || *i < 0 || *i >= len(ids) {
			return nil
		}
		return new(ids[*i])
	}
	return PaneLayout{Left: at(l.Left), Right: at(l.Right), Selected: l.Selected, Handle: l.Handle, Open: l.Open}
}

// normalizeSetLayout is the one rule set every derived layout passes through,
// for a set of n entries with in-range indices: a closed split has no right
// pane, selects left and sits at 0.5; a selection on an empty pane moves to a
// shown one; two empty panes show entry 0 in the selected pane; an empty set
// gets defaultPaneLayout.
func normalizeSetLayout(l SessionSetLayout, n int) SessionSetLayout {
	if n == 0 {
		def := defaultPaneLayout()
		return SessionSetLayout{Selected: def.Selected, Handle: def.Handle}
	}
	if !l.Open {
		l.Right, l.Selected, l.Handle = nil, PaneLeft, 0.5
	}
	other := l.Selected.other()
	if l.side(l.Selected) == nil && l.side(other) != nil {
		l.Selected = other
	}
	if l.Left == nil && l.Right == nil {
		if l.Selected == PaneRight {
			l.Right = new(0)
		} else {
			l.Left = new(0)
		}
	}
	return l
}

func (l SessionSetLayout) side(s PaneSide) *int {
	if s == PaneRight {
		return l.Right
	}
	return l.Left
}

// normalizePaneLayout applies normalizeSetLayout to an id-form layout over
// order; a side order does not hold becomes an empty pane first.
func normalizePaneLayout(l PaneLayout, order []SessionID) PaneLayout {
	return idLayout(normalizeSetLayout(indexLayout(l, order), len(order)), order)
}

// RestorePlan maps stored entry index to the session that replaces it, or
// ok=false to skip it. Called in index order on RestoreSessionSet's goroutine;
// it may block (pacing) and should honour ctx.
type RestorePlan func(ctx context.Context, index int, entry SessionSetEntry) (spec CreateSpec, ok bool)

// RestoredSession is one session RestoreSessionSet created.
type RestoredSession struct {
	Info  SessionInfo
	Index int // position in SessionSet.Sessions
}

// RestoreResult is what RestoreSessionSet did: the sessions it created in
// index order, how many entries it skipped (plan refused, or the restore
// stopped before them), how many plan deferred (CreateSpec.Defer) and how
// many creates failed.
type RestoreResult struct {
	Restored                  []RestoredSession
	Skipped, Deferred, Failed int
}

// RestoreSessionSet re-creates set through plan, then applies the stored order
// and layout unless a client set its own while the restore ran. It blocks until
// done, while POST /api/sessions and GET /api/sessions/layout answer 503. It
// returns ErrRestoreRunning while another call runs, ErrRestoreDone while a
// saving manager still saves an earlier call's entries, and ctx.Err() or
// ErrManagerClosed with the partial result when it stopped early. set is only
// read. plan gets an entry's record only when set.UID is this process's user
// id (ownUID) and before its Expires; docs/session-restore.md has more.
func (m *SessionManager) RestoreSessionSet(ctx context.Context, set *SessionSet, plan RestorePlan) (RestoreResult, error) {
	m.mu.Lock()
	if m.restoring {
		m.mu.Unlock()
		return RestoreResult{}, ErrRestoreRunning
	}
	if m.restore != nil && m.restore.next > 0 {
		m.mu.Unlock()
		return RestoreResult{}, ErrRestoreDone
	}
	m.restoring = true
	m.waitLocked(true, m.list.hostWaiting)
	orderGen, layoutGen := m.orderGen, m.layoutGen
	trusted := ownsSet(set.UID)
	progress := newRestoreProgress(set, trusted, orderGen, layoutGen)
	if m.saver != nil {
		if old := m.restore; old != nil && old.trusted == trusted && slices.EqualFunc(old.entries, set.Sessions, sameEntry) {
			// Shared, so this restore publishes the records the last save
			// of the same entries holds (fitSessionSet may have trimmed
			// one), and a save still in flight records here and reaches
			// the sessions replacing them. old created none: its next is 0.
			progress.stored, progress.created = old.stored, old.created
		}
		m.restore = progress
	}
	m.mu.Unlock()
	var gen uint64 // the last change, once a new id has to reach the disk first
	defer func() {
		m.mu.Lock()
		m.restoring = false
		m.mu.Unlock()
		// The list goes out with ids that a crash right after it cannot change.
		m.saver.awaitSaved(ctx, gen)
		m.mu.Lock()
		m.waitLocked(false, m.list.hostWaiting)
		m.mu.Unlock()
	}()

	if !trusted && (set.UID != nil || slices.ContainsFunc(set.Sessions, func(e SessionSetEntry) bool { return e.ProgramResume != nil })) {
		m.logger.Info("session restore: the set was saved under another user; no record is resumed")
	}
	res, stop := m.restoreEntries(ctx, set, trusted, plan, progress)

	m.mu.Lock()
	m.applyRestoredLocked(set.Layout, progress.created, orderGen, layoutGen)
	// Otherwise the progress stays: its unreached, deferred and failed
	// entries are saved for the next start.
	if stop == nil && res.Deferred == 0 && res.Failed == 0 {
		m.restore = nil
	}
	m.mu.Unlock()
	saving := m.saver.changed()
	if slices.ContainsFunc(res.Restored, func(r RestoredSession) bool { return r.Info.Terminal != set.Sessions[r.Index].ID }) {
		gen = saving
	}
	m.logger.Info("session restore: done",
		"restored", len(res.Restored), "skipped", res.Skipped, "deferred", res.Deferred, "failed", res.Failed)
	return res, stop
}

// restoreEntries creates set's sessions through plan in index order, until
// ctx or a manager shutdown stops it.
func (m *SessionManager) restoreEntries(ctx context.Context, set *SessionSet, trusted bool, plan RestorePlan, progress *restoreProgress) (res RestoreResult, stop error) {
	for i, entry := range set.Sessions {
		if stop = ctx.Err(); stop != nil {
			res.Skipped += len(set.Sessions) - i
			return res, stop
		}
		planned := entryForPlan(entry, trusted)
		if planned.Exited && planned.ProgramResume == nil {
			m.passRestoreEntry(progress, i)
			res.Skipped++
			continue
		}
		spec, ok := plan(ctx, i, planned)
		if !ok && ctx.Err() != nil {
			// A plan cut short by ctx did not decide the entry: it stays saved.
			res.Skipped += len(set.Sessions) - i
			return res, ctx.Err()
		}
		if !ok {
			m.passRestoreEntry(progress, i)
			res.Skipped++
			continue
		}
		if spec.Defer {
			m.deferRestoreEntry(progress, i)
			res.Deferred++
			continue
		}
		info, err := m.createWith(spec, createByRestore, func(id SessionID, h *Handler) {
			progress.created[i] = &id
			progress.next = i + 1
			h.resume.publishStored(progress.stored[i])
		}, func() (TerminalID, error) { return m.restoredIDLocked(entry.ID), nil })
		switch {
		case errors.Is(err, ErrManagerClosed):
			res.Skipped += len(set.Sessions) - i
			return res, err
		case err != nil:
			m.failRestoreEntry(progress, i)
			m.logger.Warn("session restore: create failed", "index", i, "error", err)
			res.Failed++
		default:
			res.Restored = append(res.Restored, RestoredSession{Index: i, Info: info})
		}
	}
	return res, nil
}

// sameEntry reports whether a and b hold the same entry, record included.
func sameEntry(a, b SessionSetEntry) bool {
	ra, rb := a.ProgramResume, b.ProgramResume
	a.ProgramResume, b.ProgramResume = nil, nil
	if a != b || (ra == nil) != (rb == nil) {
		return false
	}
	return ra == nil || ra.Expires.Equal(rb.Expires) && ra.Cwd == rb.Cwd && slices.Equal(ra.Argv, rb.Argv)
}

// entryForPlan is e with its own copy of the record, or none when the set is
// not trusted, which also clears Exited, or the record has expired.
func entryForPlan(e SessionSetEntry, trusted bool) SessionSetEntry {
	rec := e.ProgramResume
	e.ProgramResume = nil
	switch {
	case rec == nil:
	case !trusted:
		e.Exited = false
	case !rec.expiredAt(time.Now()):
		own := rec.clone()
		e.ProgramResume = &own
	}
	return e
}

// applyRestoredLocked puts the restored sessions first, in index order, and
// shows the stored layout over them, each only when no client wrote its own
// since the restore began (orderGen, layoutGen). created holds, per stored
// index, the id that replaced it or nil. With no restored session live it
// changes nothing: the stored layout would name no one, and normalizing it
// would replace a live arrangement with a default. Caller holds m.mu.
func (m *SessionManager) applyRestoredLocked(stored SessionSetLayout, created []*SessionID, orderGen, layoutGen uint64) {
	live := make([]*SessionID, len(created))
	anyLive := false
	for i, id := range created {
		if id != nil && m.sessions[*id] != nil {
			live[i] = id
			anyLive = true
		}
	}
	if !anyLive {
		return
	}
	if m.orderGen == orderGen {
		m.order = restoredOrder(live, m.order)
	}
	if m.layoutGen == layoutGen {
		m.layout = normalizePaneLayout(idLayout(stored, liveIDs(live)), m.order)
	}
}

// restoredOrder is the live restored ids in index order, then every other id
// of current in its relative order.
func restoredOrder(live []*SessionID, current []SessionID) []SessionID {
	order := make([]SessionID, 0, len(current))
	for _, id := range live {
		if id != nil {
			order = append(order, *id)
		}
	}
	for _, id := range current {
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	return order
}

// liveIDs turns a per-index list of live ids into idLayout's form; a nil
// entry becomes an id no order holds, so normalizePaneLayout empties its pane.
func liveIDs(live []*SessionID) []SessionID {
	ids := make([]SessionID, len(live))
	for i, id := range live {
		if id != nil {
			ids[i] = *id
		}
	}
	return ids
}
