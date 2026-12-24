package store

import (
	"context"
	"encoding/json"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"slices"
	"strings"
	"time"
)

func (s *SQLiteStore) jsonPatchExpression(field string) string {
	switch s.dialect {
	case "mysql":
		return "JSON_SET(CONVERT(data USING utf8mb4), '$." + field + "', ?, '$.updatedAt', ?)"
	case "postgres":
		return "convert_to((flow_utf8(data)::jsonb || jsonb_build_object('" + field + "',?::text,'updatedAt',?::text))::text,'UTF8')"
	default:
		// SQLite's json_set returns TEXT; keep the column a BLOB like every
		// other write (a TEXT row cannot be scanned into json.RawMessage).
		return "CAST(json_set(data, '$." + field + "', ?, '$.updatedAt', ?) AS BLOB)"
	}
}

func (s *SQLiteStore) BatchNotificationRecords(ctx context.Context, workspace, user string, input domain.NotificationBatchInput, snooze *time.Time) (int, error) {
	return s.BatchReadableNotificationRecords(ctx, NotificationQuery{Workspace: workspace, UserID: user}, nil, input, snooze)
}

// BatchReadableNotificationRecords leaves the rows alone that the query's
// reader cannot open: those about a closed issue, and the hidden ones.
func (s *SQLiteStore) BatchReadableNotificationRecords(ctx context.Context, q NotificationQuery, hidden []string, input domain.NotificationBatchInput, snooze *time.Time) (int, error) {
	workspace, user := q.Workspace, q.UserID
	field := ""
	clear := false
	switch input.Action {
	case "delete", "deleteAll", "deleteRead", "deleteReadCompleted":
		field = "deletedAt"
	case "markRead", "markAllRead":
		field = "readAt"
	case "markUnread":
		field = "readAt"
		clear = true
	case "archive", "archiveAll":
		field = "archivedAt"
	case "unarchive":
		field = "archivedAt"
		clear = true
	case "snooze", "snoozeAll":
		field = "snoozedUntil"
	case "unsnooze":
		field = "snoozedUntil"
		clear = true
	default:
		return 0, ErrIssueQuery
	}
	rows := notificationRows{from: " FROM workspace_content_records n WHERE "}
	if q.Issues != nil {
		rows = s.notificationRows(q)
	}
	where := "n.workspace_key=? AND n.kind='notification' AND n.owner_id=?"
	args := []any{workspace, user}
	if len(input.IDs) > 0 {
		clause, values := bindList("n.id", input.IDs)
		where += " AND " + clause
		args = append(args, values...)
	}
	if strings.HasPrefix(input.Action, "deleteRead") {
		where += " AND " + s.jsonText("n.data", "readAt") + " IS NOT NULL"
	}
	if input.Action == "deleteReadCompleted" {
		where += " AND n.resource_id IN (SELECT id FROM issue_records WHERE workspace_key=? AND state_type IN ('completed','canceled'))"
		args = append(args, workspace)
	}
	if q.Issues != nil {
		where += rows.open()
	}
	args = slices.Concat(rows.prefixArgs, args, rows.args)
	leaveOut := map[string]bool{}
	for _, id := range hidden {
		leaveOut[id] = true
	}
	var updated int
	var event domain.DomainEvent
	err := func() error {
		tx, err := s.lockWorkspaceWritesTx(ctx)
		if err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		defer tx.Rollback()
		now := time.Now().UTC()
		var value any = now.Format(time.RFC3339Nano)
		if clear {
			value = nil
		}
		if field == "snoozedUntil" && snooze != nil {
			value = snooze.UTC().Format(time.RFC3339Nano)
		}
		last := ""
		for {
			selected, err := tx.QueryContext(ctx, rows.prefix+"SELECT n.id"+rows.from+where+" AND n.id>? ORDER BY n.id LIMIT 500", append(slices.Clip(args), last)...)
			if err != nil {
				return err
			}
			ids := []string{}
			for selected.Next() {
				var id string
				if err := selected.Scan(&id); err != nil {
					selected.Close()
					return err
				}
				ids = append(ids, id)
			}
			err = selected.Err()
			selected.Close()
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			last = ids[len(ids)-1]
			// A person can have more hidden rows than a statement can name.
			if ids = slices.DeleteFunc(ids, func(id string) bool { return leaveOut[id] }); len(ids) == 0 {
				continue
			}
			clause, values := bindList("id", ids)
			statement := "UPDATE workspace_content_records SET data=" + s.jsonPatchExpression(field)
			params := []any{value, now.Format(time.RFC3339Nano)}
			if field == "snoozedUntil" {
				next := ""
				if snooze != nil && !clear {
					next = snooze.UTC().Format(issueRecordTimestamp)
				}
				statement += ",next_attempt_at=?"
				params = append(params, next)
			}
			statement += " WHERE workspace_key=? AND kind='notification' AND owner_id=? AND " + clause
			params = append(params, workspace, user)
			params = append(params, values...)
			if _, err := tx.ExecContext(ctx, statement, params...); err != nil {
				return err
			}
			status := "CASE WHEN " + s.jsonText("data", "deletedAt") + " IS NOT NULL THEN 'deleted' WHEN " + s.jsonText("data", "archivedAt") + " IS NOT NULL THEN 'archived' WHEN " + s.jsonText("data", "readAt") + " IS NOT NULL THEN 'read' ELSE 'unread' END"
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET status="+status+" WHERE workspace_key=? AND kind='notification' AND owner_id=? AND "+clause, append([]any{workspace, user}, values...)...); err != nil {
				return err
			}
			updated += len(ids)
		}
		payload, _ := json.Marshal(input)
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "notifications.batch_updated", AggregateID: user, Payload: payload, CreatedAt: now}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: payload, CreatedAt: now.Format(time.RFC3339Nano), WorkspaceKey: workspace}); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		return 0, err
	}
	if sink := s.realtime(); sink != nil {
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: user, ActorID: user, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
	return updated, nil
}
