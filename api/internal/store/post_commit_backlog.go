//go:build loadtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const postCommitBacklogLimit = 1024

// PostCommitBacklog is a point-in-time sample of one workspace's durable
// jobs. Due includes expired leases. Leased counts only unexpired claims.
// RetryPending counts previously attempted jobs awaiting another claim,
// including explicitly deferred work.
type PostCommitBacklog struct {
	Total           int64 `json:"total"`
	Due             int64 `json:"due"`
	Leased          int64 `json:"leased"`
	ExpiredLeases   int64 `json:"expiredLeases"`
	RetryPending    int64 `json:"retryPending"`
	OldestOverdueMs int64 `json:"oldestOverdueMs"`
	Truncated       bool  `json:"truncated"`
}

// Drained requires a complete, successful sample with no jobs, including
// jobs that are not due yet.
func (b *PostCommitBacklog) Drained() bool {
	return b != nil && !b.Truncated && b.Total == 0
}

// SamplePostCommitBacklog reads a single aggregate at a load-test checkpoint.
// The table is shared across replicas. Sample it once with a bounded context.
// The existing workspace index supports the filter. Limit the input before
// aggregating without sorting or fetching job payloads. On overflow, the
// counts and the largest overdue interval are only lower bounds.
func (s *SQLiteStore) SamplePostCommitBacklog(ctx context.Context, workspace string, now time.Time) (*PostCommitBacklog, error) {
	if workspace == "" || now.IsZero() {
		return nil, errors.New("post-commit sample requires a workspace and a clock")
	}
	query := `SELECT COUNT(*),
		COUNT(CASE WHEN is_due THEN 1 END),
		COUNT(CASE WHEN claimed AND NOT is_due THEN 1 END),
		COUNT(CASE WHEN claimed AND is_due THEN 1 END),
		COUNT(CASE WHEN NOT claimed AND attempts>0 THEN 1 END),
		MIN(due_at)
	FROM (
		SELECT ` + postCommitDueSQL + ` AS due_at, ` + postCommitDueSQL + `<=? AS is_due, claim_token<>'' AS claimed, attempts
		FROM post_commit_jobs WHERE workspace_key=?`
	args := []any{now.UnixMilli(), workspace}
	if s.dialect == "mysql" {
		// Keep the indexable equality and exclude case-insensitive matches.
		query += " AND CAST(workspace_key AS BINARY)=CAST(? AS BINARY)"
		args = append(args, workspace)
	}
	query += " LIMIT ?) AS queue_window"
	args = append(args, postCommitBacklogLimit+1)
	var result PostCommitBacklog
	var oldest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&result.Total, &result.Due, &result.Leased, &result.ExpiredLeases, &result.RetryPending, &oldest); err != nil {
		return nil, err
	}
	result.Truncated = result.Total > postCommitBacklogLimit
	if oldest.Valid && result.Due != 0 {
		// Claiming or retrying resets due_at. This measures overdue time
		// since the current due date, independent of end-to-end visibility.
		result.OldestOverdueMs = now.Sub(time.UnixMilli(oldest.Int64)).Milliseconds()
	}
	return &result, nil
}
