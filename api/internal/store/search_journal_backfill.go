package store

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"
)

// SearchJournalBackfillDeployment must keep the database offline and
// exclude other maintenance until certification and activation, including
// between calls, across cancellation and after an uncertain commit.
// Release ends this operation's hold, never the deployment-wide exclusion.
type SearchJournalBackfillDeployment interface {
	HoldSearchJournal(context.Context, *SQLiteStore, string, string) (release func(), err error)
}

// SearchJournalBackfillCursor is caller-persisted progress, never proof
// of coverage. Start with its zero value. Save only successful results.
// Replaying a committed page after a lost acknowledgement is safe.
type SearchJournalBackfillCursor struct {
	Workspace, WorkspaceID, Generation, Rules string
	Head                                      int64
	Field, After                              string
	Sweep, Done                               bool
}

const searchJournalBackfillLimit = 64

// BackfillSearchJournal rebuilds one bounded key page on an offline
// deployment. When Done, independently CertifySearchJournalBaseline. This
// method neither enrolls a workspace nor changes an existing certificate.
func (m *DatabaseMaintenance) BackfillSearchJournal(ctx context.Context, workspace, workspaceID string, cursor SearchJournalBackfillCursor, limit int, deployment SearchJournalBackfillDeployment) (SearchJournalBackfillCursor, error) {
	if limit < 1 || limit > searchJournalBackfillLimit || cursor.Done {
		return cursor, ErrMetadataCursor
	}
	tx, release, err := m.beginSearchBackfill(ctx, workspace, workspaceID, deployment)
	if err != nil {
		return cursor, err
	}
	defer release()
	s := m.store
	next := cursor
	generation, err := residentJournalGeneration(ctx, tx)
	if err != nil {
		return cursor, err
	}
	var enrolled bool
	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
 EXISTS(SELECT 1 FROM search_journal_checkpoints WHERE workspace_id=?)`, workspaceID, workspaceID).Scan(&head, &enrolled); err != nil {
		return cursor, err
	}
	if enrolled {
		return cursor, ErrConcurrentWrite
	}
	if cursor == (SearchJournalBackfillCursor{}) {
		next = SearchJournalBackfillCursor{Workspace: workspace, WorkspaceID: workspaceID, Generation: generation, Rules: s.searchJournalRules(), Head: head, Field: "issues"}
	}
	if next.Workspace != workspace || next.WorkspaceID != workspaceID || next.Generation != generation || next.Head != head || next.Rules != s.searchJournalRules() {
		return cursor, errSearchJournalRebuild
	}
	if next.Field != "issues" && !metadataSearchFieldSet[next.Field] || !validMetadataKey(RecordKey{next.Field, next.After}) || !utf8.ValidString(next.After) {
		return cursor, ErrMetadataCursor
	}
	bound := searchJournalCursor{workspace: workspace, workspaceID: workspaceID, generation: generation, after: head}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	page, err := readSearchJournalPage(ctx, tx, owner, bound)
	if err != nil {
		return cursor, err
	}
	if page.pending || page.head != head || page.next != head {
		return cursor, ErrRecordJournalCoverage
	}
	// The deployment holds the sources fixed. The consumer's publication
	// fence additionally checks identity, journal activation and term cap.
	if err := s.fenceSearchJournal(ctx, tx, searchJournalCheckpoint{searchJournalCursor: bound, rules: next.Rules, fence: "offline"}); err != nil {
		return cursor, err
	}
	// An inline collection can have no record rows even though the
	// workspace owns live entries. Never mistake its copies for orphans.
	if next.Field != "issues" {
		inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, next.Field)
		if err != nil {
			return cursor, err
		}
		if inline {
			return cursor, ErrMetadataFieldInline
		}
	}
	keys, err := s.searchBackfillKeys(ctx, tx, next, limit)
	if err != nil {
		return cursor, err
	}
	target := searchJournalProjection{searchJournalCursor: bound, backfill: tx}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return cursor, err
		}
		key := RecordKey{next.Field, k.id}
		switch {
		case next.Sweep:
			if !k.live {
				err = removeSearchBackfillOrphan(ctx, tx, workspace, key)
			}
		case next.Field == "issues":
			err = s.projectIssueSearchDelta(ctx, tx, target, RecordDelta{Key: key, Version: "1"})
		default:
			err = s.projectMetadataSearchDelta(ctx, tx, target, RecordDelta{Key: key, Version: "1"})
		}
		if err != nil {
			return cursor, err
		}
		next.After = k.id
	}
	if len(keys) < limit {
		next.advance()
	}
	if err := ctx.Err(); err != nil {
		return cursor, err
	}
	if err := tx.Commit(); err != nil {
		return cursor, err
	}
	return next, nil
}

func (c *SearchJournalBackfillCursor) advance() {
	c.After = ""
	if !c.Sweep {
		c.Sweep = true
		return
	}
	c.Sweep = false
	if c.Field == "issues" {
		c.Field = searchMetadataKinds[0].field
		return
	}
	for i, k := range searchMetadataKinds {
		if k.field == c.Field && i+1 < len(searchMetadataKinds) {
			c.Field = searchMetadataKinds[i+1].field
			return
		}
	}
	c.Done = true
}

func (m *DatabaseMaintenance) beginSearchBackfill(ctx context.Context, workspace, workspaceID string, deployment SearchJournalBackfillDeployment) (*sqlTx, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if workspace == "" || workspaceID == "" || deployment == nil {
		return nil, nil, ErrMetadataCursor
	}
	s := m.store
	if !s.RecordJournalReady() {
		return nil, nil, ErrRecordJournalUnavailable
	}
	release, err := deployment.HoldSearchJournal(ctx, s, workspace, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	if release == nil {
		return nil, nil, ErrBoundedMetadataCoverage
	}
	if err := s.addSearchCandidateVersions(ctx); err != nil {
		release()
		return nil, nil, err
	}
	opts := metadataReadOptions(s.dialect)
	opts.ReadOnly = false
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		release()
		return nil, nil, err
	}
	return tx, func() { tx.Rollback(); release() }, nil
}

type searchBackfillKey struct {
	id   string
	live bool
}

// Page through every copy, not just orphans. A sparse orphan query with a
// LIMIT can still inspect an entire healthy collection in one transaction.
func (s *SQLiteStore) searchBackfillKeys(ctx context.Context, tx *sqlTx, c SearchJournalBackfillCursor, limit int) ([]searchBackfillKey, error) {
	p := recordJournalIdentity(tx, "?")
	table, column := "workspace_metadata_records", "record_key"
	where := "d.workspace_key=" + p + " AND d.field=" + p
	args := []any{c.Workspace, c.Field}
	live := "1"
	if c.Field == "issues" {
		table, column = "issue_records", "id"
		where = "d.workspace_key=" + p
		args = args[:1]
	}
	if c.Sweep {
		if c.Field == "issues" {
			table, column = "issue_search_documents", "issue_id"
			live = "EXISTS(SELECT 1 FROM issue_records r WHERE r.workspace_key=" + recordJournalIdentity(tx, "d.workspace_key") + " AND r.id=" + recordJournalIdentity(tx, "d.issue_id") + ")"
		} else {
			table = "metadata_search_documents"
			live = "EXISTS(SELECT 1 FROM workspace_metadata_records r WHERE r.workspace_key=" + recordJournalIdentity(tx, "d.workspace_key") + " AND r.field=" + recordJournalIdentity(tx, "d.field") + " AND r.record_key=" + recordJournalIdentity(tx, "d.record_key") + ")"
		}
	}
	if c.After != "" {
		where += " AND d." + column + ">?"
		args = append(args, c.After)
	}
	valid := s.searchMigrationByteLength("d."+column) + " BETWEEN 1 AND 191"
	if s.dialect == "sqlite" {
		valid += " AND typeof(d." + column + ")='text'"
	}
	q := "SELECT CASE WHEN " + valid + " THEN d." + column + " END," + live + " FROM " + table + " d WHERE " + where + " ORDER BY d." + column + " LIMIT ?"
	rows, err := tx.QueryContext(ctx, q, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]searchBackfillKey, 0, limit)
	for rows.Next() {
		var id sql.NullString
		var live bool
		if err := rows.Scan(&id, &live); err != nil {
			return nil, err
		}
		if !id.Valid || !utf8.ValidString(id.String) || !validMetadataKey(RecordKey{c.Field, id.String}) {
			return nil, errSearchJournalRebuild
		}
		keys = append(keys, searchBackfillKey{id.String, live})
	}
	return keys, errors.Join(rows.Err(), rows.Close())
}

func removeSearchBackfillOrphan(ctx context.Context, tx *sqlTx, workspace string, key RecordKey) error {
	p := recordJournalIdentity(tx, "?")
	var tombstone int
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT deleted,version FROM record_versions WHERE workspace_key="+p+" AND field="+p+" AND record_key="+p, workspace, key.Kind, key.ID).Scan(&tombstone, &version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && (tombstone != 1 || version < 1) {
		return ErrRecordJournalCoverage
	}
	q := "DELETE FROM metadata_search_documents WHERE workspace_key=" + p + " AND field=" + p + " AND record_key=" + p
	args := []any{workspace, key.Kind, key.ID}
	kind := cacheKindSearchIndex
	if key.Kind == "issues" {
		q = "DELETE FROM issue_search_documents WHERE workspace_key=" + p + " AND issue_id=" + p
		args = []any{workspace, key.ID}
		kind = cacheKindIssues
	}
	result, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrConcurrentWrite
	}
	tx.queueCacheRevision(workspace, kind)
	return nil
}

// SearchJournalBackfillFence reads the current enrollment token for an
// explicit rebuild. A missing enrollment returns sql.ErrNoRows. Include
// the current binding, so a reused URL cannot select an old owner.
func (m *DatabaseMaintenance) SearchJournalBackfillFence(ctx context.Context, workspace, workspaceID string) (string, error) {
	if workspace == "" || workspaceID == "" {
		return "", ErrMetadataCursor
	}
	db := m.store.db
	p := recordJournalIdentity(db, "?")
	var fence string
	err := db.QueryRowContext(ctx, `SELECT c.fence FROM search_journal_checkpoints c
 JOIN workspace_states w ON w.workspace_id=`+recordJournalIdentity(db, "c.workspace_id")+`
 WHERE c.workspace_id=`+p+` AND w.workspace_key=`+p, workspaceID, workspace).Scan(&fence)
	if err != nil {
		return "", err
	}
	if fence == "" {
		return "", errSearchJournalRebuild
	}
	return fence, nil
}

// RetireSearchJournal revokes exactly the selected enrollment. It does
// not restore foreground indexing. Keep the deployment offline until the
// replacement has been certified, activated and reopened.
func (m *DatabaseMaintenance) RetireSearchJournal(ctx context.Context, workspace, workspaceID, expectedFence string, deployment SearchJournalBackfillDeployment) error {
	if expectedFence == "" {
		return ErrMetadataCursor
	}
	tx, release, err := m.beginSearchBackfill(ctx, workspace, workspaceID, deployment)
	if err != nil {
		return err
	}
	defer release()
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE NOWAIT"
	}
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_id=?"+lock, workspaceID).Scan(&key, &id); err != nil {
		return err
	}
	if id != workspaceID || key != workspace {
		return ErrConcurrentWrite
	}
	p := recordJournalIdentity(tx, "?")
	result, err := tx.ExecContext(ctx, "DELETE FROM search_journal_checkpoints WHERE workspace_id="+p+" AND fence="+p, workspaceID, expectedFence)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrConcurrentWrite
	}
	return tx.Commit()
}
