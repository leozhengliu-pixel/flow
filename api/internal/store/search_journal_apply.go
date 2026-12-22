package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// applySearchJournal owns no connection. Its caller must fence the workspace,
// rules and generation and CAS the checkpoint before committing the page.
// Never take ownership of synchronous (NULL) copies.
func applySearchJournal(ctx context.Context, tx *sqlTx, owner *ResourceRead, cursor searchJournalCursor) (page searchJournalPage, err error) {
	// Even if a caller accidentally commits after a late conflict, no prefix
	// of this page, including any caller-staged checkpoint, may be published.
	defer func() {
		if err != nil {
			page = searchJournalPage{}
			if tx.writeErr == nil {
				tx.writeErr = err
			}
		}
	}()
	if tx.writeErr != nil {
		return page, tx.writeErr
	}
	page, err = readSearchJournalPage(ctx, tx, owner, cursor)
	if err != nil {
		return page, err
	}
	slices.SortFunc(page.records, func(a, b RecordDelta) int {
		if c := strings.Compare(a.Key.Kind, b.Key.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Key.ID, b.Key.ID)
	})
	target := searchJournalProjection{searchJournalCursor: cursor}
	for _, delta := range page.records {
		if delta.Key.Kind == "issues" {
			err = owner.store.projectIssueSearchDelta(ctx, tx, target, delta)
		} else {
			err = owner.store.projectMetadataSearchDelta(ctx, tx, target, delta)
		}
		if err != nil {
			return page, err
		}
	}
	return page, ctx.Err()
}

func searchJournalVersion(ctx context.Context, tx *sqlTx, workspace string, delta RecordDelta) (int64, bool, error) {
	var version int64
	var deleted int
	p := recordJournalIdentity(tx, "?")
	err := tx.QueryRowContext(ctx, `SELECT version,deleted FROM record_versions
		WHERE workspace_key=`+p+` AND field=`+p+` AND record_key=`+p, workspace, delta.Key.Kind, delta.Key.ID).Scan(&version, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrRecordJournalCoverage
	}
	if err != nil {
		return 0, false, err
	}
	minimum, err := strconv.ParseInt(delta.Version, 10, 64)
	if err != nil || minimum <= 0 || version < minimum || (deleted != 0 && deleted != 1) ||
		(version == minimum && delta.Deleted != (deleted == 1)) {
		return 0, false, ErrRecordJournalCoverage
	}
	return version, deleted == 1, nil
}

type searchJournalProjection struct {
	searchJournalCursor
	verifyOnly bool
	// Only a held maintenance page can replace untrusted legacy stamps.
	backfill *sqlTx
}

// Use the actual source version, even when an older deletion was numbered
// later. The canonical issue and its version come from the same snapshot.
// Keep just one bounded payload alive and compare the exact stored form.
func (s *SQLiteStore) projectIssueSearchDelta(ctx context.Context, tx *sqlTx, cursor searchJournalProjection, delta RecordDelta) error {
	workspace, id := cursor.workspace, delta.Key.ID
	version, deleted, err := searchJournalVersion(ctx, tx, workspace, delta)
	if err != nil {
		return err
	}
	rows := s.newIssueMutationRows(tx, workspace)
	defer rows.Close()
	records, err := rows.load(ctx, []string{id}, false)
	if err != nil {
		return err
	}
	record, live := records[id]
	if live == deleted || len(records) != 0 && (!live || record.issue.ID != id) {
		return ErrRecordJournalCoverage
	}

	var content string
	if live {
		issue := record.issue
		// Match writeIssueSearchIndex, including literal "null" and UTF-8
		// character boundaries. ExecContext charges the bound text on writes.
		if err := rows.owner.reserve(ctx, 4*uint64(len(record.raw))+4096); err != nil {
			return err
		}
		content = capSearchText(issue.Identifier+"\n"+issue.Title+"\n"+issue.Description, tx.database.searchMaxChars)
	}
	return s.writeSearchDelta(ctx, tx, cursor, delta.Key, version, live, content)
}

// Use the same Go projection as live writes, including compact JSON fields,
// literal "null" and capped packed document text. Size before materializing
// and retain only one record through the index write.
func (s *SQLiteStore) projectMetadataSearchDelta(ctx context.Context, tx *sqlTx, cursor searchJournalProjection, delta RecordDelta) error {
	if !metadataSearchFieldSet[delta.Key.Kind] {
		return ErrRecordJournalUnavailable
	}
	version, deleted, err := searchJournalVersion(ctx, tx, cursor.workspace, delta)
	if err != nil {
		return err
	}
	p := recordJournalIdentity(tx, "?")
	from := ` FROM workspace_metadata_records WHERE workspace_key=` + p + ` AND field=` + p + ` AND record_key=` + p
	args := []any{cursor.workspace, delta.Key.Kind, delta.Key.ID}
	var size int64
	err = tx.QueryRowContext(ctx, "SELECT "+metadataByteLength(tx.dialect, "data")+from, args...).Scan(&size)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	if missing != deleted {
		return ErrRecordJournalCoverage
	}
	if deleted {
		return s.writeSearchDelta(ctx, tx, cursor, delta.Key, version, false, "")
	}
	if size <= 0 || size > int64(metadataWorkBytes()/16) {
		return ErrMetadataWorkBudget
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(size)*4+4096); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data"+from, args...).Scan(&raw); err != nil {
		return err
	}
	if int64(len(raw)) != size {
		return ErrRecordJournalCoverage
	}
	work, err := MetadataJSONDecodeWork(ctx, raw)
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, uint64(work)); err != nil {
		return err
	}
	content := capSearchText(metadataSearchText(raw), tx.database.searchMaxChars)
	return s.writeSearchDelta(ctx, tx, cursor, delta.Key, version, true, content)
}

func (s *SQLiteStore) writeSearchDelta(ctx context.Context, tx *sqlTx, cursor searchJournalProjection, record RecordKey, version int64, live bool, content string) error {
	fold := s.foldSearchContent("?")
	same := "0"
	var args []any
	if live {
		same = "CASE WHEN " + s.metadataRecordKeyEquals("content", fold) + " THEN 1 ELSE 0 END"
		args = append(args, content)
	}
	p := recordJournalIdentity(tx, "?")
	table, kind := "issue_search_documents", cacheKindIssues
	key := "workspace_key=" + p + " AND issue_id=" + p
	ids := []any{cursor.workspace, record.ID}
	insert := `INSERT INTO issue_search_documents(workspace_key,issue_id,content,source_version,source_generation)
		VALUES(?,?,` + fold + `,?,?)`
	if record.Kind != "issues" {
		table, kind = "metadata_search_documents", cacheKindSearchIndex
		key = "workspace_key=" + p + " AND field=" + p + " AND record_key=" + p
		ids = []any{cursor.workspace, record.Kind, record.ID}
		insert = `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content,source_version,source_generation)
			VALUES(?,?,?,` + fold + `,?,?)`
	}
	var old sql.NullInt64
	var generation sql.NullString
	var equal int
	err := tx.QueryRowContext(ctx, `SELECT source_version,source_generation,`+same+` FROM `+table+` WHERE `+key,
		append(args, ids...)...).Scan(&old, &generation, &equal)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	owned := generation.Valid && generation.String == cursor.generation && old.Valid && old.Int64 > 0 && old.Int64 <= version
	if !missing && !owned && (cursor.backfill != tx || !live || cursor.verifyOnly) {
		return errSearchJournalRebuild
	}
	if cursor.verifyOnly && (!live || missing || old.Int64 != version || equal != 1) {
		return errSearchJournalRebuild
	}
	if !live && missing || live && owned && old.Int64 == version && equal == 1 {
		return nil
	}

	// Compare the previous stamp on replacement. Use plain INSERT for an
	// absent key and UPDATE in place for InnoDB FULLTEXT index maintenance.
	match := key + ` AND source_generation=` + recordJournalIdentity(tx, "?") + ` AND source_version=?`
	stamp := append(ids, cursor.generation, old.Int64)
	var result sql.Result
	switch {
	case !live:
		result, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+match, stamp...)
	case missing:
		result, err = tx.ExecContext(ctx, insert, append(ids, content, version, cursor.generation)...)
	case !owned:
		// A legacy stamp can be incomplete. Compare both columns as read,
		// recomputing the canonical text even if its version already matches.
		match, stamp = key, ids
		if generation.Valid {
			match += " AND source_generation=" + p
			stamp = append(stamp, generation.String)
		} else {
			match += " AND source_generation IS NULL"
		}
		if old.Valid {
			match += " AND source_version=?"
			stamp = append(stamp, old.Int64)
		} else {
			match += " AND source_version IS NULL"
		}
		set := "source_version=?,source_generation=?"
		values := []any{version, cursor.generation}
		if equal != 1 {
			set += ",content=" + fold
			values = append(values, content)
		}
		result, err = tx.ExecContext(ctx, "UPDATE "+table+" SET "+set+" WHERE "+match, append(values, stamp...)...)
	case equal == 1:
		result, err = tx.ExecContext(ctx, `UPDATE `+table+` SET source_version=? WHERE `+match, append([]any{version}, stamp...)...)
	default:
		result, err = tx.ExecContext(ctx, `UPDATE `+table+` SET content=`+fold+`,source_version=? WHERE `+match, append([]any{content, version}, stamp...)...)
	}
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrConcurrentWrite
	}
	tx.queueCacheRevision(cursor.workspace, kind)
	return nil
}
