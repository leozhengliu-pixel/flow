package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type familyGroup struct {
	next   *domain.Notification
	choice IssueNotificationGroup
}

// Look up every recipient together through the issue prefix of
// content_resource_order_idx. An old entry can have a recent update, so
// created_at ranks candidates but cannot bound the unread window.
func (s *SQLiteStore) familyGroups(ctx context.Context, tx *sqlTx, workspace string, groups map[string]*familyGroup, recheck bool) error {
	if len(groups) == 0 {
		return nil
	}
	issues, categories := map[string]bool{}, map[string]bool{}
	var earliest time.Time
	for _, group := range groups {
		n := group.next
		issues[n.IssueID] = true
		categories["%"+n.Category] = true
		if earliest.IsZero() || n.CreatedAt.Before(earliest) {
			earliest = n.CreatedAt
		}
	}
	table := "workspace_content_records"
	switch tx.dialect {
	case "sqlite":
		table += " INDEXED BY content_resource_order_idx"
	case "mysql":
		table += " FORCE INDEX (content_resource_order_idx)"
	}
	where, args := bindList("resource_id", sortedKeys(issues))
	selection, keys, err := textListSelection(tx.dialect, sortedKeys(groups))
	if err != nil {
		return err
	}
	// The ID of an issue occurrence ends in its category. The index holds the
	// ID, so the database can skip most of an issue's history unread.
	where += " AND (id LIKE ?" + strings.Repeat(" OR id LIKE ?", len(categories)-1) + ")"
	for _, category := range sortedKeys(categories) {
		args = append(args, category)
	}
	groupKey, updated := s.jsonText("data", "groupKey"), s.jsonText("data", "updatedAt")
	query := "SELECT id,resource_id,owner_id,created_at," + groupKey + "," + updated + " FROM " + table +
		" WHERE workspace_key=? AND kind='notification' AND " + where + " AND status='unread' AND " + groupKey + " IN (" + selection + ") AND " + s.timestampTextKey(updated) + ">=?"
	args = append(append([]any{workspace}, args...), keys...)
	rows, err := tx.QueryContext(ctx, query, append(args, formatStoredTime(earliest.Add(-issueOccurrenceWindow)))...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item domain.Notification
		var created, changed string
		if err := rows.Scan(&item.ID, &item.IssueID, &item.RecipientID, &created, &item.GroupKey, &changed); err != nil {
			return err
		}
		group := groups[item.GroupKey]
		if group == nil || recheck && item.ID == group.next.ID {
			continue
		}
		if item.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return err
		}
		if item.UpdatedAt, err = time.Parse(time.RFC3339Nano, changed); err != nil {
			return err
		}
		group.choice.Consider(&item, group.next)
		if recheck && group.choice.Selected != nil {
			return ErrConcurrentWrite
		}
	}
	return rows.Err()
}

// The callback edits loaded target rows directly. Resolve every new key,
// including those of related issues, before locking any delivery. Both
// sets of rows share the same sorted delivery and notification lock passes.
func (s *SQLiteStore) writeFamilyInbox(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap) error {
	ctx = withIssueRecordWriteAdmission(ctx, s)
	base := tx.issueInbox.contentKind("notification")
	groups := make(map[string]*familyGroup)
	sources := make(map[string]contentRecordKey)
	for i := range data.Notifications {
		n := &data.Notifications[i]
		key := contentRecordKey{n.IssueID, n.ID}
		if other, ok := sources[n.ID]; ok && other != key {
			key = contentRecordKey{"", n.ID} // A delivery cannot identify its issue.
		}
		sources[n.ID] = key
		if _, loaded := base[contentRecordKey{n.IssueID, n.ID}]; !loaded {
			groups[n.GroupKey] = &familyGroup{next: n}
		}
	}
	if err := s.familyGroups(ctx, tx, workspace, groups, false); err != nil {
		return err
	}
	// Reserve original channels before redirecting any of them.
	routes := make(map[contentRecordKey][]*domain.NotificationDelivery)
	reserved := make(map[string]contentRecordKey)
	for i := range data.NotificationDeliveries {
		d := &data.NotificationDeliveries[i]
		key := sources[d.NotificationID]
		routes[key] = append(routes[key], d)
		reserved[d.ID] = key
	}
	occurrences := make(map[contentRecordKey]bool) // true for a fresh entry
	for _, key := range sortedKeys(groups) {
		group := groups[key]
		n := group.next
		from := contentRecordKey{n.IssueID, n.ID}
		if current := group.choice.Selected; current != nil {
			// A target row that was ineligible in the callback now
			// qualifies. Retry with its original delivery in the snapshot.
			if _, loaded := base[contentRecordKey{n.IssueID, current.ID}]; loaded {
				return ErrConcurrentWrite
			}
			delete(groups, key)
			if current.ID != n.ID && slices.ContainsFunc(routes[sources[n.ID]], func(d *domain.NotificationDelivery) bool {
				_, taken := reserved["delivery_"+current.ID+"_"+d.Channel]
				return taken || sources[n.ID] != from
			}) {
				occurrences[from] = true
				continue
			}
			n.ID = current.ID
			for _, d := range routes[from] {
				d.NotificationID, d.ID = n.ID, "delivery_"+n.ID+"_"+d.Channel
				reserved[d.ID] = contentRecordKey{n.IssueID, n.ID}
			}
		}
		occurrences[contentRecordKey{n.IssueID, n.ID}] = group.choice.Selected == nil
	}
	channel := func(d *domain.NotificationDelivery, row lockedContentRow) error {
		if _, planned := occurrences[reserved[d.ID]]; !row.exists || !planned {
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
	if err := writeInboxKind(ctx, tx, workspace, "delivery", tx.issueInbox.contentKind("delivery"), map[string][]domain.NotificationDelivery{"": data.NotificationDeliveries}, channel); err != nil {
		return err
	}
	notice := func(n *domain.Notification, row lockedContentRow) error {
		fresh, planned := occurrences[contentRecordKey{n.IssueID, n.ID}]
		if !planned {
			return nil
		}
		var current domain.Notification
		if row.exists {
			if err := json.Unmarshal(row.raw, &current); err != nil {
				return err
			}
			if current.ID != n.ID || current.IssueID != n.IssueID || current.RecipientID != n.RecipientID {
				return ErrConcurrentWrite
			}
			if CanAggregateNotification(&current, n.GroupKey, n.CreatedAt) {
				MergeIssueOccurrence(&current, *n)
				*n = current
				return nil
			}
		}
		if !fresh {
			return ErrConcurrentWrite // The selected group is no longer eligible.
		}
		return nil
	}
	if err := writeInboxKind(ctx, tx, workspace, "notification", base, notificationRecords(data.Notifications), notice); err != nil {
		return err
	}
	// A peer may have added or reopened another group since discovery.
	// Recheck all provisional inserts together, excluding their own IDs.
	return s.familyGroups(ctx, tx, workspace, groups, true)
}

// Reserve the lock order before the callback. Only an actual state change
// to a related issue calls for merging its newly emitted occurrences.
func (scope IssueMutationScope) hasFamily(target domain.Issue, issues []domain.Issue) bool {
	return scope.IncludeFamily && (target.ParentID != nil ||
		slices.ContainsFunc(issues, func(i domain.Issue) bool { return i.ParentID != nil && *i.ParentID == target.ID }))
}

func familyStateChanged(target string, previous map[string]domain.Issue, issues []domain.Issue) bool {
	return slices.ContainsFunc(issues, func(i domain.Issue) bool {
		return i.ID != target && previous[i.ID].State.ID != i.State.ID
	})
}
