package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// PostgreSQL keeps its search copies (issue_search_documents and
// metadata_search_documents) in lowercase and matches them with
// `content LIKE lower(?)`. PostgreSQL defines ILIKE as LIKE over lower() of
// both sides under the same collation, so results equal an ILIKE over the
// original text, but a search no longer case-folds every candidate document:
// with a term that most documents contain the trigram index cannot narrow,
// and ILIKE spent most of a search lowering each document again.
//
// The rule is enforced in the database: a BEFORE INSERT/UPDATE trigger on
// each table stores lower(content), so every writer (the record triggers, the
// SQL repairs, the Go writers that bind text, and older releases still
// running during a rolling upgrade) produces the lowercase form. The SQL
// content expressions apply lower() as well, so the repairs compare and
// rewrite against the stored form. MySQL and SQLite keep their copies as
// written; their full-text indexes fold case themselves.

// searchContentFoldRevision names the stored form. Changing it makes the next
// PostgreSQL start rebuild every issue search copy once (the metadata copies
// follow metadataSearchRules, which includes the content expression).
const searchContentFoldRevision = "lower-1"

// searchContentFoldSetting is the search_index_settings row that records the
// stored form the issue copies were last rebuilt for.
const searchContentFoldSetting = "content_fold"

// searchContentFoldTables are the PostgreSQL tables whose content is folded.
var searchContentFoldTables = []string{"issue_search_documents", "metadata_search_documents"}

// searchContentFoldStatements create the trigger that stores lower(content)
// in table. The function is shared by both tables.
func searchContentFoldStatements(table string) []string {
	return []string{
		`CREATE OR REPLACE FUNCTION flow_search_content_fold() RETURNS trigger AS $$ BEGIN NEW.content := lower(NEW.content); RETURN NEW; END; $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE TRIGGER ` + strings.TrimSuffix(table, "_documents") + `_content_fold BEFORE INSERT OR UPDATE OF content ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION flow_search_content_fold()`,
	}
}

// foldSearchContent wraps a SQL text expression in the stored form.
func (s *SQLiteStore) foldSearchContent(expression string) string {
	if s.dialect != "postgres" {
		return expression
	}
	return "lower(" + expression + ")"
}

// postgresSearchMatch is the PostgreSQL condition matching s.content against
// a LIKE pattern (escaped with '!'). While this process rebuilds copies that
// may still hold mixed case, it falls back to ILIKE, which matches both forms.
func (s *SQLiteStore) postgresSearchMatch() string {
	if s.searchFoldPending.Load() {
		return "s.content ILIKE ? ESCAPE '!'"
	}
	return "s.content LIKE lower(?) ESCAPE '!'"
}

// prepareSearchContentFold queues the one-time PostgreSQL rebuild of the issue
// search copies when they were built for another stored form. The rebuild is
// migrateIssueSearchIndex's resumable walk (64 issues per transaction); the
// metadata copies are rebuilt by migrateMetadataSearchIndex because their
// rules changed. The setting is recorded with the reset, so a start that stops
// halfway resumes from the issue checkpoints instead of starting over.
func (s *SQLiteStore) prepareSearchContentFold(ctx context.Context) error {
	if s.dialect != "postgres" {
		return nil
	}
	var stored string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM search_index_settings WHERE name=?`, searchContentFoldSetting).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && stored == searchContentFoldRevision {
		var pending bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_search_migrations WHERE complete=0)`).Scan(&pending); err != nil {
			return err
		}
		// An interrupted rebuild resumes in this start.
		s.searchFoldPending.Store(pending)
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE issue_search_migrations SET last_id='',complete=0`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_index_settings(name,value) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, searchContentFoldSetting, searchContentFoldRevision); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.searchFoldPending.Store(true)
	return nil
}

// finishSearchContentFold ends the ILIKE fallback once startup has rebuilt
// the issue and metadata copies of every workspace.
func (s *SQLiteStore) finishSearchContentFold() {
	s.searchFoldPending.Store(false)
}

// writeFoldedIssueSearchRows is writeIssueSearchIndex on PostgreSQL. The
// stored copy is lower(text), which only the database can compute exactly
// (its collation decides), so the comparison with the current copies runs in
// SQL and only missing or different copies are written. rows are
// [issue_id, content] pairs.
func writeFoldedIssueSearchRows(ctx context.Context, tx *sqlTx, workspace string, rows [][]string) error {
	wanted := make(map[string]string, len(rows))
	order := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, seen := wanted[row[0]]; !seen {
			order = append(order, row[0])
		}
		wanted[row[0]] = row[1]
	}
	if len(order) == 0 {
		return nil
	}
	preimage, _ := ctx.Value(emptyIssueIndexesKey{}).(emptyIssueIndexes)
	empty := len(order) == 1 && preimage.tx == tx && preimage.workspace == workspace && preimage.id == order[0]
	current := map[string]bool{}
	for start := 0; !empty && start < len(order); start += 250 {
		part := order[start:min(start+250, len(order))]
		args := make([]any, 0, len(part)*2+1)
		for _, id := range part {
			args = append(args, id, wanted[id])
		}
		args = append(args, workspace)
		values := strings.TrimSuffix(strings.Repeat("(?,?),", len(part)), ",")
		result, err := tx.QueryContext(ctx, `SELECT w.issue_id FROM (VALUES `+values+`) w(issue_id,content) JOIN issue_search_documents d ON d.workspace_key=? AND d.issue_id=w.issue_id AND d.content=lower(w.content)`, args...)
		if err != nil {
			return err
		}
		for result.Next() {
			var id string
			if err := result.Scan(&id); err != nil {
				result.Close()
				return err
			}
			current[id] = true
		}
		err = result.Err()
		result.Close()
		if err != nil {
			return err
		}
	}
	changed := make([]string, 0, len(order))
	for _, id := range order {
		if !current[id] {
			changed = append(changed, id)
		}
	}
	for start := 0; start < len(changed); start += 200 {
		part := changed[start:min(start+200, len(changed))]
		args := make([]any, 0, len(part)*3)
		for _, id := range part {
			args = append(args, workspace, id, wanted[id])
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,lower(?)),", len(part)), ",")
		if _, err := tx.ExecContext(ctx, `INSERT INTO issue_search_documents(workspace_key,issue_id,content) VALUES `+values+
			` ON CONFLICT(workspace_key,issue_id) DO UPDATE SET content=excluded.content WHERE issue_search_documents.content<>excluded.content`, args...); err != nil {
			return err
		}
	}
	return nil
}
