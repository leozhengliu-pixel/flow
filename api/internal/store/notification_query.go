package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type NotificationQuery struct {
	Workspace, UserID, Cursor                       string
	IncludeArchived, IncludeDeleted, IncludeSnoozed bool
	Read                                            *bool
	Limit                                           int
	SkipUnreadCount                                 bool
	ID                                              string
	PendingDesktop                                  bool
	// Issues limits the rows about an issue to the issues it can read. Judge
	// then names the closed ones of the others, by the sources they are about.
	Issues *IssueRecordAccess
	Judge  func(context.Context, []domain.Notification) (closed map[string]bool, err error)
	// AccessEpoch is the one that both decide under, when it is known.
	AccessEpoch string
}
type NotificationPage struct {
	Notifications []domain.Notification `json:"notifications"`
	UnreadCount   int                   `json:"unreadCount"`
	NextCursor    string                `json:"nextCursor,omitempty"`
	HasMore       bool                  `json:"hasMore"`
}
type contentCursor struct{ Date, ID string }

// NotificationCursor resumes after a visible row without disclosing the ID
// of a notification removed by credential projection.
func NotificationCursor(notification domain.Notification) string {
	return contentCursor{Date: notification.CreatedAt.UTC().Format(issueRecordTimestamp), ID: notification.ID}.encode()
}

func (s *SQLiteStore) jsonText(column, field string) string {
	switch s.dialect {
	case "mysql":
		return "NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(" + column + " USING utf8mb4), '$." + field + "')), 'null')"
	case "postgres":
		if strings.Contains(field, ".") {
			return "(flow_utf8(" + column + ")::jsonb #>> '{" + strings.ReplaceAll(field, ".", ",") + "}')"
		}
		return "(flow_utf8(" + column + ")::jsonb ->> '" + field + "')"
	default:
		return "json_extract(" + column + ", '$." + field + "')"
	}
}

// jsonUnset holds for rows whose fields are all missing or null.
func (s *SQLiteStore) jsonUnset(column string, fields ...string) string {
	if s.dialect == "mysql" {
		// Opens the body once for all fields. They are dates: a value that is
		// set has quotes.
		return "COALESCE(CAST(JSON_EXTRACT(CONVERT(" + column + " USING utf8mb4), '$." + strings.Join(fields, "', '$.") + "') AS CHAR),'') NOT LIKE '%\"%'"
	}
	unset := []string{}
	for _, field := range fields {
		unset = append(unset, s.jsonText(column, field)+" IS NULL")
	}
	return strings.Join(unset, " AND ")
}

// notificationWhere selects the person's rows in the query's lifecycle states
// from workspace_content_records n, with further fields that are not set.
func (s *SQLiteStore) notificationWhere(q NotificationQuery, unset ...string) (string, []any) {
	where := "n.workspace_key=? AND n.kind='notification' AND n.owner_id=?"
	args := []any{q.Workspace, q.UserID}
	if !q.IncludeSnoozed {
		where += " AND (n.next_attempt_at='' OR n.next_attempt_at<=?)"
		args = append(args, time.Now().UTC().Format(issueRecordTimestamp))
	}
	if !q.IncludeDeleted {
		unset = append(unset, "deletedAt")
	}
	if !q.IncludeArchived {
		unset = append(unset, "archivedAt")
	}
	if len(unset) > 0 {
		where += " AND " + s.jsonUnset("n.data", unset...)
	}
	return where, args
}

// notificationPageWhere adds what only the page depends on, not the number of
// unread rows.
func (s *SQLiteStore) notificationPageWhere(q NotificationQuery) (string, []any, error) {
	unset := []string{}
	if q.Read != nil && !*q.Read {
		unset = append(unset, "readAt")
	}
	where, args := s.notificationWhere(q, unset...)
	if q.Read != nil && *q.Read {
		where += " AND " + s.jsonText("n.data", "readAt") + " IS NOT NULL"
	}
	if q.ID != "" {
		where += " AND n.id=?"
		args = append(args, q.ID)
	}
	if q.PendingDesktop {
		where += ` AND EXISTS (SELECT 1 FROM workspace_content_records AS delivery
			WHERE delivery.workspace_key=n.workspace_key AND delivery.kind='delivery'
			AND delivery.owner_id=n.owner_id AND delivery.parent_id=n.id
			AND delivery.status='pending' AND ` + s.jsonText("delivery.data", "channel") + `='desktop')`
	}
	if q.Cursor != "" {
		cursor, err := q.decodeCursor()
		if err != nil {
			return "", nil, err
		}
		where += " AND (n.created_at<? OR (n.created_at=? AND n.id<?))"
		args = append(args, cursor.Date, cursor.Date, cursor.ID)
	}
	return where, args, nil
}

func (q NotificationQuery) decodeCursor() (contentCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	var cursor contentCursor
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Date == "" || cursor.ID == "" {
		return cursor, ErrIssueQuery
	}
	return cursor, nil
}

// postgresInboxKeys checks up to 1,001 entries after the cursor. Status
// guides the plan only. The page applies the full visibility rules.
func (s *SQLiteStore) postgresInboxKeys(ctx context.Context, q NotificationQuery, size int) (string, []any, error) {
	where := "n.workspace_key=? AND n.kind='notification' AND n.owner_id=?"
	args := []any{q.Workspace, q.UserID}
	if q.Cursor != "" {
		cursor, err := q.decodeCursor()
		if err != nil {
			return "", nil, err
		}
		where += " AND (n.created_at,n.id)<(?,?)"
		args = append(args, cursor.Date, cursor.ID)
	}
	probe := `SELECT COUNT(*)=1001 AND 4*COUNT(*) FILTER (WHERE pos<=?
		AND (? OR status<>'archived') AND (? OR status<>'deleted')
		AND (? OR status=CASE WHEN ? THEN 'read' ELSE 'unread' END)
		AND (? OR next_attempt_at='' OR next_attempt_at<=?))>=?
		FROM (SELECT status,next_attempt_at,ROW_NUMBER() OVER (ORDER BY n.created_at DESC,n.id DESC ROWS UNBOUNDED PRECEDING) AS pos
			FROM workspace_content_records n WHERE ` + where + `
			ORDER BY n.created_at DESC,n.id DESC LIMIT 1001) recent`
	values := []any{(3*size + 1) / 2, q.IncludeArchived, q.IncludeDeleted, q.Read == nil, q.Read != nil && *q.Read,
		q.IncludeSnoozed, time.Now().UTC().Format(issueRecordTimestamp), size}
	var ordered bool
	if err := s.db.QueryRowContext(ctx, probe, append(values, args...)...).Scan(&ordered); err != nil || !ordered {
		return "", nil, err
	}
	return where, args, nil
}

func (s *SQLiteStore) QueryNotifications(ctx context.Context, q NotificationQuery) (NotificationPage, error) {
	if q.Issues != nil {
		probe := s.dialect == "postgres" && q.ID == "" && !q.PendingDesktop
		if _, held := heldWorkspaceReader(ctx, s, q.Workspace); probe && !held {
			tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
			if err != nil {
				return NotificationPage{}, err
			}
			defer tx.Rollback()
			ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: q.Workspace, reader: tx})
		}
		return s.queryReadableNotifications(ctx, q, probe)
	}
	result := NotificationPage{Notifications: []domain.Notification{}}
	where, args, err := s.notificationPageWhere(q)
	if err != nil {
		return result, err
	}
	if !q.SkipUnreadCount {
		unread, unreadArgs := s.notificationWhere(q, "readAt")
		filter, unreadArgs := s.deliveryOwnerFilter(ctx, q.Workspace, unreadArgs)
		unread += filter
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records n WHERE "+unread, unreadArgs...).Scan(&result.UnreadCount); err != nil {
			return result, err
		}
	}
	filter, args := s.deliveryOwnerFilter(ctx, q.Workspace, args)
	where += filter
	limit := q.pageSize()
	rows, err := s.db.QueryContext(ctx, "SELECT n.data,n.created_at,n.id FROM workspace_content_records n WHERE "+where+" ORDER BY n.created_at DESC,n.id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var last contentCursor
	for rows.Next() {
		var raw []byte
		var cursor contentCursor
		if err := rows.Scan(&raw, &cursor.Date, &cursor.ID); err != nil {
			return result, err
		}
		if len(result.Notifications) == limit {
			result.HasMore = true
			break
		}
		n, err := decodeListedNotification(raw, q.UserID)
		if err != nil {
			return result, err
		}
		result.Notifications = append(result.Notifications, n)
		last = cursor
	}
	if result.HasMore {
		result.NextCursor = last.encode()
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	rows.Close()
	return result, s.currentNotificationActors(ctx, q.Workspace, result.Notifications)
}

func (q NotificationQuery) pageSize() int {
	if q.Limit <= 0 {
		return 100
	}
	return min(q.Limit, 500)
}

func (cursor contentCursor) encode() string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeListedNotification(raw []byte, owner string) (domain.Notification, error) {
	var n domain.Notification
	if err := json.Unmarshal(raw, &n); err != nil {
		return n, err
	}
	if n.RecipientID != owner {
		return n, fmt.Errorf("invalid notification owner index")
	}
	// Generated Pulse summaries are served by their own endpoint.
	n.PulseSummary, n.SummaryReports = nil, nil
	return n, nil
}

// currentNotificationActors replaces the stored actors by today's records.
func (s *SQLiteStore) currentNotificationActors(ctx context.Context, workspace string, notifications []domain.Notification) error {
	ids := []string{}
	for _, notification := range notifications {
		ids = append(ids, notification.Actor.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return err
	}
	for i, notification := range notifications {
		if actor, ok := refs.users[notification.Actor.ID]; ok {
			notifications[i].Actor = actor
		}
	}
	return nil
}
