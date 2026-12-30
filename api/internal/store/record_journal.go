package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/idgen"
	"flow/api/internal/jsonwire"
)

const recordJournalMaxBytes = 64 << 10

const RecordJournalRetentionBytes int64 = 256 << 20

var (
	ErrRecordJournalUnavailable = errors.New("record journal is unavailable")
	ErrRecordJournalCoverage    = errors.New("record journal writer coverage is incomplete")
)

type RecordDelta struct {
	Key     RecordKey `json:"key"`
	Version string    `json:"version"`
	Deleted bool      `json:"deleted"`
}

type CommittedChange struct {
	TxID          string        `json:"txId"`
	Seq           string        `json:"seq"`
	AuthzEpoch    string        `json:"authzEpoch"`
	Records       []RecordDelta `json:"records"`
	Invalidations []string      `json:"invalidations"`
}

type CommittedPage struct {
	Next           string            `json:"next"`
	Head           string            `json:"head"`
	AuthzEpoch     string            `json:"authzEpoch"`
	Transactions   []CommittedChange `json:"transactions"`
	HasMore        bool              `json:"hasMore"`
	ResyncRequired bool              `json:"resyncRequired"`
}

func recordKeyJSONBytes(key RecordKey) int64 {
	return int64(len(`{"Kind":,"ID":}`)) + jsonwire.StringBytes(key.Kind) + jsonwire.StringBytes(key.ID)
}

func recordDeltaJSONBytes(delta RecordDelta) int64 {
	boolean := int64(len("false"))
	if delta.Deleted {
		boolean = int64(len("true"))
	}
	return int64(len(`{"key":,"version":,"deleted":}`)) + recordKeyJSONBytes(delta.Key) + jsonwire.StringBytes(delta.Version) + boolean
}

func committedChangeJSONBytes(change CommittedChange) int64 {
	size := int64(len(`{"txId":,"seq":,"authzEpoch":,"records":,"invalidations":}`)) +
		jsonwire.StringBytes(change.TxID) + jsonwire.StringBytes(change.Seq) + jsonwire.StringBytes(change.AuthzEpoch)
	if change.Records == nil {
		size += int64(len("null"))
	} else {
		size += int64(2 + max(0, len(change.Records)-1))
		for _, record := range change.Records {
			size += recordDeltaJSONBytes(record)
		}
	}
	if change.Invalidations == nil {
		size += int64(len("null"))
	} else {
		size += int64(2 + max(0, len(change.Invalidations)-1))
		for _, invalidation := range change.Invalidations {
			size += jsonwire.StringBytes(invalidation)
		}
	}
	return size
}

func journalDatabaseReady(db domainEventExecer) bool {
	switch d := db.(type) {
	case *sqlDatabase:
		return d.journalReady.Load()
	case *sqlTx:
		return d.database != nil && d.database.journalReady.Load()
	}
	return false
}

// recordJournalCommitHook receives every changed record in bounded batches
// inside the writer's transaction. inbox recipients can register its recipient overlay
// here; an error rolls back every side effect, including the journal.
type recordJournalCommitHook func(context.Context, *sqlTx, string, []RecordDelta) error

// A participant that queues transaction-local publication state resets it
// here after rollback, including a savepoint rollback to the legacy path.
type recordJournalRollbackHook func(*sqlTx)

func (s *SQLiteStore) setRecordJournalCommitHook(hook recordJournalCommitHook) {
	if hook == nil {
		s.db.journalCommitHook.Store(nil)
	} else {
		s.db.journalCommitHook.Store(&hook)
	}
}

func (s *SQLiteStore) setRecordJournalRollbackHook(hook recordJournalRollbackHook) {
	if hook == nil {
		s.db.journalRollbackHook.Store(nil)
	} else {
		s.db.journalRollbackHook.Store(&hook)
	}
}

func (tx *sqlTx) resetRecordJournalParticipant() {
	if tx.database != nil {
		if hook := tx.database.journalRollbackHook.Load(); hook != nil {
			(*hook)(tx)
		}
	}
}

// RecordJournalReady reports local capture readiness without querying SQL.
// Consumers still check each workspace's writer coverage before applying changes.
func (s *SQLiteStore) RecordJournalReady() bool {
	return s != nil && s.db != nil && s.db.journalReady.Load()
}

func journalWriteStatement(query string) bool {
	rest := strings.TrimSpace(query)
	word := func() string {
		rest = strings.TrimLeft(rest, " \t\r\n")
		i := 0
		for i < len(rest) && (rest[i] >= 'a' && rest[i] <= 'z' || rest[i] >= 'A' && rest[i] <= 'Z' || rest[i] == '_') {
			i++
		}
		result := rest[:i]
		rest = rest[i:]
		return result
	}
	verb := word()
	if strings.EqualFold(verb, "INSERT") {
		next := word()
		if strings.EqualFold(next, "OR") {
			word()
			next = word()
		} else if strings.EqualFold(next, "IGNORE") {
			next = word()
		}
		if !strings.EqualFold(next, "INTO") {
			return false
		}
	} else if strings.EqualFold(verb, "DELETE") {
		if !strings.EqualFold(word(), "FROM") {
			return false
		}
	} else if !strings.EqualFold(verb, "UPDATE") {
		return false
	}
	if !recordJournalTables[strings.ToLower(word())] {
		return false
	}
	// Session activity is not an authorization change. Its trigger also
	// ignores it, so it need not open an implicit journaling transaction.
	query = strings.TrimSpace(query)
	for _, touch := range []string{"update workspace_memberships set last_seen_at=? where ", "update auth_sessions set last_seen_at=? where "} {
		if len(query) >= len(touch) && strings.EqualFold(query[:len(touch)], touch) {
			return false
		}
	}
	return true
}

func (tx *sqlTx) beginRecordJournal(ctx context.Context) error {
	if tx.journalToken != "" || tx.numbering || tx.database == nil || !tx.database.journalReady.Load() {
		return nil
	}
	prefix := "rjt"
	if tx.dialect == "sqlite" && tx.database.journalCommitHook.Load() == nil {
		prefix = "rjv2"
	}
	tx.journalToken = idgen.New(prefix)
	if tx.dialect == "mysql" && tx.database.appCapture.Load() && !tx.database.captureTriggers.Load() {
		// Application capture without triggers: the token lives only in
		// this transaction's captured rows.
		return nil
	}
	tx.journalSession = tx.dialect == "mysql"
	query := `UPDATE record_journal_context SET tx_id=? WHERE id=1`
	if tx.dialect == "mysql" {
		query = `SET @flow_record_tx=?`
	} else if tx.dialect == "postgres" {
		query = `SELECT set_config('flow.record_tx',?,true)`
	}
	var err error
	if statement := tx.database.journalWrites[query]; statement != nil {
		bound := tx.Tx.StmtContext(ctx, statement)
		_, err = bound.ExecContext(ctx, tx.journalToken)
		_ = bound.Close()
	} else {
		_, err = tx.Tx.ExecContext(ctx, rewriteSQL(query, tx.dialect), tx.journalToken)
	}
	if err == nil && tx.dialect == "mysql" {
		_, err = tx.Tx.ExecContext(ctx, `INSERT INTO record_journal_active(tx_id) VALUES(?)`, tx.journalToken)
	}
	return tx.sqliteFirstWriteError(err)
}

func (tx *sqlTx) Rollback() error {
	tx.projectSession = nil
	tx.metadataWrites++
	if tx.journalSession {
		// MySQL session variables outlive rollback and pooled transactions.
		// Clear the token before returning this connection to the pool.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(tx.context()), time.Second)
		_, _ = tx.Tx.ExecContext(ctx, `SET @flow_record_tx=''`)
		cancel()
	}
	err := tx.Tx.Rollback()
	tx.endMySQLRead()
	tx.endMeasuredWriteLock()
	if tx.releaseConn != nil {
		tx.releaseConn()
	}
	if err == nil && tx.journalToken != "" {
		tx.resetRecordJournalParticipant()
	}
	return err
}

type recordJournalDirty struct{ workspace, field, id, source string }

type recordJournalCatalogInput struct {
	raw   []byte
	order sql.NullInt64
}

type recordJournalEntry struct {
	recordJournalDirty
	version, deleted sql.NullInt64
}

type pendingRecordJournal struct {
	workspace string
	change    CommittedChange
	events    []string
	bytes     int
	oversize  bool
}

func (pending *pendingRecordJournal) add(delta RecordDelta) {
	if pending.oversize {
		return
	}
	size := recordDeltaJSONBytes(delta) + 1
	if size > int64(recordJournalMaxBytes-1024-pending.bytes) {
		pending.change.Records = []RecordDelta{}
		pending.change.Invalidations = []string{"workspace"}
		pending.oversize = true
		return
	}
	pending.bytes += int(size)
	pending.change.Records = append(pending.change.Records, delta)
}

type recordJournalBudgetState struct {
	written, sequences, signals int
	counts                      *pendingIssueCounts
}

type retryableEpochReadKey struct{}

// WithRetryableEpochRead marks a single write whose rollback leaves the
// entire request safe to repeat.
func WithRetryableEpochRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryableEpochReadKey{}, true)
}

// flushRecordJournal drains only this transaction's trigger rows. Rows from
// old binaries remain a durable coverage failure. Large writes keep their
// original SQL budget and defer sidecars to repair when that budget is tight.
func (tx *sqlTx) flushRecordJournal() error {
	if tx.journalToken == "" {
		return nil
	}
	if done, err := tx.flushSQLRecordJournal(); done {
		return err
	}
	if err := tx.materializeInlineJournal(); err != nil {
		return err
	}
	if tx.journalToken == "" || tx.maxTransactionBytes <= 0 {
		return tx.flushRecordJournalRows()
	}
	ctx := tx.context()
	if _, err := tx.Tx.ExecContext(ctx, `SAVEPOINT flow_record_journal`); err != nil {
		return err
	}
	tx.journalBudget = &recordJournalBudgetState{tx.writtenBytes, len(tx.sequencing), len(tx.signals), tx.issueCounts}
	err := tx.flushRecordJournalRows()
	if !errors.Is(err, ErrTransactionWriteBudget) {
		return err
	}
	return tx.deferRecordJournalBudget()
}

func (tx *sqlTx) finishRecordJournalSavepoint() error {
	if tx.journalBudget == nil {
		return nil
	}
	_, err := tx.Tx.ExecContext(tx.context(), `RELEASE SAVEPOINT flow_record_journal`)
	if err == nil {
		tx.journalBudget = nil
	}
	return err
}

func (tx *sqlTx) retryLegacyRecordJournalBudget(err error) error {
	if !errors.Is(err, ErrTransactionWriteBudget) || tx.journalBudget == nil {
		return err
	}
	if err := tx.deferRecordJournalBudget(); err != nil {
		return err
	}
	if err := tx.queueEventSequencing(); err != nil {
		return err
	}
	if err := tx.flushAudit(); err != nil {
		return err
	}
	return tx.flushIssueCounts()
}

func (tx *sqlTx) deferRecordJournalBudget() error {
	// New derived SQL must not turn a previously valid large business write
	// into a rejected import/cascade. Retain trigger-captured keys/versions,
	// atomically make the catalog unavailable, and require bounded repair.
	ctx, state := tx.context(), tx.journalBudget
	tx.metadataWrites++
	if _, err := tx.Tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT flow_record_journal`); err != nil {
		return err
	}
	if err := tx.materializeInlineJournal(); err != nil {
		return err
	}
	tx.writeErr, tx.writtenBytes, tx.issueCounts = nil, state.written, state.counts
	tx.sequencing, tx.signals = tx.sequencing[:state.sequences], tx.signals[:state.signals]
	tx.resetRecordJournalParticipant()
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT workspace_key FROM record_journal_dirty WHERE tx_id=? AND source IN ('workspace_metadata_records','workspace_states')`, tx.journalToken)
	if err != nil {
		return err
	}
	for rows.Next() {
		var workspace string
		if err := rows.Scan(&workspace); err != nil {
			rows.Close()
			return err
		}
		tx.queueCacheRevision(workspace, cacheKindMetadata)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	query := `UPDATE metadata_catalog_collections SET last_record_key='',started=0,phase=0,omissions=0,digest='',revision='' WHERE workspace_key IN (SELECT workspace_key FROM record_journal_dirty WHERE tx_id=?)`
	if _, err := tx.Tx.ExecContext(ctx, rewriteSQL(query, tx.dialect), tx.journalToken); err != nil {
		return err
	}
	if tx.dialect == "sqlite" {
		_, err = tx.Tx.ExecContext(ctx, `UPDATE record_journal_context SET tx_id='' WHERE id=1`)
	} else if tx.journalSession {
		if _, err = tx.Tx.ExecContext(ctx, `DELETE FROM record_journal_active WHERE tx_id=?`, tx.journalToken); err == nil {
			_, err = tx.Tx.ExecContext(ctx, `SET @flow_record_tx=''`)
		}
	}
	if err != nil {
		return err
	}
	if err := tx.finishRecordJournalSavepoint(); err != nil {
		return err
	}
	slog.Warn("record journal deferred to bounded repair", "reason", "transaction write budget", "transaction", tx.journalToken)
	return nil
}

func (tx *sqlTx) flushRecordJournalRows() error {
	if tx.journalToken == "" {
		return nil
	}
	ctx := tx.context()
	if tx.dialect != "sqlite" {
		var enabled int
		if err := tx.QueryRowContext(ctx, `SELECT enabled FROM record_journal_mode WHERE id=1`).Scan(&enabled); err != nil {
			return err
		}
		if enabled == 0 {
			// Disabling another replica must not reject a canonical write.
			// Retained dirty keys remain unavailable until activation repair.
			if tx.journalSession {
				if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_active WHERE tx_id=?`, tx.journalToken); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `SET @flow_record_tx=''`)
				return err
			}
			return nil
		}
	}
	if err := tx.openNewCatalogCollections(ctx); err != nil {
		return err
	}
	openMySQLCollections := tx.dialect == "mysql" && tx.database.boundedCatalog.Load()
	var previousCollection catalogCollectionKey
	var openedCollections []catalogCollectionKey
	openCollection := func(dirty recordJournalDirty) error {
		// Take checkpoint locks in collection order, including across pages.
		key := catalogCollectionKey{dirty.workspace, dirty.field}
		if !openMySQLCollections || key == previousCollection {
			return nil
		}
		created, err := tx.openMySQLCatalogCollection(ctx, key)
		if err != nil {
			return err
		}
		if created {
			openedCollections = append(openedCollections, key)
		}
		previousCollection = key
		return nil
	}
	pending := map[string]*pendingRecordJournal{}
	get := func(workspace string) *pendingRecordJournal {
		if pending[workspace] == nil {
			pending[workspace] = &pendingRecordJournal{workspace: workspace, change: CommittedChange{TxID: idgen.New("rj"), Records: []RecordDelta{}, Invalidations: []string{}}}
			if tx.journalRepair {
				pending[workspace].oversize = true
				pending[workspace].change.Invalidations = []string{"workspace"}
			}
		}
		return pending[workspace]
	}
	hook := tx.database.journalCommitHook.Load()
	// A hook can change the next version while this page is being read.
	// Repair can also rewrite keys. Keep both paths on per-key reads.
	joinVersions := hook == nil && !tx.journalRepair
	var checkpoint *catalogCollectionKey
	if joinVersions && ctx.Value(pointCascadeKey{}) == nil {
		checkpoint = new(catalogCollectionKey)
	}
	defer func() { tx.journalPageStable = false }()
	batchVersions := tx.batchIssueJournal && joinVersions
	batchFullPages := joinVersions && (tx.batchIssueJournal || tx.batchImportJournal)
	// Keep the gap after a full page open for later MySQL journal tokens.
	ordinary := joinVersions && !batchFullPages && (tx.dialect != "mysql" || tx.readCommitted) &&
		(tx.commentCreateJournal || ctx.Value(retryableEpochReadKey{}) != true) && ctx.Value(sqlitePromotionRetryKey{}) == nil
	pageLimit := 128
	if batchVersions {
		pageLimit = 256
	}
	query := `SELECT workspace_key,field,record_key,source FROM record_journal_dirty WHERE tx_id=? ORDER BY workspace_key,field,record_key LIMIT 128`
	if joinVersions {
		limitClause := "128"
		if batchVersions {
			limitClause = "256"
		}
		query = `SELECT d.workspace_key,d.field,d.record_key,d.source,v.version,v.deleted
			FROM record_journal_dirty d LEFT JOIN record_versions v
			ON v.workspace_key=d.workspace_key AND v.field=d.field AND v.record_key=d.record_key
			WHERE d.tx_id=? ORDER BY d.workspace_key,d.field,d.record_key LIMIT ` + limitClause
	}
	for {
		rows, err := tx.QueryContext(ctx, query, tx.journalToken)
		if err != nil {
			return err
		}
		batch := []recordJournalEntry{}
		for rows.Next() {
			var dirty recordJournalEntry
			fields := []any{&dirty.workspace, &dirty.field, &dirty.id, &dirty.source}
			if joinVersions {
				fields = append(fields, &dirty.version, &dirty.deleted)
			}
			if err := rows.Scan(fields...); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, dirty)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		shortPage := joinVersions && len(batch) < pageLimit
		skippedDelete := false
		// Only the writer owns this token. Its marks are visible even at
		// repeatable read. Projection writes can invalidate the page.
		// Keep point ordering for missing versions and budget failures.
		tx.journalPageStable = shortPage || ordinary && !slices.ContainsFunc(batch, func(e recordJournalEntry) bool {
			return e.field != "@authz" && (!e.version.Valid || !e.deleted.Valid)
		})
		var authz []string
		var projects *labelCatalogBatch
		first, end := 0, 0
		if checkpoint != nil && tx.labelCatalogWorkspace != "" && !batchFullPages && tx.patchedProject == nil && tx.journalCatalogInputs == nil {
			first, end = tx.labelCatalogRange(batch)
		}
		for i := 0; i < len(batch); i++ {
			entry := batch[i]
			dirty := entry.recordJournalDirty
			p := get(dirty.workspace)
			if dirty.source == "workspace_metadata_records" || dirty.source == "workspace_states" {
				tx.queueCacheRevision(dirty.workspace, cacheKindMetadata)
			} else if dirty.source == "issue_records" || dirty.source == "workspace_content_records" {
				tx.queueCacheRevision(dirty.workspace, cacheKindIssues)
			}
			if dirty.field == "@authz" {
				p.change.Invalidations = append(p.change.Invalidations, "authz")
				authz = append(authz, dirty.id)
				if i+1 < len(batch) && batch[i+1].workspace == dirty.workspace && batch[i+1].field == dirty.field {
					continue
				}
				clause, args := bindList("record_key", authz)
				query := "DELETE FROM record_journal_dirty"
				if tx.dialect == "mysql" {
					query = "DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY)"
				}
				if _, err := tx.ExecContext(ctx, query+" WHERE tx_id=? AND workspace_key=? AND field=? AND "+clause, append([]any{tx.journalToken, dirty.workspace, dirty.field}, args...)...); err != nil {
					return err
				}
				authz = authz[:0]
				continue
			} else {
				if dirty.field == "issueSuggestions" && dirty.source == "workspace_metadata_records" && hook == nil {
					end := i + 1
					suggestions := []recordJournalDirty{dirty}
					for end < min(i+MetadataRecordBatchMaxKeys, len(batch)) {
						next := batch[end]
						if next.workspace != dirty.workspace || next.field != dirty.field || next.source != dirty.source {
							break
						}
						suggestions = append(suggestions, next.recordJournalDirty)
						end++
					}
					if end > i+1 {
						if err := openCollection(dirty); err != nil {
							return err
						}
						if err := tx.flushIssueSuggestionJournal(ctx, dirty.workspace, suggestions, p, checkpoint); err != nil {
							return err
						}
						i = end - 1
						continue
					}
				}
				if !shortPage && (batchFullPages || tx.journalPageStable) && (dirty.source == "issue_records" || dirty.source == "workspace_content_records") {
					end, err := tx.flushIssueJournalBatch(ctx, batch, i, p)
					if err != nil {
						return err
					}
					i = end - 1
					continue
				}
				if !joinVersions {
					// Read here so an earlier commit hook's changes are visible.
					if err := tx.QueryRowContext(ctx, `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&entry.version, &entry.deleted); err != nil {
						return fmt.Errorf("journal version %s/%s/%s from %s: %w", dirty.workspace, dirty.field, dirty.id, dirty.source, err)
					}
				}
				delta, err := entry.delta()
				if err != nil {
					return err
				}
				if dirty.source == "workspace_metadata_records" {
					if err := openCollection(dirty); err != nil {
						return err
					}
					// Leave room for a full batch even if every byte needs escaping.
					if i == first && end-first > 10 &&
						(tx.maxTransactionBytes <= 0 || 2*metadataCatalogBatchBytes <= tx.maxTransactionBytes-tx.writtenBytes) &&
						(tx.dialect != "mysql" || tx.readImportPacket(ctx) == nil && 2*metadataCatalogBatchBytes <= tx.importPacket) {
						projects = &labelCatalogBatch{}
					}
					retired, err := tx.maintainRecordSummary(ctx, dirty, delta.Deleted, checkpoint, projects)
					if projects != nil && err == nil && i+1 == end {
						err = projects.flush(ctx, tx)
						projects = nil
					}
					if err != nil {
						return fmt.Errorf("journal summary %s/%s/%s: %w", dirty.workspace, dirty.field, dirty.id, err)
					}
					if retired != nil {
						delta = *retired
					}
				}
				p.add(delta)
				if hook != nil {
					var workspaceID string
					err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, dirty.workspace).Scan(&workspaceID)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					if err == nil {
						if err := (*hook)(ctx, tx, workspaceID, []RecordDelta{delta}); err != nil {
							return err
						}
					}
				}
			}
			if shortPage {
				skippedDelete = true
				continue
			}
			if err := tx.deleteJournalDirty(ctx, dirty); err != nil {
				return err
			}
		}
		if shortPage {
			if tx.journalPageStable {
				if skippedDelete && tx.dialect == "mysql" && !tx.readCommitted {
					// A delete by prefix would lock the gap behind the last
					// row, and with it the marks of every later transaction.
					if err := tx.deleteJournalPage(ctx, batch); err != nil {
						return err
					}
				} else if skippedDelete {
					delQuery := `DELETE FROM record_journal_dirty WHERE tx_id=?`
					if tx.dialect == "mysql" {
						delQuery = `DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?`
					}
					if _, err := tx.ExecContext(ctx, delQuery, tx.journalToken); err != nil {
						return err
					}
				}
				break
			}
			if err := tx.deleteJournalPage(ctx, batch); err != nil {
				return err
			}
		}
	}
	for _, key := range openedCollections {
		if err := tx.initializeMySQLCatalogOmissions(ctx, key); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.event_id,w.workspace_key FROM record_journal_event_pending p JOIN workspace_states w ON w.workspace_id=`+recordJournalIdentitySQL(tx.dialect, "p.workspace_id")+` WHERE p.tx_id=? ORDER BY p.workspace_id,p.event_id`, tx.journalToken)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, workspace string
		if err := rows.Scan(&id, &workspace); err != nil {
			rows.Close()
			return err
		}
		get(workspace).events = append(get(workspace).events, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if tx.labelDeletionWorkspace != "" {
		change := &get(tx.labelDeletionWorkspace).change
		change.Invalidations = append(change.Invalidations, "issues")
	}
	workspaces := make([]string, 0, len(pending))
	for workspace := range pending {
		workspaces = append(workspaces, workspace)
	}
	slices.Sort(workspaces)
	for _, workspace := range workspaces {
		p := pending[workspace]
		var workspaceID string
		err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&workspaceID)
		if errors.Is(err, sql.ErrNoRows) {
			// A purge or rename removed this key in the same transaction.
			continue
		}
		if err != nil {
			return err
		}
		p.change.AuthzEpoch, err = readAuthzEpoch(ctx, tx, workspaceID)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && ctx.Value(retryableEpochReadKey{}) == true {
				// Only the read's own limit expired, before COMMIT.
				err = PreWriteDatabaseError(err)
			}
			return err
		}
		slices.Sort(p.change.Invalidations)
		p.change.Invalidations = slices.Compact(p.change.Invalidations)
		if len(p.change.Records) == 0 && len(p.change.Invalidations) == 0 {
			// An event can describe a legacy side table rather than one of
			// the canonical record families. Never acknowledge it as an
			// empty change: consumers must refresh the affected workspace.
			p.change.Invalidations = []string{"workspace"}
		}
		var seq any
		if tx.dialect == "sqlite" {
			seq, err = tx.advanceRecordJournalHead(ctx, workspaceID, 1)
		} else {
			// Journal markers follow the transaction's domain events in the
			// existing commit-order queue. They never consume legacy seqs.
			tx.sequencing = append(tx.sequencing, pendingEventSequence{workspaceID: workspaceID, eventID: p.change.TxID})
		}
		if err != nil {
			return err
		}
		raw, err := json.Marshal(p.change)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)`, p.change.TxID, workspaceID, seq, p.change.AuthzEpoch, raw, formatStoredTime(time.Now())); err != nil {
			return err
		}
		for events := range slices.Chunk(p.events, 500) {
			args := make([]any, 0, len(events)*3)
			for _, event := range events {
				args = append(args, event, p.change.TxID, workspaceID)
			}
			values := strings.TrimSuffix(strings.Repeat("(?,?,?),", len(events)), ",")
			if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_events(event_id,journal_id,workspace_id) VALUES`+values, args...); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_event_pending WHERE tx_id=?`, tx.journalToken); err != nil {
		return err
	}
	if tx.dialect == "sqlite" {
		_, err = tx.ExecContext(ctx, `UPDATE record_journal_context SET tx_id='' WHERE id=1`)
	} else if tx.journalSession {
		if _, err = tx.ExecContext(ctx, `DELETE FROM record_journal_active WHERE tx_id=?`, tx.journalToken); err == nil {
			_, err = tx.ExecContext(ctx, `SET @flow_record_tx=''`)
		}
	}
	return err
}

const deleteJournalDirtySQL = `DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND record_key=?`

func (tx *sqlTx) deleteJournalDirty(ctx context.Context, dirty recordJournalDirty) error {
	_, err := tx.ExecContext(ctx, deleteJournalDirtySQL, tx.journalToken, dirty.workspace, dirty.field, dirty.id)
	return err
}

// deleteJournalPage drains the keys a page left behind. The access marks were
// drained together while the page was read.
func (tx *sqlTx) deleteJournalPage(ctx context.Context, page []recordJournalEntry) error {
	for _, entry := range page {
		if entry.field == "@authz" {
			continue
		}
		if err := tx.deleteJournalDirty(ctx, entry.recordJournalDirty); err != nil {
			return err
		}
	}
	return nil
}

func (entry recordJournalEntry) delta() (RecordDelta, error) {
	if !entry.version.Valid || !entry.deleted.Valid {
		return RecordDelta{}, fmt.Errorf("journal version %s/%s/%s from %s: %w", entry.workspace, entry.field, entry.id, entry.source, sql.ErrNoRows)
	}
	return RecordDelta{Key: RecordKey{entry.field, entry.id}, Version: strconv.FormatInt(entry.version.Int64, 10), Deleted: entry.deleted.Int64 != 0}, nil
}

// Issue and content records only contribute versions and a cache revision.
// Drain consecutive dirty keys together without rebuilding catalog rows.
func (tx *sqlTx) flushIssueJournalBatch(ctx context.Context, batch []recordJournalEntry, start int, pending *pendingRecordJournal) (int, error) {
	first := batch[start]
	end := start
	for _, entry := range batch[start:] {
		if entry.workspace != first.workspace || entry.field != first.field || entry.source != first.source {
			break
		}
		delta, err := entry.delta()
		if err != nil {
			return 0, err
		}
		pending.add(delta)
		end++
	}
	query := `DELETE FROM record_journal_dirty`
	if tx.dialect == "mysql" {
		// The workspace index includes other writers' dirty rows. Drain
		// only this transaction's primary-key range under concurrent writes.
		query = `DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY)`
	}
	query += ` WHERE tx_id=? AND workspace_key=? AND field=? AND record_key>=? AND record_key<=?`
	if tx.batchImportJournal || !tx.batchIssueJournal {
		// Preserve the original 128-key pages and the journal repair threshold.
		if end == start+1 {
			return end, tx.deleteJournalDirty(ctx, first.recordJournalDirty)
		}
		common := len(tx.journalToken) + len(first.workspace) + len(first.field)
		extra := (end-start)*(len(deleteJournalDirtySQL)+common) - len(query) - common
		for _, entry := range batch[start+1 : end-1] {
			extra += len(entry.id)
		}
		if err := tx.admitStatementWriteBytes(extra); err != nil {
			return 0, err
		}
	}
	_, err := tx.ExecContext(ctx, query, tx.journalToken, first.workspace, first.field, first.id, batch[end-1].id)
	return end, err
}

// flushIssueSuggestionJournal reads versions and small canonical payloads
// together, then maintains their catalog and drains their dirty keys in groups.
// Oversized or non-object payloads keep the streaming per-record projector.
func (tx *sqlTx) flushIssueSuggestionJournal(ctx context.Context, workspace string, batch []recordJournalDirty, pending *pendingRecordJournal, checkpoint *catalogCollectionKey) error {
	field := batch[0].field
	if err := tx.advanceCatalogRevision(ctx, workspace, field, checkpoint); err != nil {
		return err
	}
	keys := make([]string, 0, len(batch))
	for _, dirty := range batch {
		keys = append(keys, dirty.id)
	}
	clause, args := bindList("v.record_key", keys)
	data := "m.data"
	if tx.dialect == "sqlite" {
		data = "CAST(m.data AS BLOB)"
	}
	rows, err := tx.QueryContext(ctx, `SELECT v.record_key,v.version,v.deleted,COALESCE(c.omitted,0),LENGTH(`+data+`),m.collection_order,
		CASE WHEN LENGTH(`+data+`)<=? THEN `+data+` END
		FROM record_versions v
		LEFT JOIN workspace_metadata_records m ON m.workspace_key=v.workspace_key AND m.field=v.field AND m.record_key=v.record_key AND v.deleted=0
		LEFT JOIN metadata_catalog c ON c.workspace_key=v.workspace_key AND c.field=v.field AND c.record_key=v.record_key
		WHERE v.workspace_key=? AND v.field=? AND `+clause+` ORDER BY v.record_key`,
		append([]any{metadataRecordChunkBytes, workspace, field}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var catalog []metadataCatalogRow
	var removed []string
	var streamed []recordJournalDirty
	missing := map[string]RecordDelta{}
	type omissionDelta struct {
		id    string
		delta int
	}
	var omissions []omissionDelta
	index := 0
	for rows.Next() {
		key := RecordKey{Kind: field}
		var version int64
		var deleted, oldOmitted int
		var size, order sql.NullInt64
		var raw []byte
		if err := rows.Scan(&key.ID, &version, &deleted, &oldOmitted, &size, &order, &raw); err != nil {
			return err
		}
		if index == len(batch) || key.ID != batch[index].id {
			break
		}
		dirty := batch[index]
		index++
		delta := RecordDelta{Key: key, Version: strconv.FormatInt(version, 10), Deleted: deleted != 0}
		if deleted == 0 && !size.Valid || deleted != 0 && tx.journalRepair {
			// The canonical row is gone although the version is live: a
			// writer outside the journal deleted it. The streaming
			// projector records the deletion and publishes its delta.
			// Repair also checks a tombstone against the canonical row,
			// which such a writer can have re-created.
			missing[key.ID] = delta
			streamed = append(streamed, dirty)
			continue
		}
		pending.add(delta)
		newOmitted := 0
		if deleted != 0 {
			removed = append(removed, key.ID)
		} else if prefix := bytes.TrimSpace(raw[:min(len(raw), 64)]); len(prefix) == 0 || prefix[0] != '{' || !size.Valid || !order.Valid {
			streamed = append(streamed, dirty)
			continue
		} else {
			record, err := projectCatalogRecord(ctx, &canonicalMetadataReader{
				ctx: ctx, key: key, size: size.Int64, offset: size.Int64, buffer: raw,
			})
			if err != nil {
				return fmt.Errorf("journal summary %s/%s/%s: %w", workspace, field, key.ID, err)
			}
			record.order = order.Int64
			catalog = append(catalog, record)
			if record.omitted {
				newOmitted = 1
			}
		}
		if newOmitted != oldOmitted {
			omissions = append(omissions, omissionDelta{key.ID, newOmitted - oldOmitted})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if index != len(batch) {
		dirty := batch[index]
		return fmt.Errorf("journal version %s/%s/%s from %s: %w", workspace, field, dirty.id, dirty.source, sql.ErrNoRows)
	}
	if err := writeMetadataCatalogBatch(ctx, tx, workspace, field, catalog); err != nil {
		return err
	}
	if len(removed) > 0 {
		clause, args := bindList("record_key", removed)
		for _, table := range []string{"metadata_catalog_relations", "metadata_catalog"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND field=? AND `+clause,
				append([]any{workspace, field}, args...)...); err != nil {
				return err
			}
		}
	}
	for _, dirty := range streamed {
		retired, err := tx.maintainRecordSummary(ctx, dirty, missing[dirty.id].Deleted, checkpoint, nil)
		if err != nil {
			return fmt.Errorf("journal summary %s/%s/%s: %w", workspace, field, dirty.id, err)
		}
		if delta, ok := missing[dirty.id]; ok {
			if retired != nil {
				delta = *retired
			}
			pending.add(delta)
		}
	}
	for _, omission := range omissions {
		if err := tx.updateCatalogOmissions(ctx, workspace, field, omission.id, omission.delta); err != nil {
			return err
		}
	}
	clause, args = bindList("record_key", keys)
	_, err = tx.ExecContext(ctx, `DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND `+clause,
		append([]any{tx.journalToken, workspace, field}, args...)...)
	return err
}

// Dirty rows are ordered by workspace and field across page boundaries.
// Only a matched checkpoint stays locked. Retry a miss on the next key
// and keep the original byte charge for the journal savepoint.
func (tx *sqlTx) advanceCatalogRevision(ctx context.Context, workspace, field string, checkpoint *catalogCollectionKey) error {
	const q = `UPDATE metadata_catalog_collections SET revision=? WHERE workspace_key=? AND field=?`
	key := catalogCollectionKey{workspace, field}
	if checkpoint != nil && *checkpoint == key && field != "" {
		return tx.admitStatementWriteBytes(len(q) + len(tx.journalToken) + len(workspace) + len(field))
	}
	result, err := tx.ExecContext(ctx, q, tx.journalToken, workspace, field)
	if err == nil && checkpoint != nil {
		if n, e := result.RowsAffected(); e == nil && n == 1 {
			*checkpoint = key
		}
	}
	return err
}

// Only consecutive live projects in this deletion's ordered page can share writes.
func (tx *sqlTx) labelCatalogRange(page []recordJournalEntry) (int, int) {
	first, end := len(page), 0
	for i, e := range page {
		if e.field != "projects" {
			continue
		}
		first = min(first, i)
		if e.workspace != tx.labelCatalogWorkspace || e.source != "workspace_metadata_records" ||
			!e.version.Valid || e.version.Int64 <= 0 || !e.deleted.Valid || e.deleted.Int64 != 0 ||
			!issueKeyUsable(RecordKey{e.field, e.id}) || i > first && (i != end || e.id <= page[i-1].id) {
			return 0, 0
		}
		end = i + 1
	}
	return first, end
}

type labelCatalogBatch struct {
	rows                     []metadataCatalogRow
	cost, relations, inserts int
}

func (b *labelCatalogBatch) flush(ctx context.Context, tx *sqlTx) error {
	if b == nil || len(b.rows) == 0 {
		return nil
	}
	defer func() { *b = labelCatalogBatch{} }()
	ws := tx.labelCatalogWorkspace
	// Preserve the single-row bill. Each removed statement saves its fixed
	// text and common bindings, less one comma between tuples or keys.
	clearBytes := len(metadataCatalogRelationDelete+"record_key IN ()") + len(ws) + len("projects")
	extra := (len(b.rows) - 1) * (len(metadataCatalogInsert+metadataCatalogUpsert) + clearBytes - 2)
	grouped := (b.relations + catalogRelationBatch - 1) / catalogRelationBatch
	extra += (b.inserts - grouped) * (len(metadataCatalogRelationInsert+metadataCatalogRelationConflict) - 1)
	if err := tx.admitStatementWriteBytes(extra); err != nil {
		return err
	}
	return writeMetadataCatalogBatch(ctx, tx, ws, "projects", b.rows)
}

// maintainRecordSummary keeps one record's catalog row, relations and
// collection omission count in step with its canonical row. When the
// canonical row of a key this transaction did not write is gone although its
// last journaled version is live, a writer outside the journal deleted it:
// the deletion is recorded and the catalog entry retired, and the returned
// delta replaces the stale live one the caller read. In the mirror case, a
// repair whose key's version is a tombstone while its canonical row exists,
// such a writer re-created the record: it is revived (reviveCanonicalRecord)
// and the returned live delta replaces the tombstone.
func (tx *sqlTx) maintainRecordSummary(ctx context.Context, dirty recordJournalDirty, deleted bool, checkpoint *catalogCollectionKey, projects *labelCatalogBatch) (retired *RecordDelta, err error) {
	input, written := tx.journalCatalogInputs[dirty]
	// The scoped patch owns this canonical row. Its projection, including
	// the hash of the complete stored bytes, cannot change while another
	// writer holds the collection checkpoint. Do not pre-read catalog rows.
	var prepared *metadataCatalogRow
	if !deleted && !written && !tx.journalRepair && tx.patchedProject != nil && *tx.patchedProject == dirty {
		row, err := tx.projectPatchedSummary(ctx, dirty)
		if err != nil {
			return nil, err
		}
		prepared = row
	}
	// Backfill locks the checkpoint before catalog rows. Use the same order
	// so a dual write cannot deadlock a backfill installing this record.
	if err := tx.advanceCatalogRevision(ctx, dirty.workspace, dirty.field, checkpoint); err != nil {
		return nil, err
	}
	var size, order int64
	var sample []byte
	var oldOmitted int
	if !deleted && !written && prepared == nil {
		err := tx.readCanonicalRecordSummaryInput(ctx, dirty, &size, &order, &sample, &oldOmitted)
		if errors.Is(err, sql.ErrNoRows) {
			if err := projects.flush(ctx, tx); err != nil {
				return nil, err
			}
			projects = nil
			retired, err = tx.recordCanonicalDeletion(ctx, dirty, &size, &order, &sample, &oldOmitted)
			deleted = retired != nil
		}
		if err != nil {
			return nil, err
		}
	} else if deleted && !written && tx.journalRepair {
		retired, err = tx.reviveCanonicalRecord(ctx, dirty, &size, &order, &sample, &oldOmitted)
		if err != nil {
			return nil, err
		}
		deleted = retired == nil
	}
	if deleted || written || prepared != nil {
		err := tx.QueryRowContext(ctx, `SELECT omitted FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&oldOmitted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if deleted {
		for _, table := range []string{"metadata_catalog_relations", "metadata_catalog"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id); err != nil {
				return nil, err
			}
		}
		return retired, tx.updateCatalogOmissions(ctx, dirty.workspace, dirty.field, dirty.id, -oldOmitted)
	}
	if prepared != nil {
		return nil, tx.storeCatalogSummary(ctx, dirty, *prepared, oldOmitted)
	}
	if written {
		sample, size, order = input.raw, int64(len(input.raw)), input.order.Int64
		if !input.order.Valid {
			// An upsert of an initially missing row can preserve a peer's order.
			if err := tx.QueryRowContext(ctx, `SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&order); err != nil {
				return nil, err
			}
		}
	}
	row, err := tx.projectJournalRecord(ctx, dirty, size, order, sample)
	if err != nil {
		return nil, err
	}
	if projects != nil && *checkpoint == (catalogCollectionKey{dirty.workspace, dirty.field}) {
		cost, relations := metadataCatalogWriteBytes(dirty.workspace, row)
		if !row.omitted && oldOmitted == 0 && projects.cost+cost <= metadataCatalogBatchBytes &&
			(tx.maxTransactionBytes <= 0 || 2*metadataCatalogBatchBytes <= tx.maxTransactionBytes-tx.writtenBytes) {
			projects.rows = append(projects.rows, row)
			projects.cost += cost
			projects.relations += relations
			projects.inserts += (relations + catalogRelationBatch - 1) / catalogRelationBatch
			if len(projects.rows) == 32 {
				return nil, projects.flush(ctx, tx)
			}
			return nil, nil
		}
		if err := projects.flush(ctx, tx); err != nil {
			return nil, err
		}
	}
	return nil, tx.storeCatalogSummary(ctx, dirty, row, oldOmitted)
}

func (tx *sqlTx) projectPatchedSummary(ctx context.Context, dirty recordJournalDirty) (*metadataCatalogRow, error) {
	data := "data"
	if tx.dialect == "sqlite" {
		data = "CAST(data AS BLOB)"
	}
	var size, order int64
	var sample []byte
	err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+data+`),collection_order,
 CASE WHEN LENGTH(`+data+`)<=4096 THEN `+data+` ELSE SUBSTR(`+data+`,1,64) END
 FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&size, &order, &sample)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row, err := tx.projectJournalRecord(ctx, dirty, size, order, sample)
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (tx *sqlTx) projectJournalRecord(ctx context.Context, dirty recordJournalDirty, size, order int64, sample []byte) (metadataCatalogRow, error) {
	key := RecordKey{dirty.field, dirty.id}
	reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: dirty.workspace, key: key, size: size}
	if int64(len(sample)) == size {
		reader.readAhead = sample
	}
	var row metadataCatalogRow
	prefix := bytes.TrimSpace(sample[:min(len(sample), 64)])
	if len(prefix) > 0 && prefix[0] == '{' {
		var err error
		reader.pageBytes, err = integrationDeliveryCanonicalPageBytes(ctx, tx)
		if err != nil {
			return metadataCatalogRow{}, err
		}
		row, err = projectCatalogRecord(ctx, reader)
		if err != nil {
			return metadataCatalogRow{}, err
		}
	} else {
		hash := sha256.New()
		if _, err := io.Copy(hash, reader); err != nil {
			return metadataCatalogRow{}, err
		}
		summary, _ := json.Marshal(map[string]string{"id": dirty.id})
		row = metadataCatalogRow{key: key, bodyBytes: size, version: hex.EncodeToString(hash.Sum(nil)), summary: summary, omitted: true}
	}
	row.order = order
	return row, nil
}

func (tx *sqlTx) storeCatalogSummary(ctx context.Context, dirty recordJournalDirty, row metadataCatalogRow, oldOmitted int) error {
	newOmitted := 0
	if row.omitted {
		newOmitted = 1
	}
	if err := writeMetadataCatalogRow(ctx, tx, dirty.workspace, row); err != nil {
		return err
	}
	return tx.updateCatalogOmissions(ctx, dirty.workspace, dirty.field, dirty.id, newOmitted-oldOmitted)
}

// readCanonicalRecordSummaryInput reads the canonical row's size, order and
// leading bytes with the catalog's current omission flag. Small records fit
// in this read; large ones still use the canonical streaming projector with
// its original capture limits.
func (tx *sqlTx) readCanonicalRecordSummaryInput(ctx context.Context, dirty recordJournalDirty, size, order *int64, sample *[]byte, oldOmitted *int) error {
	data := "r.data"
	if tx.dialect == "sqlite" {
		data = "CAST(r.data AS BLOB)"
	}
	return tx.QueryRowContext(ctx, `SELECT LENGTH(`+data+`),r.collection_order,
		CASE WHEN LENGTH(`+data+`)<=4096 THEN `+data+` ELSE SUBSTR(`+data+`,1,64) END,COALESCE(c.omitted,0)
		FROM workspace_metadata_records r LEFT JOIN metadata_catalog c
		ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
		WHERE r.workspace_key=? AND r.field=? AND r.record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(size, order, sample, oldOmitted)
}

// recordCanonicalDeletion handles a dirty key whose canonical row is missing
// while its last journaled version may still be live. A release that wrote
// outside the record journal can delete canonical rows without recording the
// deletion; the canonical table is authoritative, so the key is a deletion.
// It locks the version row first and reads the canonical row again: under
// repair's READ COMMITTED a writer that committed the record meanwhile is
// then visible, and its row is projected (nil delta, inputs filled in).
// Otherwise the deletion is recorded as a journaled delete records it
// (version+1, deleted=1) and returned for the caller to publish.
func (tx *sqlTx) recordCanonicalDeletion(ctx context.Context, dirty recordJournalDirty, size, order *int64, sample *[]byte, oldOmitted *int) (*RecordDelta, error) {
	lock := `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`
	if tx.dialect != "sqlite" {
		lock += ` FOR UPDATE`
	}
	var version, deleted int64
	err := tx.QueryRowContext(ctx, lock, dirty.workspace, dirty.field, dirty.id).Scan(&version, &deleted)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return nil, err
	}
	err = tx.readCanonicalRecordSummaryInput(ctx, dirty, size, order, sample, oldOmitted)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if missing || deleted == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,?,?,1,1) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET version=record_versions.version+1,deleted=excluded.deleted`, dirty.workspace, dirty.field, dirty.id); err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&version); err != nil {
			return nil, err
		}
		slog.Warn("record journal retired a record deleted outside the journal", "workspace", dirty.workspace, "record", metadataRecordLabel(dirty.field, dirty.id), "version", version)
	}
	return &RecordDelta{Key: RecordKey{dirty.field, dirty.id}, Version: strconv.FormatInt(version, 10), Deleted: true}, nil
}

// reviveCanonicalRecord is recordCanonicalDeletion's mirror for a repaired
// key whose version is a tombstone: a release writing outside the journal can
// re-create a record after a journaled delete without recording it. It locks
// the version row and reads the canonical row (nil when it is gone: the key
// stays a deletion). Otherwise the revival is recorded as a journaled write
// records it (version+1, deleted=0) unless a writer already did, the inputs
// are filled in for the projection, and the live delta is returned for the
// caller to publish.
func (tx *sqlTx) reviveCanonicalRecord(ctx context.Context, dirty recordJournalDirty, size, order *int64, sample *[]byte, oldOmitted *int) (*RecordDelta, error) {
	lock := `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`
	if tx.dialect != "sqlite" {
		lock += ` FOR UPDATE`
	}
	var version, deleted int64
	err := tx.QueryRowContext(ctx, lock, dirty.workspace, dirty.field, dirty.id).Scan(&version, &deleted)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return nil, err
	}
	err = tx.readCanonicalRecordSummaryInput(ctx, dirty, size, order, sample, oldOmitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if missing || deleted != 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,?,?,1,0) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET version=record_versions.version+1,deleted=excluded.deleted`, dirty.workspace, dirty.field, dirty.id); err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`, dirty.workspace, dirty.field, dirty.id).Scan(&version); err != nil {
			return nil, err
		}
		slog.Warn("record journal revived a record re-created outside the journal", "workspace", dirty.workspace, "record", metadataRecordLabel(dirty.field, dirty.id), "version", version)
	}
	return &RecordDelta{Key: RecordKey{dirty.field, dirty.id}, Version: strconv.FormatInt(version, 10)}, nil
}

func (tx *sqlTx) updateCatalogOmissions(ctx context.Context, workspace, field, id string, delta int) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE metadata_catalog_collections SET omissions=omissions+? WHERE workspace_key=? AND field=? AND (phase>=1 OR (phase=0 AND started=1 AND last_record_key>=?))`, delta, workspace, field, id)
	return err
}

func (tx *sqlTx) advanceRecordJournalHead(ctx context.Context, workspaceID string, count int) (int64, error) {
	// MySQL and SQLite fallback commits issue an explicit upsert. SQLite
	// small commits advance the head in a trigger. PostgreSQL batches
	// the head change with event numbering in sequencePostgresBatch.
	started := sequencingStart()
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_record_journal_heads(workspace_id,head,pruned) VALUES(?,?,0) ON CONFLICT(workspace_id) DO UPDATE SET head=workspace_record_journal_heads.head+excluded.head`, workspaceID, count)
	sequencing.journalHeadSQL.since(started)
	if err != nil {
		return 0, err
	}
	var head int64
	err = tx.QueryRowContext(ctx, `SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?`, workspaceID).Scan(&head)
	return head, err
}

func (tx *sqlTx) numberRecordJournal(ctx context.Context, workspaceID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	head, err := tx.advanceRecordJournalHead(ctx, workspaceID, len(ids))
	if err != nil {
		return err
	}
	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE record_journal SET seq=? WHERE id=? AND seq IS NULL`, head-int64(len(ids))+int64(i)+1, id); err != nil {
			return err
		}
	}
	return nil
}

// RecordJournalHead is a journal cursor, distinct from the legacy event seq.
// Both streams use the same commit-order sequencer; the original event seq
// remains gap-free even when a transaction creates no domain event.
func (s *SQLiteStore) RecordJournalHead(ctx context.Context, workspaceID string) (string, error) {
	var head int64
	err := s.db.QueryRowContext(ctx, `SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?`, workspaceID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return strconv.FormatInt(head, 10), err
}

// RecordJournalEventSeq maps an existing event to its complete transaction's
// journal cursor, for sync response headers and optimistic-write barriers.
func (s *SQLiteStore) RecordJournalEventSeq(ctx context.Context, eventID string) (string, error) {
	var seq sql.NullInt64
	query := `SELECT j.seq FROM record_journal_events r JOIN record_journal j ON j.id=r.journal_id WHERE r.event_id=?`
	args := []any{eventID}
	if s.dialect == "sqlite" {
		query = `SELECT seq FROM record_journal WHERE id='rje:'||? UNION ALL SELECT j.seq FROM record_journal_events r JOIN record_journal j ON j.id=r.journal_id WHERE r.event_id=? LIMIT 1`
		args = append(args, eventID)
	}
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&seq)
	if err != nil {
		return "", err
	}
	if !seq.Valid {
		return "", ErrRecordJournalUnavailable
	}
	return strconv.FormatInt(seq.Int64, 10), nil
}

// RecordJournalEventSeqForType locates unambiguous legacy event evidence for
// a journal transaction. Eventless or multi-event changes need invalidation
// when their deletion grants cannot be reconstructed from one legacy event.
func (s *SQLiteStore) RecordJournalEventSeqForType(ctx context.Context, workspaceID, txID, eventType string) (seq int64, found bool, err error) {
	var count int
	var number sql.NullInt64
	query := `SELECT COUNT(e.id),MAX(e.seq) FROM record_journal j LEFT JOIN record_journal_events r ON r.journal_id=j.id LEFT JOIN domain_events e ON e.id=` + recordJournalIdentitySQL(s.dialect, "r.event_id") + ` AND e.event_type=? WHERE j.workspace_id=? AND j.id=? GROUP BY j.id`
	args := []any{eventType, workspaceID, txID}
	if s.dialect == "sqlite" {
		query = `WITH journal AS (SELECT id FROM record_journal WHERE workspace_id=? AND id=?), evidence AS (
			SELECT event_id FROM record_journal_events r JOIN journal j ON r.journal_id=j.id
			UNION SELECT SUBSTR(id,5) FROM journal WHERE SUBSTR(id,1,4)='rje:'
		) SELECT COUNT(e.id),MAX(e.seq) FROM journal j LEFT JOIN evidence r ON 1=1 LEFT JOIN domain_events e ON e.id=r.event_id AND e.event_type=? GROUP BY j.id`
		args = []any{workspaceID, txID, eventType}
	}
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&count, &number)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil || count != 1 || !number.Valid {
		return 0, true, err
	}
	return number.Int64, true, nil
}

// RecordVersion returns the monotone committed version, retaining tombstones
// across deletion/recreation. It is a trusted storage primitive; callers must
// authorize the key before disclosing either existence or a version.
func (s *SQLiteStore) RecordVersion(ctx context.Context, workspace string, key RecordKey) (version string, deleted bool, err error) {
	if !s.db.journalReady.Load() {
		return "", false, ErrRecordJournalUnavailable
	}
	if err = checkRecordJournalCoverage(ctx, s.db, workspace); err != nil {
		return "", false, err
	}
	return s.coveredRecordVersion(ctx, workspace, key)
}

func (s *SQLiteStore) coveredRecordVersion(ctx context.Context, workspace string, key RecordKey) (string, bool, error) {
	var number int64
	var tombstone int
	err := s.db.QueryRowContext(ctx, `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.Kind, key.ID).Scan(&number, &tombstone)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return strconv.FormatInt(number, 10), tombstone != 0, err
}

// IssuePageVersions reads committed versions for one already authorized
// issue page. Absent keys predate the journal. Keep tombstones so callers
// can check them in page order.
func (s *SQLiteStore) IssuePageVersions(ctx context.Context, workspace string, ids []string) (map[string]RecordDelta, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) == 1 {
		key := RecordKey{Kind: "issues", ID: ids[0]}
		version, deleted, err := s.RecordVersion(ctx, workspace, key)
		if err != nil || version == "" {
			return nil, err
		}
		return map[string]RecordDelta{key.ID: {Key: key, Version: version, Deleted: deleted}}, nil
	}
	if !s.RecordJournalReady() {
		return nil, ErrRecordJournalUnavailable
	}
	if err := checkRecordJournalCoverage(ctx, s.db, workspace); err != nil {
		return nil, err
	}
	versions := make(map[string]RecordDelta, len(ids))
	for len(ids) > 0 {
		n, remaining := 0, 16<<10
		for n < len(ids) && n < 100 && len(ids[n]) <= remaining {
			remaining -= len(ids[n])
			n++
		}
		if n == 0 {
			// A single key larger than the group budget still gets a point read.
			key := RecordKey{Kind: "issues", ID: ids[0]}
			version, deleted, err := s.coveredRecordVersion(ctx, workspace, key)
			if err != nil {
				return nil, err
			}
			if version != "" {
				versions[key.ID] = RecordDelta{Key: key, Version: version, Deleted: deleted}
			}
			n = 1
		} else if err := s.readIssueVersionSet(ctx, workspace, ids[:n], versions); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return versions, nil
}

func (s *SQLiteStore) readIssueVersionSet(ctx context.Context, workspace string, ids []string, versions map[string]RecordDelta) error {
	clause, args := bindList("record_key", ids)
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field='issues' AND "+clause, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var number int64
		var deleted int
		if err := rows.Scan(&id, &number, &deleted); err != nil {
			return err
		}
		versions[id] = RecordDelta{Key: RecordKey{Kind: "issues", ID: id}, Version: strconv.FormatInt(number, 10), Deleted: deleted != 0}
	}
	return rows.Err()
}

func checkRecordJournalCoverage(ctx context.Context, reader metadataRowReader, workspace string) error {
	var gaps int
	query, args := recordJournalCoverageSQL(reader, workspace)
	if err := reader.QueryRowContext(ctx, `SELECT `+query, args...).Scan(&gaps); err != nil {
		return err
	}
	if gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return nil
}

func recordJournalCoverageSQL(reader metadataRowReader, workspace string) (string, []any) {
	token := ""
	sqlite := false
	if tx, ok := reader.(*sqlTx); ok {
		token = tx.journalToken
		sqlite = tx.dialect == "sqlite"
	} else if db, ok := reader.(*sqlDatabase); ok {
		sqlite = db.dialect == "sqlite"
	}
	query := `CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=?)
		OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=? AND (?='' OR tx_id<>?))
		OR NOT EXISTS(SELECT 1 FROM record_journal_mode WHERE id=1 AND enabled=1) THEN 1 ELSE 0 END`
	args := []any{workspace, workspace, token, token}
	if sqlite {
		query += `+(SELECT COUNT(*) FROM record_journal_context i,json_each(i.keys) k WHERE i.id=1 AND json_extract(k.value,'$.workspace')=? AND (?='' OR (SELECT tx_id FROM record_journal_context WHERE id=1)<>?))
			+(SELECT COUNT(*) FROM record_journal_context i,json_each(i.events) e JOIN workspace_states w ON w.workspace_id=json_extract(e.value,'$.workspaceId') WHERE i.id=1 AND w.workspace_key=? AND (?='' OR (SELECT tx_id FROM record_journal_context WHERE id=1)<>?))`
		args = append(args, workspace, token, token, workspace, token, token)
	}
	return query, args
}

func (s *SQLiteStore) committedMetadataRecordVersion(ctx context.Context, reader metadataRowReader, workspace string, item *MetadataRecord) error {
	if !s.RecordJournalReady() {
		return nil
	}
	if err := checkRecordJournalCoverage(ctx, reader, workspace); err != nil {
		return err
	}
	var version int64
	var deleted int
	err := reader.QueryRowContext(ctx, `SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?`, workspace, item.Key.Kind, item.Key.ID).Scan(&version, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		if item.Missing {
			return nil
		}
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	if (deleted != 0) != item.Missing {
		return ErrRecordJournalCoverage
	}
	item.Version = strconv.FormatInt(version, 10)
	return nil
}

// ReadCommittedChanges returns complete transactions, never partial record
// sets. Missing old-writer coverage is an error; oversized transactions become
// one bounded invalidation. journal peer sync/recipient delivery must authorize/redact this trusted stream.
func (s *SQLiteStore) ReadCommittedChanges(ctx context.Context, workspaceID, after string, limit, maxBytes int) (CommittedPage, error) {
	page := CommittedPage{Next: after, Head: "0", Transactions: []CommittedChange{}}
	if !s.RecordJournalReady() {
		return page, ErrRecordJournalUnavailable
	}
	since := int64(0)
	var err error
	if after != "" {
		since, err = strconv.ParseInt(after, 10, 64)
	}
	if err != nil || since < 0 || workspaceID == "" {
		return page, ErrMetadataCursor
	}
	page.Next = strconv.FormatInt(since, 10)
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if maxBytes <= 0 || maxBytes > MetadataRecordPageMaxBytes {
		maxBytes = MetadataRecordPageMaxBytes
	}
	if maxBytes < 1024 {
		return page, ErrMetadataPageBudget
	}
	var tx *sqlTx
	if binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding); pinned {
		// PrepareSyncChangesRead ran before the request opened this view.
		// A rescue here would need a writer and its result would be invisible.
		held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if !binding.matches(s, held) || binding.stamp.workspaceID != workspaceID {
			return page, ErrPeerSnapshotRequired
		}
		tx = held.reader
	} else {
		if err := s.rescueStaleSequencing(ctx, workspaceID); err != nil {
			return page, err
		}
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return page, err
		}
		defer tx.Rollback()
	}
	var workspace string
	var head, pruned int64
	if err := tx.QueryRowContext(ctx, `SELECT workspace_key FROM workspace_states WHERE workspace_id=?`, workspaceID).Scan(&workspace); err != nil {
		return page, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT head,pruned FROM workspace_record_journal_heads WHERE workspace_id=?`, workspaceID).Scan(&head, &pruned); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return page, err
	}
	page.Head = strconv.FormatInt(head, 10)
	page.AuthzEpoch, err = readAuthzEpoch(ctx, tx, workspaceID)
	if err != nil {
		return page, err
	}
	if since > head || since < pruned {
		page.ResyncRequired = true
		return page, nil
	}
	var gaps int
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		page.ResyncRequired = true
		return page, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,seq,authz_epoch,LENGTH(payload),CASE WHEN LENGTH(payload)<=? THEN payload ELSE NULL END FROM record_journal WHERE workspace_id=? AND seq>? ORDER BY seq LIMIT ?`, maxBytes-512, workspaceID, since, limit+1)
	if err != nil {
		return page, err
	}
	used := 512
	for rows.Next() {
		var id, epoch string
		var seq, size int64
		var raw []byte
		if err := rows.Scan(&id, &seq, &epoch, &size, &raw); err != nil {
			rows.Close()
			return page, err
		}
		if len(page.Transactions) == limit {
			page.HasMore = true
			break
		}
		change := CommittedChange{TxID: id, Seq: strconv.FormatInt(seq, 10), AuthzEpoch: epoch, Records: []RecordDelta{}, Invalidations: []string{"workspace"}}
		if len(raw) != 0 {
			if err := json.Unmarshal(raw, &change); err != nil {
				rows.Close()
				return page, err
			}
			change.Seq = strconv.FormatInt(seq, 10)
		}
		encoded := committedChangeJSONBytes(change)
		if encoded > int64(maxBytes-used) {
			page.HasMore = true
			break
		}
		used += int(encoded)
		page.Transactions = append(page.Transactions, change)
		page.Next = change.Seq
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}
	if !page.HasMore {
		page.Next = page.Head
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_event_pending WHERE workspace_id=?`, workspaceID).Scan(&gaps); err != nil {
		return page, err
	}
	if gaps == 0 {
		// An old sequencer can discard journal-only queue markers. A
		// committed journal without its cursor or rescue row is a gap too.
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal j WHERE j.workspace_id=? AND j.seq IS NULL AND `+recordJournalMissingSequenceSQL(s.dialect), workspaceID).Scan(&gaps); err != nil {
			return page, err
		}
	}
	if gaps != 0 {
		page.Transactions = []CommittedChange{}
		page.Next, page.ResyncRequired = after, true
		return page, fmt.Errorf("%w: unjournaled events", ErrRecordJournalCoverage)
	}
	return page, nil
}

// PruneRecordJournal removes at most 128 complete transactions per call,
// independently of the legacy event retention policy. The persisted floor
// makes a reader behind pruning request a fresh manifest. Versions/tombstones
// remain, so an old upsert still cannot resurrect a deleted record.
func (s *SQLiteStore) PruneRecordJournal(ctx context.Context, workspaceID string, before time.Time, maxRetainedBytes int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var retained int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(LENGTH(payload)+256),0) FROM record_journal WHERE workspace_id=?`, workspaceID).Scan(&retained); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,seq,created_at,LENGTH(payload)+256 FROM record_journal WHERE workspace_id=? AND seq IS NOT NULL AND seq<(SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?) ORDER BY seq LIMIT 128`, workspaceID, workspaceID)
	if err != nil {
		return 0, err
	}
	type expired struct {
		id  string
		seq int64
	}
	batch := []expired{}
	for rows.Next() {
		var item expired
		var created string
		var size int64
		if err := rows.Scan(&item.id, &item.seq, &created, &size); err != nil {
			rows.Close()
			return 0, err
		}
		at, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			rows.Close()
			return 0, err
		}
		if !at.Before(before) && (maxRetainedBytes <= 0 || retained <= maxRetainedBytes) {
			break
		}
		retained -= size
		batch = append(batch, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(batch) > 0 {
		ids := make([]string, len(batch))
		for i, item := range batch {
			ids[i] = item.id
		}
		if err := retainProgressJobSequences(ctx, tx, workspaceID, ids); err != nil {
			return 0, err
		}
		clause, args := bindList("journal_id", ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_events WHERE `+clause, args...); err != nil {
			return 0, err
		}
		clause, args = bindList("id", ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal WHERE `+clause, args...); err != nil {
			return 0, err
		}
		floor := batch[len(batch)-1].seq
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=? AND pruned<?`, floor, workspaceID, floor); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}

func (s *SQLiteStore) pruneRecordJournalRetention(ctx context.Context, before time.Time) error {
	if !s.RecordJournalReady() {
		return nil
	}
	var workspaceID string
	err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM record_journal WHERE seq IS NOT NULL GROUP BY workspace_id HAVING COUNT(*)>1 AND (MIN(created_at)<? OR SUM(LENGTH(payload)+256)>?) ORDER BY MIN(created_at) LIMIT 1`, formatStoredTime(before), RecordJournalRetentionBytes).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for range 32 {
		count, err := s.PruneRecordJournal(ctx, workspaceID, before, RecordJournalRetentionBytes)
		if err != nil || count < 128 {
			return err
		}
	}
	return nil
}
