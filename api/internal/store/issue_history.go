package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// loadIssueHistoryHead performs two bounded per-issue index lookups. The
// caller invokes it lazily when an activity is appended, so a mutation that
// edits one issue never scans its unrelated siblings.
func loadIssueHistoryHead(ctx context.Context, tx *sqlTx, workspace, issueID string) (domain.ActivityHistorySnapshot, error) {
	var snapshot domain.ActivityHistorySnapshot
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, workspace, issueID).Scan(&raw)
	if err == nil {
		var event domain.ActivityEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return snapshot, err
		}
		snapshot.Activity = &event
	} else if !errors.Is(err, sql.ErrNoRows) {
		return snapshot, err
	}
	raw = nil
	err = tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, workspace, issueID).Scan(&raw)
	if err == nil {
		var comment domain.Comment
		if err := json.Unmarshal(raw, &comment); err != nil {
			return snapshot, err
		}
		snapshot.Comment = &comment
	} else if !errors.Is(err, sql.ErrNoRows) {
		return snapshot, err
	}
	return snapshot, nil
}

func deleteIssueActivity(ctx context.Context, tx *sqlTx, workspace, resource, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM issue_activity_cycles WHERE workspace_key=? AND activity_id=?`, workspace, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id=? AND id=?`, workspace, resource, id)
	return err
}

type IssueHistory struct {
	Comments         []domain.Comment       `json:"comments"`
	Activities       []domain.ActivityEvent `json:"activities"`
	CommentsCursor   string                 `json:"commentsCursor,omitempty"`
	ActivitiesCursor string                 `json:"activitiesCursor,omitempty"`
}

func readContentPage[T any](ctx context.Context, s *SQLiteStore, workspace, resource, kind, cursor string, limits ...int) ([]T, string, error) {
	items := []T{}
	limit := 100
	if len(limits) > 0 {
		limit = min(100, max(1, limits[0]))
	}
	if cursor == "-" {
		return items, "", nil
	}
	where := "workspace_key=? AND resource_id=? AND kind=?"
	args := []any{workspace, resource, kind}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		var c contentCursor
		if err != nil || json.Unmarshal(raw, &c) != nil || c.Date == "" || c.ID == "" {
			return items, "", ErrIssueQuery
		}
		where += " AND (created_at<? OR (created_at=? AND id<?))"
		args = append(args, c.Date, c.Date, c.ID)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT data,created_at,id FROM workspace_content_records WHERE "+where+" ORDER BY created_at DESC,id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return items, "", err
	}
	defer rows.Close()
	var last contentCursor
	bytes := 0
	next := ""
	for rows.Next() {
		var raw []byte
		var c contentCursor
		if err := rows.Scan(&raw, &c.Date, &c.ID); err != nil {
			return items, "", err
		}
		if len(items) == limit || len(items) > 0 && bytes+len(raw) > 1<<20 {
			encoded, _ := json.Marshal(last)
			next = base64.RawURLEncoding.EncodeToString(encoded)
			break
		}
		var item T
		if err := json.Unmarshal(raw, &item); err != nil {
			return items, "", err
		}
		items = append(items, item)
		bytes += len(raw)
		last = c
	}
	slices.Reverse(items)
	return items, next, rows.Err()
}

// ResourceCommentsPage reads one page of a resource's comments with authors resolved, so a renamed member or
// re-logoed application shows as it is now. The caller authorizes the resource before requesting its discussion page.
func (s *SQLiteStore) ResourceCommentsPage(ctx context.Context, workspace, resource, cursor string, limit int) ([]domain.Comment, string, error) {
	items, next, err := readContentPage[domain.Comment](ctx, s, workspace, resource, "comment", cursor, limit)
	if err != nil || len(items) == 0 {
		return items, next, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.User.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return items, next, err
	}
	for i, item := range items {
		if user, ok := refs.users[item.User.ID]; ok {
			items[i].User = user
		}
	}
	return items, next, nil
}

func (s *SQLiteStore) IssueHistoryPage(ctx context.Context, workspace, issue, commentsCursor, activitiesCursor string) (IssueHistory, error) {
	var result IssueHistory
	var err error
	result.Comments, result.CommentsCursor, err = readContentPage[domain.Comment](ctx, s, workspace, issue, "comment", commentsCursor)
	if err != nil {
		return result, err
	}
	result.Activities, result.ActivitiesCursor, err = readContentPage[domain.ActivityEvent](ctx, s, workspace, issue, "activity", activitiesCursor)
	if err != nil {
		return result, err
	}
	ids := []string{}
	for _, c := range result.Comments {
		ids = append(ids, c.User.ID)
	}
	for _, a := range result.Activities {
		ids = append(ids, a.Actor.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return result, err
	}
	for i, c := range result.Comments {
		if user, ok := refs.users[c.User.ID]; ok {
			result.Comments[i].User = user
		}
	}
	for i, a := range result.Activities {
		if user, ok := refs.users[a.Actor.ID]; ok {
			result.Activities[i].Actor = user
		}
	}
	return result, nil
}

// ResourceActivitiesPage reads one page of a resource's activity events
// (newest page first, oldest-to-newest within the page) with actors resolved.
// The caller authorizes the resource before requesting its activity page.
func (s *SQLiteStore) ResourceActivitiesPage(ctx context.Context, workspace, resource, cursor string, limit int) ([]domain.ActivityEvent, string, error) {
	items, next, err := readContentPage[domain.ActivityEvent](ctx, s, workspace, resource, "activity", cursor, limit)
	if err != nil || len(items) == 0 {
		return items, next, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.Actor.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return items, next, err
	}
	for i, item := range items {
		if user, ok := refs.users[item.Actor.ID]; ok {
			items[i].Actor = user
		}
	}
	return items, next, nil
}

// Activity keys precede delivery and notification keys. Include a removed
// history head in the same ordered pass as newly appended activities.
func writeIssueActivities(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap) error {
	changes := map[string]map[string]*domain.ActivityEvent{}
	for resource, head := range data.ActivityHistoryHeads {
		if head.Type == "issue.updated" && hasIssueActivityChanges(head.Metadata) {
			changes[resource] = map[string]*domain.ActivityEvent{head.ID: nil}
		}
	}
	for resource, items := range data.Activities {
		for i := range items {
			item := &items[i]
			if head, ok := data.ActivityHistoryHeads[resource]; ok && head.ID == item.ID && reflect.DeepEqual(head, *item) {
				delete(changes[resource], item.ID)
				continue
			}
			if changes[resource] == nil {
				changes[resource] = map[string]*domain.ActivityEvent{}
			}
			changes[resource][item.ID] = item
		}
	}
	for _, resource := range sortedKeys(changes) {
		for _, id := range sortedKeys(changes[resource]) {
			if item := changes[resource][id]; item != nil {
				if err := writeContentRecord(ctx, tx, workspace, "activity", resource, *item); err != nil {
					return err
				}
			} else if err := deleteIssueActivity(ctx, tx, workspace, resource, id); err != nil {
				return err
			}
		}
	}
	return nil
}
