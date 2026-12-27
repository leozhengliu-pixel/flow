package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/coordination"

	"flow/api/internal/domain"
)

// IssueReadSnapshot owns the policy and SQL snapshot of a record-only issue
// read. The caller checks live authorization before delivering its result.
type IssueReadSnapshot struct {
	hold                issueHoldCost
	store               *SQLiteStore
	live, ctx           context.Context
	tx                  *sqlTx
	work                *ResourceRead
	policyScratch       *metadataWorkLease
	workspaceID, epoch  string
	currentDocumentOnly bool
	state               *issueSnapshotState
	provisional         *metadataLogicalSource
}

type issueRecordSQLSnapshotKey struct{}

// Keep the revision first observed by the request, even if a nested
// reader replaces workspaceRead or obtains a more recent stamp.
type issueReadBinding struct {
	reader    *sqlTx
	workspace string
	stamp     copyStamp
}

// The entire binding is part of the key. Replacing the reader or even
// just the revision in a nested context must miss the original observation.
type issueSnapshotEpochKey struct{ binding issueReadBinding }

type issueSnapshotStateKey struct{ binding issueReadBinding }

// The original reader owns this state. A retained context must miss once
// End or Close releases the transaction, even if the binding still matches.
type issueSnapshotState struct {
	tx                             *sqlTx
	open                           atomic.Bool
	mu                             sync.Mutex
	browserActor, browserTokenHash string
	user                           domain.User
	role                           string
	members                        []domain.TeamMember
	sessionCreated, sessionExpires string
	kept                           *keptDocument
	projectSource                  *metadataLogicalSource
	browserSource                  *metadataLogicalSource
}

// BindBrowserSession marks this snapshot as belonging to one ordinary active
// browser session (never a chat identity, application actor or API key).
func (r *IssueReadSnapshot) BindBrowserSession(userID, token string) {
	if r == nil || r.state == nil || !r.state.open.Load() || userID == "" || token == "" || isApplicationUserID(userID) {
		return
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.browserActor != "" {
		return
	}
	r.state.browserActor = userID
	r.state.browserTokenHash = tokenHash(token)
}

func (st *issueSnapshotState) matchesBrowserActor(userID string) bool {
	if userID == "" || isApplicationUserID(userID) {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.browserActor != "" && st.browserActor == userID && st.browserTokenHash != ""
}

func (st *issueSnapshotState) matchesBrowserToken(hash string) bool {
	if hash == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.browserActor != "" && st.browserTokenHash != "" && st.browserTokenHash == hash
}

// Store the complete team list before any projection limits it to a route.
// The snapshot binding already fixes the workspace and transaction.
func (st *issueSnapshotState) rememberPrincipal(user domain.User, role string, members []domain.TeamMember) {
	if st == nil || !user.Active || user.Deleted || user.App || !st.matchesBrowserActor(user.ID) {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.user, st.role, st.members = user, role, slices.Clone(members)
}

func (st *issueSnapshotState) principalFor(userID string) (domain.User, string, []domain.TeamMember, bool) {
	if st == nil || userID == "" {
		return domain.User{}, "", nil, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.open.Load() || st.user.ID != userID || st.browserActor != userID {
		return domain.User{}, "", nil, false
	}
	return st.user, st.role, slices.Clone(st.members), true
}

func (st *issueSnapshotState) rememberSession(hash, userID, created, expires string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.browserActor == userID && st.browserTokenHash == hash {
		st.sessionCreated, st.sessionExpires = created, expires
	}
}

func (st *issueSnapshotState) sessionFor(hash, userID string) (string, string, bool) {
	if st == nil {
		return "", "", false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.open.Load() || st.browserActor != userID || st.browserTokenHash != hash || st.sessionCreated == "" {
		return "", "", false
	}
	return st.sessionCreated, st.sessionExpires, true
}

func (b issueReadBinding) matches(s *SQLiteStore, held workspaceRead) bool {
	return b.reader != nil && b.reader.database == s.db && held.database == s.db &&
		b.reader == held.reader && b.workspace == held.workspace && b.stamp.workspaceID == held.metadata.Workspace.ID
}

func issueRecordSQLSnapshot(ctx context.Context) bool {
	_, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	return pinned
}

// WriteCollections describes storage needed by a request at snapshot open.
type WriteCollections struct {
	DocumentDetail, ProjectDetail     bool
	Documents, Projects, Cycles       bool
	documents                         sql.NullString
	inlineDocuments, projects, cycles int
	trash                             *sql.NullString
}

func (c WriteCollections) NeedsInstalledWrite() bool {
	return c.Documents && (c.documents.String != "array" || c.inlineDocuments != 0) || c.projects != 0 || c.cycles != 0
}

func (s *SQLiteStore) BeginIssueReadSnapshot(ctx context.Context, workspace string, requested ...*WriteCollections) (_ *IssueReadSnapshot, err error) {
	var fields *WriteCollections
	if len(requested) > 0 {
		fields = requested[0]
	}
	if !s.BoundedMetadataEnabled() || !s.RecordJournalReady() || workspace == "" {
		return nil, ErrBoundedMetadataCoverage
	}
	measure := collectColdGateMetrics()
	var started time.Time
	if measure {
		started = time.Now()
	}
	var cost issueOpenCost
	read := &IssueReadSnapshot{store: s, live: ctx, work: &ResourceRead{store: s}}
	opened := false
	defer func() {
		if !opened {
			read.Close()
			if measure {
				elapsed := time.Since(started)
				cost.finish(elapsed, "error")
				noteIssueReadSnapshot(ctx, false, true, elapsed)
			}
		}
	}()
	// Keep the base reservation separate from retained rows. Only sequential
	// policy checks may borrow it. Context() is also used by unrelated reads.
	scratch, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	read.work.release = append(read.work.release, release)
	read.policyScratch = scratch.Value(metadataWorkLeaseKey{}).(*metadataWorkLease)
	cost.mark(started)
	var candidate *keptDocument
	if fields != nil && fields.DocumentDetail {
		candidate = s.sampleDocument(workspace)
	}
	read.tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	cost.mark(started)
	read.hold.begin(started, &cost)
	snapshot := workspaceRead{database: s.db, workspace: workspace, reader: read.tx}
	pinned := context.WithValue(ctx, workspaceReadKey{}, snapshot)
	read.state = &issueSnapshotState{tx: read.tx}
	// Do not hold a generation while waiting for a connection. Once the
	// query starts, a swap must not retire the generation under the reader.
	var gaps *int
	if candidate != nil && !candidate.source.behind.Load() && candidate.source.Retain() == nil {
		read.provisional = candidate.source
		gaps = new(int)
	} else if fields == nil || fields.ProjectDetail {
		read.provisional, _ = s.retainMetadataLogicalSource(ctx, workspace)
		read.state.projectSource = read.provisional
	}
	stamp, epoch, err := s.readAccessStampForWrite(pinned, s.db, workspace, gaps, fields, nil)
	if err != nil {
		return nil, err
	}
	cost.mark(started)
	read.workspaceID, read.epoch = stamp.workspaceID, epoch
	var data domain.Bootstrap
	current := gaps != nil && *gaps == 0 && candidate.matches(ctx, read.tx, workspace, stamp, epoch)
	if current {
		data = issueAccessMetadata(candidate.policy)
		candidate.policy = data
		candidate.epoch = epoch
		read.state.kept, read.provisional = candidate, nil
		candidate.stop = context.AfterFunc(ctx, read.state.releaseDocument)
	} else {
		s.mu.RLock()
		resident, found := s.workspaces[workspace]
		installed, _, known := s.residentStamp(workspace)
		current = found && known && installed == stamp && resident.Workspace.ID == stamp.workspaceID
		if current {
			data = issueAccessMetadata(resident)
		}
		s.mu.RUnlock()
	}
	source := "resident"
	if !current {
		source = "logical"
		data, current, err = read.installedIssuePolicy(pinned, workspace, stamp)
		if err != nil {
			return nil, err
		}
	}
	cost.mark(started)
	if !current {
		source = "sql"
		// Read just resident policy at this transaction's revision. Bootstrap
		// and release-scoped queries have additional metadata dependencies.
		policy, _, _, readErr := s.readResidentWorkspacePolicy(pinned, read.tx, workspace, func(size uint64) error {
			return read.work.reserve(pinned, size)
		}, true, "teams", "teamSettings", "workspaceSettings")
		if readErr != nil {
			return nil, readErr
		}
		normalizeStoredMetadata(&policy)
		data = issueAccessMetadata(policy)
	}
	pinned = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: read.tx, metadata: data})
	binding := issueReadBinding{reader: read.tx, workspace: workspace, stamp: stamp}
	read.state.open.Store(true)
	pinned = context.WithValue(pinned, issueSnapshotStateKey{binding}, read.state)
	pinned = context.WithValue(pinned, issueSnapshotEpochKey{binding}, epoch)
	read.ctx = context.WithValue(pinned, issueRecordSQLSnapshotKey{}, binding)
	if measure {
		elapsed := time.Since(started)
		read.hold.opened(elapsed, source)
		cost.finish(elapsed, source)
		noteIssueReadSnapshot(ctx, current, false, elapsed)
	}
	opened = true
	return read, nil
}

// A project-only installation advances the logical source independently of
// the resident policy. Never certify a different projection with its stamp.
// Decode just the issue fields into the read's own work reservation.
func (r *IssueReadSnapshot) installedIssuePolicy(ctx context.Context, workspace string, stamp copyStamp) (domain.Bootstrap, bool, error) {
	held, err := r.store.retainInstalledResourcePolicy(ctx, workspace, stamp)
	if err != nil || held == nil {
		return domain.Bootstrap{}, false, err
	}
	defer held.Close()
	fields := []string{"workspace", "teams", "teamSettings", "workspaceSettings"}
	for _, name := range fields {
		i, _, ok := metadataLogicalField(name)
		if !ok || i >= len(held.source.fields) || held.source.fields[i].unavailable {
			return domain.Bootstrap{}, false, nil
		}
	}
	var policy domain.Bootstrap
	if err := portfolioReadFields(ctx, r.work, held.source, &policy, fields...); err != nil {
		return domain.Bootstrap{}, false, err
	}
	if policy.Workspace.ID != stamp.workspaceID || policy.Workspace.URLKey != workspace {
		return domain.Bootstrap{}, false, nil
	}
	return issueAccessMetadata(policy), true, nil
}

// PrepareBrowserSource pins one exact or advanced generation for the resource
// check and handler. The snapshot owns it until Close.
func (r *IssueReadSnapshot) PrepareBrowserSource(workspace string) error {
	stamp, _, ok := r.store.pinnedSnapshotStamp(r.ctx, r.tx, workspace)
	if !ok || r.tx == nil {
		return ErrPeerSnapshotRequired
	}
	r.work.deltaOnly = true
	if err := r.work.recoverSnapshotSource(r.ctx, r.tx, workspace, stamp, nil); err != nil {
		return err
	}
	r.state.browserSource = r.work.source
	return nil
}

func (r *IssueReadSnapshot) Context() context.Context { return r.ctx }

type searchViewerSnapshotKey struct{}

// SearchContext allows only searches to reuse membership data keyed by
// this transaction's authorization epoch. End and Validate still run
// before the request can deliver a result.
func (r *IssueReadSnapshot) SearchContext() context.Context {
	return context.WithValue(r.ctx, searchViewerSnapshotKey{}, r)
}

func (s *SQLiteStore) searchViewerEpoch(ctx context.Context, workspace, workspaceID string) string {
	read, _ := ctx.Value(searchViewerSnapshotKey{}).(*IssueReadSnapshot)
	if read == nil || read.store != s || read.tx == nil || read.workspaceID != workspaceID {
		return ""
	}
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if binding.reader != read.tx || binding.workspace != workspace || binding.stamp.workspaceID != workspaceID ||
		binding.stamp.revision < 0 || !binding.matches(s, held) {
		return ""
	}
	return read.epoch
}

// The member and account may be joined only when the original two
// statements already saw the same pinned, repeatable SQL snapshot.
func (s *SQLiteStore) pinnedIssueViewer(ctx context.Context, workspace, workspaceID string) bool {
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	return binding.workspace == workspace && binding.stamp.workspaceID == workspaceID &&
		binding.stamp.revision >= 0 && binding.matches(s, held) && (binding.reader.dialect == "sqlite" || binding.reader.repeatableRead)
}

func (s *SQLiteStore) pinnedSnapshotStamp(ctx context.Context, tx *sqlTx, workspace string) (copyStamp, string, bool) {
	binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	if !pinned || binding.workspace != workspace || !s.RecordJournalReady() {
		return copyStamp{}, "", false
	}
	state := s.pinnedSnapshotState(ctx, workspace, binding.stamp.workspaceID)
	if state == nil || tx != nil && state.tx != tx {
		return copyStamp{}, "", false
	}
	epoch, ok := ctx.Value(issueSnapshotEpochKey{binding}).(string)
	if !ok || epoch == "" {
		return copyStamp{}, "", false
	}
	return binding.stamp, epoch, true
}

func (s *SQLiteStore) pinnedSnapshotState(ctx context.Context, workspace, workspaceID string) *issueSnapshotState {
	if ctx.Err() != nil || !s.pinnedIssueViewer(ctx, workspace, workspaceID) {
		return nil
	}
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	state, _ := ctx.Value(issueSnapshotStateKey{binding}).(*issueSnapshotState)
	if state == nil || state.tx != binding.reader || !state.open.Load() || state.tx.context().Err() != nil {
		return nil
	}
	return state
}

// Coverage probes need their own SQL result even on a pinned transaction.
func (s *SQLiteStore) snapshotAccessStamp(ctx context.Context, tx *sqlTx, workspace string, gaps *int) (copyStamp, string, error) {
	if gaps == nil {
		if stamp, epoch, ok := s.pinnedSnapshotStamp(ctx, tx, workspace); ok {
			return stamp, epoch, nil
		}
	}
	if tx != nil {
		return s.readAccessStamp(ctx, tx, workspace, gaps)
	}
	return s.readAccessStamp(ctx, s.db, workspace, gaps)
}

// Authority binds a subsequent owned projection to this policy snapshot.
func (r *IssueReadSnapshot) Authority() (workspaceID, epoch string) {
	return r.workspaceID, r.epoch
}

// Issue reads served from a SQL snapshot, by route (load measurement): the
// rows always come from the snapshot; installed counts the reads whose
// access policy came from the installed copy (it was current), sql the ones
// that read the policy from the snapshot because the copy was behind.
type issueReadSnapshotStats struct {
	installed, sql, openErrors                       atomic.Int64
	installedOpenNanos, sqlOpenNanos, errorOpenNanos atomic.Int64
}

var issueReadSnapshotsByRoute sync.Map // route -> *issueReadSnapshotStats

func noteIssueReadSnapshot(ctx context.Context, installedPolicy, failed bool, elapsed time.Duration) {
	route := coordination.Route(ctx)
	value, ok := issueReadSnapshotsByRoute.Load(route)
	if !ok {
		value, _ = issueReadSnapshotsByRoute.LoadOrStore(route, new(issueReadSnapshotStats))
	}
	stats := value.(*issueReadSnapshotStats)
	switch {
	case failed:
		stats.openErrors.Add(1)
		stats.errorOpenNanos.Add(elapsed.Nanoseconds())
	case installedPolicy:
		stats.installedOpenNanos.Add(elapsed.Nanoseconds())
		stats.installed.Add(1)
	default:
		stats.sqlOpenNanos.Add(elapsed.Nanoseconds())
		stats.sql.Add(1)
	}
}

// IssueReadSnapshotCounterPrefix starts the issue snapshot read counters:
// "issueReadSnapshot <route> counter".
const IssueReadSnapshotCounterPrefix = "issueReadSnapshot "

func issueReadSnapshotCounters() map[string]int64 {
	result := map[string]int64{}
	issueReadSnapshotsByRoute.Range(func(key, value any) bool {
		stats := value.(*issueReadSnapshotStats)
		prefix := IssueReadSnapshotCounterPrefix + key.(string) + " "
		result[prefix+"installedPolicy"] = stats.installed.Load()
		result[prefix+"sqlPolicy"] = stats.sql.Load()
		result[prefix+"openErrors"] = stats.openErrors.Load()
		result[prefix+"installedOpenNanos"] = stats.installedOpenNanos.Load()
		result[prefix+"sqlOpenNanos"] = stats.sqlOpenNanos.Load()
		result[prefix+"errorOpenNanos"] = stats.errorOpenNanos.Load()
		return true
	})
	return result
}

func (r *IssueReadSnapshot) Close() {
	_ = r.closeTransaction()
	r.work.Close()
	r.policyScratch = nil
	r.state = nil
	r.ctx = nil
}

func (r *IssueReadSnapshot) End() (context.Context, error) {
	return r.live, r.closeTransaction()
}

func (r *IssueReadSnapshot) closeTransaction() error {
	if r.state != nil {
		r.state.open.Store(false)
		if k := r.state.kept; k != nil {
			if k.stop != nil {
				k.stop()
			}
			defer r.state.releaseDocument()
		}
	}
	// A failed or mismatched stamp read never published its candidate.
	if r.provisional != nil {
		defer r.provisional.Release()
		r.provisional = nil
	}
	// Return the connection before dropping the last reference to a spool
	// or checking the live epoch, including on single-connection stores.
	if r.tx == nil {
		return sql.ErrTxDone
	}
	err := r.tx.Rollback()
	r.hold.end()
	r.tx = nil
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

func (r *IssueReadSnapshot) InstalledAttempt(ctx context.Context) (*IssueReadSnapshot, error) {
	epoch, err := r.store.AuthzEpoch(ctx, r.workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAuthForbidden
	}
	return &IssueReadSnapshot{store: r.store, live: ctx, workspaceID: r.workspaceID, epoch: epoch}, err
}

func (r *IssueReadSnapshot) Validate() error {
	// Keep this live point read after the request's credential and policy
	// checks. A long snapshot in the main pool need not delay delivery.
	epoch, err := r.store.AuthzEpoch(r.store.db.withCriticalReads(r.live), r.workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err == nil && epoch != r.epoch {
		return ErrResourceAccessChanged
	}
	return err
}

// The sample owns no frames until Retain succeeds. Bounded installations
// replace whole policies. Clone only the matching policy, outside both locks.
type keptDocument struct {
	store  *SQLiteStore
	source *metadataLogicalSource
	policy domain.Bootstrap
	epoch  string
	stop   func() bool
}

func (s *SQLiteStore) sampleDocument(workspace string) *keptDocument {
	if s.RecordJournalCapture() != RecordJournalCaptureTriggers {
		return nil
	}
	r := s.metadataResidency
	if _, marked := r.unpublished.Load(workspace); marked {
		return nil
	}
	s.mu.RLock()
	r.mu.Lock()
	data, found := s.workspaces[workspace]
	source := r.logical[workspace]
	stamp, known := r.stamps[workspace]
	r.mu.Unlock()
	s.mu.RUnlock()
	if !found || !known || source == nil || stamp.revision < 0 || stamp.workspaceID == "" || stamp.workspaceID != data.Workspace.ID || data.Workspace.URLKey != workspace ||
		source.Stamp() != stamp || source.committedStamp() != stamp || source.behind.Load() {
		return nil
	}
	return &keptDocument{store: s, source: source, policy: data}
}

// Replacement keeps the old frames immutable. A behind mark, however,
// withdraws their claim to represent the entire revision.
func (k *keptDocument) matches(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, epoch string) bool {
	_, marked := k.store.metadataResidency.unpublished.Load(workspace)
	return !marked && ctx.Err() == nil && epoch != "" && tx.database == k.store.db &&
		(tx.dialect == "sqlite" || tx.repeatableRead) && k.store.RecordJournalCapture() == RecordJournalCaptureTriggers &&
		k.source.Stamp() == stamp && !k.source.behind.Load()
}

// Cancellation, End and Close can all reach this reference. The document
// owner has its own reference for delivery after the transaction ends.
func (st *issueSnapshotState) releaseDocument() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if k := st.kept; k != nil && k.source != nil {
		k.source.Release()
		k.source = nil
	}
}
