package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Older pools compare catalog cursors to the checkpoint alone. The split
// deployment barrier must exclude them before compact writes can start.
// Ordinary writers still move the checkpoint. Pure project summaries may
// instead advance one of the existing cache revision shards.
const projectCatalogKind = "projects_catalog"

type projectCatalogAttempt struct {
	exclusive bool
}

// No in-place upgrade. MySQL can retain row locks across a rollback to
// savepoint, including when the audit or counters exceed the byte budget.
func (tx *sqlTx) retryExclusiveCatalog() error {
	tx.projectCatalogAttempt.exclusive = true
	return fmt.Errorf("retry with exclusive project catalog: %w", ErrConcurrentWrite)
}

func (tx *sqlTx) shareProjectCatalog(ctx context.Context, dirty recordJournalDirty, row *metadataCatalogRow) (bool, error) {
	if tx.projectCatalogAttempt == nil || tx.projectCatalogAttempt.exclusive || row == nil || row.omitted ||
		tx.dialect == "sqlite" || tx.projectSplit == nil || tx.projectSplit.phase < projectSplitCompact ||
		tx.projectSplit.key != dirty.workspace || tx.journalRepair || tx.hooks() != nil ||
		tx.database.journalCommitHook.Load() != nil || !tx.cacheRevisions[cacheRevisionKey{dirty.workspace, cacheKindMetadata}] {
		return false, nil
	}
	// A nonlocking probe rejects incomplete or omitted collections without
	// ever requesting a shared lock on a key that will need an exclusive one.
	const eligible = `SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects' AND phase=2 AND omissions=0 AND revision<>''`
	var one int
	err := tx.QueryRowContext(ctx, eligible, dirty.workspace).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = tx.QueryRowContext(ctx, eligible+" FOR SHARE", dirty.workspace).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, tx.retryExclusiveCatalog()
	}
	if err != nil {
		return false, err
	}
	tx.sharedProjectCatalog = true
	// A complete catalog must contain this existing, locked, non-omitted
	// project. The parent lock excludes another writer of this same key.
	var omitted int
	err = tx.QueryRowContext(ctx, `SELECT omitted FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?`, dirty.workspace, dirty.id).Scan(&omitted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && omitted != 0 {
		return false, tx.retryExclusiveCatalog()
	}
	if err != nil {
		return false, err
	}
	tx.queueCacheRevision(dirty.workspace, projectCatalogKind)
	return true, nil
}

// A single statement supplies the revision and scope, including for callers
// outside a page transaction. An unrelated document edit cannot revoke a
// project cursor. Preserve legacy revisions until the first shared edit.
func (s *SQLiteStore) catalogPageStamp(ctx context.Context, reader metadataRowReader, workspace, kind string) (phase int, revision string, omissions int64, err error) {
	if kind != "projects" || !s.db.projectSplitReads.Load() || s.dialect == "sqlite" {
		err = reader.QueryRowContext(ctx, `SELECT phase,revision,omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field=?`, workspace, kind).Scan(&phase, &revision, &omissions)
		return
	}
	var id string
	var advances int64
	err = reader.QueryRowContext(ctx, `SELECT c.phase,c.revision,c.omissions,COALESCE(w.workspace_id,''),
   (SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?)
   FROM metadata_catalog_collections c LEFT JOIN workspace_states w ON w.workspace_key=c.workspace_key
   WHERE c.workspace_key=? AND c.field=?`, workspace, projectCatalogKind, workspace, kind).Scan(&phase, &revision, &omissions, &id, &advances)
	if err == nil && advances > 0 && phase == 2 {
		if id == "" || revision == "" {
			err = ErrMetadataCatalogGap
			return
		}
		revision = metadataFingerprint([]byte(fmt.Sprintf("project-catalog/v1:%d:%s:%d:%s", len(id), id, advances, revision)))
	}
	return
}
