package store

import (
	"context"
	"database/sql"
	"errors"

	"flow/api/internal/domain"
)

// A stale sequence or an imported/custom ID can collide with a stored issue.
// Own and lock every possible preimage before the literal single-row writer
// repeats its read and compares owned references; new IDs are not evidence of
// absence. The row reader's batch bound and the per-row encoding lease keep
// these allowances separate from the retained callback results.
func (s *SQLiteStore) writeIssueCreateRows(ctx context.Context, tx *sqlTx, workspace string, rows *issueMutationRows, issues []domain.Issue, data domain.Bootstrap) error {
	// A parent or sibling must already be locked. A generated ID was
	// unknowable before taking the sequence. Admit it only as absent:
	// rows.load rejects any preimage outside the locked family.
	plan, _ := ctx.Value(issueLockPlanKey{}).(*issueLockPlan)
	if plan != nil {
		for _, issue := range issues {
			if _, planned := plan.wanted[issue.ID]; !planned {
				plan.wanted[issue.ID] = false
			}
		}
	}
	if len(issues) == 1 {
		if handled, err := s.writeSingleIssueCreateRow(ctx, tx, workspace, issues[0], data); handled || err != nil {
			return err
		}
	}
	for start := 0; start < len(issues); start += 1000 {
		batch := issues[start:min(start+1000, len(issues))]
		ids := make([]string, 0, len(batch))
		for _, issue := range batch {
			ids = append(ids, issue.ID)
		}
		previous, err := rows.load(ctx, ids, true)
		if err != nil {
			return err
		}
		written := map[string]bool{}
		for _, issue := range batch {
			if written[issue.ID] {
				// A custom creation key can also collide with a later
				// template/workflow issue in this same callback.
				current, err := rows.load(ctx, []string{issue.ID}, true)
				if err != nil {
					return err
				}
				previous[issue.ID] = current[issue.ID]
			}
			if err := func() error {
				release, err := reserveIssueRecordEncoding(ctx, s, issue, previous[issue.ID].raw)
				if err != nil {
					return err
				}
				defer release()
				return s.writeIssueRecord(ctx, tx, workspace, issue, data)
			}(); err != nil {
				return err
			}
			written[issue.ID] = true
			if plan != nil {
				// An idempotency key may also be a template child ID.
				plan.wanted[issue.ID] = true
			}
		}
	}
	return nil
}

// The common single-row create can lock and read a bounded preimage in one
// statement. Larger rows use the measured batch reader.
func (s *SQLiteStore) writeSingleIssueCreateRow(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, data domain.Bootstrap) (bool, error) {
	const maxPreimage = 64 << 10
	work := &ResourceRead{store: s}
	defer work.Close()
	if err := work.reserve(ctx, 4*maxPreimage); err != nil {
		if errors.Is(err, ErrMetadataWorkBudget) {
			return false, nil
		}
		return false, err
	}
	lock := ""
	plan, _ := ctx.Value(issueLockPlanKey{}).(*issueLockPlan)
	if s.dialect != "sqlite" && plan == nil {
		lock = " FOR UPDATE"
	}
	length := work.byteLength("data")
	var size int64
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT `+length+`,CASE WHEN `+length+`<=? THEN data ELSE NULL END FROM issue_records WHERE workspace_key=? AND id=?`+lock,
		maxPreimage, workspace, issue.ID).Scan(&size, &raw)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return true, err
	}
	if plan != nil && !missing && !plan.wanted[issue.ID] {
		return true, ErrConcurrentWrite
	}
	if size > maxPreimage {
		return false, nil
	}
	if int64(len(raw)) != size {
		return true, ErrMetadataRecordQuery
	}
	release, err := reserveIssueRecordEncoding(ctx, s, issue, raw)
	if err != nil {
		return true, err
	}
	defer release()
	values, err := s.issueRecordColumns(workspace, issue)
	if err != nil {
		return true, err
	}
	return true, s.persistIssueRecord(ctx, tx, workspace, issue, values, raw, []domain.Bootstrap{data}, missing)
}
