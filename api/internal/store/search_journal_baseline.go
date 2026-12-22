package store

import (
	"context"
	"database/sql"
	"errors"

	"flow/api/internal/idgen"
)

// CertifySearchJournalBaseline verifies an already versioned import before
// enrolling it for consumption. It never stamps, repairs or adopts a legacy
// document and cannot replace an existing checkpoint. This maintenance scan
// holds one snapshot until completion. Bound its duration with ctx.
func (m *DatabaseMaintenance) CertifySearchJournalBaseline(ctx context.Context, workspace, workspaceID string) error {
	s := m.store
	if workspace == "" || workspaceID == "" {
		return ErrMetadataCursor
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	if !s.db.searchStamps.Load() {
		return errSearchJournalRebuild
	}
	opts := metadataReadOptions(s.dialect)
	opts.ReadOnly = false
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c := searchJournalCheckpoint{
		searchJournalCursor: searchJournalCursor{workspace: workspace, workspaceID: workspaceID},
		rules:               s.searchJournalRules(), fence: idgen.New("search_"),
	}
	var enrolled bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
		EXISTS(SELECT 1 FROM search_journal_checkpoints WHERE workspace_id=?),generation
		FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1`, workspaceID, workspaceID).
		Scan(&c.after, &enrolled, &c.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordJournalUnavailable
	}
	if err != nil {
		return err
	}
	if enrolled {
		return ErrConcurrentWrite
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	page, err := readSearchJournalPage(ctx, tx, owner, c.searchJournalCursor)
	if err != nil {
		return err
	}
	if page.pending || page.head != c.after || page.next != c.after {
		return ErrRecordJournalCoverage
	}
	if err := s.verifySearchJournalCopies(ctx, tx, c.searchJournalCursor); err != nil {
		return err
	}
	if err := s.fenceSearchJournal(ctx, tx, c); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO search_journal_checkpoints(workspace_id,bound_key,generation,applied_seq,rules,fence)
		VALUES(?,?,?,?,?,?)`, workspaceID, workspace, c.generation, c.after, c.rules, c.fence)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Every canonical key must have a unique exact current copy. The counts
// then reject extra copies, including ones in unrecognized fields.
func (s *SQLiteStore) verifySearchJournalCopies(ctx context.Context, tx *sqlTx, c searchJournalCursor) error {
	// Empty record and document tables can agree even though the root
	// still owns live inline entries. Check before counting any copies.
	for _, kind := range searchMetadataKinds {
		inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, c.workspace, kind.field)
		if err != nil {
			return err
		}
		if inline {
			return ErrMetadataFieldInline
		}
	}
	target := searchJournalProjection{searchJournalCursor: c, verifyOnly: true}
	issues, err := s.verifySearchJournalField(ctx, tx, target, "issues")
	if err != nil {
		return err
	}
	var metadata int64
	for _, kind := range searchMetadataKinds {
		n, err := s.verifySearchJournalField(ctx, tx, target, kind.field)
		if err != nil {
			return err
		}
		metadata += n
	}
	p := recordJournalIdentity(tx, "?")
	var issueCopies, metadataCopies int64
	err = tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM issue_search_documents WHERE workspace_key=`+p+`),
		(SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=`+p+`)`, c.workspace, c.workspace).Scan(&issueCopies, &metadataCopies)
	if err != nil {
		return err
	}
	if issueCopies != issues || metadataCopies != metadata {
		return errSearchJournalRebuild
	}
	return nil
}

func (s *SQLiteStore) verifySearchJournalField(ctx context.Context, tx *sqlTx, target searchJournalProjection, field string) (int64, error) {
	p := recordJournalIdentity(tx, "?")
	column, from := "record_key", " FROM workspace_metadata_records WHERE workspace_key="+p+" AND field="+p
	args := []any{target.workspace, field}
	project := s.projectMetadataSearchDelta
	if field == "issues" {
		column, from = "id", " FROM issue_records WHERE workspace_key="+p
		args = args[:1]
		project = s.projectIssueSearchDelta
	}
	// Don't use an empty lower bound on page one. A corrupt empty key must
	// fail validation rather than disappear from the coverage check.
	var last string
	var total int64
	for {
		query := "SELECT CASE WHEN " + s.searchMigrationByteLength(column) + "<=191 THEN " + column + " END" + from
		pageArgs := args
		if last != "" {
			query += " AND " + column + ">?"
			pageArgs = append(args, last)
		}
		rows, err := tx.QueryContext(ctx, query+" ORDER BY "+column+" LIMIT 64", pageArgs...)
		if err != nil {
			return 0, err
		}
		var keys []RecordKey
		for rows.Next() {
			var id sql.NullString
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, err
			}
			key := RecordKey{Kind: field, ID: id.String}
			if !id.Valid || id.String == "" || !validMetadataKey(key) {
				rows.Close()
				return 0, errSearchJournalRebuild
			}
			keys = append(keys, key)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, err
		}
		for _, key := range keys {
			// Version 1 is a lower bound. Projection rereads the actual
			// version and rejects tombstones or missing canonical data.
			if err := project(ctx, tx, target, RecordDelta{Key: key, Version: "1"}); err != nil {
				return 0, err
			}
			last = key.ID
			total++
		}
		if len(keys) < 64 {
			return total, nil
		}
	}
}
