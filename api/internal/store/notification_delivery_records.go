package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

// NotificationDeliverySelection filters due deliveries before the batch limit.
// An empty Channel selects across all channels.
type NotificationDeliverySelection struct {
	Statuses                []string
	Channel                 string
	ExcludeTerminalFailures bool
	Limit                   int
	// ScheduleMail leaves rows that exceed preparation budgets for the next pass.
	ScheduleMail bool
	// When supplied, rendering reads record delivery IDs whose notification
	// lookup returned no row. A read error leaves the delivery unmarked.
	MissingNotifications map[string]bool
}

func (s *SQLiteStore) dueNotificationDeliveryQuery(workspace, workspaceID string, selection NotificationDeliverySelection, now time.Time) (string, []any) {
	status, statuses := bindList("status", selection.Statuses)
	// An unset next-attempt is stored as ''. It sorts before UTC timestamps,
	// so both kinds of due row fit one range on content_status_idx.
	query := ` FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND ` + status + ` AND next_attempt_at<=?`
	args := append(append([]any{workspace}, statuses...), now.UTC().Format(issueRecordTimestamp))
	if selection.Channel != "" {
		channel := s.jsonText("data", "channel")
		if s.dialect == "mysql" {
			// Match Go's exact channel comparison on older MySQL collations too.
			channel = "CAST(" + channel + " AS BINARY)"
		}
		query += ` AND ` + channel + `=?`
		args = append(args, selection.Channel)
	}
	if selection.ExcludeTerminalFailures {
		query += ` AND (status<>'failed' OR next_attempt_at<>'')`
	}
	query += " AND EXISTS (SELECT 1 FROM workspace_states WHERE workspace_key=? AND " + s.metadataRecordKeyEquals("workspace_id", "?") + ")"
	args = append(args, workspace, workspaceID)
	limit := selection.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return query + fmt.Sprintf(" ORDER BY next_attempt_at,id LIMIT %d", limit), args
}

// NotificationDeliveries returns the selected due deliveries without their
// rendering metadata. Unfiltered reads retain the legacy workspace settings.
func (s *SQLiteStore) NotificationDeliveries(ctx context.Context, workspace string, selection NotificationDeliverySelection, now time.Time) (domain.Bootstrap, error) {
	return s.notificationDeliverySnapshot(ctx, workspace, selection, now, false)
}

func (s *SQLiteStore) NotificationDeliverySnapshot(ctx context.Context, workspace string, selection NotificationDeliverySelection, now time.Time) (domain.Bootstrap, error) {
	return s.notificationDeliverySnapshot(ctx, workspace, selection, now, true)
}

func (s *SQLiteStore) notificationDeliverySnapshot(ctx context.Context, workspace string, selection NotificationDeliverySelection, now time.Time, full bool) (domain.Bootstrap, error) {
	if s.BoundedMetadataEnabled() {
		return domain.Bootstrap{}, ErrBoundedMetadataCoverage
	}
	var data domain.Bootstrap
	var ok bool
	if selection.Channel == "" {
		data, ok = s.WorkspaceSettingsMetadata(workspace)
	} else {
		// Scheduler passes need only the installed workspace identity to query.
		s.mu.RLock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		var source domain.Bootstrap
		source, ok = s.workspaces[workspace]
		data.Workspace = domain.Workspace{ID: source.Workspace.ID, URLKey: source.Workspace.URLKey}
		s.mu.RUnlock()
	}
	if !ok {
		return data, fmt.Errorf("workspace not found")
	}
	workspace = data.Workspace.URLKey
	ownerID := data.Workspace.ID
	if deliveryWorkspaceChanged(ctx, ownerID) {
		return domain.Bootstrap{}, ErrResourceAccessChanged
	}
	query, args := s.dueNotificationDeliveryQuery(workspace, ownerID, selection, now)
	rows, err := s.db.QueryContext(ctx, `SELECT data`+query, args...)
	if err != nil {
		return data, err
	}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return data, err
		}
		var delivery domain.NotificationDelivery
		if err := json.Unmarshal(raw, &delivery); err != nil {
			rows.Close()
			return data, err
		}
		data.NotificationDeliveries = append(data.NotificationDeliveries, delivery)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return data, err
	}
	rows.Close()
	if len(data.NotificationDeliveries) == 0 || !full {
		return data, nil
	}
	// Only the matching due rows need email-rendering metadata.
	deliveries := data.NotificationDeliveries
	if data, ok = s.WorkspaceMetadata(workspace); !ok {
		return data, fmt.Errorf("workspace not found")
	}
	if ownerID != data.Workspace.ID {
		return domain.Bootstrap{}, ErrResourceAccessChanged
	}
	ctx = WithDeliveryWorkspace(ctx, ownerID)
	data.NotificationDeliveries = deliveries
	seen := map[string]bool{}
	for _, delivery := range data.NotificationDeliveries {
		var raw []byte
		filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, delivery.NotificationID})
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?`+filter, args...).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) && selection.MissingNotifications != nil {
				selection.MissingNotifications[delivery.ID] = true
			}
			continue
		}
		var notification domain.Notification
		if err := json.Unmarshal(raw, &notification); err != nil {
			return data, err
		}
		data.Notifications = append(data.Notifications, notification)
		if notification.IssueID != "" && !seen[notification.IssueID] {
			seen[notification.IssueID] = true
			if issue, err := s.IssueRecord(ctx, workspace, notification.IssueID); err == nil {
				data.Issues = append(data.Issues, issue)
			}
		}
	}
	return data, nil
}

func (s *SQLiteStore) MutateNotificationDelivery(ctx context.Context, workspace, id string, mutate func(*domain.NotificationDelivery) error) error {
	return s.mutateNotificationDelivery(ctx, workspace, id, func(_ *sqlTx, d *domain.NotificationDelivery) error { return mutate(d) }, false)
}

// MutateNotificationDeliveryWithRetry reads the row again after a write
// conflict. The callback must recheck the claim and have no side effects.
func (s *SQLiteStore) MutateNotificationDeliveryWithRetry(ctx context.Context, workspace, id string, mutate func(*domain.NotificationDelivery) error) error {
	return mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.MutateNotificationDelivery(ctx, workspace, id, mutate)
	}, nil)
}

// PersonalChatJobID identifies one claim across provider and account changes.
func PersonalChatJobID(id string, at time.Time) string {
	return ChatRecordID("personal", id, at.UTC().Format(time.RFC3339Nano))
}

func (s *SQLiteStore) ClaimPersonalChatDelivery(ctx context.Context, pending domain.NotificationDelivery, job domain.ChatJob) error {
	return s.mutateNotificationDelivery(ctx, job.WorkspaceKey, pending.ID, func(tx *sqlTx, d *domain.NotificationDelivery) error {
		if d.Channel != "chat" || d.Status != "pending" || d.RecipientID != pending.RecipientID || !d.UpdatedAt.Equal(pending.UpdatedAt) {
			return ErrNoMutation
		}
		check := job.RunAt.Add(time.Minute)
		d.Status, d.UpdatedAt, d.Error, d.DeliveredAt, d.NextAttemptAt = "delivering", job.RunAt, "", nil, &check
		inserted, err := s.enqueueChatJob(ctx, tx, job)
		if err != nil {
			return err
		}
		if !inserted {
			return ErrNoMutation
		}
		return nil
	}, false)
}

func (s *SQLiteStore) PersonalChatJobStatus(ctx context.Context, workspace, id string) (string, error) {
	var status string
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{id, workspace})
	err := s.db.QueryRowContext(ctx, `SELECT status FROM chat_jobs WHERE id=? AND workspace_key=? AND kind='personal'`+filter, args...).Scan(&status)
	return status, err
}

// A nil mutation checks ownership just before sending. Release both locks
// before contacting the platform.
func (s *SQLiteStore) WithPersonalChatDelivery(ctx context.Context, job domain.ChatJob, id string, legacy bool, mutate func(*domain.NotificationDelivery) error) error {
	return s.mutateNotificationDelivery(ctx, job.WorkspaceKey, id, func(tx *sqlTx, d *domain.NotificationDelivery) error {
		if d.Channel != "chat" || d.Status != "delivering" {
			return ErrNoMutation
		}
		current := PersonalChatJobID(id, d.UpdatedAt)
		if job.ID != current {
			if !legacy {
				return ErrNoMutation
			}
			// An older job has no claim time. A newer claim takes precedence.
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM chat_jobs WHERE id=?`, current).Scan(&one)
			if err == nil {
				return ErrNoMutation
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM chat_jobs WHERE id=? AND workspace_key=? AND kind='personal' AND status='processing' AND attempts=? AND lease_until=?`+lock, job.ID, job.WorkspaceKey, job.Attempts, job.LeaseUntil.UnixMilli()).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoMutation
		}
		if err != nil || mutate == nil {
			return err
		}
		return mutate(d)
	}, mutate == nil)
}

func (s *SQLiteStore) mutateNotificationDelivery(ctx context.Context, workspace, id string, mutate func(*sqlTx, *domain.NotificationDelivery) error, readOnly bool) error {
	var owner *ResourceRead
	if s.BoundedMetadataEnabled() {
		work, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return err
		}
		ctx = work
		owner = &ResourceRead{store: s, release: []func(){release}}
		defer owner.Close()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, id})
	if owner != nil {
		var size int64
		if err := tx.QueryRowContext(ctx, `SELECT `+s.visibilityLength("data")+` FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?`+filter+lock, args...).Scan(&size); err != nil {
			return err
		}
		if size < 0 || size > (int64(metadataWorkBytes())-4096)/32 {
			return ErrMetadataWorkBudget
		}
		if err := owner.reserve(ctx, uint64(size)*32+4096); err != nil {
			return err
		}
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?`+filter+lock, args...).Scan(&raw); err != nil {
		return err
	}
	if owner != nil {
		work, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, work); err != nil {
			return err
		}
	}
	var delivery domain.NotificationDelivery
	if err := json.Unmarshal(raw, &delivery); err != nil {
		return err
	}
	if err := mutate(tx, &delivery); err != nil || readOnly {
		return err
	}
	// Keep even a fully JSON-escaped error small in a 1,000-row due read.
	delivery.Error = storableText(delivery.Error, 192)
	if owner != nil {
		work, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(delivery), 0)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, uint64(work)); err != nil {
			return err
		}
	}
	if err := writeContentRecord(ctx, tx, workspace, "delivery", "", delivery); err != nil {
		return err
	}
	return tx.Commit()
}

func issueNotificationDeliveries(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification) ([]domain.NotificationDelivery, error) {
	ids := []string{}
	for _, notification := range notifications {
		ids = append(ids, notification.ID)
	}
	return scopedDeliveryRows(ctx, tx, workspace, ids, false)
}

// Direct retries use the same preimage checks and commit as notification edits.
func scopedDeliveryRows(ctx context.Context, tx *sqlTx, workspace string, ids []string, byDeliveryID bool) ([]domain.NotificationDelivery, error) {
	column, filter := "parent_id", ""
	if byDeliveryID {
		column, filter = "id", "resource_id='' AND "
	}
	result := []domain.NotificationDelivery{}
	for start := 0; start < len(ids); start += 500 {
		where, args := bindList(column, ids[start:min(start+500, len(ids))])
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND `+filter+where, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			var delivery domain.NotificationDelivery
			if err := json.Unmarshal(raw, &delivery); err != nil {
				rows.Close()
				return nil, err
			}
			tx.recordInboxRow("delivery", "", delivery.ID, raw)
			result = append(result, delivery)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return result, nil
}
