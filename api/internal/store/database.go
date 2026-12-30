package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/objectstore"
	"flow/api/internal/telemetry"

	_ "github.com/go-sql-driver/mysql"
	"golang.org/x/sync/semaphore"
	_ "modernc.org/sqlite"
)

type DatabaseConfig struct {
	Driver              string
	URL                 string
	Path                string
	FixtureProfile      string
	FixturePassword     string
	MaxOpenConns        int
	MaxIdleConns        int
	ConnMaxLifetime     time.Duration
	MaxStateBytes       int
	MaxTransactionBytes int
	// ContentStore receives offloaded bodies (document revision content,
	// large agent transcript parts) when FLOW_STORAGE_DRIVER=s3; without it
	// they are kept gzip-compressed in the metadata_blobs table.
	ContentStore objectstore.Store
	// AgentOffloadBytes is the size above which an agent transcript part is
	// offloaded (default 8 KiB).
	AgentOffloadBytes int
	// ContentCacheBytes bounds the in-process cache of offloaded bodies that
	// workspace reloads read instead of the database or object store.
	ContentCacheBytes int
	// SearchIndexMaxChars caps the text indexed for full-text search per
	// issue and per document (default 20,000; 0 indexes everything).
	SearchIndexMaxChars int
	// MigrationLockTimeout bounds how long startup waits for another server
	// that is running the schema work on the same database (default
	// DefaultStartupLockTimeout).
	MigrationLockTimeout time.Duration
	// AuthorizationStatementTimeout bounds live authorization reads.
	AuthorizationStatementTimeout time.Duration
	// MetadataSpoolBytes sets the process disk quota from the configuration
	// file. Zero uses the process default.
	MetadataSpoolBytes int64
	// RecordJournalCapture is server.database.recordJournalCapture: auto
	// (default), triggers or application (record_capture_mode.go).
	RecordJournalCapture string
	// DocumentCheckpoints admits compact editor snapshots under the bounded
	// record journal. Nil selects the database driver's default.
	DocumentCheckpoints *bool
	// ProjectProgressCompaction enables the compact progress writer and backfill.
	ProjectProgressCompaction bool
	// Telemetry observes startup and store-owned background work when enabled.
	Telemetry *telemetry.Recorder
}

func (s *SQLiteStore) SmallRecordWritesEnabled() bool {
	return s.BoundedMetadataEnabled() && s.metadataResidency.requireCoverage
}

type sqlDatabase struct {
	*sql.DB
	store                         *SQLiteStore // owner of retained work in row-level persistence hooks
	authorizationStatementTimeout time.Duration
	dialect                       string
	maxTransactionBytes           int
	projectProgressCompaction     bool
	projectLinkQuery              string // PostgreSQL catalog verified under the startup lock
	labelDeleteOnce               sync.Once
	labelDeleteSlots              *semaphore.Weighted
	labelDeleteLimit              int64
	labelDeleteMetadata           *semaphore.Weighted
	// notified receives the notifications a committed transaction created
	// (or brought back as unread news), for the notification.created
	// realtime signal.
	notified atomic.Pointer[func([]notificationSignal)]
	// content offloads large metadata bodies (content_offload.go).
	content                      *contentOffload
	documentCheckpointsRequested bool
	documentCheckpointsDefaultOn bool
	documentCheckpointRollout    atomic.Bool
	legacyDocumentPacking        atomic.Bool
	recoverDocumentCheckpoints   atomic.Bool
	packedDocuments              atomic.Bool
	committedNumbers             committedNumberQueue
	metadataCommits              [64]atomic.Uint64

	// searchMaxChars caps the text indexed per issue and per document; 0
	// indexes everything.
	searchMaxChars int
	// SQLite WAL pools keep search and other snapshot reads away from the writer.
	sqliteWriter       writeLockQueue
	sqlitePreparer     writeLockQueue
	sqliteCoordinated  atomic.Bool
	snapshots          *sql.DB
	useSQLiteSnapshots bool // route non-search read transactions as well
	// sqliteReads serves standalone queries without waiting for the sole
	// writer or taking a connection needed by a retained snapshot.
	sqliteReads *sql.DB
	// critical serves short statements and at most one initial MySQL
	// event numbering transaction at a time (critical_reads.go).
	critical *sql.DB
	// authorizationControl interrupts cancelled MySQL reads independently
	// of the serving connections.
	authorizationControl *sql.DB
	// commitHooks lets tests pause a transaction around its commit
	// (change_cursor_test.go); nil in production.
	commitHooks         atomic.Pointer[commitHooks]
	journalReady        atomic.Bool
	journalSQLFlush     *sql.Stmt
	journalWrites       map[string]*sql.Stmt
	journalCommitHook   atomic.Pointer[recordJournalCommitHook]
	journalRollbackHook atomic.Pointer[recordJournalRollbackHook]
	journalStop         context.CancelFunc
	journalWorkers      sync.WaitGroup
	// boundedCatalog: a bounded store serves this database, so the journal
	// flush opens the catalog checkpoint of a collection a write starts
	// (bounded_catalog_collections.go).
	boundedCatalog atomic.Bool
	// utf8Repair: PostgreSQL's flow_utf8 is the repair decoder, so a write
	// of a raw invalid UTF-8 body needs no switch (postgres_utf8_decoder.go).
	utf8Repair atomic.Bool
	// appCapture: MySQL journal inputs are recorded by the writer's
	// transaction instead of triggers (record_capture.go). captureTriggers:
	// triggers may still be installed, so writers also identify themselves
	// to them with the session token.
	appCapture, captureTriggers atomic.Bool
}

// commitHooks run inside sqlTx.Commit: beforeCommit once the transaction's
// events have their sequencing rows (before the rows every writer shares),
// afterCommit once it committed (before its events are numbered),
// afterSequence when Commit is about to return, which is before the writer
// drops any cached copy of what it changed.
type commitHooks struct {
	commitAnswer                             func(*sqlTx) error
	commitSQL                                func(*sqlTx) error
	metadataShard                            func(*sqlTx, string) int
	afterMetadataStamps                      func(*sqlTx)
	beforeMetadataCheck                      func(*sqlTx, context.CancelFunc)
	beforeCommit, afterCommit, afterSequence func(tx *sqlTx)
}

type sqlTx struct {
	*sql.Tx
	readOnly    bool
	preparation bool
	// Only native read-only network transactions with explicitly requested
	// snapshot isolation. Keep manually wrapped or moving readers conservative.
	repeatableRead      bool
	readCommitted       bool
	dialect             string
	maxTransactionBytes int
	writtenBytes        int
	writeErr            error
	database            *sqlDatabase
	projectRoot         *projectWriteRoot
	signals             []notificationSignal
	revocations         []domain.WebhookDelivery
	issueInbox          *recordBase
	deletedParents      map[string]bool
	rolloverAdded       []domain.Cycle
	rolloverWorkspace   string
	rolloverField       []string // Sorted keys from the full field lock before an epoch check.
	inboxReads          map[contentRecordKey]inboxRead
	// issueCounts: the issue counter deltas and revisions this transaction
	// applies when it commits (issue_stats.go).
	issueCounts *pendingIssueCounts
	// Split projects affected by this attempt, attached to its source event.
	progressJobs []string
	// Explicit issue target protected by a row lock or the session epoch.
	issueProjectTarget string
	// A full workspace move locks members before records and adds ancestor
	// memberships after the records, when it can advance the access epoch.
	teamMoveMembers map[string]bool
	createWorkspace bool // The first write must claim a fresh key after syncing seed activities.
	// rebasedMetadata: the metadata records this transaction locked and
	// compared with the writer's copy (metadata_record_merge.go).
	rebasedMetadata    map[metadataRecordKey]bool
	oauthArrays        []string                   // shapes checked before locking application and grant records
	metadataRootNoWait bool                       // a record or authorization epoch lock may already be held
	deltaInserts       map[metadataRecordKey]bool // non-nil while the delta holds its ordered record locks
	// expectedEpoch: the policy epoch this transaction was decided at and
	// does not hold yet (authz_epoch.go).
	expectedEpoch       *expectedAuthzEpoch
	familyDeadline      time.Time
	checkEditorDeadline func() error
	// Absent keys reserved by this transaction, cleaned before commit.
	fenceReservations map[string][]RecordKey
	// metadataWritten: a metadata record or the workspace document changed,
	// so the shared metadata cache must be dropped after commit.
	metadataWritten  bool
	checkpointPacked bool
	releaseConn      func()
	sqliteConn       *sql.Conn
	// The COLD publisher may use this receipt only for a committed transaction.
	initiativeProjectLinks initiativeProjectLinks
	// sequencing: the change-log events this transaction inserted without a
	// cursor; they are queued at commit and numbered after it
	// (event_sequencer.go).
	sequencing []pendingEventSequence
	// cacheRevisions: the workspace cache revisions this transaction
	// advances as its last statements (cache_revisions.go).
	cacheRevisions map[cacheRevisionKey]bool
	ctx            context.Context
	// numbering: this transaction assigns change-log cursors
	// (sequenceWorkspaceBatch); commit hooks skip it.
	numbering bool
	// utf8Repair: this transaction switched PostgreSQL to the repair
	// decoder (postgres_utf8_decoder.go).
	utf8Repair bool
	// audit: the mutation whose staged audit entries this transaction
	// inserts when it commits (audit_events.go).
	audit                  *auditCollector
	journalToken           string
	batchIssueJournal      bool
	commentCreateJournal   bool
	batchImportJournal     bool
	indexRollover          func()
	releaseRollover        func()
	rolloverActivities     map[string]string
	rolloverStored         map[contentRecordKey]bool
	importPacket           int
	journalRepair          bool
	journalBudget          *recordJournalBudgetState
	journalFinal           bool
	retiredWorkspaceKey    string
	journalCounts          map[string]bool
	labelCatalogWorkspace  string
	labelDeletionWorkspace string
	labelCascadeWorkspace  string
	journalOrder           recordJournalOrder
	journalCatalogInputs   map[recordJournalDirty]recordJournalCatalogInput
	patchedProject         *recordJournalDirty
	metadataCommitStamps   map[string]*metadataCommitStamp
	writeLockAcquired      time.Time
	// commitStarted means that a failed Commit may have committed. It stays
	// false if the database refused COMMIT and rolled the transaction back.
	commitStarted bool
	sqliteRead    bool
	// Staged input must be consumed and deleted before its write commits.
	metadataSQLStages      int
	metadataSQLStageOwners map[string]*metadataSQLWriteStage
	// metadataWrites counts statements that may change rows (writes,
	// savepoint rollbacks, the transaction's end). Scoped metadata read
	// windows (collection_snapshot.go) are valid only while it
	// is unchanged.
	metadataWrites    uint64
	projectSession    *lockedProjectSession
	mayDirtyDocuments bool
	journalPageStable bool
	// journalSession: the MySQL session token and active marker are set for
	// triggers (record_journal.go), so the transaction's end clears them.
	journalSession bool
	// readTag marks the SELECTs of a read-only MySQL transaction, whose
	// statements stopReadInterrupt's callback stops when the transaction's
	// context ends first (mysql_read_interrupt.go).
	readTag           string
	stopReadInterrupt func() bool
}

// notificationSignal names a notification that is news to its recipient.
type notificationSignal struct {
	workspace, id, recipient string
}

var ErrTransactionWriteBudget = errors.New("transaction write budget exceeded")

// Commit writes what the transaction queued for its end, commits, and numbers
// the change-log events it inserted. Statement order matters: the events'
// sequencing rows come after every read and write the events describe
// (event_sequencer.go), and the rows every writer of a workspace shares (issue
// counters, cache revisions) come last, so a writer holds them only while it
// commits.
func (tx *sqlTx) Commit() error { return tx.commit(nil) }

func (tx *sqlTx) commit(install func() error) error {
	return tx.commitChecked(install, nil)
}

func (tx *sqlTx) commitChecked(install, check func() error) (err error) {
	defer telemetry.Begin(tx.ctx, telemetry.Commit).End()
	if telemetry.Enabled() {
		defer func() { recordTransactionConflict(tx.ctx, tx.dialect, err, false) }()
	}
	tx.metadataWrites++
	if tx.writeErr != nil {
		_ = tx.Rollback()
		return tx.writeErr
	}
	if err := tx.holdExpectedAuthzEpoch(tx.context()); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, d := range tx.revocations {
		if _, err := tx.database.store.insertWebhookDelivery(tx.context(), tx, d, millis(d.CreatedAt), 0, []byte("[]")); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	// A progress selection belongs to a single source event. Never commit
	// issue changes if a writer forgot to persist that event and its jobs.
	if len(tx.progressJobs) != 0 {
		_ = tx.Rollback()
		return ErrBoundedMetadataCoverage
	}
	// Event numbering runs after commit and inherits the canonical
	// writer's context. It does not write a document or consume a receipt.
	if tx.database != nil && tx.database.recoverDocumentCheckpoints.Load() && !tx.numbering {
		if err := tx.finishDocumentCheckpoint(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	lateJournal := tx.journalToken != "" && tx.dialect == "sqlite" && !tx.journalRepair && tx.database.journalCommitHook.Load() == nil && tx.hooks() == nil
	flushJournal := func() error {
		if tx.journalToken == "" {
			return nil
		}
		defer telemetry.Begin(tx.ctx, telemetry.CommitJournal).End()
		return tx.flushRecordJournal()
	}
	if !lateJournal {
		if err := flushJournal(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.queueEventSequencing(); err != nil {
		_ = tx.Rollback()
		return err
	}
	hooks := tx.hooks()
	if hooks != nil && hooks.beforeCommit != nil {
		hooks.beforeCommit(tx)
	}
	if tx.writeErr != nil {
		_ = tx.Rollback()
		return tx.writeErr
	}
	// The audit chain head is a row every audited write of the workspace
	// shares: it is locked late, just before the counters every writer shares.
	deferredErr := tx.flushAudit()
	if deferredErr == nil {
		if lateJournal && tx.issueCounts != nil {
			tx.journalCounts = tx.issueCounts.revisions
		}
		deferredErr = tx.flushIssueCounts()
	}
	if deferredErr != nil {
		if err := tx.retryLegacyRecordJournalBudget(deferredErr); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.finishRecordJournalSavepoint(); err != nil {
		_ = tx.Rollback()
		return err
	}
	pending := make([]metadataCommitInterval, 0, 1)
	if tx.dialect != "sqlite" && tx.database != nil && (len(tx.cacheRevisions) != 0 || tx.retiredWorkspaceKey != "") {
		defer func() {
			for _, c := range pending {
				c.finish()
			}
		}()
		count := func(workspace string) {
			slots := &tx.database.metadataCommits
			slot := &slots[uint32(sequencingLockKey(workspace))%uint32(len(slots))]
			pending = append(pending, metadataCommitInterval{workspace, slot, slot.Add(1)})
		}
		for key := range tx.cacheRevisions {
			if key.kind == cacheKindMetadata {
				count(key.workspace)
			}
		}
		// A rename retires the old revision rows and their publication proof.
		if tx.retiredWorkspaceKey != "" {
			count(tx.retiredWorkspaceKey)
		}
	}
	// A write following its copy's metadata revision reads it here, after
	// its other statements and before its own increment
	// (metadata_copy_revision.go).
	write := tx.metadataWriteOf()
	var revision int64
	var revisionErr error
	if write != nil {
		var stamp copyStamp
		stamp, revisionErr = readMetadataStamp(tx.context(), tx, write.workspace)
		revision = stamp.revision
		if revisionErr == nil && stamp.workspaceID != write.base.workspaceID {
			revisionErr = errors.New("workspace replaced")
		}
	}
	for workspace, capture := range tx.metadataCommitStamps {
		if tx.cacheRevisions[cacheRevisionKey{workspace, cacheKindMetadata}] {
			capture.ownAdvance = 1
		}
	}
	// Keep the keys through COMMIT even for workspaces without a
	// publication stamp. SQLite can flush and detach this map below.
	revisions := tx.cacheRevisions
	if lateJournal {
		// SQLite has one writer. After audit/count work and the copy's stamp
		// read, bounded maintenance can also flush queued cache revisions.
		tx.journalFinal = true
		if err := flushJournal(); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.finishRecordJournalSavepoint(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if len(tx.fenceReservations) != 0 {
		if err := tx.releaseRecordReservations(); err != nil {
			_ = tx.Rollback()
			if write != nil {
				write.fail()
			}
			return err
		}
	}
	if revisions == nil {
		// The journal can queue the first revision itself.
		revisions = tx.cacheRevisions
	}
	if err := tx.flushCacheRevisions(); err != nil {
		_ = tx.Rollback()
		if write != nil {
			write.fail()
		}
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.readMetadataCommitStamps(); err != nil {
		_ = tx.Rollback()
		if write != nil {
			write.fail()
		}
		return err
	}
	if hooks != nil && hooks.afterMetadataStamps != nil && len(tx.metadataCommitStamps) != 0 {
		hooks.afterMetadataStamps(tx)
	}
	if tx.metadataSQLStages != 0 || len(tx.metadataSQLStageOwners) != 0 {
		_ = tx.Rollback()
		if write != nil {
			write.fail()
		}
		return ErrMetadataSQLStageOpen
	}
	if err := tx.context().Err(); err != nil {
		_ = tx.Rollback()
		if write != nil {
			write.fail()
		}
		return err
	}
	if !tx.familyDeadline.IsZero() && !time.Now().Before(tx.familyDeadline) {
		_ = tx.Rollback()
		if write != nil {
			write.fail()
		}
		return ErrAuthForbidden
	}
	// Reading the final metadata stamps can take time after the editor check.
	if tx.checkEditorDeadline != nil {
		if err := tx.checkEditorDeadline(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if len(revisions) != 0 || tx.retiredWorkspaceKey != "" {
		tx.trackLocalMetadata(revisions, true, false)
		defer func() { tx.trackLocalMetadata(revisions, false, tx.commitStarted && err == nil) }()
	}
	tx.commitStarted = true
	commit := telemetry.Begin(tx.ctx, telemetry.CommitSQL)
	if hooks != nil && hooks.commitSQL != nil {
		err = hooks.commitSQL(tx)
	} else {
		err = tx.Tx.Commit()
	}
	if err == nil && hooks != nil && hooks.commitAnswer != nil {
		err = hooks.commitAnswer(tx)
	}
	commit.End()
	tx.endMySQLRead()
	tx.endMeasuredWriteLock()
	if err != nil && tx.sqliteConn != nil && sqliteBusy(err) {
		// The driver attempts rollback after a busy COMMIT without
		// reporting its result. Discard the still-reserved connection.
		discardSQLiteConnection(tx.sqliteConn)
	}
	if tx.releaseConn != nil {
		tx.releaseConn()
	}
	if err != nil {
		tx.commitStarted = !commitRolledBack(err)
	}
	// commitChecked itself increments metadataWrites once. Plain read
	// transactions do not count as a step of a multi-part write.
	if tx.commitStarted && tx.metadataWrites > 1 {
		noteWriteCommit(tx.ctx)
	}
	if err != nil {
		if write != nil {
			write.fail()
		}
		if tx.commitStarted && tx.database != nil && tx.database.store != nil {
			tx.markUnpublishedWorkspaces(tx.database.store, revisions, true)
		}
		if tx.commitStarted && !tx.readOnly {
			return &commitFailure{error: err, unknown: true}
		}
		// A busy SQLite COMMIT has already waited for the lock.
		if !tx.commitStarted && sqliteBusy(err) {
			return fmt.Errorf("%w: %w", ErrDatabaseWriteBusy, err)
		}
		return err
	}
	var checkedWrite bool
	for len(pending) != 0 {
		c := pending[0]
		pending = pending[1:]
		capture := tx.metadataCommitStamps[c.workspace]
		watched := write != nil && write.workspace == c.workspace
		// An open commit needs a live comparison before trusting a local interval.
		// As on main, an unanswered commit can land after that comparison.
		check := c.finish()
		if s := tx.database.store; !check && s != nil && s.coordinator == nil {
			m := s.metadataResidency.pending(c.workspace)
			check = m != nil && m.open
		}
		if check {
			if watched && capture == nil {
				capture = &metadataCommitStamp{value: copyStamp{write.base.workspaceID, revision + 1}}
			}
			if capture != nil {
				tx.checkCommittedMetadata(c.workspace, capture)
				if watched {
					checkedWrite = capture.confirmed && !capture.behind && capture.value == (copyStamp{write.base.workspaceID, revision + 1})
					if !checkedWrite {
						write.fail()
					}
				}
			}
		} else if tx.readCommitted && tx.database.store != nil {
			// Earlier snapshots can miss a commit that finished before
			// this interval began. A raw capture has no interval at all.
			if capture != nil && capture.ownAdvance == 1 {
				capture.local = c
			}
			if watched {
				checkedWrite = c.current(tx.database.store, write.workspace)
			}
		}
	}
	if write != nil {
		write.observe(tx.context(), tx.database.store, revision, revisionErr, checkedWrite)
	}
	if tx.utf8Repair && tx.database != nil {
		tx.database.utf8Repair.Store(true)
	}
	if tx.audit != nil {
		tx.audit.pending = nil
	}
	if hooks != nil && hooks.afterCommit != nil {
		hooks.afterCommit(tx)
	}
	if install != nil {
		// Publish the committed metadata before the independent event
		// numbering transaction. Readers can already see this stamp in SQL.
		for _, capture := range tx.metadataCommitStamps {
			capture.ready = true
		}
		if installErr := install(); installErr != nil {
			slog.ErrorContext(tx.context(), "committed metadata installation failed", "error", installErr)
			if tx.database != nil && tx.database.store != nil {
				tx.markUnpublishedWorkspaces(tx.database.store, revisions, false)
			}
		}
	}
	if len(tx.sequencing) != 0 {
		sequencing := telemetry.Begin(tx.ctx, telemetry.CommitEvents)
		tx.sequenceCommittedEvents()
		sequencing.End()
	}
	if hooks != nil && hooks.afterSequence != nil {
		hooks.afterSequence(tx)
	}
	if len(tx.signals) > 0 && tx.database != nil {
		if sink := tx.database.notified.Load(); sink != nil {
			(*sink)(tx.signals)
		}
	}
	tx.signals = nil
	for _, capture := range tx.metadataCommitStamps {
		capture.ready = true
	}
	return err
}

func (tx *sqlTx) hooks() *commitHooks {
	if tx.database == nil || tx.numbering {
		return nil
	}
	return tx.database.commitHooks.Load()
}

// context is the context of the transaction's first statement, for the
// statements Commit writes on its behalf.
func (tx *sqlTx) context() context.Context {
	if tx.ctx == nil {
		return context.Background()
	}
	return tx.ctx
}

// noteNotificationRow records a written notification row that is news for
// its recipient: a new unread notification, or an unread one whose
// occurrence count grew or whose activity started a fresh group under
// the same key. Read-state edits
// (read, archive, snooze, mark unread) are not news; they have their own
// notification.* events.
func (tx *sqlTx) noteNotificationRow(row contentRecordRow, previous []byte, existed bool) {
	if row.kind != "notification" || row.status != "unread" || row.nextAttempt != "" || row.owner == "" {
		return
	}
	if existed {
		var before, after struct {
			CreatedAt       time.Time `json:"createdAt"`
			OccurrenceCount int       `json:"occurrenceCount"`
		}
		if json.Unmarshal(previous, &before) != nil || json.Unmarshal(row.raw, &after) != nil {
			return
		}
		if after.OccurrenceCount <= before.OccurrenceCount && !after.CreatedAt.After(before.CreatedAt) {
			return
		}
	}
	tx.signals = append(tx.signals, notificationSignal{workspace: row.workspace, id: row.id, recipient: row.owner})
}

func OpenDatabase(config DatabaseConfig) (*SQLiteStore, error) {
	return OpenDatabaseContext(context.Background(), config)
}

// OpenDatabaseContext uses ctx for startup, including each journal and
// catalog batch. A successfully opened store owns its worker lifetime.
func OpenDatabaseContext(ctx context.Context, config DatabaseConfig) (*SQLiteStore, error) {
	return openDatabase(ctx, config, openDatabaseServing)
}

type databaseOpenPurpose uint8

const (
	openDatabaseServing databaseOpenPurpose = iota
	openDatabaseMaintenance
)

func openDatabase(ctx context.Context, config DatabaseConfig, purpose databaseOpenPurpose) (*SQLiteStore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if config.MetadataSpoolBytes != 0 {
		metadataSpoolBytes.Store(config.MetadataSpoolBytes)
	}
	driver := normalizeDatabaseDriver(config.Driver)
	if purpose == openDatabaseServing {
		if err := validateBoundedMetadataCoverage(); err != nil {
			return nil, err
		}
	}
	sqlDriver, dsn, sqlitePath, err := databaseConnection(config, driver)
	if err != nil {
		return nil, err
	}
	if path := sqliteFilePath(sqlitePath); path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	// Startup creates or rewrites schema and seed rows, so servers starting
	// on the same database at once (several replicas of a fresh install, a
	// rolling upgrade) take turns. A server that waited reads the
	// schema_migrations rows the first one wrote, and each idempotent stage
	// finds its tables, indexes and backfills in place. SQLite takes the lock
	// before even switching the journal mode, which itself needs the file.
	openStartupLock := func(ctx context.Context) (startupLockBackend, error) {
		return openStartupLockBackend(ctx, driver, sqlDriver, dsn, sqlitePath)
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, 30*time.Second)
	lockBackend, err := openStartupLock(lockCtx)
	cancelLock()
	if err != nil {
		return nil, fmt.Errorf("connect to %s database: %w", driver, err)
	}
	var startup *startupLock
	if lockBackend != nil {
		if startup, err = acquireStartupLock(ctx, lockBackend, startupLockOptions{name: "database schema", timeout: config.MigrationLockTimeout}); err != nil {
			return nil, err
		}
		defer startup.release()
	}
	db, err := openDatabasePool(sqlDriver, dsn)
	if err != nil {
		return nil, err
	}
	maxOpen := config.MaxOpenConns
	if maxOpen <= 0 {
		if driver == "sqlite" {
			maxOpen = 1
		} else {
			maxOpen = 20
		}
	}
	maxIdle := config.MaxIdleConns
	if maxIdle < 0 {
		maxIdle = 0
	} else if maxIdle == 0 {
		// Keep one idle SQLite connection so connection-scoped PRAGMAs
		// (busy_timeout, synchronous, temp_store) remain in effect between
		// requests. A zero idle pool would reopen a fresh connection for each
		// statement and silently lose those settings.
		if driver == "sqlite" {
			maxIdle = 1
		} else {
			maxIdle = 5
		}
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(min(maxIdle, maxOpen))
	if config.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(config.ConnMaxLifetime)
	}
	// SQLite defaults to a rollback journal and a zero busy timeout. WAL keeps
	// readers moving while a write commits, and NORMAL sync avoids an fsync for
	// every full workspace snapshot without disabling durability. Configure it
	// after pool sizing so the first connection is retained in the pool.
	if driver == "sqlite" {
		if err := configureSQLite(ctx, db, dsn); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure sqlite: %w", err)
		}
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = db.PingContext(pingCtx)
	cancel()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to %s database: %w", driver, err)
	}
	maxStateBytes := config.MaxStateBytes
	if maxStateBytes <= 0 {
		maxStateBytes = 64 << 20
	}
	maxTransactionBytes := config.MaxTransactionBytes
	if maxTransactionBytes <= 0 {
		maxTransactionBytes = 32 << 20
	}
	checkpointsRequested := config.documentCheckpointsRequested()
	s := &SQLiteStore{
		db: &sqlDatabase{
			DB: db, dialect: driver, maxTransactionBytes: maxTransactionBytes,
			authorizationStatementTimeout: config.AuthorizationStatementTimeout,
			content:                       newContentOffload(config), searchMaxChars: max(config.SearchIndexMaxChars, 0),
			documentCheckpointsRequested: checkpointsRequested,
			documentCheckpointsDefaultOn: checkpointsRequested && config.DocumentCheckpoints == nil,
			projectProgressCompaction:    config.ProjectProgressCompaction,
		},
		dialect: driver, fixtureProfile: strings.TrimSpace(config.FixtureProfile), fixturePassword: config.FixturePassword,
		maxStateBytes: maxStateBytes, recordJournalCapture: normalizeRecordJournalCapture(config.RecordJournalCapture),
	}
	s.db.store = s
	s.db.boundedCatalog.Store(true)
	if driver == "sqlite" {
		s.db.useSQLiteSnapshots = purpose == openDatabaseServing
		if err := s.db.openSQLiteSnapshotPool(sqlDriver, dsn, sqlitePath, maxOpen); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure sqlite: %w", err)
		}
	} else if err := s.db.openCriticalPool(sqlDriver, dsn, config.ConnMaxLifetime); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to %s database: %w", driver, err)
	}
	if driver == "mysql" {
		pool, err := openDatabasePool(sqlDriver, dsn)
		if err != nil {
			_ = s.db.closePools()
			return nil, fmt.Errorf("open MySQL authorization control pool: %w", err)
		}
		pool.SetMaxOpenConns(2)
		pool.SetMaxIdleConns(1)
		pool.SetConnMaxIdleTime(time.Minute)
		s.db.authorizationControl = pool
	}
	databasePools.Store(s.db, struct{}{})
	s.changeLogMinRows.Store(DefaultChangeLogMinRows)
	notify := s.publishNotificationSignals
	s.db.notified.Store(&notify)
	startupCtx := context.WithValue(telemetry.WithRecorder(ctx, config.Telemetry), heldStartupLockKey{}, startup)
	s.lifecycle, s.stopLifecycle = context.WithCancel(telemetry.WithRecorder(context.Background(), config.Telemetry))
	// Startup runs schema checks, loads workspace metadata and applies
	// idempotent data migrations. Stage timings are logged for slow opens.
	var admitAfterMigrations bool
	stages := []struct {
		name string
		run  func(context.Context) error
	}{
		{"checkStoredTeamIDs", func(ctx context.Context) error { return s.checkStoredTeamIDs(ctx, purpose) }},
		{"checkRecordJournalCaptureAuthority", s.checkRecordJournalCaptureAuthority},
		{"migrate", s.migrate},
		{"detectDocumentCheckpointRollout", s.RefreshDocumentCheckpointRollout},
		{"detectRecordJournalCapture", s.detectRecordJournalCapture},
		{"ensureIssueRecords", s.ensureIssueRecords},
		{"ensureAttachmentIndex", s.ensureAttachmentIndex},
		{"ensureIssueListProjection", s.ensureIssueListProjection},
		{"ensureIssueSearchIndex", s.ensureIssueSearchIndex},
		{"ensureContentRecords", s.ensureContentRecords},
		{"ensureIssueStats", s.ensureIssueStats},
		{"ensureSCIMSchema", s.ensureSCIMSchema},
		{"ensureWorkspaceMetadataRecords", s.ensureWorkspaceMetadataRecords},
		{"ensureProjectUpdateParentIndex", s.ensureProjectUpdateParentIndex},
		{"ensureProjectLinkIndex", s.ensureProjectLinkIndex},
		{"ensureMySQLOAuthClientIndex", s.ensureMySQLOAuthClientIndex},
		{"ensureMetadataCatalog", s.ensureMetadataCatalog},
		{"ensureApplicationAgents", s.ensureApplicationAgents},
		{"ensureRecordJournal", s.ensureRecordJournal},
		{"ensureIssueCommentSubscriptionIndex", s.ensureIssueCommentSubscriptionIndex},
		{"ensureAuditStreamSecrets", s.ensureAuditStreamSecrets},
		{"ensureAuditEvents", s.ensureAuditEvents},
		{"ensureWebhookDeliveries", s.ensureWebhookDeliveries},
		{"ensureOffloadedContent", s.ensureOffloadedContent},
		{"detectPackedDocuments", s.detectPackedDocuments},
		{"applySearchIndexCap", s.applySearchIndexCap},
		{"ensureMetadataSearchIndex", s.ensureMetadataSearchIndex},
		{"ensureAPIKeyLookup", s.ensureAPIKeyLookup},
		{"ensureCustomerFilterIndex", s.ensureCustomerFilterIndex},
		{"ensureReleaseIssueIndex", s.ensureReleaseIssueIndex},
		{"ensureTeamDefaultFavorites", s.ensureTeamDefaultFavorites},
		{"ensureLoopRunRecords", s.ensureLoopRunRecords},
		{"ensureLoopDocumentAppends", s.ensureLoopDocumentAppends},
		{"ensureAgentRuns", s.ensureAgentRuns},
		{"ensureCodingSessions", s.ensureCodingSessions},
		{"ensureFileUploads", s.ensureFileUploads},
		{"ensureWorkspaceDeletionReceipts", s.ensureWorkspaceDeletionReceipts},
		{"ensureWorkspaceKeyRenames", s.ensureWorkspaceKeyRenames},
		{"migrateStoredTimes", s.migrateStoredTimes},
		{"loadWorkspaceMetadata", func(ctx context.Context) error {
			pending, err := s.historicalStartupPending(ctx)
			if err != nil {
				return err
			}
			if pending {
				admitAfterMigrations = purpose == openDatabaseServing
				return s.loadMigrationWorkspaceImages(ctx)
			}
			if purpose == openDatabaseMaintenance {
				return nil
			}
			return s.loadStartupMetadata(ctx)
		}},
		{"seedWorkspaceOwners", func(ctx context.Context) error {
			if strings.EqualFold(strings.TrimSpace(config.FixtureProfile), "test") {
				return s.ensureAuthTestFixture(ctx)
			}
			return s.ensureSeedWorkspaceOwners(ctx)
		}},
		{"migrateIssueCollections", s.migrateIssueCollections},
		{"migrateWorkspaceMetadataRecords", s.migrateWorkspaceMetadataRecords},
		{"migrateContentIndexes", s.migrateContentIndexes},
		{"migrateIssueStats", s.migrateIssueStats},
		{"migrateIssueSequences", s.migrateIssueSequences},
		{"migrateIssueAttributes", s.migrateIssueAttributes},
		{"migrateRecurrenceInstances", s.migrateRecurrenceInstances},
		{"migrateAttachmentIndex", s.migrateAttachmentIndex},
		{"migrateIssueListProjection", s.migrateIssueListProjection},
		{"migrateIssueSearchIndex", s.migrateIssueSearchIndex},
		{"ensureContentActivityCycles", s.ensureContentActivityCycles},
		{"migrateMetadataSearchIndex", s.migrateMetadataSearchIndex},
		{"migrateAPIKeyLookup", s.migrateAPIKeyLookup},
		{"migrateCustomerFilterIndex", s.migrateCustomerFilterIndex},
		{"migrateReleaseIssueIndex", s.migrateReleaseIssueIndex},
		{"migrateLoopRunRecords", s.migrateLoopRunRecords},
		{"dataMigrations", func(ctx context.Context) error {
			return s.runDataMigrations(WithColdWork(ctx, "data migrations"))
		}},
		{"backfillAllProjectProgress", s.backfillAllProjectProgress},
		{"admitMetadata", func(ctx context.Context) error {
			if admitAfterMigrations {
				return s.loadStartupMetadata(ctx)
			}
			return nil
		}},
		{"checkDocumentCheckpointRecovery", func(ctx context.Context) error {
			if purpose != openDatabaseServing {
				return nil
			}
			return s.configureDocumentCheckpointRecovery(ctx)
		}},
	}
	s.startupLock, s.startupLockTimeout = openStartupLock, config.MigrationLockTimeout
	opened := time.Now()
	timings := make([]string, 0, len(stages))
	for _, stage := range stages {
		if err := startupCtx.Err(); err != nil {
			_ = s.Close()
			return nil, err
		}
		began := time.Now()
		if err := stage.run(startupCtx); err != nil {
			_ = s.Close()
			return nil, err
		}
		if elapsed := time.Since(began); elapsed >= 50*time.Millisecond {
			timings = append(timings, fmt.Sprintf("%s=%dms", stage.name, elapsed.Milliseconds()))
		}
	}
	if total := time.Since(opened); total >= time.Second {
		slog.Info("workspace store opened", "driver", driver, "total_ms", total.Milliseconds(), "stages", strings.Join(timings, " "))
	}
	if purpose == openDatabaseMaintenance {
		s.workspaces, s.copyRevisions = nil, nil
	} else {
		s.startRecordJournalMaintenance()
	}
	return s, nil
}

// As in the migration loader, consult the legacy row only if no workspace exists.
func (s *SQLiteStore) checkStoredTeamIDs(ctx context.Context, purpose databaseOpenPurpose) error {
	if purpose != openDatabaseServing {
		return nil
	}
	for _, query := range []string{`SELECT workspace_key,data FROM workspace_states`, `SELECT '',data FROM workspace_state WHERE id=1`} {
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			code := DatabaseErrorCode(err)
			if code == "mysql_1146" || code == "postgres_42P01" || code == "sqlite_1" && strings.Contains(err.Error(), "no such table:") {
				continue // New database, before schema creation.
			}
			return err
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			found = true
			var key string
			var raw sql.RawBytes
			if err := rows.Scan(&key, &raw); err != nil {
				return err
			}
			var root struct {
				Workspace struct{ URLKey string }
				Teams     []json.RawMessage
			}
			if json.Unmarshal(raw, &root) == nil {
				if err := duplicateTeamIDError(cmp.Or(key, root.Workspace.URLKey), root.Teams); err != nil {
					return err
				}
			}
		}
		if found || rows.Err() != nil {
			return rows.Err()
		}
	}
	return nil
}

// historicalStartupPending identifies workspace layouts and migrations that
// still need a temporary decoded copy before the current catalog can be used.
func (s *SQLiteStore) historicalStartupPending(ctx context.Context) (bool, error) {
	pending, err := s.dataMigrationsPending(ctx)
	if err != nil || pending {
		return pending, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM workspace_metadata_records WHERE field='loopRuns'
	) OR (NOT EXISTS(SELECT 1 FROM workspace_states) AND (?
		OR EXISTS(SELECT 1 FROM workspace_state WHERE id=1)))`, strings.EqualFold(s.fixtureProfile, "test")).Scan(&pending)
	return pending, err
}

func databaseConnection(config DatabaseConfig, driver string) (sqlDriver, dsn, sqlitePath string, err error) {
	switch driver {
	case "sqlite":
		path := strings.TrimSpace(config.Path)
		if path == "" {
			path = "data/flow.db"
		}
		return "sqlite", sqliteDSN(path), path, nil
	case "postgres":
		if strings.TrimSpace(config.URL) == "" {
			return "", "", "", fmt.Errorf("database URL is required for postgres")
		}
		return "pgx", config.URL, "", nil
	case "mysql":
		if strings.TrimSpace(config.URL) == "" {
			return "", "", "", fmt.Errorf("database URL is required for mysql")
		}
		dsn, err = mysqlDSN(config.URL)
		return "mysql", dsn, "", err
	default:
		return "", "", "", fmt.Errorf("unsupported database driver %q (expected sqlite, postgres, or mysql)", driver)
	}
}

// WithStartupLock runs action while no other server on this database runs
// startup schema or seed work. It is for one-off startup tasks that write
// shared rows (for example installing built-in applications); waiting
// servers then see the result instead of racing to create the same rows. A
// repair during startup itself runs under the lock startup already holds.
func (s *SQLiteStore) WithStartupLock(ctx context.Context, name string, action func(context.Context) error) error {
	if held, _ := ctx.Value(heldStartupLockKey{}).(*startupLock); s.startupLock == nil || held.held() {
		return action(ctx)
	}
	backend, err := s.startupLock(ctx)
	if err != nil {
		return fmt.Errorf("%s startup lock: %w", name, err)
	}
	return withStartupLock(ctx, backend, startupLockOptions{name: name, timeout: s.startupLockTimeout}, func() error { return action(ctx) })
}

func configureSQLite(ctx context.Context, db *sql.DB, dsn string) error {
	// Set the timeout before changing the journal so startup also tolerates a
	// short-lived lock held by another process (for example a backup job).
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=5000`); err != nil {
		return err
	}
	// SQLite cannot enable WAL for an anonymous in-memory database. The other
	// pragmas are safe and useful for both file-backed and named in-memory DBs.
	if !strings.HasPrefix(strings.TrimSpace(dsn), ":memory:") {
		if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL`); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `PRAGMA synchronous=NORMAL`); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `PRAGMA temp_store=MEMORY`)
	return err
}

// sqliteDSN applies connection-scoped settings to every connection opened by
// database/sql, not just the first connection used during startup. This keeps
// busy_timeout/foreign_keys enabled when an operator opts into a larger pool.
func sqliteDSN(path string) string {
	trimmed := strings.TrimSpace(path)
	separator := "?"
	if strings.Contains(trimmed, "?") {
		separator = "&"
	}
	pragmas := []string{"_pragma=busy_timeout(5000)", "_pragma=foreign_keys(1)", "_pragma=temp_store(MEMORY)"}
	if !strings.Contains(trimmed, ":memory:") {
		pragmas = append(pragmas, "_pragma=journal_mode(WAL)", "_pragma=synchronous(NORMAL)")
	}
	return trimmed + separator + strings.Join(pragmas, "&")
}

func mysqlDSN(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		separator := "?"
		if strings.Contains(raw, "?") {
			separator = "&"
		}
		dsn := raw + separator + "parseTime=true"
		if !strings.Contains(raw, "interpolateParams=") {
			dsn += "&interpolateParams=true"
		}
		return dsn, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "mysql" || parsed.Host == "" || strings.TrimPrefix(parsed.Path, "/") == "" {
		return "", fmt.Errorf("invalid mysql database URL")
	}
	password, _ := parsed.User.Password()
	credentials := parsed.User.Username()
	if password != "" {
		credentials += ":" + password
	}
	query := parsed.Query()
	query.Set("parseTime", "true")
	// Without client-side interpolation every parameterized statement costs
	// three round trips (prepare, execute, close); startup migrations and
	// batched writes issue tens of thousands of them.
	if !query.Has("interpolateParams") {
		query.Set("interpolateParams", "true")
	}
	return fmt.Sprintf("%s@tcp(%s)/%s?%s", credentials, parsed.Host, strings.TrimPrefix(parsed.Path, "/"), query.Encode()), nil
}

func (d *sqlDatabase) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == d {
		return nil, errors.New("cannot write inside a workspace read snapshot")
	}
	if (d.journalReady.Load() || d.appCapture.Load()) && journalWriteStatement(query) {
		return d.execTransaction(ctx, query, args...)
	}
	if _, err := d.admitRawUTF8(ctx, d.DB, false, args); err != nil {
		return nil, err
	}
	observeSQLStatement(ctx, query, args...)
	defer telemetry.BeginSQL(ctx, query).End()
	if pool := d.criticalPool(ctx); pool != nil {
		return pool.ExecContext(ctx, rewriteSQL(query, d.dialect), textArgs(d.dialect, args)...)
	}
	return d.DB.ExecContext(ctx, rewriteSQL(query, d.dialect), textArgs(d.dialect, args)...)
}

// execTransaction gives a single statement the same commit outcome as a
// multi-statement write. Callers that inspect the result after commit
// must distinguish an inspection error from a failed statement.
func (d *sqlDatabase) execTransaction(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (d *sqlDatabase) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == d {
		return snapshot.reader.QueryContext(ctx, query, args...)
	}
	observeSQLStatement(ctx, query, args...)
	defer telemetry.BeginSQL(ctx, query).End()
	return d.queryPool(ctx, query).QueryContext(ctx, mysqlAuthorizationSQL(ctx, d.dialect, rewriteSQL(query, d.dialect)), textArgs(d.dialect, args)...)
}

func (d *sqlDatabase) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == d {
		return snapshot.reader.QueryRowContext(ctx, query, args...)
	}
	observeSQLStatement(ctx, query, args...)
	defer telemetry.BeginSQL(ctx, query).End()
	pool := d.queryPool(ctx, query)
	if testing.Testing() {
		if observe, ok := ctx.Value(sqlStatementObserverKey{}).(func(string, bool)); ok {
			observe(query, pool == d.critical)
		}
	}
	return pool.QueryRowContext(ctx, mysqlAuthorizationSQL(ctx, d.dialect, rewriteSQL(query, d.dialect)), textArgs(d.dialect, args)...)
}

func (d *sqlDatabase) queryPool(ctx context.Context, query string) *sql.DB {
	if d.isSQLiteSearchRead(ctx) {
		return d.snapshots
	}
	if pool := d.criticalPool(ctx); pool != nil {
		return pool
	}
	if d.sqliteReads != nil {
		const verb = "SELECT"
		query = strings.TrimSpace(query)
		if len(query) > len(verb) && strings.EqualFold(query[:len(verb)], verb) && strings.ContainsRune(" \t\r\n", rune(query[len(verb)])) {
			return d.sqliteReads
		}
	}
	return d.DB
}

// claimTxOptions is the isolation for lease/claim transactions that select
// candidates with FOR UPDATE SKIP LOCKED. MySQL's default REPEATABLE READ takes
// gap and next-key locks on the scanned index range, which SKIP LOCKED does not
// skip, so concurrent claimers deadlock (error 1213) on the follow-up UPDATE.
// READ COMMITTED locks only the matched rows (and is PostgreSQL's default).
var claimTxOptions = &sql.TxOptions{Isolation: sql.LevelReadCommitted}

func (d *sqlDatabase) BeginTx(ctx context.Context, options *sql.TxOptions) (*sqlTx, error) {
	return d.beginTxOn(ctx, options, d.DB)
}

// Only the sequencer may select a different writer pool. In particular a
// critical read context never changes a caller's transaction routing.
func (d *sqlDatabase) beginTxOn(ctx context.Context, options *sql.TxOptions, pool *sql.DB) (*sqlTx, error) {
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == d {
		return nil, errors.New("cannot start a transaction inside a workspace read snapshot")
	}
	if d.recoverDocumentCheckpoints.Load() && d.dialect == "sqlite" && (options == nil || !options.ReadOnly) {
		if _, folding := ctx.Value(documentCheckpointKey{}).(DocumentCheckpoint); folding {
			tx, release, err := d.beginDurableCheckpointTx(ctx, options)
			if err == nil {
				tx.releaseConn = sync.OnceFunc(release)
			}
			return tx, err
		}
	}
	writeSnapshot := options == sqliteWriteSnapshot
	if d.snapshots != nil && !writeSnapshot && options != nil && options.ReadOnly && (d.useSQLiteSnapshots || d.isSQLiteSearchRead(ctx)) {
		pool = d.snapshots
	}
	timing := telemetry.Begin(ctx, telemetry.SQLBegin)
	var tx *sql.Tx
	var sqliteConn *sql.Conn
	var release func()
	var err error
	if options == sqlitePreparation {
		tx, release, err = d.beginSQLitePreparation(ctx)
		if demand := metadataWorkDemandFrom(ctx); err == nil && demand != nil {
			demand.preparing.Add(1)
			closeReader := release
			release = sync.OnceFunc(func() {
				demand.preparing.Add(-1)
				if closeReader != nil {
					closeReader()
				}
			})
		}
	} else if d.dialect == "sqlite" && (writeSnapshot || options == nil || !options.ReadOnly) {
		tx, sqliteConn, release, err = d.beginSQLiteWrite(ctx, options, pool)
	} else {
		tx, err = beginBuildPoolTx(ctx, pool, options)
	}
	timing.End()
	if err != nil {
		recordTransactionConflict(ctx, d.dialect, err, false)
		return nil, err
	}
	if testing.Testing() {
		if count, _ := ctx.Value(sqlTransactionCountKey{}).(*atomic.Int64); count != nil {
			count.Add(1)
		}
	}
	read := &sqlTx{Tx: tx, dialect: d.dialect, maxTransactionBytes: d.maxTransactionBytes, database: d, ctx: ctx}
	read.releaseConn = release
	read.sqliteConn = sqliteConn
	read.readOnly = options != nil && options.ReadOnly
	read.preparation = options == sqlitePreparation
	read.repeatableRead = (d.dialect == "mysql" || d.dialect == "postgres") && read.readOnly && options.Isolation == sql.LevelRepeatableRead
	// PostgreSQL record writes use the default isolation. MySQL requests
	// read committed explicitly.
	read.readCommitted = d.dialect == "postgres" && (options == nil || options.Isolation == sql.LevelDefault) ||
		d.dialect != "sqlite" && options != nil && options.Isolation == sql.LevelReadCommitted
	read.watchMySQLRead(options)
	return read, nil
}

func statementWriteBytes(query string, args []any) int {
	bytes := len(query)
	for _, arg := range args {
		switch value := arg.(type) {
		case string:
			bytes += len(value)
		case []byte:
			bytes += len(value)
		case json.RawMessage:
			bytes += len(value)
		default:
			bytes += 16
		}
	}
	return bytes
}

func (tx *sqlTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx.metadataWrites++
	if !tx.mayDirtyDocuments && statementMayDirtyDocuments(query, args) {
		tx.mayDirtyDocuments = true
	}
	if tx.journalPageStable && statementMayAddJournalDirty(query) {
		tx.journalPageStable = false
	}
	if tx.projectSession != nil && statementTouchesAuthSession(query) {
		tx.projectSession = nil
	}
	if tx.writeErr != nil {
		return nil, tx.writeErr
	}
	stageStatement, err := metadataSQLStageStatementInContext(ctx, tx, query, args)
	if err != nil {
		return nil, err
	}
	if stageStatement != nil {
		// Nested journal writes retain ordinary accounting. Only this exact
		// checked staging statement consumes its previously admitted bill.
		ctx = context.WithValue(ctx, metadataSQLStageStatementKey{}, nil)
	}
	tx.journalOrder.valid = false
	if tx.database != nil && tx.database.journalReady.Load() && !tx.numbering && tx.journalToken == "" && journalWriteStatement(query) {
		if err := tx.beginRecordJournal(ctx); err != nil {
			tx.writeErr = err
			return nil, err
		}
	}
	bytes := statementWriteBytes(query, args)
	observeSQLWriteBytes(ctx, bytes)
	first := tx.writtenBytes == 0
	if stageStatement != nil {
		stageStatement.recordSQLInput(tx, query, args)
		bytes = 0
		first = stageStatement.operation == metadataSQLStageInsert && stageStatement.stage.firstWrite
	}
	if err := tx.admitStatementWriteBytes(bytes); err != nil {
		return nil, err
	}
	if tx.journalToken == "" {
		if workspace, ok := metadataWriteWorkspace(query, args); ok {
			tx.queueCacheRevision(workspace, cacheKindMetadata)
		}
	}
	if !tx.utf8Repair {
		switched, err := tx.database.admitRawUTF8(ctx, tx.Tx, true, args)
		if err != nil {
			return nil, err
		}
		tx.utf8Repair = switched
	}
	var capture *capturePlan
	if tx.captureApplication() && journalWriteStatement(query) {
		if capture, err = tx.captureBefore(ctx, query, args); err != nil {
			return nil, err
		}
	}
	observeSQLStatement(ctx, query, args...)
	timing := telemetry.BeginSQL(ctx, query)
	var result sql.Result
	if capture != nil && capture.replace {
		result, err = tx.captureDeleteKeys(ctx, capture)
	} else if tx.journalToken != "" && tx.database.journalWrites[query] != nil {
		statement := tx.Tx.StmtContext(ctx, tx.database.journalWrites[query])
		result, err = statement.ExecContext(ctx, textArgs(tx.dialect, args)...)
		_ = statement.Close()
	} else {
		result, err = tx.Tx.ExecContext(ctx, rewriteSQL(query, tx.dialect), textArgs(tx.dialect, args)...)
	}
	timing.End()
	if err != nil {
		recordTransactionConflict(ctx, tx.dialect, err, false)
	}
	if err == nil && capture != nil {
		if err = tx.captureAfter(ctx, capture, result); err != nil {
			// The canonical change must not commit without its journal input.
			tx.writeErr = fmt.Errorf("record journal capture: %w", err)
			return result, err
		}
	}
	if err == nil && tx.journalToken != "" {
		if workspace, ok := metadataWriteWorkspace(query, args); ok {
			if affected, countErr := result.RowsAffected(); countErr != nil || affected > 0 {
				tx.queueCacheRevision(workspace, cacheKindMetadata)
			}
		}
	}
	if first && err != nil {
		return result, tx.sqliteFirstWriteError(err)
	}
	return result, err
}

// countMetadataWrite counts a query that is not a plain SELECT (for
// example INSERT ... RETURNING) as a possible write.
func (tx *sqlTx) countMetadataWrite(query string) {
	// Only this complete, read-only CTE is a known save lookup.
	if tx.isProjectLinkQuery(query) {
		return
	}
	query = strings.TrimSpace(query)
	if len(query) < 7 || !strings.EqualFold(query[:7], "SELECT ") {
		tx.metadataWrites++
		if !plainReadStatement(query) {
			tx.mayDirtyDocuments = true
			tx.journalPageStable = false
			tx.projectSession = nil
		}
	} else if tx.dialect == "sqlite" && !tx.readOnly {
		tx.sqliteRead = true
	}
}

func (tx *sqlTx) isProjectLinkQuery(query string) bool {
	return tx.dialect == "postgres" && tx.database != nil && query != "" && query == tx.database.projectLinkQuery
}

func (tx *sqlTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if tx.journalOrder.valid {
		tx.journalOrder.valid = false
	}
	tx.countMetadataWrite(query)
	observeSQLStatement(ctx, query, args...)
	defer telemetry.BeginSQL(ctx, query).End()
	// The catalog-qualified lookup already uses numbered parameters. Its
	// quoted schema name may contain a literal question mark.
	if !tx.isProjectLinkQuery(query) {
		query = tx.mysqlReadSQL(ctx, mysqlAuthorizationSQL(ctx, tx.dialect, rewriteSQL(query, tx.dialect)))
	}
	rows, err := tx.Tx.QueryContext(ctx, query, textArgs(tx.dialect, args)...)
	if err != nil {
		recordTransactionConflict(ctx, tx.dialect, err, false)
	}
	return rows, err
}

func (tx *sqlTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if tx.journalOrder.valid {
		tx.journalOrder.valid = false
	}
	tx.countMetadataWrite(query)
	observeSQLStatement(ctx, query, args...)
	defer telemetry.BeginSQL(ctx, query).End()
	row := tx.Tx.QueryRowContext(ctx, tx.mysqlReadSQL(ctx, mysqlAuthorizationSQL(ctx, tx.dialect, rewriteSQL(query, tx.dialect))), textArgs(tx.dialect, args)...)
	if telemetry.Enabled() {
		recordTransactionConflict(ctx, tx.dialect, row.Err(), false)
	}
	return row
}

var excludedColumn = regexp.MustCompile(`excluded\.([a-zA-Z_][a-zA-Z0-9_]*)`)
var conflictUpdateClause = regexp.MustCompile(`(?i)\s+ON\s+CONFLICT\s*\([^)]*\)\s+DO\s+UPDATE\s+SET\s+`)
var conflictIgnoreClause = regexp.MustCompile(`(?i)\s+ON\s+CONFLICT(?:\s*\([^)]*\))?\s+DO\s+NOTHING$`)

func rewriteSQL(query, dialect string) string {
	query = strings.TrimSpace(query)
	if dialect == "mysql" {
		query = strings.ReplaceAll(query, sharedIssueChildJoin, mysqlSharedIssueChildJoin)
		if index := conflictIgnoreClause.FindStringIndex(query); index != nil {
			query = query[:index[0]]
			query = strings.Replace(query, "INSERT INTO ", "INSERT IGNORE INTO ", 1)
		}
		if index := conflictUpdateClause.FindStringIndex(query); index != nil {
			updates := excludedColumn.ReplaceAllString(query[index[1]:], "VALUES($1)")
			query = query[:index[0]] + " ON DUPLICATE KEY UPDATE " + updates
		}
	}
	if dialect == "postgres" {
		var builder strings.Builder
		argument := 1
		for index := 0; index < len(query); index++ {
			if query[index] == '?' {
				builder.WriteByte('$')
				builder.WriteString(strconv.Itoa(argument))
				argument++
			} else {
				builder.WriteByte(query[index])
			}
		}
		query = builder.String()
	}
	return query
}

func databaseMigrations(dialect string) []string {
	idType, emailType, queryType, blobType, claimsType := "TEXT", "TEXT", "TEXT", "BLOB", "TEXT"
	if dialect == "postgres" {
		blobType = "BYTEA"
	}
	if dialect == "mysql" {
		idType, emailType, queryType, blobType, claimsType = "VARCHAR(191)", "VARCHAR(320)", "VARCHAR(300)", "LONGBLOB", "LONGTEXT"
	}
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workspace_state (id INTEGER PRIMARY KEY, data %s NOT NULL, updated_at VARCHAR(40) NOT NULL)`, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workspace_states (workspace_key %s PRIMARY KEY, workspace_id %s NOT NULL UNIQUE, data %s NOT NULL, updated_at VARCHAR(40) NOT NULL)`, idType, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS account_state (id INTEGER PRIMARY KEY, last_workspace_key %s NOT NULL, viewer %s NOT NULL, updated_at VARCHAR(40) NOT NULL)`, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS domain_events (id %s PRIMARY KEY, event_type VARCHAR(191) NOT NULL, aggregate_id %s NOT NULL, payload %s NOT NULL, created_at VARCHAR(40) NOT NULL)`, idType, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_users (id %s PRIMARY KEY, email %s UNIQUE, name VARCHAR(320) NOT NULL, display_name VARCHAR(320) NOT NULL, avatar_url VARCHAR(2048) NOT NULL DEFAULT '', password_hash VARCHAR(255) NOT NULL, email_verified_at VARCHAR(40), active INTEGER NOT NULL DEFAULT 1, created_at VARCHAR(40) NOT NULL, updated_at VARCHAR(40) NOT NULL)`, idType, emailType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_identities (id %s PRIMARY KEY, user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, provider VARCHAR(191) NOT NULL, issuer VARCHAR(2048) NOT NULL, subject VARCHAR(320) NOT NULL, identity_key VARCHAR(64) NOT NULL UNIQUE, username VARCHAR(320) NOT NULL DEFAULT '', claims_json %s NOT NULL, created_at VARCHAR(40) NOT NULL, last_login_at VARCHAR(40) NOT NULL)`, idType, idType, claimsType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_sessions (token_hash %s PRIMARY KEY, user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, expires_at VARCHAR(40) NOT NULL, created_at VARCHAR(40) NOT NULL, last_seen_at VARCHAR(40) NOT NULL)`, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_account_state (user_id %s PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE, last_workspace_key %s NOT NULL, updated_at VARCHAR(40) NOT NULL)`, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_tokens (token_hash %s PRIMARY KEY, user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, kind VARCHAR(64) NOT NULL, expires_at VARCHAR(40) NOT NULL, used_at VARCHAR(40), created_at VARCHAR(40) NOT NULL)`, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS oauth_clients (client_id %s PRIMARY KEY, data %s NOT NULL, created_at VARCHAR(40) NOT NULL)`, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS oauth_authorization_codes (code_hash %s PRIMARY KEY, data %s NOT NULL, expires_at VARCHAR(40) NOT NULL, used_at VARCHAR(40), created_at VARCHAR(40) NOT NULL)`, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS oauth_refresh_tokens (token_hash %s PRIMARY KEY, data %s NOT NULL, expires_at VARCHAR(40) NOT NULL, revoked_at VARCHAR(40), created_at VARCHAR(40) NOT NULL)`, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workspace_memberships (workspace_id %s NOT NULL, user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, role VARCHAR(32) NOT NULL, status VARCHAR(32) NOT NULL DEFAULT 'active', joined_at VARCHAR(40) NOT NULL, last_seen_at VARCHAR(40), PRIMARY KEY(workspace_id,user_id))`, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS team_memberships (workspace_id %s NOT NULL, team_id %s NOT NULL, user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, role VARCHAR(32) NOT NULL DEFAULT 'member', joined_at VARCHAR(40) NOT NULL, PRIMARY KEY(workspace_id,team_id,user_id))`, idType, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workspace_invitations (id %s PRIMARY KEY, workspace_id %s NOT NULL, email %s NOT NULL, role VARCHAR(32) NOT NULL, team_ids %s NOT NULL, token_hash %s NOT NULL UNIQUE, inviter_id %s NOT NULL REFERENCES auth_users(id), status VARCHAR(32) NOT NULL DEFAULT 'pending', expires_at VARCHAR(40) NOT NULL, created_at VARCHAR(40) NOT NULL, accepted_at VARCHAR(40))`, idType, idType, emailType, blobType, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS search_history (user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, workspace_id %s NOT NULL, query %s NOT NULL, use_count INTEGER NOT NULL DEFAULT 1, last_used_at VARCHAR(40) NOT NULL, PRIMARY KEY(user_id,workspace_id,query))`, idType, idType, queryType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS recently_viewed (user_id %s NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, workspace_id %s NOT NULL, resource_type VARCHAR(64) NOT NULL, resource_id %s NOT NULL, last_viewed_at VARCHAR(40) NOT NULL, PRIMARY KEY(user_id,workspace_id,resource_type,resource_id))`, idType, idType, idType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS document_collaboration_updates (update_id %s PRIMARY KEY, workspace_key %s NOT NULL, document_id %s NOT NULL, client_id %s NOT NULL, update_data %s NOT NULL, created_at VARCHAR(40) NOT NULL)`, idType, idType, idType, idType, blobType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS scim_tokens (id %s PRIMARY KEY, workspace_id %s NOT NULL, token_hash %s NOT NULL UNIQUE, name VARCHAR(191) NOT NULL, created_at VARCHAR(40) NOT NULL, last_used_at VARCHAR(40), revoked_at VARCHAR(40))`, idType, idType, idType),
	}
	indexes := []string{
		"workspace_states_updated_idx ON workspace_states(updated_at)",
		"domain_events_aggregate_idx ON domain_events(aggregate_id,created_at)",
		"domain_events_created_idx ON domain_events(created_at)",
		"auth_sessions_user_idx ON auth_sessions(user_id,expires_at)",
		"auth_identities_user_idx ON auth_identities(user_id)",
		"workspace_memberships_user_idx ON workspace_memberships(user_id,status)",
		"team_memberships_role_idx ON team_memberships(workspace_id,team_id,role)",
		"workspace_invitations_email_idx ON workspace_invitations(email,status)",
		"workspace_invitations_workspace_created_idx ON workspace_invitations(workspace_id,created_at)",
		"search_history_recent_idx ON search_history(user_id,workspace_id,last_used_at)",
		"recently_viewed_recent_idx ON recently_viewed(user_id,workspace_id,last_viewed_at)",
		"document_collaboration_updates_document_idx ON document_collaboration_updates(workspace_key,document_id,created_at)",
		"scim_tokens_workspace_idx ON scim_tokens(workspace_id,revoked_at)",
	}
	for _, index := range indexes {
		prefix := "CREATE INDEX IF NOT EXISTS "
		if dialect == "mysql" {
			prefix = "CREATE INDEX "
		}
		statements = append(statements, prefix+index)
	}
	return statements
}
