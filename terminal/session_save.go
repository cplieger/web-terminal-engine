package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// WithSessionSetSave has the manager keep its session set saved through save,
// called one capture at a time on a worker of its own, never on a session's
// reader, after every change; resume, the host's token for a session, runs on
// the same worker. A record change is published (ProgramResume, List,
// CaptureSessionSet) only once a save holding it returned nil; a failed save
// is retried a second later. save gets a context Shutdown's return cancels,
// and may call List but not Shutdown. docs/session-restore.md "Saving the
// set" has the rules; Shutdown makes the last save.
func WithSessionSetSave(save func(context.Context, SessionSet) error, resume func(SessionInfo) string) ManagerOption {
	return func(c *managerConfig) { c.save, c.saveResume = save, resume }
}

// WithPendingRestore tells a saving manager that set will be restored: until
// RestoreSessionSet runs, every save keeps set's entries as stored, so a save
// made before the restore starts cannot replace them with an empty set. Pass
// the same set to RestoreSessionSet. Ignored without WithSessionSetSave.
func WithPendingRestore(set *SessionSet) ManagerOption {
	return func(c *managerConfig) { c.pending = set }
}

// ErrSaveUnfinished is wrapped by Shutdown's error when its last save of the
// session set did not return nil within the budget: the stored set may then be
// the one before the shutdown, or older.
var ErrSaveUnfinished = errors.New("terminal: the session set's last save did not finish")

// saveRetry is how long the worker waits before retrying a failed save, and
// saveAckBound how long a DELETE waits for the save without its session. Vars
// so tests can shorten them.
var (
	saveRetry    = time.Second
	saveAckBound = 5 * time.Second
)

// sessionSaver is a manager's WithSessionSetSave worker state.
type sessionSaver struct {
	ctx     context.Context
	save    func(context.Context, SessionSet) error
	resume  func(SessionInfo) string
	logger  *slog.Logger
	cancel  context.CancelFunc
	wake    chan struct{}
	final   chan finalSave
	done    chan struct{}
	savedCh chan struct{}
	last    []byte
	// gen counts changes; saved is the highest gen a successful save
	// covered, stored under mu with savedCh's close.
	gen     atomic.Uint64
	saved   atomic.Uint64
	mu      sync.Mutex
	failing bool
}

// saveJob is one capture's set and the records to publish once it is saved;
// skip is a capture taken after Shutdown emptied the manager.
type saveJob struct {
	// stored, when the set merged a restore's entries, records once the set
	// is saved which records it holds for them.
	stored func()
	pubs   []publishedRecord
	set    SessionSet
	skip   bool
}

// finalSave is Shutdown's last save: build runs on the worker, so the host's
// token callback never runs on the Shutdown caller or beside another capture.
type finalSave struct {
	build  func() *saveJob
	result chan error
}

// publishedRecord is one session's applied record as a capture read it.
type publishedRecord struct {
	r   *resumeRecords
	rec *ProgramResume
	seq uint64
}

func newSessionSaver(cfg *managerConfig) *sessionSaver {
	if cfg.save == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &sessionSaver{
		ctx: ctx, cancel: cancel, save: cfg.save, resume: cfg.saveResume, logger: cfg.logger,
		wake: make(chan struct{}, 1), final: make(chan finalSave),
		done: make(chan struct{}), savedCh: make(chan struct{}),
	}
}

// changed records a change and wakes the worker without blocking; it returns
// the change's gen, 0 without a saver. It takes no lock, so it is safe under
// any engine lock.
func (s *sessionSaver) changed() uint64 {
	if s == nil {
		return 0
	}
	gen := s.gen.Add(1)
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return gen
}

// newest returns the gen of the last change, 0 without a saver: a save covering it holds
// what there is now.
func (s *sessionSaver) newest() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// removedSession records a session's removal as changed does; once a save
// covering it returns nil, r reports no record. Called under the lock that
// removed the session, so a capture covering the gen cannot hold it.
func (s *sessionSaver) removedSession(r *resumeRecords) uint64 {
	if s == nil {
		return 0
	}
	gen := s.changed()
	r.removed(gen)
	return gen
}

// run is the worker: it saves after each wake until Shutdown hands it the
// last set, saves that and returns.
func (s *sessionSaver) run(capture func() *saveJob) {
	defer close(s.done)
	var retry <-chan time.Time
	for {
		select {
		case f := <-s.final:
			if err := s.ctx.Err(); err != nil {
				f.result <- err
				return
			}
			gen := s.gen.Load()
			f.result <- s.commit(gen, f.build(), true)
			return
		case <-s.wake:
			if retry != nil {
				continue // the retry's capture holds this change
			}
		case <-retry:
		case <-s.ctx.Done():
			return
		}
		retry = nil
		if s.ctx.Err() != nil {
			return
		}
		gen := s.gen.Load() // before the capture, so the capture holds every change up to gen
		if job := capture(); !job.skip && s.commit(gen, job, false) != nil {
			retry = time.After(saveRetry)
		}
	}
}

// commit saves job's set unless it equals the last one saved, then publishes
// its records and marks gen saved; final is Shutdown's last save, which is
// not retried. It starts no save once Shutdown returned, which a token
// callback that outlived Shutdown's budget would otherwise do.
func (s *sessionSaver) commit(gen uint64, job *saveJob, final bool) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(job.set)
	if err == nil && !bytes.Equal(data, s.last) {
		err = s.save(s.ctx, job.set)
	}
	if err != nil {
		// A save that failed may still have written its bytes, so nothing
		// known is on disk: the next save writes even an unchanged set.
		s.last = nil
		s.logFailure(err, final)
		return err
	}
	if s.failing {
		s.failing = false
		s.logger.Info("terminal.list.save_recovered")
	}
	s.last = data
	for _, p := range job.pubs {
		p.r.publish(p.seq, p.rec)
	}
	if job.stored != nil {
		job.stored()
	}
	s.mu.Lock()
	s.saved.Store(max(s.saved.Load(), gen))
	close(s.savedCh)
	s.savedCh = make(chan struct{})
	s.mu.Unlock()
	return nil
}

// logFailure logs a failed save: a retried one at Warn while saves were
// working, then at Debug until one succeeds; the last save at Warn.
func (s *sessionSaver) logFailure(err error, final bool) {
	if final {
		s.logger.Warn("terminal.list.last_save_failed", "detail", "The list of the open terminals could not be saved at the stop. The next start brings back what was saved before.", "error", err)
		return
	}
	level := slog.LevelWarn
	if s.failing {
		level = slog.LevelDebug
	}
	s.failing = true
	s.logger.Log(s.ctx, level, "terminal.list.save_failed", "detail", "The list of the open terminals could not be saved. It is tried again.", "error", err)
}

// awaitSaved blocks until a save covering gen returned nil, ctx expires or
// saveAckBound passes, and reports whether such a save returned nil. With no
// saver there is nothing to save, so it reports true.
func (s *sessionSaver) awaitSaved(ctx context.Context, gen uint64) bool {
	if s == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, saveAckBound)
	defer cancel()
	for {
		s.mu.Lock()
		saved, ch := s.saved.Load(), s.savedCh
		s.mu.Unlock()
		if saved >= gen {
			return true
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// finishWith hands the worker build, the final set's capture, and waits for
// its save, both bounded by ctx; Shutdown's owner is its only caller. The
// manager's context is cancelled on return, which aborts a save still
// running. A ctx already done starts no save: the readers were not waited
// for, so the set last saved is the better one to keep. The hand-off is
// unbuffered, so a capture the worker never took dies with this call
// instead of staying queued on a manager the host may keep.
func (s *sessionSaver) finishWith(ctx context.Context, build func() *saveJob) error {
	defer s.cancel()
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrSaveUnfinished, ctx.Err())
	}
	result := make(chan error, 1)
	select {
	case s.final <- finalSave{build: build, result: result}:
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrSaveUnfinished, ctx.Err())
	}
	select {
	case err := <-result:
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSaveUnfinished, err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrSaveUnfinished, ctx.Err())
	}
}

// saveCapture is the worker's capture: the live set, each session with the
// record it applied, merged with a restore's unreached entries.
func (m *SessionManager) saveCapture() *saveJob {
	var layout PaneLayout
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return &saveJob{skip: true}
	}
	items := m.listItemsLocked(&layout)
	pending := m.pendingRestoreLocked()
	m.mu.Unlock()
	var cleanExit []bool
	list := finishList(items, &cleanExit)
	return m.saveJobOf(list, cleanExit, items, layout, pending, nil)
}

// saveJobOf builds the job for list, finishList's result over items, with
// each exit read again: an exit latched since finishList counts. A session in
// undrained keeps its tab but stores no record: a read it had taken may hold
// a clear. Each session publishes its own copy of the record the set
// serializes for it, nil when the set left it out.
func (m *SessionManager) saveJobOf(list []SessionInfo, cleanExit []bool, items []listItem, layout PaneLayout, pending *restoreSnapshot, undrained map[*Handler]bool) *saveJob {
	now := time.Now()
	seqs := make([]uint64, len(items))
	for i := range items {
		rec, seq := items[i].handler.resume.applied(now)
		seqs[i] = seq
		if undrained[items[i].handler] {
			list[i].ProgramResume = nil
			cleanExit[i] = false
			continue
		}
		cleanExit[i] = items[i].handler.exitedCleanly()
		list[i].ProgramResume = rec
	}
	set, ids := buildSessionSet(list, cleanExit, layout, m.saver.resume)
	var from []int
	if pending != nil {
		ids, from = pending.merge(&set, ids)
	}
	fitSessionSet(&set)
	job := &saveJob{set: set}
	if pending != nil {
		job.stored = m.storedRecordsOf(pending.progress, set.Sessions, from)
	}
	stored := make(map[SessionID]*ProgramResume, len(ids))
	for k, id := range ids {
		if id != "" {
			stored[id] = set.Sessions[k].ProgramResume
		}
	}
	for i := range items {
		r := items[i].handler.resume
		if r == nil {
			continue
		}
		var rec *ProgramResume
		if s := stored[items[i].info.ID]; s != nil {
			own := s.clone()
			rec = &own
		}
		job.pubs = append(job.pubs, publishedRecord{r: r, rec: rec, seq: seqs[i]})
	}
	return job
}

// storedRecordsOf returns the commit step that makes the saved copy of each
// stored entry's record, nil when the save left it out, the one a session
// that later replaces the entry publishes; a session that replaced a saved
// entry after the capture publishes it at once. from maps each of the saved
// sessions to its stored index, -1 for a live session.
func (m *SessionManager) storedRecordsOf(p *restoreProgress, sessions []SessionSetEntry, from []int) func() {
	recs := make([]*ProgramResume, len(p.entries))
	saved := make([]bool, len(p.entries))
	for k, i := range from {
		if i < 0 {
			continue
		}
		saved[i] = true
		if r := sessions[k].ProgramResume; r != nil {
			own := r.clone()
			recs[i] = &own
		}
	}
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		copy(p.stored, recs)
		for i, id := range p.created {
			if !saved[i] || id == nil || m.sessions[*id] == nil {
				continue
			}
			// No save holding the session has committed yet: saves commit
			// in capture order, and this capture predates it.
			var rec *ProgramResume
			if recs[i] != nil {
				own := recs[i].clone()
				rec = &own
			}
			m.sessions[*id].handler.resume.publish(0, rec)
		}
	}
}

// restoreProgress is a RestoreSessionSet's state for the save capture.
// Guarded by the manager's mu.
type restoreProgress struct {
	entries []SessionSetEntry
	// stored holds, per stored index, the record the last saved set held
	// for the entry, nil for none: what readers see of a session replacing
	// it until a save commits the session's own.
	stored []*ProgramResume
	// created holds, per stored index, the session that replaced the entry.
	created []*SessionID
	// failed marks the entries whose create failed; they stay saved until
	// Shutdown.
	failed []bool
	// deferred marks the entries plan deferred; they stay saved until
	// Shutdown.
	deferred []bool
	layout   SessionSetLayout
	// next is the first index the restore has not passed; an entry from it
	// on without a session is still saved.
	next                int
	orderGen, layoutGen uint64
	// trusted is whether the set's records may be kept: it was saved under
	// this process's user id (ownUID).
	trusted bool
}

// kept returns the index of the stored entry with id when it has no session and stays
// saved for the next start, else -1. Nil-safe. Caller holds the manager's mu.
func (p *restoreProgress) kept(id TerminalID) int {
	if p == nil {
		return -1
	}
	i := slices.IndexFunc(p.entries, func(e SessionSetEntry) bool { return e.ID == id })
	if i < 0 || p.created[i] != nil || (i < p.next && !p.failed[i] && !p.deferred[i]) {
		return -1
	}
	return i
}

// forget leaves the kept entry with id out of every later save, and reports whether
// there was one. Nil-safe. Caller holds the manager's mu.
func (p *restoreProgress) forget(id TerminalID) bool {
	i := p.kept(id)
	if i >= 0 {
		p.created[i] = new(SessionID) // names no session, as if its own were closed
	}
	return i >= 0
}

// newRestoreProgress is a restore of set. taken reports the ids of terminals there are:
// an entry with one of them gets a new id.
func newRestoreProgress(set *SessionSet, trusted bool, orderGen, layoutGen uint64, taken func(TerminalID) bool) *restoreProgress {
	entries := slices.Clone(set.Sessions)
	nameEntries(entries)
	for i := range entries {
		if taken(entries[i].ID) {
			entries[i].ID = NewTerminalID()
		}
	}
	stored := make([]*ProgramResume, len(entries))
	for i := range entries {
		if rec := entries[i].ProgramResume; rec != nil {
			own := rec.clone()
			entries[i].ProgramResume = &own
			stored[i] = entryForPlan(entries[i], trusted).ProgramResume
		}
	}
	layout := set.Layout
	layout.Left, layout.Right = clonePtr(layout.Left), clonePtr(layout.Right)
	return &restoreProgress{
		entries: entries, stored: stored, created: make([]*SessionID, len(entries)), failed: make([]bool, len(entries)),
		deferred: make([]bool, len(entries)), trusted: trusted, layout: layout,
		orderGen: orderGen, layoutGen: layoutGen,
	}
}

// overEntry reports whether entry i, planned, has nothing to bring back: it ended and
// left no record, or somebody closed the terminal before the restore reached it.
func (m *SessionManager) overEntry(p *restoreProgress, i int, planned *SessionSetEntry) bool {
	if planned.Exited && planned.ProgramResume == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, closed := m.list.closed.get(p.entries[i].ID, time.Now())
	return closed || p.created[i] != nil
}

// passRestoreEntry records that the restore passed entry i without a session.
func (m *SessionManager) passRestoreEntry(p *restoreProgress, i int) {
	m.mu.Lock()
	p.next = i + 1
	m.mu.Unlock()
	m.saver.changed()
}

// failRestoreEntry records that entry i's create failed: it stays saved.
func (m *SessionManager) failRestoreEntry(p *restoreProgress, i int) {
	m.mu.Lock()
	p.next = i + 1
	p.failed[i] = true
	m.mu.Unlock()
	m.saver.changed()
}

// deferRestoreEntry records that plan deferred entry i: it stays saved.
func (m *SessionManager) deferRestoreEntry(p *restoreProgress, i int) {
	m.mu.Lock()
	p.next = i + 1
	p.deferred[i] = true
	m.mu.Unlock()
	m.saver.changed()
}

// restoreSnapshot is a restoreProgress copy a capture merges outside mu.
type restoreSnapshot struct {
	progress *restoreProgress
	entries  []SessionSetEntry
	created  []*SessionID
	failed   []bool
	deferred []bool
	layout   SessionSetLayout
	next     int
	// storedLayout is whether the stored layout still applies: no client
	// set one since the restore began.
	storedLayout bool
	// clientOrder is whether a client set the order since the restore
	// began: the live sessions then fill their slots in that order.
	clientOrder bool
	records     bool
}

// pendingRestoreLocked snapshots m.restore, nil when none. Caller holds m.mu.
func (m *SessionManager) pendingRestoreLocked() *restoreSnapshot {
	p := m.restore
	if p == nil {
		return nil
	}
	return &restoreSnapshot{
		progress: p, entries: p.entries, created: slices.Clone(p.created), failed: slices.Clone(p.failed),
		deferred: slices.Clone(p.deferred), layout: p.layout, next: p.next,
		storedLayout: m.layoutGen == p.layoutGen,
		clientOrder:  m.orderGen != p.orderGen,
		records:      p.trusted,
	}
}

// merge places live, built with ids, into the stored order: each stored entry
// becomes a live session slot when the session that replaced it is live, or
// stays as stored when the restore has not reached it, deferred it or failed
// to create it, and the other live sessions follow. A slot holds the session
// that replaced its entry, or, under clientOrder, the next live session in
// display order. It returns the ids in the merged order, "" for a stored
// entry, and each merged entry's stored index, -1 for a live session.
func (p *restoreSnapshot) merge(live *SessionSet, ids []SessionID) (outIDs []SessionID, from []int) {
	fill, replaced := p.slots(ids)
	storedAt, liveAt := unplaced(len(p.entries)), unplaced(len(ids))
	out := make([]SessionSetEntry, 0, len(p.entries)+len(ids))
	outIDs, from = make([]SessionID, 0, cap(out)), make([]int, 0, cap(out))
	place := func(j int) {
		liveAt[j] = len(out)
		out, outIDs, from = append(out, live.Sessions[j]), append(outIDs, ids[j]), append(from, -1)
	}
	for i := range p.entries {
		switch {
		case fill[i] >= 0:
			place(fill[i])
		case p.created[i] == nil && (i >= p.next || p.failed[i] || p.deferred[i]):
			storedAt[i] = len(out)
			out, outIDs, from = append(out, p.pendingEntry(i)), append(outIDs, ""), append(from, i)
		}
	}
	for j := range ids {
		if liveAt[j] < 0 {
			place(j)
		}
	}
	for i, j := range replaced {
		if j >= 0 {
			storedAt[i] = liveAt[j]
		}
	}
	n := min(len(out), MaxSessionSetSessions)
	out, outIDs, from = out[:n], outIDs[:n], from[:n]
	dropDuplicateAliases(out)
	at, l := liveAt, live.Layout
	if p.storedLayout {
		at, l = storedAt, p.layout
	}
	live.Sessions = out
	live.Layout = normalizeSetLayout(remapLayout(l, at, len(out)), len(out))
	return outIDs, from
}

// slots maps each stored entry to the index in ids of the live session
// placed at its position (fill) and of the one that replaced it (replaced),
// -1 for none. The two differ only under clientOrder.
func (p *restoreSnapshot) slots(ids []SessionID) (fill, replaced []int) {
	pos := make(map[SessionID]int, len(ids))
	for j, id := range ids {
		pos[id] = j
	}
	fill, replaced = unplaced(len(p.entries)), unplaced(len(p.entries))
	next := 0
	for i, id := range p.created {
		if id == nil {
			continue
		}
		j, ok := pos[*id]
		if !ok {
			continue
		}
		replaced[i], fill[i] = j, j
		if p.clientOrder {
			fill[i] = next
			next++
		}
	}
	return fill, replaced
}

// pendingEntry is stored entry i as a save keeps it, entryForPlan's view.
func (p *restoreSnapshot) pendingEntry(i int) SessionSetEntry {
	return entryForPlan(p.entries[i], p.records)
}

func unplaced(n int) []int {
	at := make([]int, n)
	for i := range at {
		at[i] = -1
	}
	return at
}

// remapLayout moves l's indices through at; a side at does not place within
// n becomes an empty pane.
func remapLayout(l SessionSetLayout, at []int, n int) SessionSetLayout {
	side := func(i *int) *int {
		if i == nil || *i < 0 || *i >= len(at) || at[*i] < 0 || at[*i] >= n {
			return nil
		}
		return new(at[*i])
	}
	l.Left, l.Right = side(l.Left), side(l.Right)
	return l
}

// dropDuplicateAliases clears an alias an earlier entry holds, which
// ParseSessionSet would refuse: a session opened before the restore may hold
// a stored entry's name.
func dropDuplicateAliases(entries []SessionSetEntry) {
	seen := make(map[string]struct{}, len(entries))
	for i := range entries {
		if a := entries[i].Alias; a != "" {
			if _, dup := seen[a]; dup {
				entries[i].Alias = ""
			}
			seen[a] = struct{}{}
		}
	}
}
