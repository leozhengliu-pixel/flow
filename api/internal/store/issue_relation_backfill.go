package store

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const (
	issueRelationProtocol    = "issue-relation-target-v1"
	issueRelationPageRows    = 64
	issueRelationPageBytes   = 8 << 20
	issueRelationTargetLimit = 4096
)

var errRelationPageFull = errors.New("issue relation page full")

// Done means this scan exhausted the source keys. By itself it cannot
// authorize a delete, even if all fields of the cursor match.
type issueRelationCursor struct {
	Protocol, Workspace, WorkspaceID, Generation string
	LastID                                       string
	Done                                         bool
}

// The maintenance owner must serialize the checkpoint and pin its writer
// generation through commit. Both methods use the supplied transaction.
// Never derive a generation or cursor from issue_attribute_migrations.
type issueRelationCheckpoint interface {
	lockRelationProgress(context.Context, *sqlTx, string) (string, issueRelationCursor, error)
	saveRelationProgress(context.Context, *sqlTx, issueRelationCursor) error
}

func (s *SQLiteStore) backfillIssueRelationPage(ctx context.Context, workspace string, progress issueRelationCheckpoint, limit int, maxBytes int64, maxTargets int) (bool, error) {
	if progress == nil || workspace == "" || limit < 1 || limit > issueRelationPageRows || maxBytes < 1 || maxBytes > issueRelationPageBytes || maxTargets < 1 || maxTargets > issueRelationTargetLimit {
		return false, ErrMetadataRecordQuery
	}
	// One page of headers plus two sets of bounded target fields and SQL
	// arguments. readAttributeIssue separately admits each source body.
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 256<<10+maxTargets*1024)
	if err != nil {
		return false, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+fenceLock(tx, false), workspace).Scan(&key, &id); err != nil {
		return false, err
	}
	if key != workspace || id == "" {
		return false, ErrMetadataRecordQuery
	}
	generation, cursor, err := progress.lockRelationProgress(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if generation == "" {
		return false, ErrMetadataRecordQuery
	}
	if cursor.Protocol != issueRelationProtocol || cursor.Workspace != key || cursor.WorkspaceID != id || cursor.Generation != generation {
		cursor = issueRelationCursor{Protocol: issueRelationProtocol, Workspace: key, WorkspaceID: id, Generation: generation}
	}
	if cursor.Done {
		return true, nil
	}
	headers, done, err := s.lockIssueRelationHeaders(ctx, tx, cursor, limit, maxBytes)
	if err != nil {
		return false, err
	}
	remaining := maxTargets
	for i, header := range headers {
		if remaining == 0 {
			done = false
			break
		}
		err := s.readAttributeIssue(ctx, tx, key, header, func(ctx context.Context, issue domain.Issue) error {
			if issue.ID != header.id {
				return ErrMetadataRecordQuery
			}
			return s.repairIssueRelationTargets(ctx, tx, key, issue, &remaining)
		})
		if err == errRelationPageFull {
			if i == 0 {
				return false, ErrMetadataWorkBudget
			}
			done = false
			break
		}
		if err != nil {
			return false, err
		}
		cursor.LastID = header.id
	}
	cursor.Done = done
	if err := progress.saveRelationProgress(ctx, tx, cursor); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return done, nil
}

// Lock a bounded primary-key range before the ordinary readAttributeIssue
// read. MySQL uses READ COMMITTED here, not the compatibility writer's old
// snapshot. A SQLite snapshot that lost a write race cannot commit progress.
func (s *SQLiteStore) lockIssueRelationHeaders(ctx context.Context, tx *sqlTx, cursor issueRelationCursor, limit int, remaining int64) ([]attributeHeader, bool, error) {
	from := "issue_records"
	valid := s.attributeColumnLength("id") + " BETWEEN 1 AND 764"
	if tx.dialect == "mysql" {
		from += " FORCE INDEX (PRIMARY)"
	}
	if tx.dialect == "sqlite" {
		valid += " AND typeof(id)='text'"
	}
	query := "SELECT CASE WHEN " + valid + " THEN id END," + s.attributeColumnLength("data") + " FROM " + from + " WHERE workspace_key=?"
	args := []any{cursor.Workspace}
	if cursor.LastID != "" {
		query += " AND id>?"
		args = append(args, cursor.LastID)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY id LIMIT ?"+fenceLock(tx, true), append(args, limit)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	headers := make([]attributeHeader, 0, limit)
	for rows.Next() {
		var h attributeHeader
		if err := rows.Scan(&h.id, &h.size); err != nil {
			return nil, false, err
		}
		if h.size <= 0 || !utf8.ValidString(h.id) || strings.ContainsRune(h.id, '\x00') {
			return nil, false, ErrMetadataRecordQuery
		}
		if h.size > remaining {
			if len(headers) == 0 {
				return nil, false, ErrMetadataWorkBudget
			}
			return headers, false, rows.Close()
		}
		remaining -= h.size
		headers = append(headers, h)
	}
	return headers, len(headers) < limit, rows.Err()
}

// Only the internal target namespace belongs to this repair. A full index
// diff against a partial set would erase unrelated attributes.
// Charge the larger of current and desired cardinality for each source.
// A full page is signaled strictly before writes so the caller can commit
// its prefix and revisit this source with a fresh allowance.
func (s *SQLiteStore) repairIssueRelationTargets(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, remaining *int) error {
	wanted := map[string]bool{}
	for _, rel := range issue.Relations {
		if field := issueRelationTargetField(rel.RelatedIssueID); field != "" {
			wanted[field] = true
			if len(wanted) > *remaining {
				return errRelationPageFull
			}
		}
	}
	from := "issue_attribute_records"
	length := s.attributeColumnLength("field")
	if tx.dialect == "mysql" {
		from += " FORCE INDEX (PRIMARY)"
	}
	query := "SELECT CASE WHEN " + length + "<=79 THEN field END,value='true' FROM " + from + " WHERE workspace_key=? AND issue_id=? AND field LIKE 'relationTarget:%' LIMIT ?" + fenceLock(tx, true)
	rows, err := tx.QueryContext(ctx, query, workspace, issue.ID, *remaining+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	var stale []string
	desired, previous := len(wanted), 0
	for rows.Next() {
		previous++
		if previous > *remaining {
			if err := rows.Close(); err != nil {
				return err
			}
			return errRelationPageFull
		}
		var field string
		var present bool
		if err := rows.Scan(&field, &present); err != nil {
			return err
		}
		if !strings.HasPrefix(field, "relationTarget:") {
			continue
		}
		if !wanted[field] {
			stale = append(stale, field)
		} else if present {
			delete(wanted, field)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	*remaining -= max(previous, desired)
	for len(stale) > 0 {
		n := min(len(stale), 200)
		where, args := bindList("field", stale[:n])
		if _, err := tx.ExecContext(ctx, "DELETE FROM issue_attribute_records WHERE workspace_key=? AND issue_id=? AND "+where, append([]any{workspace, issue.ID}, args...)...); err != nil {
			return err
		}
		stale = stale[n:]
	}
	for len(wanted) > 0 {
		var values []string
		var args []any
		for field := range wanted {
			values = append(values, "(?,?,?,'true')")
			args = append(args, workspace, issue.ID, field)
			delete(wanted, field)
			if len(values) == 200 {
				break
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO issue_attribute_records(workspace_key,issue_id,field,value) VALUES "+strings.Join(values, ",")+" ON CONFLICT(workspace_key,issue_id,field) DO UPDATE SET value=excluded.value", args...); err != nil {
			return err
		}
	}
	return nil
}
