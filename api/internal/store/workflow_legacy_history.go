package store

import (
	"context"
	"errors"
)

// The legacy appenders use an installed image selected before the SQL
// transaction's guarded stamp. In particular, adding a new ID does not
// conflict with a peer that advanced the tail under another ID. Check the
// actual callback source before the ordinary per-row rebase can change it.
func (p *legacyMetadataWritePlan) checkWorkflowHistory(ctx context.Context, source *metadataLogicalSource, stamp copyStamp, field *legacyMetadataWriteField) error {
	if source.Stamp() == stamp && !source.behind.Load() {
		return nil
	}
	// When only unrelated records advanced, an immutable receipt pinned
	// to this exact source can still prove its complete ordered history.
	// Never certify an unknown source with versions just read from SQL.
	state, err := validateFenceSource(p.tx, p.workspace, source)
	if errors.Is(err, ErrRecordJournalCoverage) {
		return errMutationCopyStale
	}
	if err != nil {
		return err
	}
	previous := state.records["workflowRuns"]
	if field.full || field.point != nil || !state.fenceableCollection("workflowRuns") ||
		state.manifest["workflowRuns"] != "array" || len(field.oldOrder) != len(previous) || len(previous) > workflowHistoryLimit {
		return errMutationCopyStale
	}
	backed, err := metadataFieldRecordBacked(ctx, p.tx, p.workspace, "workflowRuns", field.before.typ)
	if err != nil {
		return err
	}
	if !backed {
		return errMutationCopyStale
	}
	work := &ResourceRead{store: p.store}
	defer work.Close()
	rows, err := readWorkflowHistoryRows(ctx, p.tx, work, p.workspace)
	if errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrBoundedMetadataCoverage) {
		return errMutationCopyStale
	}
	if err != nil {
		return err
	}
	if len(rows) != len(previous) {
		return errMutationCopyStale
	}
	for i, row := range rows {
		old := previous[row.id]
		if row.id != field.rows[field.oldOrder[i]].id || old.physical || row.order != old.order || row.version != old.version {
			return errMutationCopyStale
		}
	}
	return nil
}

// At READ COMMITTED the original publication stamp is rechecked after
// the journal updates the shared history checkpoint. The MySQL full-image
// fallback can instead keep its first snapshot even after a peer commits.
// Compare that snapshot with a current locking read of just the history
// range. Take no checkpoint out of journal order. Refuse contention without
// waiting while holding business rows. Issue creation can leave >500 rows.
func (s *SQLiteStore) lockMySQLFullWorkflowHistory(ctx context.Context, tx *sqlTx, workspace string) error {
	const query = `SELECT h.record_key,h.collection_order,COALESCE(v.version,-1)
		FROM workspace_metadata_records h LEFT JOIN record_versions v
		ON v.workspace_key=h.workspace_key AND v.field=h.field AND v.record_key=h.record_key AND v.deleted=0
		WHERE h.workspace_key=? AND h.field='workflowRuns' ORDER BY h.record_key`
	work := &ResourceRead{store: s}
	defer work.Close()
	if err := work.reserve(ctx, 64<<10); err != nil {
		return err
	}
	var snapshot []workflowHistoryRow
	read := func(lock string) error {
		rows, err := tx.QueryContext(ctx, query+lock, workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var row workflowHistoryRow
			if err := rows.Scan(&row.id, &row.order, &row.version); err != nil {
				return err
			}
			if lock == "" {
				// MySQL record keys fit 191 characters. Charge retained
				// keys and slice growth in blocks, not a lease per row.
				if n%128 == 0 {
					if err := work.reserve(ctx, 128*(191*4+128)); err != nil {
						return err
					}
				}
				snapshot = append(snapshot, row)
			} else if n >= len(snapshot) || row != snapshot[n] {
				return errMutationCopyStale
			}
			n++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if n != len(snapshot) {
			return errMutationCopyStale
		}
		return nil
	}
	if err := read(""); err != nil {
		return err
	}
	err := tx.measureWriteLock(ctx, func() error { return read(" FOR UPDATE NOWAIT") })
	if DatabaseErrorCode(err) == "mysql_3572" {
		return ErrConcurrentWrite
	}
	if err == nil {
		tx.captureMetadataCommitStamp(workspace).mysqlWorkflowHistoryLocked = true
	}
	return err
}

// Point writers can already own the definition when they need to insert
// into our history range or evict its oldest row. The full writer must
// release that range and retry instead of waiting on the reverse edge.
func (tx *sqlTx) mysqlWorkflowDefinitionNowait(workspace, field string) bool {
	if tx.dialect != "mysql" || field != "workflowDefinitions" {
		return false
	}
	stamp := tx.metadataCommitStamps[workspace]
	return stamp != nil && stamp.mysqlWorkflowHistoryLocked
}
