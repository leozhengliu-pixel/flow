package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"

	"golang.org/x/sync/singleflight"
)

type SQLiteStore struct {
	db      *sqlDatabase
	dialect string
	// mu guards the in-memory snapshots (workspaces, lastWorkspaceKey,
	// viewer). writeMu serializes workspace writers; changing a snapshot
	// requires both. Writers that edit the stored snapshot in place hold mu
	// for the whole write (lockWorkspaceWrites). Writers that work on a private
	// copy hold only writeMu while their transaction runs and take mu just to
	// install the result (installWorkspace), so readers never wait on a
	// database round trip.
	mu               sync.RWMutex
	writeMu          coldWriteMutex
	coldWrite        *coldFullWrite
	coldParent       *SQLiteStore
	pulseIndexes     pulseIndexCache
	issueGroupCounts issueGroupCountCache
	workspaces       map[string]domain.Bootstrap
	lastWorkspaceKey string
	// copyRevisions: the metadata revision each copy in workspaces is exact
	// at, when known (metadata_copy_revision.go). Guarded by mu.
	copyRevisions     map[string]copyRevision
	copyRevisionEpoch uint64
	copyReloads       singleflight.Group
	peerApplied       map[string]peerAppliedWorkspace // installed journal cursors; guarded by writeMu (record_peer_apply.go)
	// metadataDecodes keeps the legacy decode-call diagnostic. Scoped bounded
	// hydration does not count as a full workspace decode.
	metadataDecodes atomic.Int64
	// documentCanonicalRefused (tests only) refuses BeginDocumentRead's
	// canonical hydration, as an oversized or over-budget workspace row does.
	documentCanonicalRefused atomic.Bool
	// signInOff: see SetSignInOff.
	signInOff            atomic.Bool
	metadataResidency    *metadataResidency
	projectUpdateSources projectUpdateSourceShares // project_update_source_share.go
	logicalTestViews     []*metadataResidency
	viewer               domain.User
	// The sinks are read after every committed write; atomics keep that
	// read from queueing behind a writer holding mu.
	realtimeSink atomic.Pointer[func(string, domain.RealtimeEvent)]
	webhookSink  atomic.Pointer[func(string, domain.DomainEvent)]
	// chatSnapshotFlags caches, per workspace key, whether a connected chat
	// application needs event diffs (see chatSnapshotFlag).
	chatSnapshotFlags sync.Map
	accountSink       atomic.Pointer[func(string)]       // see SetAccountAccessSink
	agentReplies      atomic.Pointer[AgentReplyListener] // see SetAgentReplyListener
	agentRunExpiry    atomic.Pointer[agentRunExpiryCursor]
	agentRunWake      agentRunWaker // see AgentRunWake
	agentRunCancel    agentRunWaker // see AgentRunCancelWake
	coordinator       WorkspaceCoordinator
	// deletionMu serializes starting a workspace purge with canceling the
	// deletion (workspace_purge.go).
	deletionMu sync.Mutex
	// keyObjects moves objects named after a workspace's URL key on a
	// rename (workspace_rename.go).
	keyObjects      atomic.Pointer[WorkspaceKeyObjects]
	fixtureProfile  string
	fixturePassword string
	maxStateBytes   int
	testViewOwner   *SQLiteStore
	lifecycle       context.Context
	stopLifecycle   context.CancelFunc
	closeOnce       sync.Once
	closeErr        error
	// workerMu serializes worker registration with Close.
	workerMu         sync.Mutex
	workersClosed    bool
	workerShutdowns  []func() <-chan struct{}
	workers          sync.WaitGroup
	absentChecks     absentMarkChecks
	apiKeyUseMu      sync.Mutex
	apiKeyUseTimes   map[string]time.Time
	apiKeyUseQueue   chan credentialActivity[apiKeyUse]
	sessionTouches   chan credentialActivity[sessionTouch]
	sessionTouchKeys map[string]bool
	teamMembershipMu sync.Mutex
	// changeLogMinRows: see SetChangeLogMinRows.
	changeLogMinRows atomic.Int64
	// searchFoldPending: PostgreSQL search copies may still hold mixed case
	// while startup rebuilds them (search_content_fold.go).
	searchFoldPending atomic.Bool
	// startupCacheDrops lists workspaces whose metadata records a startup
	// data migration rewrote. The store opens before its coordinator is
	// attached, so their shared (Redis) metadata cache is dropped then.
	startupCacheDrops []string
	// startupLock opens the cross-process startup lock for this database
	// (nil backend: none needed); see WithStartupLock.
	startupLock        func(context.Context) (startupLockBackend, error)
	startupLockTimeout time.Duration
	// recordJournalCapture is server.database.recordJournalCapture
	// (record_capture_mode.go).
	recordJournalCapture string
}

// lockWorkspaceWrites serializes the caller with other writers and excludes
// readers until unlockWorkspaceWrites.
func (s *SQLiteStore) lockWorkspaceWrites() {
	s.writeMu.Lock()
	s.mu.Lock()
}

// lockWorkspaceWritesContext is lockWorkspaceWrites for ctx's writer class: a
// person's write waits only until its admission deadline (LockContext).
func (s *SQLiteStore) lockWorkspaceWritesContext(ctx context.Context) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	return nil
}

func (s *SQLiteStore) unlockWorkspaceWrites() {
	s.mu.Unlock()
	s.writeMu.Unlock()
}

// lockWorkspaceWritesTx is lockWorkspaceWrites for a writer whose SQL under
// the locks runs in one transaction: the transaction begins after the write
// lock and before the store lock. A read snapshot holds a database
// connection (SQLite has one) and may then wait for the store's read lock
// (ResolveAccess, a resource read); a writer that waited for a connection
// while holding the store lock deadlocked with it until a request timed out.
// The caller ends the transaction and calls unlockWorkspaceWrites.
func (s *SQLiteStore) lockWorkspaceWritesTx(ctx context.Context) (*sqlTx, error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		s.writeMu.Unlock()
		return nil, err
	}
	s.mu.Lock()
	return tx, nil
}

// storedWorkspace reads a workspace snapshot. Copy-on-write writers call it
// while holding writeMu, so the snapshot cannot change until they install
// their result.
// In bounded mode this is the exact installed core/policy borrow under the
// process resident cap. It never hydrates omitted records; each writer must
// declare its own complete inputs before treating those records as available.
func (s *SQLiteStore) storedWorkspace(workspaceKey string) (domain.Bootstrap, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, ok := s.workspaces[workspaceKey]
	return data, ok
}

// installWorkspace publishes a copy-on-write writer's committed snapshot,
// whose metadata revision is not known (installWrittenWorkspace records it).
// The caller holds writeMu.
func (s *SQLiteStore) installWorkspace(workspaceKey string, data domain.Bootstrap, last bool) {
	s.mu.Lock()
	s.setWorkspaceLocked(workspaceKey, data)
	if last {
		s.lastWorkspaceKey = workspaceKey
	}
	s.mu.Unlock()
}

// WorkspaceKeys returns a stable snapshot for background workers. Callers do
// not hold the store mutex while processing a workspace.
func (s *SQLiteStore) WorkspaceKeys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.workspaces))
	for key := range s.workspaces {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

type WorkspaceCoordinator interface {
	WithWorkspaceLock(context.Context, string, func() error) error
}

// Each attempt takes the workspace lock, reads fresh rows and finishes its
// transaction before backoff. The caller publishes only the final event.
func (s *SQLiteStore) workspaceMutationAttempts(ctx context.Context, key string, apply func(context.Context) error) error {
	attempt := func(ctx context.Context) error {
		return s.workspaceMutationAttempt(ctx, key, apply)
	}
	return s.recordMutationAttempts(ctx, attempt)
}

func (s *SQLiteStore) recordMutationAttempts(ctx context.Context, attempt func(context.Context) error) error {
	if s.coldWrite != nil {
		// The caller owns the cold slot for the lifetime of the facade.
		// Allow one immediate retry while it is borrowed.
		return mutationAttemptsWithBackoff(ctx, 2, attempt, nil, func(ctx context.Context, _ int) error { return ctx.Err() })
	}
	return mutationAttempts(ctx, fullMutationAttempts, attempt, nil)
}

func (s *SQLiteStore) workspaceMutationAttempt(ctx context.Context, key string, apply func(context.Context) error) error {
	if s.coordinator != nil {
		return s.withWorkspaceWriteLock(ctx, key, func() error { return apply(ctx) })
	}
	return apply(ctx)
}

// A coordinator can report an unlock error after the write succeeded.
// Preserve that distinction for callers that own files used by the write.
func (s *SQLiteStore) withWorkspaceWriteLock(ctx context.Context, key string, write func() error) error {
	completed := false
	err := s.coordinator.WithWorkspaceLock(ctx, key, func() error {
		err := write()
		completed = err == nil
		return err
	})
	if completed {
		return afterCommitError(err)
	}
	return err
}

func OpenSQLite(path string) (*SQLiteStore, error) {
	return OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: path, MaxOpenConns: 1})
}

// OpenSQLiteTestFixture is reserved for automated tests. Production callers
// must use OpenSQLite or OpenDatabase so a fresh installation remains empty.
func OpenSQLiteTestFixture(path string) (*SQLiteStore, error) {
	return OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", MaxOpenConns: 1})
}

func (s *SQLiteStore) workerOwner() *SQLiteStore {
	if s.coldParent != nil {
		return s.coldParent.workerOwner()
	}
	if s.testViewOwner != nil {
		return s.testViewOwner.workerOwner()
	}
	return s
}

func (s *SQLiteStore) WorkerContext() context.Context {
	ctx := s.workerOwner().lifecycle
	if ctx == nil {
		ctx = context.Background()
	}
	if s.metadataResidency != nil {
		// Background work runs COLD per operation (WithColdWork).
		ctx = WithColdWork(ctx, "worker")
	}
	return telemetry.WithWork(ctx, telemetry.WorkBackground)
}

// publishNotificationSignals sends notification.created for notifications a
// committed transaction created. The paged realtime filter delivers it only
// to the recipient (it resolves the record for the connected viewer).
func (s *SQLiteStore) publishNotificationSignals(signals []notificationSignal) {
	sink := s.realtime()
	if sink == nil {
		return
	}
	// Content records are written in map order; publish in a stable order.
	signals = slices.Clone(signals)
	slices.SortFunc(signals, func(a, b notificationSignal) int {
		return strings.Compare(a.workspace+"\x00"+a.id, b.workspace+"\x00"+b.id)
	})
	signals = slices.CompactFunc(signals, func(a, b notificationSignal) bool { return a.workspace == b.workspace && a.id == b.id })
	now := time.Now().UTC()
	for index, signal := range signals {
		payload, _ := json.Marshal(map[string]string{"id": signal.id, "recipientId": signal.recipient})
		sink(signal.workspace, domain.RealtimeEvent{ID: fmt.Sprintf("evt_notification_%s_%d", idgen.Stamp(), index), Type: "notification.created", AggregateID: signal.id, Payload: payload, CreatedAt: now})
	}
}

func (s *SQLiteStore) SetRealtimeSink(sink func(string, domain.RealtimeEvent)) {
	if sink == nil {
		s.realtimeSink.Store(nil)
		return
	}
	s.realtimeSink.Store(&sink)
}

func (s *SQLiteStore) SetWebhookSink(sink func(string, domain.DomainEvent)) {
	if sink == nil {
		s.webhookSink.Store(nil)
		return
	}
	s.webhookSink.Store(&sink)
}

func (s *SQLiteStore) webhookConfigured() bool {
	return s.webhookSink.Load() != nil
}

func (s *SQLiteStore) webhookNeeded(ctx context.Context, workspaceKey string) bool {
	needed := func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		data, ok := s.workspaces[workspaceKey]
		if !ok {
			return false
		}
		for _, webhook := range data.Webhooks {
			if webhook.Enabled && strings.TrimSpace(webhook.URL) != "" {
				return true
			}
		}
		// Event loops and chat subscriptions need the changed fields too.
		for _, loop := range data.Loops {
			if loop.Enabled && loop.Status != "draft" && loop.TriggerType != "" && loop.TriggerType != "schedule" {
				return true
			}
		}
		for _, connection := range data.IntegrationConnections {
			if (connection.Provider == "feishu" || connection.Provider == "lark") && connection.Status == "connected" {
				return true
			}
		}
		return false
	}()
	if needed || s.labelAutomationLoopsNeedWebhook(ctx, workspaceKey) {
		return true
	}
	// A setup interrupted before display metadata sync must not lose diffs,
	// so the authoritative application records are consulted too, through a
	// flag kept current by the chat integration writes.
	return s.chatSnapshotFlag(ctx, workspaceKey)
}

func (s *SQLiteStore) webhook() func(string, domain.DomainEvent) {
	if sink := s.webhookSink.Load(); sink != nil {
		return *sink
	}
	return nil
}

func (s *SQLiteStore) realtime() func(string, domain.RealtimeEvent) {
	if sink := s.realtimeSink.Load(); sink != nil {
		return *sink
	}
	return nil
}

func (s *SQLiteStore) SetWorkspaceCoordinator(coordinator WorkspaceCoordinator) {
	s.mu.Lock()
	s.coordinator = coordinator
	if s.dialect == "sqlite" && s.db != nil {
		s.db.sqliteCoordinated.Store(coordinator != nil)
	}
	drops := s.startupCacheDrops
	if coordinator != nil {
		s.startupCacheDrops = nil
	}
	s.mu.Unlock()
	if coordinator == nil {
		return
	}
	// A cache filled before this instance's startup migrations still holds
	// the records they replaced; a reload must read the database instead.
	for _, workspace := range drops {
		s.dropMetadataCache(context.Background(), workspace)
	}
}

// ReloadWorkspace replaces this instance's copy with the stored one. It
// normally prepares the replacement before taking writeMu and validates its
// revision before installing it. An unchanged revision needs no decode.
func (s *SQLiteStore) ReloadWorkspace(ctx context.Context, workspaceKey string) error {
	if s.metadataResidency == nil {
		return ErrBoundedMetadataCoverage
	}
	if err := s.repairJournalBeforeReload(ctx, workspaceKey); err != nil {
		return err
	}
	// Keep the same build slot through recovery. Otherwise another reload
	// can prepare the same revision before the fallback installs it.
	peer := s.metadataResidency.requireCoverage && PeerInstall(ctx)
	var deltaErr error
	inSlot := s.metadataResidency.requireCoverage && !coldIncrementalDisabled.Load() &&
		ctx.Value(coldReloadFullKey{}) == nil && ctx.Value(refreshWithoutWaitKey{}) == nil
	if inSlot {
		trace := workspaceReloadTrace(ctx)
		var queued time.Time
		if trace != nil {
			queued = time.Now()
		}
		role := "reload"
		if peer {
			role = "peer"
		}
		var unlock func()
		var err error
		ctx, unlock, err = s.metadataResidency.reloadBuilds.acquireReload(ctx, workspaceKey, role)
		if trace != nil {
			// Count abandoned waits too. Neither delta nor full timing
			// includes the wait behind a different publisher.
			trace.BuildWait += time.Since(queued)
		}
		if err != nil {
			return err
		}
		defer unlock()
		deltaErr = s.reloadPublicationInSlot(ctx, workspaceKey, false, peer)
	} else {
		deltaErr = s.reloadPublication(ctx, workspaceKey, false)
	}
	if deltaErr == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(settlingWriteKey{}) != nil && MetadataWorkContended(deltaErr) {
		return deltaErr
	}
	if s.metadataResidency.requireCoverage {
		// Keep the third attempt in the build slot. Ordinary refreshes keep
		// their install policy and cannot retain a raced peer prefix.
		if errors.Is(deltaErr, errResidentReloadRace) {
			if !peer && ctx.Value(refreshWithoutWaitKey{}) == nil {
				err := s.tryReloadKnownPublication(ctx, workspaceKey, false)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, errResidentReloadRace) {
					if trace := workspaceReloadTrace(ctx); trace != nil {
						trace.DeltaRaces++
					}
				} else if !errors.Is(err, errMutationCopyStale) && !errors.Is(err, errColdPublishInexact) && !errors.Is(err, errColdJournalChanged) {
					return err
				}
			}
		} else {
			if trace := workspaceReloadTrace(ctx); trace != nil {
				switch {
				case errors.Is(deltaErr, errMutationCopyStale):
					trace.Fallback = "stale"
				case errors.Is(deltaErr, errColdJournalChanged):
					// A journal reset also wraps errColdPublishInexact.
					trace.Fallback = "generation"
				case errors.Is(deltaErr, errColdPublishInexact):
					trace.Fallback = "inexact"
				case errors.Is(deltaErr, ErrMetadataWorkBudget):
					trace.Fallback = "work"
				case errors.Is(deltaErr, ErrRecordJournalCoverage):
					trace.Fallback = "coverage"
				default:
					trace.Fallback = "other"
				}
			}
			for attempt := range 3 {
				if attempt == 2 && peer {
					ctx = s.withLastPeerBuild(ctx, workspaceKey, true)
				}
				handled, err := s.reloadResidentWorkspaceOptimistic(ctx, workspaceKey)
				if !handled {
					return ErrBoundedMetadataCoverage
				}
				if !errors.Is(err, errResidentReloadRace) {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if peer {
			return errResidentReloadRace
		}
		return errors.Join(ErrDatabaseWriteBusy, ErrConcurrentWrite, errResidentReloadRace)
	}
	// Partial views do not have the coverage evidence for optimistic
	// publication. Only the owning store can establish that evidence.
	started := time.Now()
	// The sampled stamp identifies the queued install, while the reload reads SQL under the lock.
	lock := s.writeMu.LockContext
	if stamp, err := readMetadataStamp(ctx, s.db, workspaceKey); err == nil {
		lock = func(ctx context.Context) error {
			return s.writeMu.LockInstall(ctx, reloadInstallKey{workspaceKey, stamp})
		}
	}
	if err := lock(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	trace := workspaceReloadTrace(ctx)
	if trace == nil {
		return s.reloadResidentWorkspace(ctx, workspaceKey)
	}
	trace.InstallWait += time.Since(started)
	started = time.Now()
	err := s.reloadResidentWorkspace(ctx, workspaceKey)
	trace.LockedReload += time.Since(started)
	return err
}

// ReloadAllWorkspaces prepares a complete catalog without the write lock.
// Install only if the local store remained unchanged through the SQL scan.
func (s *SQLiteStore) ReloadAllWorkspaces(ctx context.Context) error {
	if s.metadataResidency == nil || s.writeMu.shared != nil {
		return ErrBoundedMetadataCoverage
	}
	reload := func() error {
		ctx, unlock, err := s.metadataResidency.reloadBuilds.acquireReload(ctx, "\x00catalog", "catalog")
		if err != nil {
			return err
		}
		defer unlock()
		for range 3 {
			err := s.loadResidentWorkspaces(ctx, s.writeMu.LockContext)
			if ctx.Err() != nil && err != nil {
				return ctx.Err()
			}
			if !errors.Is(err, errResidentReloadRace) {
				return err
			}
		}
		return errors.Join(ErrDatabaseWriteBusy, ErrConcurrentWrite, errResidentReloadRace)
	}
	err := reload()
	if !errors.Is(err, ErrBoundedMetadataCoverage) || s.startupLock == nil {
		return err
	}
	// A legacy peer can create a workspace without catalog checkpoints.
	// Repair it outside the read snapshot and write lock, with the row drift
	// a writer outside the journal can leave (#333).
	if err := s.WithStartupLock(ctx, "metadata reload repair", func(ctx context.Context) error {
		if err := s.requireStartupMetadata(ctx); err != nil {
			return err
		}
		_, err := s.repairAdmissionDrift(ctx, 1)
		return err
	}); err != nil {
		return err
	}
	return reload()
}

func (s *SQLiteStore) loadWorkspaceState(ctx context.Context, workspaceKey string) (domain.Bootstrap, error) {
	data, _, err := s.loadWorkspaceStamped(ctx, workspaceKey)
	return data, err
}

// loadWorkspaceStamped decodes the stored workspace metadata and reads, in
// the same snapshot, the metadata revision the result is exact at.
func (s *SQLiteStore) loadWorkspaceStamped(ctx context.Context, workspaceKey string) (_ domain.Bootstrap, _ copyStamp, err error) {
	if s.metadataResidency != nil {
		return domain.Bootstrap{}, copyStamp{}, fmt.Errorf("%w: full workspace load %q", ErrBoundedMetadataCoverage, workspaceKey)
	}
	// This result can replace the canonical cache. A request's callback/read
	// selection must never turn it into a partial workspace snapshot.
	if _, scoped := ctx.Value(metadataRecordScopeKey{}).(MetadataRecordScope); scoped {
		ctx = context.WithValue(ctx, metadataRecordScopeKey{}, nil)
	}
	defer func() {
		// database/sql may roll this snapshot back before the reader learns
		// its context ended. A live context still gets ErrTxDone.
		if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	var stamp copyStamp
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Bootstrap{}, stamp, err
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT `+metadataStampColumns+`,data FROM workspace_states WHERE workspace_key=?`, workspaceKey, cacheKindMetadata, workspaceKey).Scan(&stamp.workspaceID, &stamp.revision, &raw); err != nil {
		return domain.Bootstrap{}, stamp, err
	}
	if len(raw) > s.maxStateBytes {
		return domain.Bootstrap{}, stamp, fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	data, err := s.decodeWorkspaceMetadata(ctx, workspaceKey, raw, tx)
	if err != nil {
		return domain.Bootstrap{}, stamp, err
	}
	normalizeStoredMetadata(&data)
	if err := tx.Commit(); err != nil {
		return data, stamp, err
	}
	domain.RebuildTeamDirectory(&data)
	return data, stamp, nil
}

func (s *SQLiteStore) migrate(ctx context.Context) error {
	if err := s.ensurePostgresUTF8Decoder(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name VARCHAR(191) NOT NULL, applied_at VARCHAR(40) NOT NULL)`); err != nil {
		return fmt.Errorf("create schema migrations table: %w", err)
	}
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read schema migrations: %w", err)
	}
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			rows.Close()
			return fmt.Errorf("scan schema migration: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close schema migration rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read schema migration rows: %w", err)
	}
	fresh := len(applied) == 0
	migrations := []struct {
		version int
		name    string
		apply   func(context.Context) error
	}{
		{version: 1, name: "base schema", apply: func(ctx context.Context) error { return s.applyMigrationStatements(ctx, databaseMigrations(s.dialect)) }},
		{version: 2, name: "nullable external identity email", apply: s.makeAuthEmailNullable},
		{version: 3, name: "domain event previous values", apply: s.addDomainEventPreviousValues},
		{version: 4, name: "session authentication policy context", apply: s.createSessionSecuritySchema},
		{version: 5, name: "encrypted connector credentials", apply: s.createConnectorSecretsSchema},
		{version: 6, name: "team membership role index", apply: s.createTeamMembershipRoleIndex},
		{version: 7, name: "team membership origin", apply: s.addTeamMembershipOrigin},
		{version: 8, name: "workspace departures", apply: s.createWorkspaceDeparturesSchema},
		{version: 9, name: "domain event workspace", apply: s.addDomainEventWorkspace},
		{version: 10, name: "workspace change log", apply: s.addChangeLog},
		{version: 11, name: "members' code host accounts", apply: s.createCodeHostAccountsSchema},
		{version: 12, name: "code host account refresh lease", apply: s.addCodeHostAccountRefreshLease},
		{version: 13, name: "review import state", apply: s.createReviewImportSchema},
		{version: 14, name: "members' personal connections", apply: s.createPersonalConnectionsSchema},
		{version: 15, name: "chat integrations and notification cursors", apply: func(ctx context.Context) error {
			if err := s.EnsureChatIntegrationsSchema(ctx); err != nil {
				return err
			}
			if err := s.createChatDomainCursorSchema(ctx); err != nil {
				return err
			}
			return s.createChatMutationReceiptsSchema(ctx)
		}},
		{version: 16, name: "large event and identity values", apply: s.widenLargeValueColumns},
		{version: 17, name: "wider issue attribute fields", apply: s.widenKeyColumns},
		{version: 18, name: "agent run tool calls, states and activities", apply: s.createAgentRunStateSchema},
		{version: 19, name: "change log numbering after commit and cache revisions", apply: func(ctx context.Context) error {
			if err := s.createEventSequencingSchema(ctx); err != nil {
				return err
			}
			return s.createCacheRevisionSchema(ctx)
		}},
		{version: 20, name: "chat binding project sets", apply: s.migrateChatBindingProjectSets},
		{version: 21, name: "chat initiative bindings and message threads", apply: func(ctx context.Context) error {
			if err := s.createChatInitiativeBindingSchema(ctx); err != nil {
				return err
			}
			return s.createChatThreadSchema(ctx)
		}},
		{version: 22, name: "chat intake requests", apply: s.createChatIntakeRequestSchema},
		{version: 23, name: "chat reply thread leases", apply: s.createChatReplyLeaseSchema},
		{version: 24, name: "personal data exports and account erasure", apply: s.createPersonalDataSchema},
		{version: boundedMetadataStagingSchemaVersion, name: "transactional bounded metadata write staging", apply: s.createBoundedMetadataStagingSchema},
		{version: boundedMetadataStagingChunksSchemaVersion, name: "bounded metadata write staging chunks", apply: s.createBoundedMetadataStagingChunksSchema},
		{version: 32, name: "versioned issue mutation receipts", apply: s.addIssueMutationReceiptVersion},
		// The release that installed migration 38 understands packed bodies.
		// Record that history before this binary can install 38 itself.
		{version: documentCheckpointRolloutSchemaVersion, name: "document checkpoint writer rollout", apply: func(ctx context.Context) error {
			return s.createDocumentCheckpointRollout(ctx, fresh, applied[documentCheckpointRetrySchemaVersion])
		}},
		{version: documentCheckpointSchemaVersion, name: "durable document checkpoints", apply: s.createDocumentCheckpointSchema},
		{version: documentCheckpointRetrySchemaVersion, name: "document checkpoint retry deadlines", apply: s.addDocumentCheckpointRetryAt},
		{version: 40, name: "directory membership indexes", apply: s.createDirectoryMembershipIndexes},
		{version: documentBodyDeltaSchemaVersion, name: "document body delta receipts", apply: s.createDocumentBodyDeltaSchema},
		{version: postCommitSchemaVersion, name: "durable post-commit work", apply: s.createPostCommitSchema},
		{version: 44, name: "webhook public team routing", apply: s.addWebhookPublicTeamRouting},
		{version: issueLabelTombstoneSchemaVersion, name: "issue label tombstones", apply: s.createIssueLabelTombstoneSchema},
		{version: 54, name: "domain event aggregate field", apply: s.addDomainEventAggregateField},
		{version: 55, name: "project progress journal coverage", apply: s.createProjectProgressCoverage},
		// Versions from 1000 up are data migrations (runDataMigrations),
		// which run after the workspaces are loaded.
	}
	ran := []string{}
	defer func() {
		if len(ran) > 0 {
			slog.Info("applied database migrations", "driver", s.dialect, "migrations", strings.Join(ran, ", "))
		}
	}()
	for _, migration := range migrations {
		// applied was read under the startup lock, so a server that waited
		// for another one skips what that server already applied.
		if applied[migration.version] {
			continue
		}
		if err := migration.apply(ctx); err != nil {
			return fmt.Errorf("database migration %d (%s): %w", migration.version, migration.name, err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`, migration.version, migration.name, formatStoredTime(time.Now())); err != nil {
			return fmt.Errorf("record database migration %d: %w", migration.version, err)
		}
		ran = append(ran, fmt.Sprintf("%d (%s)", migration.version, migration.name))
	}
	s.dropLegacyIssueFirstLiveLabelView(ctx)
	return nil
}

func (s *SQLiteStore) createTeamMembershipRoleIndex(ctx context.Context) error {
	prefix := "CREATE INDEX IF NOT EXISTS "
	if s.dialect == "mysql" {
		prefix = "CREATE INDEX "
	}
	return s.applyMigrationStatements(ctx, []string{prefix + "team_memberships_role_idx ON team_memberships(workspace_id,team_id,role)"})
}

func (s *SQLiteStore) createDirectoryMembershipIndexes(ctx context.Context) error {
	if s.dialect == "mysql" {
		// The cursor uses byte order. A typed column keeps the full utf8mb4
		// key indexable; a binary cast of this width yields a BLOB in MySQL.
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE workspace_memberships ADD COLUMN directory_user_id VARBINARY(764) GENERATED ALWAYS AS (CAST(user_id AS BINARY)) VIRTUAL`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
		return s.applyMigrationStatements(ctx, []string{
			"CREATE INDEX workspace_memberships_directory_idx ON workspace_memberships(workspace_id,joined_at,directory_user_id)",
			"CREATE INDEX team_memberships_viewer_idx ON team_memberships(workspace_id,user_id,team_id)",
		})
	}
	order := directoryUserIDOrder(s.dialect, "")
	return s.applyMigrationStatements(ctx, []string{
		"CREATE INDEX IF NOT EXISTS workspace_memberships_directory_idx ON workspace_memberships(workspace_id,joined_at," + order + ")",
		"CREATE INDEX IF NOT EXISTS team_memberships_viewer_idx ON team_memberships(workspace_id,user_id,team_id)",
	})
}

func (s *SQLiteStore) addDomainEventPreviousValues(ctx context.Context) error {
	// A document's pre-edit body does not fit MySQL TEXT (64 KiB); see
	// largeValueColumns.
	textType := "TEXT"
	if s.dialect == "mysql" {
		textType = "LONGTEXT"
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE domain_events ADD COLUMN previous_values `+textType)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

// addDomainEventWorkspace records which workspace wrote each event, so event
// reads can be scoped to one workspace. Aggregate IDs alone are not unique
// across workspaces (each workspace numbers its issues from issue_1). Events
// written before this column existed keep a NULL workspace and are not served.
func (s *SQLiteStore) addDomainEventWorkspace(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `ALTER TABLE domain_events ADD COLUMN workspace_id VARCHAR(191)`)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

func (s *SQLiteStore) applyMigrationStatements(ctx context.Context, statements []string) error {
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			message := strings.ToLower(err.Error())
			if s.dialect == "mysql" && (strings.Contains(message, "duplicate key name") || strings.Contains(message, "already exists")) {
				continue
			}
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) makeAuthEmailNullable(ctx context.Context) error {
	switch s.dialect {
	case "postgres":
		_, err := s.db.ExecContext(ctx, `ALTER TABLE auth_users ALTER COLUMN email DROP NOT NULL`)
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "does not exist") && !strings.Contains(strings.ToLower(err.Error()), "already allows null") {
			return err
		}
		return nil
	case "mysql":
		_, err := s.db.ExecContext(ctx, `ALTER TABLE auth_users MODIFY COLUMN email VARCHAR(320) NULL`)
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return err
		}
		return nil
	case "sqlite":
		rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(auth_users)`)
		if err != nil {
			return err
		}
		notNull := false
		for rows.Next() {
			var cid int
			var name, columnType string
			var required, primaryKey int
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &columnType, &required, &defaultValue, &primaryKey); err != nil {
				return err
			}
			if name == "email" {
				notNull = required == 1
			}
		}
		rowErr := rows.Err()
		rows.Close()
		if rowErr != nil {
			return rowErr
		}
		if !notNull {
			return nil
		}
		_, err = s.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF`)
		if err != nil {
			return err
		}
		defer s.db.ExecContext(ctx, `PRAGMA foreign_keys=ON`)
		statements := []string{
			`CREATE TABLE auth_users_new (id TEXT PRIMARY KEY, email TEXT UNIQUE, name VARCHAR(320) NOT NULL, display_name VARCHAR(320) NOT NULL, avatar_url VARCHAR(2048) NOT NULL DEFAULT '', password_hash VARCHAR(255) NOT NULL, email_verified_at VARCHAR(40), active INTEGER NOT NULL DEFAULT 1, created_at VARCHAR(40) NOT NULL, updated_at VARCHAR(40) NOT NULL)`,
			`INSERT INTO auth_users_new(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) SELECT id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at FROM auth_users`,
			`DROP TABLE auth_users`,
			`ALTER TABLE auth_users_new RENAME TO auth_users`,
		}
		for _, statement := range statements {
			if _, err := s.db.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SQLiteStore) loadMigrationWorkspaceImages(ctx context.Context) error {
	s.workspaces = map[string]domain.Bootstrap{}
	s.copyRevisions = nil
	historyChanged := map[string]bool{}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT workspace_key,data,workspace_id,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r WHERE r.workspace_key=workspace_states.workspace_key AND r.kind=?) FROM workspace_states ORDER BY updated_at ASC`, cacheKindMetadata)
	if err != nil {
		return err
	}
	type storedWorkspace struct {
		key   string
		raw   []byte
		stamp copyStamp
	}
	stored := []storedWorkspace{}
	for rows.Next() {
		var key string
		var raw []byte
		var stamp copyStamp
		if err := rows.Scan(&key, &raw, &stamp.workspaceID, &stamp.revision); err != nil {
			rows.Close()
			return err
		}
		if len(raw) > s.maxStateBytes {
			rows.Close()
			return fmt.Errorf("workspace %q state exceeds %d bytes", key, s.maxStateBytes)
		}
		stored = append(stored, storedWorkspace{key, raw, stamp})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range stored {
		key := item.key
		data, err := s.decodeWorkspaceMetadata(ctx, key, item.raw, tx)
		if err != nil {
			return err
		}
		externalIssues := data.Issues == nil
		normalizeStoredMetadata(&data)
		if !externalIssues {
			// Legacy inline issue migration keeps its original history format.
			historyChanged[key] = refreshProjectProgressHistories(&data, time.Now().UTC())
		}
		domain.RebuildTeamDirectory(&data)
		s.workspaces[key] = data
		if !historyChanged[key] {
			s.setCopyRevisionLocked(key, item.stamp)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(s.workspaces) > 0 {
		var viewerRaw []byte
		_ = s.db.QueryRowContext(ctx, `SELECT last_workspace_key,viewer FROM account_state WHERE id = 1`).Scan(&s.lastWorkspaceKey, &viewerRaw)
		_ = json.Unmarshal(viewerRaw, &s.viewer)
		if _, ok := s.workspaces[s.lastWorkspaceKey]; !ok {
			s.lastWorkspaceKey = firstWorkspaceKey(s.workspaces)
		}
		if s.viewer.ID == "" {
			s.viewer = s.workspaces[s.lastWorkspaceKey].Viewer
		}
		for key, data := range s.workspaces {
			if historyChanged[key] {
				if err := s.persistWorkspace(ctx, key, data, nil); err != nil {
					return err
				}
				OmitBootstrapProjectProgress(&data)
				s.workspaces[key] = data
			}
		}
		return nil
	}

	var raw []byte
	err = s.db.QueryRowContext(ctx, `SELECT data FROM workspace_state WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if strings.EqualFold(s.fixtureProfile, "test") {
			data := localSQLiteFixture()
			normalize(&data)
			refreshProjectProgressHistories(&data, time.Now().UTC(), s.db.projectProgressCompaction)
			domain.RebuildTeamDirectory(&data)
			s.setWorkspaceLocked(data.Workspace.URLKey, data)
			s.lastWorkspaceKey = data.Workspace.URLKey
			s.viewer = data.Viewer
			return s.persistWorkspace(ctx, data.Workspace.URLKey, data, nil)
		}
		s.viewer = bootstrapViewer()
		s.lastWorkspaceKey = ""
		return nil
	}
	if err != nil {
		return err
	}
	var data domain.Bootstrap
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	normalize(&data)
	refreshProjectProgressHistories(&data, time.Now().UTC())
	domain.RebuildTeamDirectory(&data)
	s.setWorkspaceLocked(data.Workspace.URLKey, data)
	s.lastWorkspaceKey = data.Workspace.URLKey
	s.viewer = data.Viewer
	return s.persistWorkspace(ctx, data.Workspace.URLKey, data, nil)
}

func bootstrapViewer() domain.User {
	return domain.User{ID: "usr_local", Name: "Flow user", DisplayName: "Flow user", Active: true, EmailVerified: true}
}

func legacyReleaseStageStatus(stage string) string {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "in progress":
		return "inProgress"
	case "released":
		return "released"
	case "canceled", "cancelled":
		return "canceled"
	default:
		return "planned"
	}
}

func legacyReleaseSlug(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, value), "-")
}

func normalizeDocumentPermissions(document *domain.Document) {
	if document.Permissions == nil {
		document.Permissions = []domain.DocumentPermission{}
	}
	if document.Creator.ID != "" && !slices.ContainsFunc(document.Permissions, func(permission domain.DocumentPermission) bool {
		return permission.SubjectType == "user" && permission.SubjectID == document.Creator.ID
	}) {
		now := document.CreatedAt
		if now.IsZero() {
			now = time.Now().UTC()
		}
		document.Permissions = append(document.Permissions, domain.DocumentPermission{ID: "document_permission_" + document.Creator.ID, DocumentID: document.ID, SubjectType: "user", SubjectID: document.Creator.ID, Role: "owner", CreatedAt: now, UpdatedAt: now})
	}
}

func normalize(data *domain.Bootstrap) {
	for projectIndex := range data.Projects {
		for resourceIndex := range data.Projects[projectIndex].Resources {
			if data.Projects[projectIndex].Resources[resourceIndex].PinnedTeamIDs == nil {
				data.Projects[projectIndex].Resources[resourceIndex].PinnedTeamIDs = []string{}
			}
		}
	}
	for index := range data.States {
		if data.States[index].TeamID == "" && data.States[index].ID == "state_backlog" {
			data.States[index].Default = true
		}
		if data.States[index].TeamID == "" && data.States[index].ID == "state_duplicate" {
			data.States[index].Reserved = true
		}
		// Workspace workflow statuses are editable: only fill a missing colour and move
		// the old built-in defaults to the reference app's current defaults.
		if data.States[index].TeamID == "" {
			if fallback, ok := canonicalWorkflowStateColors[data.States[index].ID]; ok {
				color := data.States[index].Color
				if color == "" || isLegacyDefaultColor(color, fallback.legacy) {
					data.States[index].Color = fallback.color
				}
			}
		}
	}
	if data.Settings == nil {
		data.Settings = map[string]any{}
	}
	if data.UserSettings == nil {
		data.UserSettings = map[string]domain.UserSettings{}
	}
	for _, user := range data.Users {
		if _, ok := data.UserSettings[user.ID]; !ok {
			data.UserSettings[user.ID] = defaultUserSettings(user.ID)
		}
	}
	for userID, settings := range data.UserSettings {
		// An unset personal schedule follows the workspace default. (Older
		// builds stored "never" here, which silently opted everyone out.)
		if settings.PulseSchedule == "" {
			settings.PulseSchedule = "default"
			data.UserSettings[userID] = settings
		}
		if settings.PersonalSettingsVersion < 1 {
			settings.PersonalSettingsVersion = 1
			settings.CodeReviewsEnabled = true
			settings.MergeStrategy = "Squash and merge"
			settings.CodeTheme = "Flow Light"
			settings.CodeFont = "12px, Regular, Default"
			settings.ReviewCommentsFilter = "Exclude Bots"
			settings.ReviewRequests = true
			settings.GithubTeamReviewRequests = true
			settings.ChecksMergeQueue = true
			settings.GitAttachmentFormat = "Title"
			settings.GitBranchMoveStarted = true
			settings.CodingToolMoveStarted = true
			settings.ChangelogUpdates = true
			settings.InviteAcceptedUpdates = true
			settings.PrivacyUpdates = true
			data.UserSettings[userID] = settings
		}
	}
	if data.WorkspaceSettings.SessionDurationDays == 0 {
		data.WorkspaceSettings = defaultWorkspaceSettings()
	}
	delete(data.WorkspaceSettings.FeatureFlags, "library")
	if data.WorkspaceSettings.AllowedDomains == nil {
		data.WorkspaceSettings.AllowedDomains = []string{}
	}
	if data.LabelGroups == nil {
		data.LabelGroups = []domain.LabelGroup{}
	}
	if data.APIKeys == nil {
		data.APIKeys = []domain.APIKey{}
	}
	for index := range data.APIKeys {
		// A nil scope is the public API's full-access representation. Do not
		// materialize it as read/write: doing so silently strips admin access
		// from keys created before granular scopes were introduced.
		if data.APIKeys[index].TeamRestriction == "" {
			if len(data.APIKeys[index].TeamIDs) > 0 {
				data.APIKeys[index].TeamRestriction = "selected"
			} else {
				data.APIKeys[index].TeamRestriction = "all"
			}
		}
	}
	if data.OAuthApplications == nil {
		data.OAuthApplications = []domain.OAuthApplication{}
	}
	if data.OAuthAuthorizations == nil {
		data.OAuthAuthorizations = []domain.OAuthAuthorization{}
	}
	if data.IntegrationConnections == nil {
		data.IntegrationConnections = []domain.IntegrationConnection{}
	}
	if data.IdentityProviders == nil {
		data.IdentityProviders = []domain.IdentityProvider{}
	}
	if data.IntegrationDeliveries == nil {
		data.IntegrationDeliveries = []domain.IntegrationDelivery{}
	}
	for index := range data.Webhooks {
		if data.Webhooks[index].TeamRestriction == "" {
			if len(data.Webhooks[index].TeamIDs) > 0 {
				data.Webhooks[index].TeamRestriction = "selected"
			} else {
				data.Webhooks[index].TeamRestriction = "all"
			}
		}
	}
	if data.GitAutomationStates == nil {
		data.GitAutomationStates = []domain.GitAutomationState{}
	}
	if data.TargetBranches == nil {
		data.TargetBranches = []domain.TargetBranch{}
	}
	for i := range data.IntegrationConnections {
		if data.IntegrationConnections[i].Scopes == nil {
			data.IntegrationConnections[i].Scopes = []string{}
		}
		if data.IntegrationConnections[i].Channels == nil {
			data.IntegrationConnections[i].Channels = []string{}
		}
	}
	if data.CustomEmojis == nil {
		data.CustomEmojis = []domain.CustomEmoji{}
	}
	if data.AgentSessions == nil {
		data.AgentSessions = []domain.AgentSession{}
	}
	if data.AgentSkills == nil {
		data.AgentSkills = []domain.PersonalAgentSkill{}
	}
	if data.Reviews == nil {
		data.Reviews = []domain.CodeReview{}
	}
	for index := range data.Initiatives {
		if data.Initiatives[index].ParentInitiativeIDs == nil {
			data.Initiatives[index].ParentInitiativeIDs = []string{}
		}
	}
	for index := range data.Labels {
		if data.Labels[index].ResourceType == "" {
			data.Labels[index].ResourceType = "issue"
		}
	}
	for index := range data.IssueTemplates {
		if data.IssueTemplates[index].Scope == "" {
			data.IssueTemplates[index].Scope = "team"
		}
		if data.IssueTemplates[index].TemplateType == "" {
			data.IssueTemplates[index].TemplateType = "standard"
		}
	}
	if data.Members == nil {
		data.Members = []domain.WorkspaceMember{}
	}
	if data.TeamMembers == nil {
		data.TeamMembers = []domain.TeamMember{}
	}
	if data.Invitations == nil {
		data.Invitations = []domain.Invitation{}
	}
	if data.Cycles == nil {
		data.Cycles = []domain.Cycle{}
	}
	for index := range data.Cycles {
		if data.Cycles[index].Resources == nil {
			data.Cycles[index].Resources = []domain.CycleResource{}
		}
		if data.Cycles[index].Insight == nil {
			data.Cycles[index].Insight = map[string]string{"measure": "Issue count", "slice": "Status", "segment": "Priority"}
		}
	}
	if data.CycleSettings == nil {
		data.CycleSettings = map[string]domain.CycleSettings{}
	}
	if data.TeamSettings == nil {
		data.TeamSettings = map[string]domain.TeamSettings{}
	}
	if data.IssueTemplates == nil {
		data.IssueTemplates = []domain.IssueTemplate{}
	}
	if data.ProjectTemplates == nil {
		data.ProjectTemplates = []domain.ProjectTemplate{}
	}
	if data.DocumentTemplates == nil {
		data.DocumentTemplates = []domain.DocumentTemplate{}
	}
	if data.Documents == nil {
		data.Documents = []domain.Document{}
	}
	for index := range data.Documents {
		normalizeDocumentPermissions(&data.Documents[index])
	}
	if data.CustomerRequests == nil {
		data.CustomerRequests = []domain.CustomerRequest{}
	}
	if data.Releases == nil {
		data.Releases = []domain.Release{}
	}
	for index := range data.Releases {
		if data.Releases[index].SlugID == "" {
			base := legacyReleaseSlug(data.Releases[index].Name)
			if base == "" {
				base = "release"
			}
			data.Releases[index].SlugID = fmt.Sprintf("%s-%x", base, data.Releases[index].CreatedAt.UnixNano()&0xffffffffffff)
		}
		if data.Releases[index].Resources == nil {
			data.Releases[index].Resources = []domain.ReleaseResource{}
		}
	}
	if data.ReleasePipelines == nil {
		data.ReleasePipelines = []domain.ReleasePipeline{}
	}
	for index := range data.ReleasePipelines {
		if data.ReleasePipelines[index].SlugID == "" {
			base := legacyReleaseSlug(data.ReleasePipelines[index].Name)
			if base == "" {
				base = fmt.Sprintf("pipeline-%d", index+1)
			}
			candidate := base
			for suffix := 2; slices.ContainsFunc(data.ReleasePipelines[:index], func(item domain.ReleasePipeline) bool { return item.SlugID == candidate }); suffix++ {
				candidate = fmt.Sprintf("%s-%d", base, suffix)
			}
			data.ReleasePipelines[index].SlugID = candidate
		}
		if data.ReleasePipelines[index].StageStatuses == nil {
			data.ReleasePipelines[index].StageStatuses = map[string]string{}
		}
		for _, stage := range data.ReleasePipelines[index].Stages {
			if _, ok := data.ReleasePipelines[index].StageStatuses[stage]; !ok {
				data.ReleasePipelines[index].StageStatuses[stage] = legacyReleaseStageStatus(stage)
			}
		}
	}
	if data.Asks == nil {
		data.Asks = []domain.Ask{}
	}
	if data.Loops == nil {
		data.Loops = []domain.Loop{}
	}
	if data.SLARules == nil {
		data.SLARules = []domain.SLARule{}
	}
	if data.IssueSLAs == nil {
		data.IssueSLAs = []domain.IssueSLA{}
	}
	if data.SLAEvents == nil {
		data.SLAEvents = []domain.SLAEvent{}
	}
	if data.Drafts == nil {
		data.Drafts = []domain.Draft{}
	}
	if data.Favorites == nil {
		data.Favorites = []domain.Favorite{}
	}
	if data.FavoriteFolders == nil {
		data.FavoriteFolders = []domain.FavoriteFolder{}
	}
	if data.Subscriptions == nil {
		data.Subscriptions = []domain.Subscription{}
	}
	if data.ThreadSubscriptions == nil {
		data.ThreadSubscriptions = []domain.ThreadSubscription{}
	}
	if data.AuditLog == nil {
		data.AuditLog = []domain.AuditLogEntry{}
	}
	if data.Trash == nil {
		data.Trash = []domain.TrashEntry{}
	}
	if data.ImportJobs == nil {
		data.ImportJobs = []domain.ImportJob{}
	}
	if data.ExportJobs == nil {
		data.ExportJobs = []domain.ExportJob{}
	}
	if data.MigrationJobs == nil {
		data.MigrationJobs = []domain.MigrationJob{}
	}
	normalizeParity(data)
	if data.Webhooks == nil {
		data.Webhooks = []domain.Webhook{}
	}
	if data.OAuthSyncGroupRequests == nil {
		data.OAuthSyncGroupRequests = []domain.OAuthSyncGroupRequest{}
	}
	if data.WebhookFailureEvents == nil {
		data.WebhookFailureEvents = []domain.WebhookFailureEvent{}
	}
	for _, team := range data.Teams {
		settings := data.TeamSettings[team.ID]
		if settings.TeamID == "" {
			settings = domain.TeamSettings{TeamID: team.ID, Timezone: "Etc/UTC", EstimateType: "notUsed", DefaultStateID: defaultStateID(data, team.ID)}
		}
		if settings.Access == "" {
			settings.Access = "public"
			if team.Private {
				settings.Access = "private"
			}
		}
		if settings.MembershipRestriction == "" {
			settings.MembershipRestriction = "open"
		}
		if settings.SettingsPermission == "" {
			settings.SettingsPermission = "allMembers"
		}
		if settings.LabelPermission == "" {
			settings.LabelPermission = "allMembers"
		}
		if settings.TemplatePermission == "" {
			settings.TemplatePermission = "allMembers"
		}
		if settings.AgentSkillPermission == "" {
			settings.AgentSkillPermission = "allMembers"
		}
		if settings.LoopPermission == "" {
			settings.LoopPermission = "allMembers"
		}
		if settings.MemberPermission == "" {
			settings.MemberPermission = "allMembers"
		}
		if settings.SlackNotifications == nil {
			settings.SlackNotifications = map[string]bool{}
		}
		if settings.PRAutomations == nil {
			settings.PRAutomations = map[string]string{}
		}
		if settings.StaleMonths == 0 {
			settings.StaleMonths = 6
		}
		if settings.AutoArchiveMonths == 0 {
			settings.AutoArchiveMonths = 6
		}
		if settings.ProgressOrder == "" {
			settings.ProgressOrder = "first"
		}
		if settings.TriageAction == "" {
			settings.TriageAction = "none"
		}
		if settings.ReleaseAutomations == nil {
			settings.ReleaseAutomations = []domain.TeamAutomationRule{}
		}
		if settings.TriageRules == nil {
			settings.TriageRules = []domain.TeamAutomationRule{}
		}
		if settings.AgentSkills == nil {
			settings.AgentSkills = []domain.TeamAgentSkill{}
		}
		data.TeamSettings[team.ID] = settings
	}
	if len(data.ProjectStatuses) == 0 {
		data.ProjectStatuses = canonicalProjectStatuses()
	}
	for index := range data.ProjectStatuses {
		// Project statuses are editable: only fill a missing colour, and move the
		// previous built-in defaults (which used to be re-applied on every load)
		// to the current defaults. Colours a workspace chose are kept.
		if fallback, ok := canonicalProjectStatusColors[data.ProjectStatuses[index].ID]; ok {
			color := data.ProjectStatuses[index].Color
			if color == "" || isLegacyDefaultColor(color, fallback.legacy) {
				data.ProjectStatuses[index].Color = fallback.color
			}
		}
		if data.ProjectStatuses[index].Position == 0 && index > 0 {
			data.ProjectStatuses[index].Position = float64(index)
		}
	}
	// Projects embed their status; keep the copy in step with the edited status
	// so a renamed or recoloured status shows the same everywhere.
	statusByID := make(map[string]domain.ProjectStatus, len(data.ProjectStatuses))
	for _, status := range data.ProjectStatuses {
		statusByID[status.ID] = status
	}
	for index := range data.Projects {
		if status, ok := statusByID[data.Projects[index].Status.ID]; ok {
			data.Projects[index].Status = status
		}
	}
	if data.SavedViews == nil {
		data.SavedViews = []domain.SavedView{}
	}
	if data.Comments == nil {
		data.Comments = map[string][]domain.Comment{}
	}
	if data.Activities == nil {
		data.Activities = map[string][]domain.ActivityEvent{}
	}
	if data.Notifications == nil {
		data.Notifications = []domain.Notification{}
	}
	if data.NotificationPreferences == nil {
		data.NotificationPreferences = map[string]domain.NotificationPreferences{}
	}
	if data.NotificationDeliveries == nil {
		data.NotificationDeliveries = []domain.NotificationDelivery{}
	}
	if data.PushSubscriptions == nil {
		data.PushSubscriptions = []domain.PushSubscription{}
	}
	if data.TriageResponsibilities == nil {
		data.TriageResponsibilities = []domain.TriageResponsibility{}
	}
	if data.TriageRoutingRules == nil {
		data.TriageRoutingRules = []domain.TriageRoutingRule{}
	}
	if data.TriageAssignments == nil {
		data.TriageAssignments = []domain.TriageAssignment{}
	}
	if data.WorkflowDefinitions == nil {
		data.WorkflowDefinitions = []domain.WorkflowDefinition{}
	}
	if data.WorkflowRuns == nil {
		data.WorkflowRuns = []domain.WorkflowRun{}
	}
	if data.EmailIntakeAddresses == nil {
		data.EmailIntakeAddresses = []domain.EmailIntakeAddress{}
	}
	if data.EmailIntakeMessages == nil {
		data.EmailIntakeMessages = []domain.EmailIntakeMessage{}
	}
	for _, user := range data.Users {
		if _, ok := data.NotificationPreferences[user.ID]; !ok {
			data.NotificationPreferences[user.ID] = defaultNotificationPreferences(user.ID)
		}
	}
	if data.Initiatives == nil {
		data.Initiatives = []domain.Initiative{}
	}
	if data.InitiativeUpdates == nil {
		data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	}
	for i := range data.Initiatives {
		if data.Initiatives[i].Creator.ID == "" {
			data.Initiatives[i].Creator = data.Viewer
		}
		if data.Initiatives[i].ContributingTeamIDs == nil {
			data.Initiatives[i].ContributingTeamIDs = []string{}
		}
		if data.Initiatives[i].LabelIDs == nil {
			data.Initiatives[i].LabelIDs = []string{}
		}
		if data.Initiatives[i].ProjectIDs == nil {
			data.Initiatives[i].ProjectIDs = []string{}
		}
		if data.Initiatives[i].Resources == nil {
			data.Initiatives[i].Resources = []domain.InitiativeResource{}
		}
		if data.Initiatives[i].Comments == nil {
			data.Initiatives[i].Comments = []domain.Comment{}
		}
		if data.Initiatives[i].DescriptionHistory == nil {
			data.Initiatives[i].DescriptionHistory = []domain.InitiativeDescriptionRevision{}
		}
		if data.Initiatives[i].UpdateSchedule.Cadence == "" {
			data.Initiatives[i].UpdateSchedule = domain.InitiativeUpdateSchedule{Cadence: "none", Weekday: 1, TimeRange: "09:00-12:00"}
		}
		if !data.Initiatives[i].NotificationRules.DescriptionChanges && !data.Initiatives[i].NotificationRules.NewUpdate && !data.Initiatives[i].NotificationRules.AllProjectUpdates {
			data.Initiatives[i].NotificationRules = domain.InitiativeNotificationRules{DescriptionChanges: true, NewUpdate: true}
		}
	}
	for initiativeID := range data.InitiativeUpdates {
		for i := range data.InitiativeUpdates[initiativeID] {
			if data.InitiativeUpdates[initiativeID][i].Comments == nil {
				data.InitiativeUpdates[initiativeID][i].Comments = []domain.Comment{}
			}
			if data.InitiativeUpdates[initiativeID][i].Reactions == nil {
				data.InitiativeUpdates[initiativeID][i].Reactions = map[string][]string{}
			}
		}
	}
	for i := range data.Notifications {
		if data.Notifications[i].OccurrenceCount < 1 {
			data.Notifications[i].OccurrenceCount = 1
		}
		if data.Notifications[i].Category == "" {
			data.Notifications[i].Category = legacyNotificationCategory(data.Notifications[i].Type)
		}
		if data.Notifications[i].GroupKey == "" {
			data.Notifications[i].GroupKey = data.Notifications[i].RecipientID + ":" + data.Notifications[i].IssueID + ":" + data.Notifications[i].Category
		}
		if len(data.Notifications[i].LatestActorIDs) == 0 && data.Notifications[i].Actor.ID != "" {
			data.Notifications[i].LatestActorIDs = []string{data.Notifications[i].Actor.ID}
		}
		if data.Notifications[i].FavoritedAt != nil {
			data.Notifications[i].Favorite = true
		}
		if data.Notifications[i].Favorite && data.Notifications[i].FavoritedAt == nil {
			now := time.Now().UTC()
			data.Notifications[i].FavoritedAt = &now
		}
	}
	for issueID := range data.Comments {
		for i := range data.Comments[issueID] {
			if data.Comments[issueID][i].Version < 1 {
				data.Comments[issueID][i].Version = 1
			}
			if data.Comments[issueID][i].Reactions == nil {
				data.Comments[issueID][i].Reactions = map[string][]string{}
			}
		}
	}
	for i := range data.Issues {
		if data.Issues[i].Version < 1 {
			data.Issues[i].Version = 1
		}
		if data.Issues[i].Reactions == nil {
			data.Issues[i].Reactions = map[string][]string{}
		}
		if data.Issues[i].Labels == nil {
			data.Issues[i].Labels = []domain.IssueLabel{}
		}
		if data.Issues[i].SubscriberIDs == nil {
			data.Issues[i].SubscriberIDs = []string{}
		}
		if data.Issues[i].SubIssueIDs == nil {
			data.Issues[i].SubIssueIDs = []string{}
		}
		if data.Issues[i].Relations == nil {
			data.Issues[i].Relations = []domain.IssueRelation{}
		}
		if data.Issues[i].Attachments == nil {
			data.Issues[i].Attachments = []domain.Attachment{}
		}
	}
	issueIndexes := make(map[string]int, len(data.Issues))
	for i := range data.Issues {
		issueIndexes[data.Issues[i].ID] = i
	}
	for i := range data.Issues {
		if data.Issues[i].ParentID == nil {
			continue
		}
		parentIndex, ok := issueIndexes[*data.Issues[i].ParentID]
		if !ok || parentIndex == i {
			data.Issues[i].ParentID = nil
			continue
		}
		if !slices.Contains(data.Issues[parentIndex].SubIssueIDs, data.Issues[i].ID) {
			data.Issues[parentIndex].SubIssueIDs = append(data.Issues[parentIndex].SubIssueIDs, data.Issues[i].ID)
		}
	}
	refreshResourceCounts(data)
}

// FirstDay stays empty until the user picks one so clients can apply the
// locale default (Sunday for English, Monday for zh-CN).
// The operator's defaults (defaults.user in the config file) apply on top: a
// member's settings are created here, once, when they first appear in a
// workspace.
func defaultUserSettings(userID string) domain.UserSettings {
	settings := domain.UserSettings{UserID: userID, Language: "en-US", HomeView: "Flow Agent (default)", DisplayNames: "Full name", FirstDay: "", Emoticons: true, SendComments: "Enter", FontSize: "Default", InterfaceTheme: "System preference", LightTheme: "Light", DarkTheme: "Dark", ReviewAutoAssign: true, BranchFormat: "{identifier}-{title}", PersonalSettingsVersion: 1, CodeReviewsEnabled: true, MergeStrategy: "Squash and merge", CodeTheme: "Flow Light", CodeFont: "12px, Regular, Default", ReviewCommentsFilter: "Exclude Bots", ReviewRequests: true, GithubTeamReviewRequests: true, ChecksMergeQueue: true, GitAttachmentFormat: "Title", GitBranchMoveStarted: true, CodingToolMoveStarted: true, ChangelogUpdates: true, InviteAcceptedUpdates: true, PrivacyUpdates: true, AgentEnabled: true, PulseSchedule: "default", UpdatedAt: time.Now().UTC()}
	domain.CurrentCreationDefaults().User.Apply(&settings)
	return settings
}

// defaultWorkspaceSettings are a new workspace's settings, with the operator's
// defaults (defaults.workspace in the config file) applied.
func defaultWorkspaceSettings() domain.WorkspaceSettings {
	mcpConnectorsOn := true
	settings := domain.WorkspaceSettings{FiscalMonth: "January", GuestsAllowed: true, SessionDurationDays: 30, InvitePermission: "admins", TeamCreatePermission: "members", LabelPermission: "members", TemplatePermission: "members", APIKeyPermission: "members", FeatureFlags: map[string]bool{"ai": true, "initiatives": true, "documents": true, "customer-requests": true, "releases": true, "pulse": true, "asks": true, "dashboards": true, "sidebar-teams": true, "sidebar-try": true, "recently-deleted": true, "audit-log": true, "emojis": true, "triage-intelligence": false}, FeatureSettings: domain.FeatureSettings{InitiativeUpdateSchedule: "none", InitiativeUpdateWeekday: 4, InitiativeUpdateHour: 14, CustomerRevenueFormat: "annual", CustomerRevenueCurrency: "USD", CustomerManualEdits: true, CustomerStatuses: []domain.FeatureOption{{ID: "active", Name: "Active", Color: "#5e6ad2"}, {ID: "prospect", Name: "Prospect", Color: "#4cb782"}, {ID: "churned", Name: "Churned", Color: "#eb5757"}, {ID: "lost", Name: "Lost", Color: "#f2994a"}}, CustomerTiers: []domain.FeatureOption{}, CustomerExcludedDomains: []string{}, CustomerGenericDomains: []string{}, PulseWorkspaceSchedule: "daily", AsksEmailAddresses: []string{}, TriageIntelligence: domain.TriageIntelligenceSettings{AssigneeAction: "suggest", ProjectAction: "suggest", LabelAction: "suggest", TeamAction: "suggest", DuplicateAction: "suggest", RelatedAction: "suggest"}}, GoogleAuthEnabled: true, EmailAuthEnabled: true, AllowedAuthServices: []string{"google", "email"}, CodingAgentSettings: domain.CodingAgentSettings{}, InitiativePermission: "members", LoopPermission: "members", AgentGuidancePermission: "admins", MCPConnectors: &mcpConnectorsOn, MCPConnectorsEnabled: true, UpdatedAt: time.Now().UTC()}
	domain.CurrentCreationDefaults().Workspace.Apply(&settings)
	return settings
}

func defaultStateID(data *domain.Bootstrap, teamID string) string {
	for _, state := range data.States {
		if (state.TeamID == "" || state.TeamID == teamID) && state.Default {
			return state.ID
		}
	}
	for _, state := range data.States {
		if (state.TeamID == "" || state.TeamID == teamID) && state.Type == "backlog" {
			return state.ID
		}
	}
	return ""
}

func defaultNotificationPreferences(userID string) domain.NotificationPreferences {
	categories := map[string]bool{"assignments": true, "statusChanges": true, "comments": true, "mentions": true, "reactions": true, "subscriptions": true, "documents": true, "updates": true, "reminders": true, "loops": true, "integrations": true, "customerRequests": true, "triage": true}
	clone := func() map[string]bool {
		result := make(map[string]bool, len(categories))
		for key, value := range categories {
			result[key] = value
		}
		return result
	}
	preferences := domain.NotificationPreferences{UserID: userID, Inbox: domain.NotificationChannelPreferences{Enabled: true, Categories: clone()}, Email: domain.NotificationChannelPreferences{Enabled: true, Categories: clone()}, Desktop: domain.NotificationChannelPreferences{Enabled: true, Categories: clone()}, EmailFormat: "digest", DelayLowPriority: true, ImmediateUrgent: true, SoundEnabled: true, UpdatedAt: time.Now().UTC()}
	domain.CurrentCreationDefaults().User.ApplyNotifications(&preferences)
	return preferences
}

func legacyNotificationCategory(value string) string {
	switch value {
	case "assignment":
		return "assignments"
	case "mention":
		return "mentions"
	case "comment":
		return "comments"
	default:
		return "statusChanges"
	}
}

func (s *SQLiteStore) Bootstrap() domain.Bootstrap {
	data, _ := s.BootstrapFor("")
	return data
}

func (s *SQLiteStore) BootstrapFor(workspaceKey string) (domain.Bootstrap, bool) {
	return s.BootstrapForContext(context.Background(), workspaceKey)
}

// Propagate request cancellation through compatibility collection reads so a
// disconnected browser does not keep decoding the workspace in the background.
func (s *SQLiteStore) BootstrapForContext(ctx context.Context, workspaceKey string) (domain.Bootstrap, bool) {
	if view, release, handled := s.coldProjectionView(ctx, "BootstrapFor", workspaceKey); handled {
		defer release()
		if view == nil {
			return domain.Bootstrap{}, false
		}
		return view.BootstrapForContext(ctx, view.lastWorkspaceKey)
	}
	if s.skeletalRead("BootstrapFor") {
		return domain.Bootstrap{}, false
	}
	s.mu.RLock()
	if workspaceKey == "" {
		workspaceKey = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspaceKey]
	if !ok {
		s.mu.RUnlock()
		return domain.Bootstrap{}, false
	}
	// Clone under the read lock so concurrent writers cannot race shared slices/maps.
	clone := cloneBootstrap(data)
	workspaceURLKey := data.Workspace.URLKey
	issuesNil := data.Issues == nil
	s.mu.RUnlock()
	if issuesNil {
		issues, err := s.readIssueRecords(ctx, workspaceURLKey)
		if err != nil {
			return domain.Bootstrap{}, false
		}
		clone.Issues = issues
	}
	if err := s.hydrateContentRecords(ctx, workspaceURLKey, &clone); err != nil {
		return domain.Bootstrap{}, false
	}
	if err := s.HideDeletedIssueLabels(ctx, workspaceURLKey, clone.Issues); err != nil {
		return domain.Bootstrap{}, false
	}
	refreshDisplayReferences(&clone)
	refreshIssueReferences(&clone)
	refreshResourceCounts(&clone)
	return clone, true
}

func (s *SQLiteStore) CycleForCalendar(ctx context.Context, id, token string) (domain.Cycle, bool, error) {
	if workspace, handled := s.installedCycleForCalendar(ctx, id, token); handled {
		if workspace == "" {
			return domain.Cycle{}, false, nil
		}
		return s.storedCycleForCalendar(ctx, workspace, id, token)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, data := range s.workspaces {
		for _, cycle := range data.Cycles {
			if cycle.ID == id && cycle.CalendarToken != "" && cycle.CalendarToken == token {
				scope := NewDocumentLinkScope(data.Teams, data.TeamSettings)
				if scope.PublicLinkTeam(cycle.TeamID) {
					return cycle, true, nil
				}
			}
		}
	}
	return domain.Cycle{}, false, nil
}

// storedCycleForCalendar reads the feed's cycle from SQL. The feed has no
// session and nothing compared the installed copy with SQL for it, so the
// copy only tells which workspace the cycle is in.
func (s *SQLiteStore) storedCycleForCalendar(ctx context.Context, workspace, id, token string) (cycle domain.Cycle, found bool, err error) {
	err = s.withCurrentRecords(ctx, workspace, []string{"cycles", "teams", "teamSettings"}, func(owner *ResourceRead) error {
		var policy domain.Bootstrap
		if err := owner.directoryTeams(ctx, &policy, nil); err != nil {
			return err
		}
		scope := NewDocumentLinkScope(policy.Teams, policy.TeamSettings)
		return owner.visitNativeID(ctx, "cycles", id, func(_ int, node metadataLogicalNode) error {
			value, err := owner.node(ctx, node, false)
			if err != nil {
				return err
			}
			candidate := value.Interface().(domain.Cycle)
			if candidate.CalendarToken == "" || candidate.CalendarToken != token || !scope.PublicLinkTeam(candidate.TeamID) {
				return nil
			}
			cycle, found = exactCopyValue(value).Interface().(domain.Cycle), true
			return ErrMetadataIterationDone
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Cycle{}, false, nil
	}
	return cycle, found, err
}

// installedCycleForCalendar is CycleForCalendar on a bounded store, whose
// image holds no cycles (the public calendar feed answered 404, resident image readers): each
// workspace's cycles are read from its legacy view, in workspace key order.
// handled is false flag off and on a store without installed sources (a test
// view), which read the image as before.
func (s *SQLiteStore) installedCycleForCalendar(ctx context.Context, id, token string) (workspace string, handled bool) {
	if s.metadataResidency == nil || s.coldParent != nil {
		return "", false
	}
	for _, key := range s.WorkspaceKeys() {
		view, release, handled := s.coldAccessorView(context.Background(), "CycleForCalendar", key, []string{"cycles", "teams", "teamSettings"})
		if !handled {
			return "", false
		}
		if view == nil {
			release()
			continue
		}
		_, found, err := view.CycleForCalendar(ctx, id, token)
		release()
		if err == nil && found {
			return key, true
		}
	}
	return "", true
}

func (s *SQLiteStore) Account() domain.AccountBootstrap {
	counts, _ := s.issueCollectionCounts(context.Background())
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := domain.AccountBootstrap{Viewer: s.viewer, Workspaces: []domain.WorkspaceMembership{}, LastWorkspaceKey: s.lastWorkspaceKey}
	for _, data := range s.workspaces {
		joined := data.Workspace.CreatedAt
		if joined.IsZero() {
			joined = time.Now().UTC()
		}
		result.Workspaces = append(result.Workspaces, domain.WorkspaceMembership{Workspace: data.Workspace, Role: "Admin", JoinedAt: joined, IssueCount: counts[data.Workspace.URLKey]})
	}
	slices.SortFunc(result.Workspaces, func(a, b domain.WorkspaceMembership) int {
		return strings.Compare(strings.ToLower(a.Workspace.Name), strings.ToLower(b.Workspace.Name))
	})
	return result
}

func (s *SQLiteStore) Mutate(ctx context.Context, eventType, aggregateID string, payload any, mutate func(*domain.Bootstrap) error) error {
	return s.MutateWorkspace(ctx, "", eventType, aggregateID, payload, mutate)
}

func (s *SQLiteStore) MutateWorkspace(ctx context.Context, workspaceKey, eventType, aggregateID string, payload any, mutate func(*domain.Bootstrap) error) error {
	ctx = withMutationAggregateID(ctx, aggregateID)
	return s.MutateWorkspaceWithAggregate(ctx, workspaceKey, eventType, payload, func(data *domain.Bootstrap) (string, error) {
		return aggregateID, mutate(data)
	})
}

// MutateWithAggregate lets create operations derive their aggregate ID inside
// the same serialized transaction that allocates the entity ID.
func (s *SQLiteStore) MutateWithAggregate(ctx context.Context, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	return s.MutateWorkspaceWithAggregate(ctx, "", eventType, payload, mutate)
}

func (s *SQLiteStore) MutateWorkspaceWithAggregate(ctx context.Context, workspaceKey, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) (err error) {
	ctx = telemetry.WithWork(ctx, telemetry.WorkWrite)
	defer telemetry.BeginMutation(ctx, eventType).End()
	if scope, scoped := metadataRecordScopeFromContext(ctx); scoped && (s.metadataResidency != nil && !residentRecordEvent(eventType) || !projectRecordSelectionEnabled(ctx)) {
		if err := validateMetadataRecordScope(scope); err != nil {
			return err
		}
		if metadataRecordPointMutation(ctx, eventType, payload) {
			return fmt.Errorf("%w: record scope is not supported by the %s point callback", ErrMetadataRecordQuery, eventType)
		}
		ctx = WithMetadataFields(ctx, metadataRecordFields(scope)...)
		mutate = metadataRecordMutationAdapter(ctx, mutate)
	}
	ctx, trace := startMutationTrace(ctx)
	defer func() { trace.report(workspaceKey, eventType, err) }()
	// Audit entries the callback stages are committed by the mutation's own
	// transaction (audit_events.go). A path that succeeded without one (it
	// found nothing to write) still records them.
	auditKey := workspaceKey
	if auditKey == "" {
		s.mu.RLock()
		auditKey = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx, collector, mutate := collectMutationAudit(ctx, auditKey, mutate)
	if err = s.dispatchMutation(ctx, workspaceKey, eventType, payload, mutate); err != nil || len(collector.pending) == 0 {
		return err
	}
	pending := collector.pending
	collector.pending = nil
	workspaceID := collector.workspaceID
	if workspaceID == "" {
		workspaceID, err = s.WorkspaceIDForKey(ctx, auditKey)
	}
	if err != nil {
		slog.Error("audit entries not recorded", "workspace", auditKey, "event", eventType, "error", err)
		return nil
	}
	if auditErr := s.AppendAuditEntries(context.WithValue(ctx, auditCollectorKey{}, (*auditCollector)(nil)), workspaceID, pending...); auditErr != nil {
		slog.Error("audit entries not recorded", "workspace", workspaceKey, "event", eventType, "error", auditErr)
	}
	return nil
}

func (s *SQLiteStore) dispatchMutation(ctx context.Context, workspaceKey, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if s.coldParent != nil {
		if s.coldWrite == nil {
			return ErrBoundedMetadataCoverage
		}
		if err := validateColdMetadataMutation(ctx, eventType, payload); err != nil {
			return err
		}
	}
	if s.metadataResidency != nil {
		ctx = trackMetadataWorkDemand(ctx)
		if write := discussionWriteFrom(ctx); write != nil {
			return s.writeDiscussion(ctx, workspaceKey, eventType, payload, write, mutate)
		}
		if advancedScheduleMaintenance(ctx) != nil && eventType == "schedules.maintained" {
			return s.mutateBoundedAdvancedSchedule(ctx, workspaceKey, eventType, payload, mutate)
		}
		if reply, selected := agentReplyNotificationFromContext(ctx); selected && eventType == "agent_task.replied" {
			if reply.Kind == "issue" {
				return s.mutateBoundedScopedIssuePoint(ctx, workspaceKey, eventType, payload, scopedIssueAgentReplyProfile, mutate)
			}
			return s.mutateBoundedScopedImage(ctx, workspaceKey, eventType, payload, agentReplyImageProfile{reply: reply}, mutate)
		}
		if resolution, selected := commentActionResolutionFromContext(ctx); selected && eventType == "issue.updated" && !UsesIssueRecordMutations(ctx) {
			return s.mutateBoundedScopedImage(ctx, workspaceKey, eventType, payload, &commentActionResolveProfile{resolution: resolution}, mutate)
		}
		if commentActionProposalEvent(ctx, eventType) && IsIssueDiscussionMutation(ctx) {
			return s.mutateBoundedCommentActionProposal(ctx, workspaceKey, eventType, payload, mutate)
		}
		if _, selected := cycleScheduleMaintenance(ctx); selected && eventType == "cycles.automatically_maintained" {
			return s.mutateBoundedCycleSchedule(ctx, workspaceKey, eventType, payload, mutate)
		}
		if documentUpdateWriteEvent(ctx, eventType) {
			return s.mutateBoundedDocumentUpdate(ctx, workspaceKey, eventType, payload, mutate)
		}
		if boundedRecurringOccurrenceEvent(ctx, eventType) {
			return s.mutateBoundedRecurringOccurrence(ctx, workspaceKey, eventType, payload, mutate)
		}
		if boundedIssueRelationEvent(ctx, eventType) {
			return s.mutateBoundedIssueRelation(ctx, workspaceKey, eventType, payload, mutate)
		}
		if boundedIssueReleasesEvent(ctx, eventType) {
			return s.mutateBoundedIssueReleases(ctx, workspaceKey, eventType, payload, mutate)
		}
		if eventType == "issue.created" && UsesIssueRecordMutations(ctx) {
			return s.createIssueRecords(ctx, workspaceKey, payload, mutate)
		}
		if _, batch := issueBatchUpdateFromContext(ctx); batch && UsesIssueRecordMutations(ctx) && eventType == "issue.batch_updated" {
			return s.mutateBoundedIssueBatch(ctx, workspaceKey, eventType, payload, mutate)
		}
		if _, suggestions := issueSuggestionWriteFromContext(ctx); suggestions && UsesIssueRecordMutations(ctx) {
			return s.mutateBoundedIssueSuggestions(ctx, workspaceKey, eventType, payload, mutate)
		}
		if issueRecurrenceTimingMutation(ctx) {
			return s.mutateBoundedIssueRecurrenceTiming(ctx, workspaceKey, eventType, payload, mutate)
		}
		if desktopNotificationAcknowledgement(ctx) && eventType == "notification.desktop_acknowledged" {
			return s.mutateBoundedDesktopAck(ctx, workspaceKey, eventType, payload, mutate)
		}
		if boundedIssueAttachmentEvent(ctx, eventType) {
			if UsesIssueRecordMutations(ctx) {
				return s.mutateBoundedIssueAttachment(ctx, workspaceKey, eventType, payload, mutate)
			}
			return s.mutateBoundedLegacyDiscussion(ctx, workspaceKey, eventType, payload, mutate)
		}
		if IsIssueDiscussionMutation(ctx) && boundedIssueDiscussionEvent(eventType) {
			return s.mutateBoundedIssueDiscussion(ctx, workspaceKey, eventType, payload, mutate)
		}
		if UsesIssueRecordMutations(ctx) && eventType == "issue.reaction_toggled" {
			return s.mutateBoundedIssueReaction(ctx, workspaceKey, eventType, payload, mutate)
		}
		if !UsesIssueRecordMutations(ctx) && boundedLegacyIssueEvent(eventType) && mutationAggregateID(ctx) != "" {
			return s.mutateBoundedLegacyDiscussion(ctx, workspaceKey, eventType, payload, mutate)
		}
		if coldCapable(ctx) {
			if residentRecordWriterReady(ctx, eventType) {
				if err := s.mutateResidentRecords(ctx, workspaceKey, eventType, payload, mutate); !projectRecordSelectionEnabled(ctx) || MayHaveCommitted(err) || !(errors.Is(err, ErrMetadataPageBudget) || errors.Is(err, ErrMetadataRecordQuery) || errors.Is(err, ErrBoundedMetadataCoverage)) {
					return err
				}
			}
			// No migrated writer serves this COLD write: run the literal
			// legacy dispatch on the COLD facade (default_cold.go).
			return s.coldLegacyMutation(ctx, workspaceKey, eventType, payload, mutate)
		}
		return s.mutateResidentRecords(ctx, workspaceKey, eventType, payload, mutate)
	}
	if projectRecordSelectionEnabled(ctx) {
		return s.mutateProjectRecordSelection(ctx, workspaceKey, eventType, payload, mutate)
	}
	if eventType == "loop.output_contract" {
		return s.mutateLoopContract(ctx, workspaceKey, payload, mutate)
	}
	if eventType == "workspace_preferences.updated" && featureFlagsOnly(payload) {
		return s.mutateFeatureFlags(ctx, workspaceKey, payload, mutate)
	}
	if userSettingsRecordMutation(eventType, payload) {
		return s.mutateUserSettingsRecord(ctx, workspaceKey, eventType, payload, mutate)
	}
	if standaloneFavoriteMutation(eventType, payload) {
		return s.mutateStandaloneFavorite(ctx, workspaceKey, eventType, payload, mutate)
	}
	if metadataTeamMutation(eventType, payload) {
		return s.mutateTeamMetadata(ctx, workspaceKey, eventType, payload, mutate)
	}
	if eventType == "issue.created" && UsesIssueRecordMutations(ctx) {
		return s.createIssueRecords(ctx, workspaceKey, payload, mutate)
	}
	if UsesIssueRecordMutations(ctx) {
		return s.mutateIssueScope(ctx, workspaceKey, eventType, payload, mutate)
	}
	if scope, ok := mutationScopeFromContext(ctx); ok {
		return s.mutateScoped(ctx, workspaceKey, eventType, payload, scope, mutate)
	}
	return s.mutateFull(ctx, workspaceKey, eventType, payload, mutate)
}

// Profile edits can arrive after the directory was scrubbed but before
// membership removal. Check the stored identity before replacing the
// viewer and the matching directory entry with the request actor.
func erasedProfileActor(event string, data *domain.Bootstrap, actorID string) bool {
	switch event {
	case "account.profile_updated", "workspace_member.identity_cascaded", "workspace_member.updated", "workspace_member.username_updated", "user_settings.updated":
	default:
		return false
	}
	if data.Viewer.ID == actorID && data.Viewer.Deleted {
		return true
	}
	for i := range data.Users {
		if data.Users[i].ID == actorID && data.Users[i].Deleted {
			return true
		}
	}
	return false
}

// mutateFull runs a mutation against the workspace snapshot. Unless the event
// is metadata-only it loads every issue and content record first.
func (s *SQLiteStore) mutateFull(ctx context.Context, workspaceKey, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if s.metadataResidency != nil {
		return s.mutateResidentRecords(ctx, workspaceKey, eventType, payload, mutate)
	}
	if workspaceKey == "" {
		s.mu.RLock()
		workspaceKey = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if s.coldWrite != nil {
		s.coldWrite.requested = workspaceKey
	}
	var event domain.DomainEvent
	var realtimePayload json.RawMessage
	webhookEnabled := s.webhookConfigured() && s.webhookNeeded(ctx, workspaceKey)
	var refreshBase bool
	var privateIssueKeys []string
	apply := func(ctx context.Context) error {
		// Every callback works on a copy of the snapshot (cloneBootstrap or
		// a field snapshot), so only writers are serialized while the
		// transaction runs; readers keep reading the committed snapshot.
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		if s.coldWrite != nil {
			var err error
			if workspaceKey, err = s.refreshColdFullWriteLocked(ctx); err != nil {
				return err
			}
			webhookEnabled = s.webhookConfigured() && s.webhookNeeded(ctx, workspaceKey)
		}
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		if refreshBase || s.coordinator != nil && s.coldWrite != nil {
			if err := s.refreshWorkspaceCopy(ctx, workspaceKey); err != nil {
				return fmt.Errorf("reload workspace before mutation: %w", err)
			}
		}
		current, ok := s.storedWorkspace(workspaceKey)
		if !ok {
			return fmt.Errorf("workspace %q: %w", workspaceKey, errors.New("not found"))
		}
		// writeMu holds the copy (and its revision) until the install.
		ctx, copyWrite := s.watchMetadataWrite(ctx, workspaceKey)
		metadataOnly := metadataOnlyMutation(eventType, payload)
		if metadataOnly {
			traceStart(ctx, "metadata")
		} else {
			traceStart(ctx, "full")
		}
		stored := current
		fields, fieldScoped := metadataFieldsFromContext(ctx)
		fieldScoped = fieldScoped && metadataOnly
		if fieldScoped {
			current = metadataRecordFieldSnapshot(ctx, stored, fields)
		} else {
			if labelAutomationScope(ctx) != nil {
				current.WorkflowDefinitions, current.Loops = nil, nil
			}
			current = cloneBootstrap(current)
		}
		traceMark(ctx, "clone")
		// The records are read outside the write transaction and other
		// servers commit standalone record transactions meanwhile: base
		// lets the replace keep their records (see recordBase).
		var base *recordBase
		if !metadataOnly {
			base = newRecordBase()
			_, base.checkCycles = mutationScopeFromContext(ctx)
		}
		if current.Issues == nil && !metadataOnly {
			base.checkReferences = eventType == "import.committed"
			issues, err := s.readIssueRecordsWithBase(ctx, workspaceKey, base)
			if err != nil {
				return err
			}
			current.Issues = issues
		}
		if eventType == "comment.created" {
			traceLoadMark(ctx, "issue_records")
		}
		if !metadataOnly {
			if err := s.hydrateContentRecordsWithBase(ctx, workspaceKey, &current, base); err != nil {
				return err
			}
		}
		if eventType == "comment.created" {
			traceLoadMark(ctx, "content_records")
		}
		traceMark(ctx, "load")
		// Freshly loaded collections are owned by this transaction. Rollback
		// discards them; only webhook before/after comparison needs a second copy.
		next := current
		if webhookEnabled {
			if fieldScoped {
				next = metadataRecordFieldSnapshot(ctx, current, fields)
			} else {
				next = cloneBootstrap(current)
			}
		}
		refreshDisplayReferences(&next)
		refreshIssueReferencesWithBase(&next, base)
		var takeViewer bool
		originalViewerRole := next.ViewerRole
		if actor, ok := actorFromContext(ctx); ok {
			if erasedProfileActor(eventType, &next, actor.ID) {
				return ErrAuthForbidden
			}
			next.Viewer = actor
			role, teams, err := s.viewerActorAccess(ctx, next.Workspace.ID, actor.ID, stored.Viewer.ID, &takeViewer)
			// Account-wide writes can visit workspaces the actor has left.
			// Personal key creation requires an active workspace role.
			if _, selected := metadataRecordScopeFromContext(ctx); err != nil && (eventType == "api_key.created" || selected && coldLegacyWrite(ctx) && residentRecordEvent(eventType) || !errors.Is(err, ErrAuthForbidden)) {
				return err
			}
			if err == nil {
				// The canonical snapshot does not carry a viewer-specific role.
				// Populate it only while authorization-aware callbacks execute,
				// then restore the snapshot value before persistence.
				next.ViewerRole, next.ViewerTeamIDs = role, teams
			}
			if fieldScoped && !slices.Contains(fields, "users") {
				// Users are not part of this mutation's snapshot.
			} else if index := slices.IndexFunc(next.Users, func(user domain.User) bool { return user.ID == actor.ID }); index >= 0 {
				next.Users[index] = actor
			} else {
				next.Users = append(next.Users, actor)
			}
		}
		if base != nil {
			if err := base.fingerprintLoaded(next); err != nil {
				return err
			}
		}
		next.FormerMembers = s.formerMemberLookup(ctx, s.db, &next)
		readers := s.newIssueReadersLookup(ctx, s.db, workspaceKey, stored)
		next.IssueReaders = readers.readers
		next.CollaborationUpdates = collaborationUpdatesLookup(ctx, s.db, workspaceKey)
		var progressInputs projectProgressInputs
		progressChecks := copyWrite.base.progressChecks
		var progressProjects []string
		if !metadataOnly && progressEvent(eventType) {
			progressInputs = captureProjectProgressInputs(next)
		}
		var labelTx *sqlTx
		var labelAutomations labelAutomationProjection
		if labelAutomationScope(ctx) != nil {
			// The full fallback may load more issue records, but the automation
			// projection is still selected and locked in the write transaction.
			var err error
			labelTx, err = s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			defer labelTx.Rollback()
			labelAutomations, err = loadLabelAutomations(ctx, labelTx, workspaceKey, &next)
			if err != nil {
				return err
			}
		}
		aggregateID, err := s.releaseLinkCallback(ctx, s.db, s.documentSubscriberCallback(ctx, s.db, mutate))(&next)
		next.CollaborationUpdates = nil
		next.ViewerRole, next.ViewerTeamIDs, next.FormerMembers, next.IssueReaders = originalViewerRole, nil, nil, nil
		if readers.err != nil {
			return readers.err
		}
		traceMark(ctx, "mutate")
		if err != nil {
			return err
		}
		if fieldScoped {
			// Unlisted fields were hidden from the callback; keep the stored
			// (shared, unchanged) values so the delta skips them.
			restoreMetadataRecordFields(ctx, &current, stored, fields)
			restoreMetadataRecordFields(ctx, &next, stored, fields)
		}
		restoreStoredViewer(ctx, takeViewer, stored.Viewer, &next.Viewer)
		previousValues := json.RawMessage(nil)
		if webhookEnabled {
			previousValues = aggregatePreviousValuesRef(current, next, eventAggregateRef(eventType, aggregateID))
		}
		if !metadataOnly && progressEvent(eventType) {
			// The write transaction computes progress from the committed issue rows.
			changed := progressInputs.changedProjects(next)
			stale, checks, err := s.checkProjectProgress(ctx, workspaceKey, next, changed, copyWrite.base.progressChecks)
			if err != nil {
				return err
			}
			progressChecks = checks
			progressProjects = mergeSortedProjectIDs(changed, stale)
			base.progressProjects = progressProjects
		}
		if !metadataOnly {
			refreshResourceCounts(&next)
		} else if input, ok := payload.(domain.TeamMutationInput); ok && eventType == "team.updated" && input.Private != nil && *input.Private {
			base = &recordBase{privateTeam: aggregateID}
		}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregateID, Payload: payloadRaw, PreviousValues: previousValues, CreatedAt: time.Now().UTC()}
		// Keep the persisted domain event backward compatible while enriching the
		// realtime envelope with the post-mutation entity. Clients can apply a
		// delta for common entities without downloading another full bootstrap.
		realtimePayload = enrichRealtimePayload(payloadRaw, aggregateJSONValueRef(next, eventAggregateRef(eventType, aggregateID)), eventType)
		if labelTx == nil {
			if err := s.persistWorkspaceOnto(ctx, workspaceKey, &stored, &next, &event, base); err != nil {
				return err
			}
		} else {
			if err := s.recheckViewer(ctx, labelTx, workspaceKey, stored.Viewer, &next.Viewer, false); err != nil {
				return err
			}
			changes, err := writeLabelAutomations(ctx, labelTx, workspaceKey, labelAutomations, &next, stored)
			if err != nil {
				return err
			}
			if err := s.persistWorkspaceTx(ctx, labelTx, workspaceKey, &stored, &next, nil, &event, base); err != nil {
				return err
			}
			if next, err = applyLabelMetadataChanges(next, changes); err != nil {
				return err
			}
			if err := labelTx.Commit(); err != nil {
				return err
			}
			s.dropMetadataCache(ctx, workspaceKey)
		}
		traceMark(ctx, "persist")
		if base != nil {
			privateIssueKeys = base.privateIssueKeys
		}
		if progressChecks != nil {
			copyWrite.progressChecks = progressChecks.afterWrite(stored.Projects, next.Projects, progressProjects, copyWrite)
		}
		next = collectionMetadata(next)
		domain.RebuildTeamDirectory(&next)
		s.installWrittenWorkspace(workspaceKey, next, true, copyWrite)
		return nil
	}
	// A record the callback changed was changed on another server after the
	// load: run the callback again on fresh records.
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		if s.coordinator != nil {
			return s.withWorkspaceWriteLock(ctx, workspaceKey, func() error { return apply(ctx) })
		}
		return apply(ctx)
	}, func(conflict error) error {
		// A conversion depends on every entry, including rows without
		// an individual edit. Refresh its base under the next write lock.
		refreshBase = refreshBase || errors.Is(conflict, errMutationCopyStale)
		return s.refreshConflictedMetadata(ctx, workspaceKey)(conflict)
	})
	if err != nil {
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	// Team publication also advances the issue query generation.
	if cache := s.hotCache(); cache != nil && len(privateIssueKeys) > 0 {
		for i, id := range privateIssueKeys {
			privateIssueKeys[i] = cache.CacheKey(workspaceKey, "issue", id)
		}
		_ = cache.CacheDel(ctx, privateIssueKeys...)
	}
	s.publishMutation(ctx, workspaceKey, event, realtimePayload)
	traceMark(ctx, "publish")
	return nil
}

// publishMutation fans a committed event out to the hot cache, webhooks
// and realtime subscribers.
func (s *SQLiteStore) publishMutation(ctx context.Context, workspaceKey string, event domain.DomainEvent, realtimePayload json.RawMessage) {
	if event.ID == "" {
		return
	}
	defer telemetry.Begin(ctx, telemetry.Realtime).End()
	plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	if event.Type == "issue.deleted" && plan != nil && plan.DeleteRoot != "" {
		event.AggregateID = plan.DeleteRoot
	}
	s.invalidateHotCache(ctx, workspaceKey, event.Type, event.AggregateID)
	if sink := s.webhook(); sink != nil {
		sink(workspaceKey, webhookEvent(ctx, event, realtimePayload))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		if len(realtimePayload) == 0 {
			realtimePayload = event.Payload
		}
		sink(workspaceKey, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: realtimePayload, CreatedAt: event.CreatedAt})
	}
	if event.Type == "issue.deleted" && plan != nil && len(plan.ExtraDeletes) > 0 {
		ctx, _ = WithPostCommitPlan(ctx, "")
		for _, e := range plan.ExtraDeletes {
			s.publishMutation(ctx, workspaceKey, e.DomainEvent, e.realtime)
		}
	}
}

// enrichRealtimePayload adds the post-mutation entity only to the transient
// realtime event. Domain event payloads and webhooks continue to contain the
// original mutation input so existing consumers remain compatible.
func enrichRealtimePayload(payload json.RawMessage, entity any, eventType string) json.RawMessage {
	fields := realtimePayloadFields(payload, entity, eventType)
	encoded, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return encoded
}

func realtimePayloadFields(payload json.RawMessage, entity any, eventType string) map[string]any {
	var fields map[string]any
	if len(payload) > 0 && json.Unmarshal(payload, &fields) != nil {
		var input any
		if json.Unmarshal(payload, &input) == nil {
			fields = map[string]any{"input": input}
		}
	}
	if fields == nil {
		fields = map[string]any{}
	}
	if entity != nil {
		fields["entity"] = entity
	}
	if strings.HasSuffix(eventType, ".deleted") {
		fields["deleted"] = true
	}
	return fields
}

func aggregatePreviousValues(previous, next domain.Bootstrap, aggregateID string) json.RawMessage {
	return aggregatePreviousValuesRef(previous, next, RecordKey{ID: aggregateID})
}

func aggregatePreviousValuesRef(previous, next domain.Bootstrap, ref RecordKey) json.RawMessage {
	if strings.TrimSpace(ref.ID) == "" {
		return nil
	}
	oldValue := aggregateJSONValueRef(previous, ref)
	if oldValue == nil {
		return nil
	}
	newValue := aggregateJSONValueRef(next, ref)
	if newValue == nil {
		encoded, _ := json.Marshal(oldValue)
		return encoded
	}
	oldMap, oldOK := oldValue.(map[string]any)
	newMap, newOK := newValue.(map[string]any)
	if !oldOK || !newOK {
		encoded, _ := json.Marshal(oldValue)
		return encoded
	}
	diff := map[string]any{}
	for key, value := range oldMap {
		if nextValue, exists := newMap[key]; !exists || !reflect.DeepEqual(value, nextValue) {
			diff[key] = value
		}
	}
	if len(diff) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(diff)
	return encoded
}

func aggregateJSONValue(data domain.Bootstrap, aggregateID string) any {
	return realtimeJSONValue(nativeAggregateEntity(data, aggregateID))
}

func realtimeJSONValue(entity any) any {
	if entity == nil {
		return nil
	}
	raw, err := json.Marshal(entity)
	if err != nil {
		return nil
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

func nativeAggregateEntity(data domain.Bootstrap, aggregateID string) any {
	data = compactImportInputs(data)
	entity, found := aggregateEntityByID(data, aggregateID)
	if !found && aggregateID != "" {
		countAggregateImageSearch()
		entity = findAggregateValue(reflect.ValueOf(data), aggregateID)
	}
	if project, ok := entity.(domain.Project); ok {
		OmitProjectProgress(&project)
		return project
	}
	return entity
}

// Team metadata writes know the aggregate type from the ID prefix. Scanning
// the matching typed collection avoids a reflection walk over every entity;
// unknown IDs still fall back to the generic lookup below.
func aggregateEntityByID(data domain.Bootstrap, id string) (any, bool) {
	switch {
	// Team overview resources and sections share the "team_" prefix. A
	// deleted one has no entity; skip the reflection walk either way.
	case strings.HasPrefix(id, "team_resource_section_"):
		for index := range data.TeamResourceSections {
			if data.TeamResourceSections[index].ID == id {
				return data.TeamResourceSections[index], true
			}
		}
		return nil, true
	case strings.HasPrefix(id, "team_resource_"):
		for index := range data.TeamPinnedResources {
			if data.TeamPinnedResources[index].ID == id {
				return data.TeamPinnedResources[index], true
			}
		}
		return nil, true
	case strings.HasPrefix(id, "team_"):
		for index := range data.Teams {
			if data.Teams[index].ID == id {
				return data.Teams[index], true
			}
		}
	case strings.HasPrefix(id, "state_"):
		for index := range data.States {
			if data.States[index].ID == id {
				return data.States[index], true
			}
		}
	case strings.HasPrefix(id, "usr_"):
		for index := range data.Users {
			if data.Users[index].ID == id {
				return data.Users[index], true
			}
		}
	case strings.HasPrefix(id, "label_"):
		for index := range data.Labels {
			if data.Labels[index].ID == id {
				return data.Labels[index], true
			}
		}
	case strings.HasPrefix(id, "issue_"):
		for index := range data.Issues {
			if data.Issues[index].ID == id {
				return data.Issues[index], true
			}
		}
	case strings.HasPrefix(id, "project_"):
		for index := range data.Projects {
			if data.Projects[index].ID == id {
				return data.Projects[index], true
			}
		}
	case strings.HasPrefix(id, "document_"):
		for index := range data.Documents {
			if data.Documents[index].ID == id {
				return data.Documents[index], true
			}
		}
	case strings.HasPrefix(id, "cycle_"):
		for index := range data.Cycles {
			if data.Cycles[index].ID == id {
				return data.Cycles[index], true
			}
		}
	case strings.HasPrefix(id, "workflow_run_"):
		for index := range data.WorkflowRuns {
			if data.WorkflowRuns[index].ID == id {
				return data.WorkflowRuns[index], true
			}
		}
	case strings.HasPrefix(id, "workflow_"):
		for index := range data.WorkflowDefinitions {
			if data.WorkflowDefinitions[index].ID == id {
				return data.WorkflowDefinitions[index], true
			}
		}
	}
	return nil, false
}

func (s *SQLiteStore) persistWorkspace(ctx context.Context, workspaceKey string, data domain.Bootstrap, event *domain.DomainEvent) error {
	return s.persistWorkspaceFrom(ctx, workspaceKey, nil, data, event)
}

// persistWorkspaceFrom persists data. When before is the stored metadata
// state, only the metadata fields that differ from it are encoded and written;
// otherwise the whole metadata document is compared against the stored rows.
func (s *SQLiteStore) persistWorkspaceFrom(ctx context.Context, workspaceKey string, before *domain.Bootstrap, data domain.Bootstrap, event *domain.DomainEvent) error {
	return s.persistWorkspaceOnto(ctx, workspaceKey, before, &data, event, nil)
}

// A bound session creation holds the epoch, not the project. One that committed
// while the deletion waited there is not in its cascade: run the deletion again.
func checkDeletedProjectIssues(ctx context.Context, tx *sqlTx, workspace string, event *domain.DomainEvent, before, after *domain.Bootstrap) error {
	if tx.dialect == "sqlite" || event == nil {
		return nil
	}
	var ids []string
	switch event.Type {
	case "project.deleted":
		ids = []string{event.AggregateID}
	case "migration.rolled_back":
		ids = removedRecordIDs(before.Projects, after.Projects, func(p *domain.Project) string { return p.ID })
	}
	for _, id := range ids {
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM issue_records WHERE workspace_key=? AND project_id=? LIMIT 1", workspace, id).Scan(new(int))
		if err == nil {
			return errors.Join(ErrConcurrentWrite, ErrDatabaseWriteBusy)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// persistWorkspaceOnto persists data like persistWorkspaceFrom. base, when
// set, names the records data's collections were loaded from (see
// recordBase): records committed elsewhere since are kept.
func (s *SQLiteStore) persistWorkspaceOnto(ctx context.Context, workspaceKey string, before *domain.Bootstrap, data *domain.Bootstrap, event *domain.DomainEvent, base *recordBase) error {
	var raw []byte
	if before == nil {
		var err error
		if raw, err = s.encodeWorkspaceMetadata(*data); err != nil {
			return err
		}
	}
	moving := false
	if event != nil {
		_, moving = teamParentChange(event.Type, event.Payload)
		if moving && before != nil {
			// The callback has already applied the patch, including any null
			// or unchanged parent field. Only an actual move copies members.
			id := event.AggregateID
			moving = before.TeamSettings[id].ParentTeamID != data.TeamSettings[id].ParentTeamID
		}
	}
	var options *sql.TxOptions
	if s.coldWrite != nil || ctx.Value(metadataWriteKey{}) != nil || moving || base != nil && len(base.progressProjects) > 0 {
		// A publishing writer also needs a current final revision sum.
		// Parent changes read the current subtree after locking its members.
		// Progress rebuilt in the transaction counts issue rows other servers
		// commit while it runs (see recordWriteTxOptions).
		options = s.recordTxOptions()
	}
	if event != nil && (event.Type == "webhook.deleted" || event.Type == "project.deleted" || event.Type == "migration.rolled_back") {
		// What commits while the deletion waits for its lock must be visible to
		// the read that follows (deleteLateWebhookFailures, checkDeletedProjectIssues).
		options = s.recordTxOptions()
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockTerminalChatRun(ctx, tx); err != nil {
		return err
	}
	// Failure records can commit independently of the workspace lock.
	// Reserve the SQLite writer before rereading the webhook on retry.
	if event != nil && (event.Type == "webhook.updated" || event.Type == "webhook.deleted") {
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
	}
	attachment := event != nil && event.Type == "document.attachment_created"
	authority, _ := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	journalPolicy := attachment && authority.epoch != "" && !strings.Contains(authority.epoch, ":revision:") && tx.dialect != "sqlite"
	if journalPolicy {
		if err := lockDocumentJournalMode(ctx, tx); err != nil {
			return err
		}
	}
	if attachment {
		if err := checkAttachmentAuthority(ctx, tx, data.Workspace.ID); err != nil {
			return err
		}
	}
	if err := tx.lockIssueFamilySession(ctx, workspaceKey, data.Workspace.ID); err != nil {
		return err
	}
	if moving {
		members := map[string]bool{}
		if tx.dialect != "sqlite" {
			accounts, err := lockTeamMoveAccounts(ctx, tx, *data, event.AggregateID, "")
			if err != nil {
				return err
			}
			members, err = lockTeamMoveMemberships(ctx, tx, *data, event.AggregateID, "", accounts, false)
			if err != nil {
				return err
			}
		}
		tx.teamMoveMembers = members
	}
	if before != nil {
		if err := s.recheckViewer(ctx, tx, workspaceKey, before.Viewer, &data.Viewer, false); err != nil {
			return err
		}
	}
	if attachment {
		if journalPolicy {
			if err := s.lockFallbackAttachment(ctx, tx, workspaceKey, before, data); err != nil {
				return err
			}
		} else if err := s.checkAttachmentPolicyEpoch(ctx, tx, workspaceKey, false); err != nil {
			return err
		}
	}
	if err := checkExpectedAuthzEpoch(ctx, tx, data.Workspace.ID); err != nil {
		return err
	}
	tx.batchImportJournal = event != nil && event.Type == "import.committed" && base.issueRecords() != nil &&
		len(data.Issues) > len(base.issues)+1
	if err := s.persistWorkspaceTx(ctx, tx, workspaceKey, before, data, raw, event, base); err != nil {
		return err
	}
	if s.coldWrite != nil {
		if err := s.prepareColdFullWrite(ctx, tx, workspaceKey, *data); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.coldWrite != nil && s.coldWrite.publishBase != nil {
		s.coldWrite.publishBase.projectLinks = tx.initiativeProjectLinks
	}
	s.dropMetadataCache(ctx, workspaceKey)
	return nil
}

// encodeWorkspaceMetadata splits the persisted metadata document from the
// record-backed collections it excludes.
func (s *SQLiteStore) encodeWorkspaceMetadata(data domain.Bootstrap) ([]byte, error) {
	data = compactImportInputs(data)
	data.Issues = nil
	data.Activities = nil
	data.Comments = nil
	data.Notifications = nil
	data.NotificationDeliveries = nil
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if len(raw) > s.maxStateBytes {
		return nil, fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	return raw, nil
}

// persistWorkspaceTx writes the metadata document, the non-nil record
// collections and the domain event inside tx. A nil collection is left as
// stored. With before (the stored metadata state) the metadata document is
// written as a delta and raw is unused. A cursor-only Pulse tick clears its
// event so the caller can skip publication.
func (s *SQLiteStore) persistWorkspaceTx(ctx context.Context, tx *sqlTx, workspaceKey string, before *domain.Bootstrap, target *domain.Bootstrap, raw []byte, event *domain.DomainEvent, base *recordBase) error {
	if started, ok := ctx.Value(importRecoveryKey{}).(string); ok && event != nil && event.Type == "import.failed" {
		// A retry may already be running under the same job ID.
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_states WHERE workspace_key=? AND `+s.jsonText("data", "workspace.deletionRequestedAt")+` IS NULL`+s.lockClause(), workspaceKey).Scan(&one)
		if err == nil {
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='importJobs' AND record_key=?
				AND `+s.jsonText("data", "status")+`='running' AND `+s.jsonText("data", "updatedAt")+`=?`+s.lockClause(), workspaceKey, event.AggregateID, started).Scan(&one)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoMutation
		}
		if err != nil {
			return err
		}
	}
	if event != nil && (event.Type == "export.completed" || event.Type == "export.recovering" || event.Type == "export.failed") {
		attempt, _ := ctx.Value(exportRecoveryKey{}).(string)
		if err := s.checkQueuedExport(ctx, tx, workspaceKey, event.AggregateID, attempt); err != nil {
			return err
		}
	}
	if event != nil && event.Type == "workspace.created" {
		if err := checkPurgeReservation(ctx, tx, workspaceKey); err != nil {
			return err
		}
	}
	inputData := *target
	data := compactImportInputs(inputData)
	issues := data.Issues
	activities, comments := data.Activities, data.Comments
	notifications := data.Notifications
	deliveries := data.NotificationDeliveries
	data.Issues = nil
	data.Activities = nil
	data.Comments = nil
	data.Notifications = nil
	data.NotificationDeliveries = nil
	if base != nil {
		if before != nil && event != nil && event.Type == "cycles.automatically_maintained" {
			tx.rolloverAdded = data.Cycles[min(len(before.Cycles), len(data.Cycles)):]
		}
		if before != nil && tx.dialect != "sqlite" {
			if err := lockReplacementMetadata(ctx, tx, workspaceKey, *before, data, base); err != nil {
				return err
			}
		}
		if before != nil && base.privateTeam != "" {
			// As in mutateFull, resolve issue users before overlaying the actor.
			refs := data
			refs.Users = before.Users
			if err := s.cleanPrivateTeamIssues(ctx, tx, workspaceKey, &refs, base); err != nil {
				return err
			}
		}
		if before != nil && issues != nil {
			if err := s.lockRetiredRecords(ctx, tx, workspaceKey, *before, data, base); err != nil {
				return err
			}
		}
		kinds := []string{}
		for kind, present := range map[string]bool{"delivery": deliveries != nil, "notification": notifications != nil, "activity": activities != nil, "comment": comments != nil} {
			if present {
				kinds = append(kinds, kind)
			}
		}
		slices.Sort(kinds)
		// Edits which only keep or remove existing issues can still merge
		// with unrelated creates. New rows depend on the loaded numbering.
		base.checkNumber = base.issues != nil && slices.ContainsFunc(issues, func(issue domain.Issue) bool {
			_, loaded := base.issues[issue.ID]
			return !loaded
		})
		base.checkNumber = base.checkNumber || base.issues != nil && event != nil && strings.HasPrefix(event.Type, "workflow_state")
		if err := s.lockReplacedRecords(ctx, tx, workspaceKey, base, issues != nil, kinds); err != nil {
			return err
		}
	}
	if err := writeImportInputs(ctx, tx, workspaceKey, inputData); err != nil {
		return err
	}
	if event != nil && event.Type == "pulse.summary_scheduled" {
		written, err := writePulseSummaryRows(ctx, tx, workspaceKey, notifications, deliveries)
		if err != nil {
			return err
		}
		if !written {
			*event = domain.DomainEvent{}
			event = nil
		}
		notifications, deliveries = nil, nil
	}
	if deliveries != nil {
		if err := syncContentRecordsFrom(ctx, tx, workspaceKey, "delivery", map[string][]domain.NotificationDelivery{"": deliveries}, data, base.contentKind("delivery")); err != nil {
			return err
		}
	}
	if notifications != nil {
		if err := syncContentRecordsFrom(ctx, tx, workspaceKey, "notification", notificationRecords(notifications), data, base.contentKind("notification")); err != nil {
			return err
		}
	}
	repository := s
	if s.coldParent != nil {
		repository = s.coldParent
	}
	contentCtx := ctx
	if event != nil && event.Type == "import.committed" && base.issueRecords() != nil &&
		len(issues) > len(base.issues)+1 {
		// Leave headroom above the 1 MiB page for bindings and escaping.
		if err := tx.readImportPacket(ctx); err != nil {
			return err
		}
		if tx.dialect != "mysql" || tx.importPacket >= 4<<20 {
			contentCtx = context.WithValue(ctx, importContentKey{}, repository)
		}
	}
	if activities != nil {
		if err := syncContentRecordsFrom(contentCtx, tx, workspaceKey, "activity", activities, data, base.contentKind("activity")); err != nil {
			return err
		}
	}
	if comments != nil {
		if err := syncContentRecordsFrom(contentCtx, tx, workspaceKey, "comment", comments, data, base.contentKind("comment")); err != nil {
			return err
		}
	}
	if issues != nil {
		if err := s.replaceIssueRecords(ctx, tx, workspaceKey, issues, data, base); err != nil {
			return err
		}
	}
	if before != nil && !scopedMetadataAlreadyPersisted(ctx) {
		stored := *before
		if event != nil {
			if err := s.deleteLateWebhookFailures(ctx, tx, workspaceKey, event.Type, before, &data); err != nil {
				return err
			}
		}
		if base != nil && len(base.progressProjects) > 0 {
			var err error
			if stored, err = s.rebuildProgressTx(ctx, tx, workspaceKey, stored, &data, base.progressProjects); err != nil {
				return err
			}
		}
		deltaBefore, deltaAfter := stored, data
		if event != nil && s.coldWrite != nil &&
			(event.Type == "initiative.created" || event.Type == "initiative.updated") {
			patched, err := s.writeInitiativeProjectLinks(ctx, tx, workspaceKey, stored.Projects, data.Projects)
			if err != nil {
				return err
			}
			if patched {
				// The callback's postimage is unchanged. The SQL patch has
				// already persisted its project links.
				deltaBefore.Projects = deltaAfter.Projects
			}
		}
		if event != nil && event.Type == "import.committed" && base.issueRecords() != nil && tx.journalToken != "" && len(deltaAfter.Projects) > 0 {
			// Locked digests and one page of capped search documents.
			if _, done, err := repository.tryMetadataWork(ctx, 256<<10+128*len(deltaAfter.Projects), true); err == nil {
				defer done()
				ctx = context.WithValue(ctx, fullProjectRowsKey{}, make(map[string][32]byte, len(deltaAfter.Projects)))
			}
		}
		if _, err := s.writeWorkspaceMetadataDelta(ctx, tx, workspaceKey, deltaBefore, &deltaAfter); err != nil {
			return err
		}
		if err := checkDeletedProjectIssues(ctx, tx, workspaceKey, event, before, &deltaAfter); err != nil {
			return err
		}
		// Records merged with another write's change go back to the caller,
		// which installs them (import inputs stay as the caller has them).
		source, destination := reflect.ValueOf(&deltaAfter).Elem(), reflect.ValueOf(target).Elem()
		for _, field := range persistedMetadataFields() {
			setRebasedField(field, destination.Field(field.index), source.Field(field.index))
		}
	} else if before == nil {
		tx.createWorkspace = event != nil && event.Type == "workspace.created"
		if err := writeWorkspaceMetadata(ctx, tx, workspaceKey, data.Workspace.ID, raw); err != nil {
			return err
		}
	}
	if tx.teamMoveMembers != nil {
		if _, err := syncTeamAncestorMembers(ctx, tx, *target, event.AggregateID, tx.teamMoveMembers); err != nil {
			return err
		}
	}
	if preserve, _ := ctx.Value(preserveSummarySelectionKey{}).(bool); !preserve {
		viewerRaw, _ := json.Marshal(s.viewer)
		if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
			viewerRaw, _ = json.Marshal(data.Viewer)
		}
		if err := writeAccountMetadata(ctx, tx, workspaceKey, viewerRaw); err != nil {
			return err
		}
	}
	if event != nil && event.Type == "application_policy.updated" {
		if err := insertInitialConnectorSecret(ctx, tx, workspaceKey, event.AggregateID); err != nil {
			return err
		}
	}
	if event != nil {
		if before != nil && (event.Type == "team.archived" || event.Type == "team.updated" || event.Type == "team.unarchived") {
			if err := tx.queueEstimateChanges(ctx, workspaceKey, before.TeamSettings, target.TeamSettings); err != nil {
				return err
			}
		}
		previous, err := storedEventPreviousValues(ctx, tx, workspaceKey, event.Type, event.AggregateID, event.PreviousValues)
		if err != nil {
			return err
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: []byte(event.Payload), PreviousValues: previous, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: data.Workspace.ID, WorkspaceKey: workspaceKey}); err != nil {
			return err
		}
	}
	return nil
}

func firstWorkspaceKey(workspaces map[string]domain.Bootstrap) string {
	keys := make([]string, 0, len(workspaces))
	for key := range workspaces {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

func (s *SQLiteStore) CreateWorkspace(ctx context.Context, name, urlKey, region string) (domain.Bootstrap, error) {
	return s.CreateWorkspaceWith(ctx, name, urlKey, region, nil)
}

// WorkspaceSeed adds starter content (the "Getting started" issues) to a new
// workspace's defaults before they are first persisted. data.Viewer is the
// workspace creator.
type WorkspaceSeed func(data *domain.Bootstrap) error

// CreateWorkspaceWith creates a workspace like CreateWorkspace and lets seed
// add starter content in the same write, so a workspace never exists without
// it (or with half of it).
func (s *SQLiteStore) CreateWorkspaceWith(ctx context.Context, name, urlKey, region string, seed WorkspaceSeed) (domain.Bootstrap, error) {
	if s.metadataResidency == nil {
		return domain.Bootstrap{}, ErrBoundedMetadataCoverage
	}
	if s.coordinator == nil {
		return s.createResidentWorkspace(ctx, name, urlKey, region, seed)
	}
	var created domain.Bootstrap
	err := s.coordinator.WithWorkspaceLock(ctx, "__workspace_catalog__", func() error {
		if err := s.ReloadAllWorkspaces(ctx); err != nil {
			return err
		}
		var err error
		created, err = s.createResidentWorkspace(ctx, name, urlKey, region, seed)
		return err
	})
	if err == nil {
		s.publishWorkspaceEvent(ctx, created.Workspace.URLKey, "workspace.created", created.Workspace.ID, map[string]string{"urlKey": created.Workspace.URLKey})
	}
	return created, err
}

// createWorkspaceLocked is the workspace creation write. The caller holds writeMu
// through publication. Keep mu free during SQL so readers with a connection
// can finish their policy checks. persisted reports the metadata commit.
func (s *SQLiteStore) createWorkspaceLocked(ctx context.Context, name, urlKey, region string, seed WorkspaceSeed, persisted *bool) (domain.Bootstrap, error) {
	if s.HasWorkspace(urlKey) {
		return domain.Bootstrap{}, ErrWorkspaceKeyTaken
	}
	// Rows still under the key (a deleted workspace's that were never
	// purged, or written under a renamed workspace's previous key) would
	// appear in the new workspace.
	if table, err := s.workspaceKeyInUse(ctx, urlKey); err != nil {
		return domain.Bootstrap{}, err
	} else if table != "" {
		return domain.Bootstrap{}, ErrWorkspaceKeyTaken
	}
	s.mu.Lock()
	viewer := s.viewer
	if actor, ok := actorFromContext(ctx); ok {
		viewer = actor
	}
	if viewer.ID == "" {
		viewer = bootstrapViewer()
		s.viewer = viewer
	}
	s.mu.Unlock()
	data := EmptyWorkspace(name, urlKey, region, viewer)
	if seed != nil {
		if err := seed(&data); err != nil {
			return domain.Bootstrap{}, fmt.Errorf("seed workspace: %w", err)
		}
		normalize(&data)
	}
	event := &domain.DomainEvent{ID: idgen.New("evt_"), Type: "workspace.created", AggregateID: data.Workspace.ID, Payload: json.RawMessage(fmt.Sprintf(`{"urlKey":%q}`, urlKey)), CreatedAt: time.Now().UTC()}
	if err := s.persistWorkspace(ctx, urlKey, data, event); err != nil {
		return domain.Bootstrap{}, err
	}
	*persisted = true
	now := formatStoredTime(time.Now())
	if _, err := s.db.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,display_name=excluded.display_name,active=excluded.active,updated_at=excluded.updated_at`, viewer.ID, nullableString(viewer.Email), viewer.Name, viewer.DisplayName, viewer.AvatarURL, "", nullableTime(viewer.EmailVerified, time.Now().UTC()), boolInt(viewer.Active), now, now); err != nil {
		return domain.Bootstrap{}, fmt.Errorf("auth user: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,user_id) DO UPDATE SET role=excluded.role,status=excluded.status,joined_at=excluded.joined_at,last_seen_at=excluded.last_seen_at`, data.Workspace.ID, viewer.ID, "owner", "active", now, now); err != nil {
		return domain.Bootstrap{}, fmt.Errorf("workspace membership: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO auth_account_state(user_id,last_workspace_key,updated_at) VALUES(?,?,?) ON CONFLICT(user_id) DO UPDATE SET last_workspace_key=excluded.last_workspace_key,updated_at=excluded.updated_at`, viewer.ID, urlKey, now); err != nil {
		return domain.Bootstrap{}, fmt.Errorf("auth account state: %w", err)
	}
	if len(data.Teams) > 0 {
		_, _ = s.db.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?) ON CONFLICT(workspace_id,team_id,user_id) DO UPDATE SET role=excluded.role,joined_at=excluded.joined_at`, data.Workspace.ID, data.Teams[0].ID, viewer.ID, "owner", now)
	}
	return data, nil
}

func (s *SQLiteStore) UpdateWorkspace(ctx context.Context, workspaceKey string, workspace domain.Workspace) (domain.Bootstrap, error) {
	if s.metadataResidency != nil {
		// COLD: the literal legacy update on the COLD facade, which answers
		// and writes the complete workspace (default_cold.go). A
		// rename also publishes the new key and drops the old one.
		next := workspace.URLKey
		if next == "" {
			next = workspaceKey
		}
		if next != workspaceKey && s.metadataResidency.requireCoverage {
			// A legacy replica can leave journal work and a newer canonical
			// image at the old key. Reconcile both before moving the rows.
			if err := s.ReloadWorkspace(ctx, workspaceKey); err != nil {
				return domain.Bootstrap{}, err
			}
		}
		var updated domain.Bootstrap
		err := s.coldLegacyWrite(ctx, workspaceKey, func(ctx context.Context, facade *SQLiteStore) error {
			var err error
			updated, err = facade.UpdateWorkspace(ctx, workspaceKey, workspace)
			return err
		}, next)
		if err == nil {
			if next != workspaceKey && !s.HasWorkspace(next) {
				// Legacy work can also commit between the refresh and move.
				// The rename has committed, so repair before serving the new
				// key without turning a deferred install into a failed write.
				if err := s.ReloadWorkspace(context.WithoutCancel(ctx), next); err != nil {
					s.markUnpublished(next)
					slog.Warn("bounded metadata: renamed workspace refresh deferred")
				}
			}
			s.setLastWorkspaceKey(next)
		}
		return updated, err
	}
	if s.coordinator == nil {
		updated, err := s.updateWorkspace(ctx, workspaceKey, workspace)
		if errors.Is(err, ErrNoMutation) {
			return updated, nil
		}
		return updated, err
	}
	var updated domain.Bootstrap
	err := s.withWorkspaceWriteLock(ctx, "__workspace_catalog__", func() error {
		update := func() error {
			// The facade only owns this workspace. The destination key is
			// checked in SQL under the catalog lock by updateWorkspace.
			var err error
			updated, err = s.updateWorkspace(ctx, workspaceKey, workspace)
			return err
		}
		if workspace.URLKey == "" || workspace.URLKey == workspaceKey {
			return update()
		}
		// A rename also waits for writers of the workspace on other
		// servers, so none writes under the old key while its rows move.
		return s.withWorkspaceWriteLock(ctx, workspaceKey, update)
	})
	if errors.Is(err, ErrNoMutation) {
		return updated, nil
	}
	if err == nil {
		s.publishWorkspaceEvent(ctx, updated.Workspace.URLKey, "workspace.updated", updated.Workspace.ID, map[string]string{"previousUrlKey": workspaceKey, "urlKey": updated.Workspace.URLKey})
	}
	return updated, err
}

func (s *SQLiteStore) updateWorkspace(ctx context.Context, workspaceKey string, workspace domain.Workspace) (updated domain.Bootstrap, err error) {
	// Writers are held off for the whole update; readers only while the
	// transaction runs and the result is installed, not while a rename
	// copies objects (workspace_rename.go).
	if err := s.writeMu.LockContext(ctx); err != nil {
		return domain.Bootstrap{}, err
	}
	defer s.writeMu.Unlock()
	data, ok := s.storedWorkspace(workspaceKey)
	if !ok {
		return domain.Bootstrap{}, fmt.Errorf("workspace not found")
	}
	if workspace.URLKey == "" {
		workspace.URLKey = workspaceKey
	}
	renaming := workspace.URLKey != workspaceKey
	if renaming {
		if s.coldWrite != nil {
			// The COLD facade was admitted before the shared write lock.
			// An old replica's write can have advanced SQL since then.
			if err := s.refreshWorkspaceCopy(ctx, workspaceKey); err != nil {
				return domain.Bootstrap{}, err
			}
			data, _ = s.storedWorkspace(workspaceKey)
		}
		if _, exists := s.storedWorkspace(workspace.URLKey); exists {
			return domain.Bootstrap{}, ErrWorkspaceKeyTaken
		}
	}
	workspace.ID = data.Workspace.ID
	workspace.CreatedAt = data.Workspace.CreatedAt
	// The region is declared at creation and never changes.
	workspace.Region = data.Workspace.Region
	if current := data.Workspace; workspace.Name == current.Name && workspace.URLKey == current.URLKey && workspace.Icon == current.Icon && workspace.LogoURL == current.LogoURL && workspace.Color == current.Color && workspace.Region == current.Region {
		// The current values again: nothing is written or published.
		return data, ErrNoMutation
	}
	var move *workspaceKeyMove
	if renaming {
		// A workspace whose purge started keeps the key its receipt names.
		if started, err := s.workspacePurgeStarted(ctx, data.Workspace.ID); err != nil {
			return domain.Bootstrap{}, err
		} else if started {
			return domain.Bootstrap{}, ErrWorkspacePurging
		}
		// Rows still under the new key (a deleted workspace's, or written
		// under another workspace's previous key) would join this one.
		if table, err := s.probeWorkspaceKey(ctx, workspace.URLKey, true); err != nil {
			return domain.Bootstrap{}, err
		} else if table != "" {
			return domain.Bootstrap{}, ErrWorkspaceKeyTaken
		}
		if move, err = s.prepareWorkspaceKeyMove(ctx, data, workspaceKey, workspace.URLKey, false, nil); err != nil {
			return domain.Bootstrap{}, fmt.Errorf("prepare workspace rename: %w", err)
		}
		defer func() {
			if !MayHaveCommitted(err) {
				s.finishWorkspaceKeyMove(ctx, move, err == nil)
			}
		}()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	before := data
	data.Workspace = workspace
	renameTeam := len(data.Teams) == 1 && strings.EqualFold(data.Teams[0].Name, before.Workspace.Name)
	prepared := data
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		data = prepared
		if renameTeam {
			// The rebase merges peer fields into the edited team in place.
			data.Teams = slices.Clone(prepared.Teams)
			data.Teams[0].Name = workspace.Name
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// Hold the workspace identity through the move or inline changes.
		// A rename and the first purge receipt lock the same row by ID.
		if renaming {
			err = s.lockPurgeKey(ctx, tx, workspace.ID, workspaceKey)
			if errors.Is(err, ErrWorkspaceKeyReused) {
				return ErrConcurrentWrite
			}
		} else {
			// Never let the delta's missing-root fallback recreate a moved key.
			var currentID string
			err = tx.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?"+s.lockClause(), workspaceKey).Scan(&currentID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && currentID != workspace.ID {
				return ErrConcurrentWrite
			}
		}
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if renaming {
			var pending int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_deletion_receipts WHERE workspace_id=? AND status=?", workspace.ID, WorkspacePurgePurging).Scan(&pending); err != nil {
				return err
			}
			if pending != 0 {
				return ErrWorkspacePurging
			}
			if err := checkPurgeReservation(ctx, tx, workspace.URLKey); err != nil {
				return err
			}
			// Search entries have to move before the metadata update. Hold
			// the source rows before moving issue records or their versions.
			if err := lockWorkspaceMetadataForRename(ctx, tx, workspaceKey); err != nil {
				return err
			}
			// Every other workspace_key table, JSON naming the workspace,
			// credential IDs and token references derived from the key. The
			// search documents move before the records: on PostgreSQL and MySQL
			// a trigger writes the moved records' documents under the new key.
			if _, err := s.applyWorkspaceKeyMove(ctx, tx, move); err != nil {
				return err
			}
			// An issue edit can commit without the coordinator. Once its issue
			// row has moved, the old key cannot be used to edit it again. Under
			// read committed, detect jobs inserted after the queue was moved.
			var late int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM post_commit_jobs WHERE workspace_key=? AND kind=? LIMIT 1`, workspaceKey, PostCommitProjectProgress).Scan(&late)
			if err == nil {
				return ErrConcurrentWrite
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET workspace_key=? WHERE workspace_key=?`, workspace.URLKey, workspaceKey); err != nil {
				return err
			}
			if err := recordWorkspaceRename(ctx, tx, workspace.ID, workspaceKey, workspace.URLKey, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workspace_states SET workspace_key=? WHERE workspace_key=?`, workspace.URLKey, workspaceKey); err != nil {
				return err
			}
		}
		// Only workspace settings and the matching default team can change.
		// The facade can omit histories and a progress worker can commit while
		// external objects are being copied. Keep both row and inline projects
		// as stored, including any publication whose job has already been removed.
		if err := s.persistMetadataTx(ctx, tx, workspace.URLKey, before, &data); err != nil {
			return err
		}
		viewerRaw, _ := json.Marshal(s.viewer)
		if err := writeAccountMetadata(ctx, tx, workspace.URLKey, viewerRaw); err != nil {
			return err
		}
		payload, _ := json.Marshal(workspace)
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: idgen.New("evt_"), Type: "workspace.updated", AggregateID: workspace.ID, Payload: payload, CreatedAt: now.Format(time.RFC3339Nano), WorkspaceID: workspace.ID}); err != nil {
			return err
		}
		if err := commitWorkspaceKeyMove(ctx, tx, move); err != nil {
			return err
		}
		return nil
	}, nil)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if renaming {
		// Accounts moved to the new key in the transaction; caches are
		// dropped once the old objects are gone (finishWorkspaceKeyMove).
		s.forgetChatSnapshotFlag(workspaceKey, workspace.URLKey)
		s.issueGroupCounts.drop(workspaceKey)
		s.issueGroupCounts.drop(workspace.URLKey)
	}
	delete(s.workspaces, workspaceKey)
	s.forgetCopyRevisionLocked(workspaceKey)
	domain.RebuildTeamDirectory(&data)
	s.setWorkspaceLocked(workspace.URLKey, data)
	s.lastWorkspaceKey = workspace.URLKey
	return data, nil
}

func (s *SQLiteStore) ScheduleWorkspaceDeletion(ctx context.Context, workspaceKey string) (domain.Workspace, error) {
	ctx = WithColdWork(ctx, "schedule workspace deletion")
	var updated domain.Workspace
	err := s.MutateWorkspace(ctx, workspaceKey, "workspace.deletion_scheduled", workspaceKey, nil, func(data *domain.Bootstrap) error {
		if data.Workspace.DeletionRequestedAt != nil {
			updated = data.Workspace
			return nil
		}
		now := time.Now().UTC()
		data.Workspace.DeletionRequestedAt = &now
		updated = data.Workspace
		return nil
	})
	return updated, err
}

// CancelWorkspaceDeletion keeps a workspace scheduled for deletion. Once the
// permanent purge started it returns ErrWorkspacePurging.
func (s *SQLiteStore) CancelWorkspaceDeletion(ctx context.Context, workspaceKey string) (domain.Workspace, error) {
	ctx = WithColdWork(ctx, "cancel workspace deletion")
	var updated domain.Workspace
	err := s.withDeletionLock(ctx, workspaceKey, func() error {
		if data, ok, err := s.WorkspaceMetadataFieldsContext(ctx, workspaceKey); err != nil {
			return err
		} else if ok {
			if started, err := s.workspacePurgeStarted(ctx, data.Workspace.ID); err != nil {
				return err
			} else if started {
				return ErrWorkspacePurging
			}
		}
		return s.MutateWorkspace(ctx, workspaceKey, "workspace.deletion_canceled", workspaceKey, nil, func(data *domain.Bootstrap) error {
			data.Workspace.DeletionRequestedAt = nil
			updated = data.Workspace
			return nil
		})
	})
	return updated, err
}

func (s *SQLiteStore) WorkspaceAccessStatus(ctx context.Context, workspaceKey, userID string) (exists bool, hasMembership bool, role string, data domain.Bootstrap, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	bootstrap, found := s.workspaces[workspaceKey]
	if !found {
		return false, false, "", domain.Bootstrap{}, false
	}
	exists = true
	data = bootstrap
	if userID == "" {
		return exists, false, "", data, true
	}
	role, status, err := s.WorkspaceRole(ctx, bootstrap.Workspace.ID, userID)
	if err != nil || status != "active" {
		return exists, false, "", data, true
	}
	return exists, true, role, data, true
}

// DeleteWorkspace permanently deletes a workspace now: it leaves the catalog,
// then every row it owns and its offloaded content are deleted
// (PurgeWorkspaceRows). Uploaded files are the server's to delete, which also
// records a receipt (cmd/server/workspace_deletion.go); scheduled deletion
// goes through there.
func (s *SQLiteStore) DeleteWorkspace(ctx context.Context, workspaceKey string) error {
	data, ok := s.BootstrapFor(workspaceKey)
	if !ok && s.coordinator != nil {
		if err := s.ReloadAllWorkspaces(ctx); err != nil {
			return err
		}
		data, ok = s.BootstrapFor(workspaceKey)
	}
	if !ok {
		return fmt.Errorf("workspace not found")
	}
	target := WorkspacePurgeTarget{Key: workspaceKey, ID: data.Workspace.ID}
	if err := s.RemoveWorkspaceFromCatalog(ctx, target, nil); err != nil {
		return err
	}
	return s.PurgeWorkspaceRows(ctx, target, map[string]int64{})
}

func (s *SQLiteStore) publishWorkspaceEvent(ctx context.Context, workspaceKey, eventType, aggregateID string, payload any) {
	sink := s.realtime()
	if sink == nil {
		return
	}
	raw, _ := json.Marshal(payload)
	actor, _ := actorFromContext(ctx)
	sink(workspaceKey, domain.RealtimeEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: raw, CreatedAt: time.Now().UTC()})
}

func (s *SQLiteStore) Events(ctx context.Context, aggregateID string) ([]domain.DomainEvent, error) {
	query := `SELECT id,event_type,aggregate_id,payload,previous_values,created_at FROM domain_events`
	args := []any{}
	if aggregateID != "" {
		query += ` WHERE aggregate_id = ?`
		args = append(args, eventAggregateKey(aggregateID))
	}
	query += ` ORDER BY created_at ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []domain.DomainEvent
	for rows.Next() {
		var event domain.DomainEvent
		var created string
		var previous sql.NullString
		if err := rows.Scan(&event.ID, &event.Type, &event.AggregateID, &event.Payload, &previous, &created); err != nil {
			return nil, err
		}
		if previous.Valid && previous.String != "" {
			event.PreviousValues = json.RawMessage(previous.String)
		}
		event.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		events = append(events, event)
	}
	// RFC3339Nano drops trailing zeros, so lexical SQL order can place a later
	// fractional timestamp before an earlier one. Compare decoded instants.
	slices.SortStableFunc(events, func(a, b domain.DomainEvent) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return events, rows.Err()
}
