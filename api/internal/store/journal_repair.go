package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
)

// RepairRecordJournal repairs at most 128 old-writer keys and 128 events in
// one transaction. A first activation can also seed a page of missing versions.
// The original transaction boundaries are unknowable, so
// the repair publishes a workspace invalidation, never a partial upsert set.
// Continue while remaining is true. Normal serving still rejects gaps until
// every batch has committed. metadata catalog's bounded catalog pass seeds untouched legacy
// metadata versions; this method reconciles writes made during that pass.
func (s *SQLiteStore) RepairRecordJournal(ctx context.Context, workspaceID string) (remaining bool, err error) {
	if !s.RecordJournalReady() {
		return true, ErrRecordJournalUnavailable
	}
	// A request can repair the journal before its own write. Neither this
	// commit nor the numbering after it is a step of that write.
	ctx = context.WithValue(ctx, toolWriteOutcomeKey{}, new(atomic.Bool))
	var options *sql.TxOptions
	if s.dialect == "mysql" {
		// A legacy writer can refresh a dirty key between the scan and
		// its removal. After acquiring that row's lock, project the
		// current record rather than the scan's older read snapshot.
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return true, err
	}
	defer tx.Rollback()
	if err := tx.beginRecordJournal(ctx); err != nil {
		return true, err
	}
	tx.journalRepair = true
	var workspace string
	if err := tx.QueryRowContext(ctx, `SELECT workspace_key FROM workspace_states WHERE workspace_id=?`, workspaceID).Scan(&workspace); err != nil {
		return true, err
	}
	var phase int
	var field, key string
	var seedCursor sql.NullString
	coverage := `SELECT phase,last_field,last_key FROM record_journal_coverage WHERE workspace_key=?`
	dest := []any{&phase, &field, &key}
	if tx.dialect != "sqlite" {
		coverage = `SELECT phase,last_field,last_key,seed_cursor FROM record_journal_coverage WHERE workspace_key=? FOR UPDATE`
		dest = append(dest, &seedCursor)
	}
	err = tx.QueryRowContext(ctx, coverage, workspace).Scan(dest...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	activation := err == nil
	if activation && phase == journalActivationSeed {
		more, err := tx.seedRecordJournalVersions(ctx, workspace, field, key, seedCursor.String)
		if err != nil {
			return true, err
		}
		if more {
			return true, tx.Commit()
		}
	}
	if activation && phase != journalActivationSeed {
		if err := tx.repairRecordJournalActivation(ctx, workspace, field, key); err != nil {
			return true, err
		}
	}
	if activation && phase == journalActivationSeed {
		// Publish the workspace invalidation in the same transaction that
		// finishes the initial version walk.
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'@core','root','workspace_states') ON CONFLICT(tx_id,workspace_key,field,record_key) DO NOTHING`, tx.journalToken, workspace); err != nil {
			return true, err
		}
	}
	keys, err := tx.journalRepairKeys(ctx, workspace)
	if err != nil {
		return true, err
	}
	for _, key := range keys {
		// Multiple old tokens can name the same key. Collapse them without
		// overwriting its current version, tombstone or canonical value.
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) SELECT ?,workspace_key,field,record_key,source FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND record_key=? ON CONFLICT(tx_id,workspace_key,field,record_key) DO NOTHING`, tx.journalToken, key.token, workspace, key.field, key.id); err != nil {
			return true, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND record_key=?`, key.token, workspace, key.field, key.id); err != nil {
			return true, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT event_id FROM record_journal_event_pending WHERE workspace_id=? ORDER BY event_id LIMIT 128`, workspaceID)
	if err != nil {
		return true, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return true, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE record_journal_event_pending SET tx_id=? WHERE event_id=?`, tx.journalToken, id); err != nil {
			return true, err
		}
	}
	// An old sequencer may have removed a journal marker as an unknown
	// event. Requeue a bounded invalidation in place of its stale upserts.
	rows, err = tx.QueryContext(ctx, `SELECT j.id FROM record_journal j WHERE j.workspace_id=? AND j.seq IS NULL AND `+recordJournalMissingSequenceSQL(s.dialect)+` ORDER BY j.created_at,j.id LIMIT 128`, workspaceID)
	if err != nil {
		return true, err
	}
	stranded := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return true, err
		}
		stranded = append(stranded, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true, err
	}
	epoch, err := readAuthzEpoch(ctx, tx, workspaceID)
	if err != nil {
		return true, err
	}
	for _, id := range stranded {
		raw, _ := json.Marshal(CommittedChange{TxID: id, AuthzEpoch: epoch, Records: []RecordDelta{}, Invalidations: []string{"workspace"}})
		if _, err := tx.ExecContext(ctx, `UPDATE record_journal SET payload=?,authz_epoch=? WHERE id=?`, raw, epoch, id); err != nil {
			return true, err
		}
		if tx.dialect != "sqlite" {
			tx.sequencing = append(tx.sequencing, pendingEventSequence{workspaceID: workspaceID, eventID: id})
		}
	}
	if tx.dialect == "sqlite" {
		if err := tx.numberRecordJournal(ctx, workspaceID, stranded); err != nil {
			return true, err
		}
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	var gaps int
	query := `SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=?)
		OR EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=?)
		OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?)
		OR EXISTS(SELECT 1 FROM record_journal j WHERE j.workspace_id=? AND j.seq IS NULL AND ` + recordJournalMissingSequenceSQL(s.dialect) + `)`
	args := []any{workspace, workspace, workspaceID, workspaceID}
	if s.dialect == "sqlite" {
		query += ` OR EXISTS(SELECT 1 FROM record_journal_context i,json_each(i.keys) k WHERE i.id=1 AND json_extract(k.value,'$.workspace')=?)
			OR EXISTS(SELECT 1 FROM record_journal_context i,json_each(i.events) e WHERE i.id=1 AND json_extract(e.value,'$.workspaceId')=?)`
		args = append(args, workspace, workspaceID)
	}
	err = s.db.QueryRowContext(ctx, query+` THEN 1 ELSE 0 END`, args...).Scan(&gaps)
	return gaps != 0, err
}

type journalRepairKey struct{ token, field, id, source string }

func (tx *sqlTx) journalRepairKeys(ctx context.Context, workspace string) ([]journalRepairKey, error) {
	query := `SELECT d.tx_id,d.field,d.record_key,COALESCE(LENGTH(m.data),0) FROM record_journal_dirty d LEFT JOIN workspace_metadata_records m ON d.source='workspace_metadata_records' AND m.workspace_key=d.workspace_key AND m.field=d.field AND m.record_key=d.record_key WHERE d.workspace_key=? AND d.tx_id<>? ORDER BY d.tx_id,d.field,d.record_key LIMIT 128`
	if tx.dialect == "mysql" {
		query = `SELECT tx_id,field,record_key,source FROM record_journal_dirty WHERE workspace_key=? AND tx_id<>? ORDER BY tx_id,field,record_key LIMIT 128`
	}
	rows, err := tx.QueryContext(ctx, query, workspace, tx.journalToken)
	if err != nil {
		return nil, err
	}
	keys, fields := []journalRepairKey{}, map[string][]string{}
	cost, budget := int64(0), tx.recordJournalRepairBudget()
	for rows.Next() {
		var key journalRepairKey
		var size int64
		if tx.dialect == "mysql" {
			err = rows.Scan(&key.token, &key.field, &key.id, &key.source)
			if key.source == "workspace_metadata_records" {
				fields[key.field] = append(fields[key.field], key.id)
			}
		} else {
			err = rows.Scan(&key.token, &key.field, &key.id, &size)
			cost += recordJournalRepairKeyCost(size)
		}
		if err != nil || len(keys) > 0 && cost > budget {
			rows.Close()
			return keys, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil || tx.dialect != "mysql" {
		return keys, err
	}
	// Match all returned identities by bytes. Only sizes survive until claim.
	sizes := map[recordJournalDirty]int64{}
	for field, ids := range fields {
		clause, args := bindList("record_key", ids)
		err := tx.captureQuery(ctx, `SELECT workspace_key,field,record_key,LENGTH(data) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause, append([]any{workspace, field}, args...), func(rows *sql.Rows) error {
			key := recordJournalDirty{source: "workspace_metadata_records"}
			var size int64
			err := rows.Scan(&key.workspace, &key.field, &key.id, &size)
			sizes[key] = size
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	for i, key := range keys {
		cost += recordJournalRepairKeyCost(sizes[recordJournalDirty{workspace, key.field, key.id, key.source}])
		if i > 0 && cost > budget {
			return keys[:i], nil
		}
	}
	return keys, nil
}

// A dual-writing server can have catalog rows for every collection. Once an
// old replica removes the workspace, repair all its orphan summaries in
// bounded batches, even when only one collection's backfill was requested.
func (s *SQLiteStore) pruneOrphanRecordCatalog(ctx context.Context, workspace string) (MetadataCatalogProgress, error) {
	progress := MetadataCatalogProgress{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return progress, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE metadata_catalog_collections SET revision=revision WHERE workspace_key=?`, workspace); err != nil {
		return progress, err
	}
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&present); err != nil {
		return progress, err
	}
	if present != 0 {
		return MetadataCatalogProgress{}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT field,record_key FROM metadata_catalog WHERE workspace_key=? ORDER BY field,record_key LIMIT 128`, workspace)
	if err != nil {
		return progress, err
	}
	keys := []RecordKey{}
	for rows.Next() {
		var key RecordKey
		if err := rows.Scan(&key.Kind, &key.ID); err != nil {
			rows.Close()
			return progress, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return progress, err
	}
	for _, key := range keys {
		for _, table := range []string{"metadata_catalog_relations", "metadata_catalog"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.Kind, key.ID); err != nil {
				return progress, err
			}
		}
	}
	progress.Pruned = len(keys)
	complete := len(keys) < 128
	for _, table := range []string{"record_versions", "record_journal_dirty"} {
		rows, err := tx.QueryContext(ctx, `SELECT field,record_key FROM `+table+` WHERE workspace_key=? ORDER BY field,record_key LIMIT 128`, workspace)
		if err != nil {
			return progress, err
		}
		batch := []RecordKey{}
		for rows.Next() {
			var key RecordKey
			if err := rows.Scan(&key.Kind, &key.ID); err != nil {
				rows.Close()
				return progress, err
			}
			batch = append(batch, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return progress, err
		}
		for _, key := range batch {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.Kind, key.ID); err != nil {
				return progress, err
			}
		}
		complete = complete && len(batch) < 128
	}
	if complete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_field_versions WHERE workspace_key=?`, workspace); err != nil {
			return progress, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_catalog_collections WHERE workspace_key=?`, workspace); err != nil {
			return progress, err
		}
		progress.Complete = true
	}
	return progress, tx.Commit()
}
