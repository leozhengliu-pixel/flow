package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

// The issue locks serialize status writers. Discover just the key needed
// for each recipient's channels, without locking ahead of delivery rows.
func (s *SQLiteStore) familyGroup(ctx context.Context, tx *sqlTx, workspace string, n domain.Notification, exclude string) (string, error) {
	query := "SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND owner_id=? AND status='unread' AND id<>? AND " +
		s.metadataRecordKeyEquals(s.jsonText("data", "groupKey"), "?") + " AND " + s.timestampTextKey(s.jsonText("data", "updatedAt")) + ">=? ORDER BY created_at DESC,id DESC LIMIT 1"
	var id string
	err := tx.QueryRowContext(ctx, query, workspace, n.IssueID, n.RecipientID, exclude, n.GroupKey, formatStoredTime(n.CreatedAt.Add(-issueOccurrenceWindow))).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// A family state callback emits occurrences into empty slices. Resolve all
// delivery keys before the first lock, then merge each row under that lock.
// The ordinary Inbox writer sorts and chunks both kinds by primary key.
func (s *SQLiteStore) writeFamilyInbox(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap) error {
	ctx = withIssueRecordWriteAdmission(ctx, s)
	groups := make(map[string]string)
	fresh := make(map[contentRecordKey]bool)
	for i := range data.Notifications {
		n := &data.Notifications[i]
		id, err := s.familyGroup(ctx, tx, workspace, *n, "")
		if err != nil {
			return err
		}
		if id == "" {
			fresh[contentRecordKey{n.IssueID, n.ID}] = true
		} else {
			groups[n.ID] = id
			n.ID = id
		}
	}
	for i := range data.NotificationDeliveries {
		d := &data.NotificationDeliveries[i]
		if id := groups[d.NotificationID]; id != "" {
			d.NotificationID, d.ID = id, "delivery_"+id+"_"+d.Channel
		}
	}
	channel := func(d *domain.NotificationDelivery, row lockedContentRow) error {
		if !row.exists {
			return nil
		}
		var current domain.NotificationDelivery
		if err := json.Unmarshal(row.raw, &current); err != nil {
			return err
		}
		if current.ID != d.ID || current.NotificationID != d.NotificationID || current.RecipientID != d.RecipientID || current.Channel != d.Channel {
			return ErrConcurrentWrite
		}
		RequeueIssueDelivery(&current, d.Status, d.UpdatedAt)
		if d.Status == "digest" {
			current.NextAttemptAt = d.NextAttemptAt
		}
		*d = current
		return nil
	}
	if err := writeInboxKind(ctx, tx, workspace, "delivery", nil, map[string][]domain.NotificationDelivery{"": data.NotificationDeliveries}, channel); err != nil {
		return err
	}
	notice := func(n *domain.Notification, row lockedContentRow) error {
		var current domain.Notification
		if row.exists {
			if err := json.Unmarshal(row.raw, &current); err != nil {
				return err
			}
			if current.ID != n.ID || current.IssueID != n.IssueID || current.RecipientID != n.RecipientID || current.GroupKey != n.GroupKey {
				return ErrConcurrentWrite
			}
			if CanAggregateNotification(&current, n.GroupKey, n.CreatedAt) {
				MergeIssueOccurrence(&current, *n)
				*n = current
				return nil
			}
		}
		if !fresh[contentRecordKey{n.IssueID, n.ID}] {
			return ErrConcurrentWrite // The selected group is no longer eligible.
		}
		return nil
	}
	if err := writeInboxKind(ctx, tx, workspace, "notification", nil, notificationRecords(data.Notifications), notice); err != nil {
		return err
	}
	// A peer may have added or reopened a different group since discovery.
	// Roll back our provisional channels too, then plan again in lock order.
	for _, n := range data.Notifications {
		if !fresh[contentRecordKey{n.IssueID, n.ID}] {
			continue
		}
		id, err := s.familyGroup(ctx, tx, workspace, n, n.ID)
		if err != nil {
			return err
		}
		if id != "" {
			return ErrConcurrentWrite
		}
	}
	return nil
}

// Typed state edits can emit occurrences for a parent or its children.
// Ordering boundaries alone do not make a family.
func (scope IssueMutationScope) familyOccurrences(target domain.Issue, issues []domain.Issue) bool {
	input, ok := scope.Payload.(domain.IssueUpdateInput)
	return ok && input.StateID != nil && scope.IncludeFamily && (target.ParentID != nil ||
		slices.ContainsFunc(issues, func(i domain.Issue) bool { return i.ParentID != nil && *i.ParentID == target.ID }))
}
