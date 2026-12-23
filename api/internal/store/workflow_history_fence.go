package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"unicode/utf8"
)

// A workflow append keeps the workspace's last 500 runs. The first row
// matters even if the callback only sees 499: the next append can evict it.
const workflowHistoryLimit = 500

type workflowHistoryRow struct {
	id             string
	order, version int64
}

// Owned by the attempt's ResourceRead through the write transaction.
// The caller must derive its run inputs from this same SQL read snapshot,
// checking body identities when it projects them, never from a stale replica.
type workflowHistoryFence struct {
	workspace, workspaceID, generation string
	root                               int64
	rows                               []workflowHistoryRow
}

// beginWorkflowHistoryFence runs in the repeatable preparation snapshot.
// Only a split array with an existing complete checkpoint can use this path.
// Even an empty history needs that row, prepared by BackfillMetadataCatalog.
func (a *smallRecordAttempt) beginWorkflowHistoryFence(ctx context.Context) (*workflowHistoryFence, error) {
	if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
		return nil, err
	}
	if err := a.owner.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	f := &workflowHistoryFence{workspace: a.workspace, workspaceID: a.base.workspaceID}
	var split int
	query := "SELECT m.generation,v.version,CASE WHEN " +
		a.store.jsonText("w.data", metadataCollectionsKey+".workflowRuns") + "='array' AND " +
		journalNoInlineArraySQL(a.tx.dialect, "w.data", "workflowRuns") + ` THEN 1 ELSE 0 END
		FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
		AND v.field='@core' AND v.record_key='root' AND v.deleted=0
		JOIN metadata_catalog_collections c ON c.workspace_key=w.workspace_key
		AND c.field='workflowRuns' AND c.phase=2 AND c.revision<>''
		CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=?
		AND m.id=1 AND m.enabled=1 AND m.capturing=1`
	err := a.tx.QueryRowContext(ctx, query, f.workspace, f.workspaceID).Scan(&f.generation, &f.root, &split)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, err
	}
	if f.generation == "" || f.root <= 0 {
		return nil, ErrRecordJournalCoverage
	}
	if split != 1 {
		return nil, ErrMetadataFieldInline
	}
	f.rows, err = readWorkflowHistoryRows(ctx, a.tx, a.owner, a.workspace)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Read only indexed order, bounded physical keys and captured versions. A
// missing version must not turn a present row into a shorter history.
func readWorkflowHistoryRows(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace string) ([]workflowHistoryRow, error) {
	// Includes both the driver window and the retained keys. Never fetch a
	// run's output for the fence, even for a historical oversized output.
	if err := owner.reserve(ctx, 64<<10+workflowHistoryLimit*(191*4+128)); err != nil {
		return nil, err
	}
	key := "CASE WHEN " + owner.byteLength("h.record_key") + "<=191 THEN h.record_key END"
	if tx.dialect == "sqlite" {
		// A TEXT key and its BLOB alias can coexist. This writer uses TEXT.
		key = "CASE WHEN typeof(h.record_key)='text' THEN " + key + " END"
	}
	args := []any{workspace}
	if tx.dialect == "mysql" {
		// Recovery compares field bytes. Do not let a collation alias
		// become a predecessor, or evict it as if it were a real run.
		key = "CASE WHEN CAST(h.field AS BINARY)=CAST('workflowRuns' AS BINARY) AND CAST(h.workspace_key AS BINARY)=CAST(? AS BINARY) THEN " + key + " END"
		args = append(args, workspace)
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+key+`,h.collection_order,COALESCE(v.version,-1)
		FROM workspace_metadata_records h LEFT JOIN record_versions v
		ON v.workspace_key=h.workspace_key AND v.field=h.field AND v.record_key=h.record_key AND v.deleted=0
		WHERE h.workspace_key=? AND h.field='workflowRuns' ORDER BY h.collection_order LIMIT 501`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]workflowHistoryRow, 0, workflowHistoryLimit)
	for rows.Next() {
		if len(result) == workflowHistoryLimit {
			return nil, ErrBoundedMetadataCoverage
		}
		var id sql.NullString
		var row workflowHistoryRow
		if err := rows.Scan(&id, &row.order, &row.version); err != nil {
			return nil, err
		}
		row.id = id.String
		if row.version <= 0 || row.id == "" || !utf8.ValidString(row.id) || !validMetadataKey(RecordKey{"workflowRuns", row.id}) {
			return nil, ErrRecordJournalCoverage
		}
		if row.order >= math.MaxInt || len(result) > 0 && row.order <= result[len(result)-1].order {
			return nil, ErrBoundedMetadataCoverage
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// lock verifies the callback's preimage before any history writes, in the
// caller's READ COMMITTED write transaction (SQLite takes its writer first).
// The shared root version protects the split layout. The exclusive checkpoint
// orders participating appenders even when no run exists. Its revision alone
// cannot prove history equality because backfill can replace that token.
//
// Only use with writers that all take this fence in the same order, after
// authorization and before history rows. An older writer flushes its catalog
// changes after canonical rows and never validates this preimage. Do not mix
// the two protocols or call lock from commitChecked's post-journal check.
func (f *workflowHistoryFence) lock(ctx context.Context, a *smallRecordAttempt) error {
	if a.workspace != f.workspace || a.base.workspaceID != f.workspaceID {
		return ErrResourceAccessChanged
	}
	err := a.tx.measureWriteLock(ctx, func() error {
		if a.tx.dialect == "sqlite" {
			if err := a.tx.beginRecordJournal(ctx); err != nil {
				return err
			}
			if a.tx.journalToken == "" {
				return ErrRecordJournalCoverage
			}
		}
		var generation string
		var root int64
		err := a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM record_journal_mode m CROSS JOIN record_versions v
			WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=?
			AND v.field='@core' AND v.record_key='root' AND v.deleted=0`+a.shareLock, f.workspace).Scan(&generation, &root)
		if err != nil {
			return err
		}
		if generation != f.generation {
			return ErrRecordJournalCoverage
		}
		if root != f.root {
			return ErrConcurrentWrite
		}
		var ready int
		return a.tx.QueryRowContext(ctx, `SELECT 1 FROM metadata_catalog_collections
			WHERE workspace_key=? AND field='workflowRuns' AND phase=2 AND revision<>''`+a.lock, f.workspace).Scan(&ready)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	var id string
	if err := a.tx.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", f.workspace).Scan(&id); err != nil {
		return err
	}
	if id != f.workspaceID {
		return ErrResourceAccessChanged
	}
	if err := checkRecordJournalCoverage(ctx, a.tx, f.workspace); err != nil {
		return err
	}
	scratch := &ResourceRead{store: a.store}
	defer scratch.Close()
	current, err := readWorkflowHistoryRows(ctx, a.tx, scratch, f.workspace)
	if err != nil {
		return err
	}
	if !slices.Equal(f.rows, current) {
		return ErrConcurrentWrite
	}
	return nil
}
