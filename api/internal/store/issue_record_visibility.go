package store

import (
	"context"
	"database/sql"

	"flow/api/internal/telemetry"
)

// Related IDs are checked independently of the current view's filters: an
// issue outside the view can still be readable, but a private reference cannot.
func (s *SQLiteStore) VisibleIssueRecordIDs(ctx context.Context, q IssueRecordQuery, ids []string) (map[string]bool, error) {
	return s.visibleIssueRecordIDs(ctx, q, ids, false)
}

func (s *SQLiteStore) visibleIssueRecordIDs(ctx context.Context, q IssueRecordQuery, ids []string, point bool) (map[string]bool, error) {
	return s.visibleIssueRecordIDsFrom(ctx, s.db, q, ids, point)
}

func (s *SQLiteStore) visibleIssueRecordIDsFrom(ctx context.Context, reader metadataReader, q IssueRecordQuery, ids []string, point bool) (map[string]bool, error) {
	result := map[string]bool{}
	q = relatedIssueVisibilityScope(q)
	from := "issue_records i"
	if s.dialect == "mysql" {
		// Every batch already has exact issue IDs. Keep it on the covering
		// index instead of scanning the workspace's team and issue records.
		from += " FORCE INDEX (issue_records_search_visibility_idx)"
	}
	for start := 0; start < len(ids); start += 500 {
		q.Filter = IssueFilter{Field: "id", Values: ids[start:min(start+500, len(ids))]}
		where, args, err := issueRecordWhere(s.dialect, q)
		if err != nil {
			return nil, err
		}
		prefix, prefixArgs := issueAccessCTE(q)
		if point {
			prefix, prefixArgs = issuePointAccessCTE(q, q.Filter.Values)
		}
		if err := visitPresenceRows(ctx, reader, telemetry.PresenceIssueVisibility, prefix+"SELECT i.id FROM "+from+" WHERE "+where, append(prefixArgs, args...), func(rows *sql.Rows) error {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				result[id] = true
			}
			return rows.Err()
		}); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func relatedIssueVisibilityScope(q IssueRecordQuery) IssueRecordQuery {
	q.Text = ""
	q.Archived = "all"
	q.TeamIDs = nil
	q.StateIDs = nil
	q.ProjectIDs = nil
	q.ReleaseIDs = nil
	q.IssueIDs = nil
	q.RestrictToIssueIDs = false
	q = q.withoutGroupValue()
	q.GroupBy = ""
	return q
}
