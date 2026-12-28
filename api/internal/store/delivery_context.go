package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// NotificationDeliveryContextRead owns the exact rendering inputs consumed by
// immediate and digest email delivery. Data is a rendering projection, not a
// complete workspace snapshot, and stays charged until Close.
type NotificationDeliveryContextRead struct {
	WorkspaceID string
	Data        domain.Bootstrap
	// Unread holds the notifications of due deliveries that exist, or may
	// exist, and could not be read with their issue.
	Unread map[string]bool
	due    *DueNotificationDeliveryRead
	id     *InstalledWorkspaceIdentityRead
	source *InstalledMetadataRead
	owner  *ResourceRead
}

func (r *NotificationDeliveryContextRead) Close() {
	if r == nil {
		return
	}
	r.WorkspaceID = ""
	r.Data = domain.Bootstrap{}
	if r.due != nil {
		r.due.Close()
		r.due = nil
	}
	if r.source != nil {
		r.source.Close()
		r.source = nil
	}
	if r.id != nil {
		_ = r.id.Close()
		r.id = nil
	}
	if r.owner != nil {
		r.owner.Close()
		r.owner = nil
	}
}

func (r *NotificationDeliveryContextRead) unread(id string) {
	if r.Unread == nil {
		r.Unread = map[string]bool{}
	}
	r.Unread[id] = true
}

func (s *SQLiteStore) CurrentNotificationMailClaims(ctx context.Context, workspace string, claims []domain.NotificationDelivery) ([]string, error) {
	args := []any{workspace}
	for _, d := range claims {
		args = append(args, d.ID)
	}
	for _, d := range claims {
		args = append(args, d.ID, d.UpdatedAt.Format(time.RFC3339Nano))
	}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, args)
	pairs := strings.TrimSuffix(strings.Repeat("(?,?),", len(claims)), ",")
	return queryStrings(ctx, s.db, `SELECT d.id FROM workspace_content_records d WHERE d.workspace_key=? AND d.kind='delivery' AND d.resource_id=''
		AND d.id IN (`+placeholders(len(claims))+`)
		AND d.status='delivering' AND (d.id,`+s.jsonText("d.data", "updatedAt")+`) IN (`+pairs+`) AND EXISTS (SELECT 1 FROM workspace_content_records n
		WHERE n.workspace_key=d.workspace_key AND n.kind='notification' AND n.id=d.parent_id AND n.status<>'deleted'
		AND (n.status<>'archived' OR COALESCE(`+s.jsonText("n.data", "type")+`, '') NOT IN ('projectUpdateReminder','projectUpdateDueReminder')))`+filter, args...)
}

// NotificationEmailContentHidden checks the delivery's workspace just before
// composition. Keep the collected setting only if its row is absent.
func (s *SQLiteStore) NotificationEmailContentHidden(ctx context.Context, workspace string, hidden bool) (bool, error) {
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	key, keys := bindBootstrapRecordKeys("record_key", []string{"hipaaCompliance"}, s.dialect == "sqlite")
	filter, args := s.deliveryOwnerFilter(ctx, workspace, append(keys, workspace))
	var missing bool
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT r.record_key IS NULL,
		CASE WHEN COUNT(*) OVER ()=1 AND `+s.visibilityLength("r.data")+`<=? THEN r.data END
		FROM workspace_states w LEFT JOIN workspace_metadata_records r ON r.workspace_key=w.workspace_key
		AND r.field='workspaceSettings' AND `+key+` WHERE w.workspace_key=?`+filter, append([]any{MetadataRecordPageMaxBytes}, args...)...).Scan(&missing, &raw)
	if err == nil && !missing {
		err = json.Unmarshal(raw, &hidden)
	}
	return hidden, err
}

// BeginNotificationDeliveryContextRead keeps the legacy due-row query and its
// contextless installed-M rendering choice. Only recipients, referenced review
// headers, and native notification/issue display fields enter request memory.
func (s *SQLiteStore) BeginNotificationDeliveryContextRead(ctx context.Context, workspace string, selection NotificationDeliverySelection, now time.Time) (_ *NotificationDeliveryContextRead, err error) {
	if !s.BoundedMetadataEnabled() {
		data, err := s.NotificationDeliverySnapshot(ctx, workspace, selection, now)
		if err != nil {
			return nil, err
		}
		return &NotificationDeliveryContextRead{WorkspaceID: data.Workspace.ID, Data: data}, nil
	}
	r := &NotificationDeliveryContextRead{owner: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	r.due, err = s.BeginDueNotificationDeliveryRead(ctx, workspace, selection, now)
	if err != nil {
		return nil, err
	}
	r.WorkspaceID = r.due.WorkspaceID
	r.Data.NotificationDeliveries = r.due.Deliveries[:0]
	if len(r.due.Deliveries) == 0 {
		return r, nil
	}
	var found bool
	r.id, found, err = s.BeginInstalledWorkspaceIdentityRead(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("workspace not found")
	}
	workspace = r.id.Identity.URLKey
	r.source, found, err = s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("workspace not found")
	}
	if r.WorkspaceID != r.id.Identity.ID || r.WorkspaceID != r.source.source.Stamp().workspaceID {
		return nil, ErrResourceAccessChanged
	}
	ctx = WithDeliveryWorkspace(ctx, r.WorkspaceID)
	if err := r.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	err = r.source.source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		if name != "workspaceSettings" {
			return nil
		}
		value, err := r.owner.projectNode(ctx, node, "HIPAACompliance")
		if err == nil {
			r.Data.WorkspaceSettings = value.Interface().(domain.WorkspaceSettings)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	users, reviews, issues, unreadIssues := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	if selection.ScheduleMail {
		// Keep the 2 MiB update allowance plus small row costs free after projection.
		_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, mailDisplayScratch)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	fields := []string{"id", "type", "issueId", "reviewId", "title", "text", "actor.id", "actor.name", "actor.displayName", "actor.email", "actor.avatarUrl", "actor.app", "actor.builtinAgent", "sourceType", "sourceId", "projectId", "payload.updates", "createdAt", "archivedAt", "deletedAt"}
	issueFields := []string{"id", "identifier", "title", "team.id"}
	var notices, linked map[string]mailDisplay
	// Compact in due order before any immediate or digest claim.
	end := 0
	for i, delivery := range r.due.Deliveries {
		if selection.ScheduleMail && i == end && len(r.due.Deliveries) > 3 {
			notices, linked = nil, nil
			var ids, refs []string
			for bytes := 0; end < len(r.due.Deliveries) && end-i < 100; end++ {
				id := r.due.Deliveries[end].NotificationID
				if bytes += len(id); bytes > 16<<10 {
					break
				}
				ids = append(ids, id)
			}
			end = max(end, i+1)
			room := int64(mailDisplayScratch)
			notices = s.mailDisplayPage(ctx, workspace, "workspace_content_records", "workspace_key=? AND kind='notification'", ids, fields, &room)
			refBytes := 0
			for _, key := range ids {
				if row := notices[key]; row.values != nil {
					id := row.values[2]
					if id != "" && !issues[id] && refBytes+len(id) <= 16<<10 && !slices.Contains(refs, id) {
						refBytes += len(id)
						refs = append(refs, id)
					}
				}
			}
			linked = s.mailDisplayPage(ctx, workspace, "issue_records", "workspace_key=?", refs, issueFields, &room)
		}
		held, nUsers, nReviews := len(r.owner.release), len(r.Data.Users), len(r.Data.Reviews)
		deferRow := func(err error) bool {
			if !selection.ScheduleMail || !errors.Is(err, ErrMetadataWorkBudget) {
				return false
			}
			r.Data.Users, r.Data.Reviews = slices.Delete(r.Data.Users, nUsers, len(r.Data.Users)), slices.Delete(r.Data.Reviews, nReviews, len(r.Data.Reviews))
			for _, release := range r.owner.release[held:] {
				release()
			}
			r.owner.release = slices.Delete(r.owner.release, held, len(r.owner.release))
			return true
		}
		if !users[delivery.RecipientID] && delivery.RecipientID != "" {
			header, found, err := r.header(ctx, "users", delivery.RecipientID, "ID", "Email")
			if deferRow(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if found {
				r.Data.Users = append(r.Data.Users, header.Interface().(domain.User))
			}
		}
		values, queryErr := s.deliveryDisplayColumns(ctx, r.owner, workspace, "workspace_content_records", "workspace_key=? AND kind='notification' AND id=?", delivery.NotificationID, fields, notices)
		// A missing notification is left out. One that could not be read is
		// named, so that its delivery waits.
		if queryErr != nil {
			if deferRow(queryErr) {
				continue
			}
			if errors.Is(queryErr, ErrMetadataWorkBudget) || ctx.Err() != nil {
				return nil, queryErr
			}
			users[delivery.RecipientID] = true
			r.Data.NotificationDeliveries = append(r.Data.NotificationDeliveries, delivery)
			if !errors.Is(queryErr, sql.ErrNoRows) {
				r.unread(delivery.NotificationID)
			} else if selection.MissingNotifications != nil {
				selection.MissingNotifications[delivery.ID] = true
			}
			continue
		}
		notification := domain.Notification{ID: values[0], RecipientID: delivery.RecipientID, SourceType: values[13], SourceID: values[14], Type: values[1], IssueID: values[2], ReviewID: values[3], Title: values[4], Text: values[5],
			Actor: domain.User{ID: values[6], Name: values[7], DisplayName: values[8], Email: values[9], AvatarURL: values[10], App: values[11] == "true" || values[11] == "1", BuiltinAgent: values[12] == "true" || values[12] == "1"}}
		notification.ProjectID = values[15]
		notification.CreatedAt, _ = time.Parse(time.RFC3339Nano, values[17])
		for index, at := range []**time.Time{&notification.ArchivedAt, &notification.DeletedAt} {
			if value, err := time.Parse(time.RFC3339Nano, values[18+index]); err == nil {
				*at = &value
			}
		}
		// The updates name the projects and initiatives a notification is
		// about; a list that cannot be read names none of them.
		if values[16] != "" {
			var updates []domain.PulseUpdateRef
			if json.Unmarshal([]byte(values[16]), &updates) == nil && len(updates) > 0 {
				notification.Payload = &domain.NotificationPayload{Updates: updates}
			}
		}
		if notification.ReviewID != "" && !reviews[notification.ReviewID] {
			header, found, err := r.header(ctx, "reviews", notification.ReviewID, "ID", "SlugID", "Title")
			if deferRow(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if found {
				r.Data.Reviews = append(r.Data.Reviews, header.Interface().(domain.CodeReview))
			}
		}
		if notification.IssueID != "" && !issues[notification.IssueID] {
			values, queryErr := s.deliveryDisplayColumns(ctx, r.owner, workspace, "issue_records", "workspace_key=? AND id=?", notification.IssueID, issueFields, linked)
			if deferRow(queryErr) {
				continue
			}
			issues[notification.IssueID] = true
			if queryErr == nil {
				r.Data.Issues = append(r.Data.Issues, domain.Issue{ID: values[0], Identifier: values[1], Title: values[2], Team: domain.Team{ID: values[3]}})
			} else if errors.Is(queryErr, ErrMetadataWorkBudget) || ctx.Err() != nil {
				return nil, queryErr
			} else if !errors.Is(queryErr, sql.ErrNoRows) {
				unreadIssues[notification.IssueID] = true
			}
		}
		users[delivery.RecipientID], reviews[notification.ReviewID] = true, true
		r.Data.NotificationDeliveries = append(r.Data.NotificationDeliveries, delivery)
		r.Data.Notifications = append(r.Data.Notifications, notification)
		if unreadIssues[notification.IssueID] {
			r.unread(notification.ID)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *NotificationDeliveryContextRead) header(ctx context.Context, kind, ref string, fields ...string) (reflect.Value, bool, error) {
	var result reflect.Value
	err := r.source.source.VisitFields(ctx, func(name string, collection metadataLogicalNode) error {
		if name != kind {
			return nil
		}
		return collection.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			matched := false
			err := node.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
				if key.String() != "ID" && (kind != "reviews" || key.String() != "SlugID") {
					return nil
				}
				equal, err := value.StringEqual(ctx, ref)
				matched = matched || equal
				return err
			})
			if err != nil || !matched {
				return err
			}
			result, err = r.owner.projectNode(ctx, node, fields...)
			if err != nil {
				return err
			}
			return ErrMetadataIterationDone
		})
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		err = nil
	}
	return result, result.IsValid(), err
}

// Stage pages in the scheduler's update allowance. Charge retained rows in
// due order, using point reads for large pages, ambiguous keys and errors.
const mailDisplayScratch = 3 << 20

type mailDisplay struct {
	values []string
	cost   uint64
}

func (s *SQLiteStore) mailDisplayPage(ctx context.Context, workspace, table, where string, ids, fields []string, room *int64) map[string]mailDisplay {
	if len(ids) < 2 || ctx.Value(workspaceReadKey{}) != nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	columns := s.mailDisplayColumns(fields)
	page := map[string]mailDisplay{}
	costs := map[string]int64{}
	for pass, selects := range []string{s.visibilityLength(columns...), strings.Join(columns, ",")} {
		keys, args := bindList("id", ids)
		filter, args := s.deliveryOwnerFilter(ctx, workspace, append([]any{workspace}, args...))
		from := " FROM " + table + " WHERE " + where + " AND " + keys + filter + " LIMIT 101"
		rows, err := tx.QueryContext(ctx, "SELECT id,"+selects+from, args...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if pass == 0 {
				var size int64
				if rows.Scan(&id, &size) != nil || len(costs) == 100 || costs[id] != 0 || size < 0 {
					return nil
				}
				costs[id] = 8192 + 32*min(size, mailDisplayScratch)
				continue
			}
			values, scans := make([]string, len(fields)), []any{&id}
			for i := range values {
				scans = append(scans, &values[i])
			}
			if rows.Scan(scans...) != nil || page[id].cost == 0 {
				return nil
			}
			page[id] = mailDisplay{values, page[id].cost}
		}
		if pass == 0 {
			for _, id := range ids {
				if cost := costs[id]; cost != 0 && page[id].cost == 0 {
					if cost > min(int64(metadataWorkBytes()), *room) {
						break
					}
					page[id], *room = mailDisplay{cost: uint64(cost)}, *room-cost
				}
			}
			ids = sortedKeys(page)
		}
		if rows.Err() != nil || len(page) == 0 {
			return nil
		}
	}
	return page
}

func (s *SQLiteStore) mailDisplayColumns(fields []string) []string {
	columns := make([]string, len(fields))
	for index, field := range fields {
		columns[index] = "COALESCE(" + s.jsonText("data", field) + ",'')"
	}
	return columns
}

func (s *SQLiteStore) deliveryDisplayColumns(ctx context.Context, owner *ResourceRead, workspace, table, where, id string, fields []string, page map[string]mailDisplay) ([]string, error) {
	if row := page[id]; row.values != nil {
		return row.values, owner.reserve(ctx, row.cost)
	}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, id})
	from := " FROM " + table + " WHERE " + where + filter
	snapshot, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	reader := snapshot.reader
	if snapshot.database != s.db || reader == nil {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		reader = tx
	}
	columns := s.mailDisplayColumns(fields)
	var size int64
	if err := reader.QueryRowContext(ctx, "SELECT "+s.visibilityLength(columns...)+from, args...).Scan(&size); err != nil {
		return nil, err
	}
	if size < 0 || size > (int64(metadataWorkBytes())-8192)/32 {
		return nil, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*32+8192); err != nil {
		return nil, err
	}
	result, scans := make([]string, len(fields)), make([]any, len(fields))
	for index := range result {
		scans[index] = &result[index]
	}
	err := reader.QueryRowContext(ctx, "SELECT "+strings.Join(columns, ",")+from, args...).Scan(scans...)
	return result, err
}

// IntegrationDeliveryDue includes interrupted claims. Like webhook claims,
// they expire after a minute, beyond the send and result write deadlines.
func IntegrationDeliveryDue(item domain.IntegrationDelivery, now time.Time) bool {
	if item.Status == "delivering" {
		return !item.UpdatedAt.Add(time.Minute).After(now)
	}
	return item.Attempts < 8 && (item.Status == "pending" || item.Status == "failed" && item.NextAttemptAt != nil && !item.NextAttemptAt.After(now))
}

// IntegrationDeliveryTooOld checks the age at the time of the claim.
// An explicit retry after this cutoff does not resume automatic attempts.
func IntegrationDeliveryTooOld(createdAt, claimedAt time.Time) bool {
	return createdAt.Before(claimedAt.Add(-48 * time.Hour))
}

const InterruptedDeliveryMessage = "Delivery was interrupted. Check whether the message arrived before retrying."

// IntegrationDeliveryExpiry returns the terminal result for a scheduler
// visit that must close the row without making another network request.
func IntegrationDeliveryExpiry(item domain.IntegrationDelivery, now time.Time) string {
	if !IntegrationDeliveryDue(item, now) {
		return ""
	}
	if item.Status == "delivering" {
		return InterruptedDeliveryMessage
	}
	if IntegrationDeliveryTooOld(item.CreatedAt, now) {
		return "Delivery expired after two days."
	}
	return ""
}

// DueIntegrationDeliveryIDs preserves installed collection order while
// transferring only the scalar headers consumed by the scheduler tick.
func (s *SQLiteStore) DueIntegrationDeliveryIDs(ctx context.Context, workspace string, now time.Time, visit func(string) error) error {
	if !s.BoundedMetadataEnabled() {
		s.mu.RLock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		var ids []string
		for _, item := range s.workspaces[workspace].IntegrationDeliveries {
			if IntegrationDeliveryDue(item, now) {
				ids = append(ids, item.ID)
			}
		}
		s.mu.RUnlock()
		for _, id := range ids {
			if err := visit(id); err != nil {
				return err
			}
		}
		return nil
	}
	read, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return err
	}
	defer read.Close()
	return read.source.VisitFields(ctx, func(name string, collection metadataLogicalNode) error {
		if name != "integrationDeliveries" {
			return nil
		}
		return collection.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			scratch := &ResourceRead{store: s}
			defer scratch.Close()
			value, err := scratch.projectNode(ctx, node, "ID", "Status", "Attempts", "NextAttemptAt", "UpdatedAt")
			if err != nil {
				return err
			}
			item := value.Interface().(domain.IntegrationDelivery)
			if !IntegrationDeliveryDue(item, now) {
				return nil
			}
			return visit(item.ID)
		})
	})
}
