package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

// A new group changes created_at. Aggregating in place changes the
// activity or count, independently of recipient timestamps.
type notificationOccurrence struct {
	created, activity, count string
}

func (s *SQLiteStore) notificationGeneration() string {
	return "n.created_at,COALESCE(" + s.jsonText("n.data", "activityId") + ",''),COALESCE(" + s.jsonText("n.data", "occurrenceCount") + ",'0')"
}

func (s *SQLiteStore) notificationPoint(columns string) string {
	table, lock := "workspace_content_records n", " FOR UPDATE"
	if s.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	if s.dialect == "sqlite" {
		lock = ""
	}
	return "SELECT " + columns + " FROM " + table + " WHERE n.workspace_key=? AND n.kind='notification' AND n.resource_id=? AND n.id=? AND n.owner_id=?" + lock
}

func (s *SQLiteStore) notificationOrder() (string, string) {
	switch s.dialect {
	case "mysql":
		return "BINARY n.resource_id", "BINARY n.id"
	case "postgres":
		return `n.resource_id COLLATE "C"`, `n.id COLLATE "C"`
	}
	return "n.resource_id", "n.id"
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
	markRead := field == "readAt" && !clear
	resourceOrder, idOrder := s.notificationOrder()
	generation := s.notificationGeneration()
	unread := s.jsonUnset("n.data", "readAt")
	selectPage := rows.prefix + "SELECT n.resource_id,n.id," + generation + "," + unread + rows.from + where
	order := " ORDER BY " + resourceOrder + "," + idOrder + " LIMIT 500"
	point := s.notificationPoint(generation + "," + unread + "," + s.jsonUnset("n.data", "archivedAt") + "," + s.jsonUnset("n.data", "deletedAt"))
	// Remember only unread targets. A retry may revisit a page, but
	// must not read a new occurrence or a new key in the covered range.
	observed := map[contentRecordKey]notificationOccurrence{}
	var through contentRecordKey
	var work *ResourceRead
	if markRead && s.BoundedMetadataEnabled() {
		work = &ResourceRead{store: s}
		defer work.Close()
	}
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		updated = 0
		tx, err := s.lockWorkspaceWritesWithOptions(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		defer tx.Rollback()
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		now := time.Now().UTC()
		stamp := now.Format(time.RFC3339Nano)
		var value any = stamp
		if clear {
			value = nil
		}
		statement := "UPDATE workspace_content_records SET data=" + s.jsonPatchExpression(field)
		next := ""
		if field == "snoozedUntil" {
			statement += ",next_attempt_at=?"
			if snooze != nil && !clear {
				value = snooze.UTC().Format(time.RFC3339Nano)
				next = snooze.UTC().Format(issueRecordTimestamp)
			}
		}
		statement += ",status=? WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=? AND owner_id=?"
		type target struct {
			contentRecordKey
			occurrence notificationOccurrence
			unread     bool
		}
		var last contentRecordKey
		var lockedResource string
		locked := false
		for {
			query, params := selectPage, args
			if last != (contentRecordKey{}) {
				query += " AND (" + resourceOrder + ">? OR (" + resourceOrder + "=? AND " + idOrder + ">?))"
				params = append(slices.Clip(args), last.resource, last.resource, last.id)
			}
			selected, err := tx.QueryContext(ctx, query+order, params...)
			if err != nil {
				return err
			}
			var page []target
			for selected.Next() {
				var n target
				if err := selected.Scan(&n.resource, &n.id, &n.occurrence.created, &n.occurrence.activity, &n.occurrence.count, &n.unread); err != nil {
					selected.Close()
					return err
				}
				page = append(page, n)
			}
			if err := errors.Join(selected.Err(), selected.Close()); err != nil {
				return err
			}
			// Retain the whole selection before a point lock can abort this try.
			if markRead {
				var cost uint64
				for _, n := range page {
					if n.resource < through.resource || n.resource == through.resource && n.id <= through.id {
						continue
					}
					through = n.contentRecordKey
					if n.unread && !leaveOut[n.id] {
						observed[through] = n.occurrence
						cost += 192 + uint64(len(n.resource)+len(n.id)+len(n.occurrence.created)+len(n.occurrence.activity)+len(n.occurrence.count))
					}
				}
				if work != nil && cost > 0 {
					if err := work.reserve(ctx, cost); err != nil {
						return err
					}
				}
			}
			for _, n := range page {
				if leaveOut[n.id] {
					continue
				}
				updated++
				if markRead && (!n.unread || observed[n.contentRecordKey] != n.occurrence) {
					continue
				}
				var current notificationOccurrence
				var unreadNow, active, present bool
				// A MySQL IN scan can visit IDs in index collation order.
				// Never wait for a second ID there while holding the first.
				lock := point
				if s.dialect == "mysql" && locked && lockedResource == n.resource {
					lock += " NOWAIT"
				}
				err := tx.QueryRowContext(ctx, lock, workspace, n.resource, n.id, user).Scan(&current.created, &current.activity, &current.count, &unreadNow, &active, &present)
				if err != nil && lock != point && DatabaseErrorCode(err) == "mysql_3572" {
					return ErrConcurrentWrite
				}
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				lockedResource, locked = n.resource, true
				if markRead && (!unreadNow || current != n.occurrence) {
					continue
				}
				if strings.HasPrefix(input.Action, "deleteRead") && unreadNow {
					continue
				}
				params := []any{value, stamp}
				switch field {
				case "readAt":
					unreadNow = clear
				case "archivedAt":
					active = clear
				case "deletedAt":
					present = false
				case "snoozedUntil":
					params = append(params, next)
				}
				status := "unread"
				switch {
				case !present:
					status = "deleted"
				case !active:
					status = "archived"
				case !unreadNow:
					status = "read"
				}
				params = append(params, status, workspace, n.resource, n.id, user)
				if _, err := tx.ExecContext(ctx, statement, params...); err != nil {
					return err
				}
			}
			if len(page) < 500 {
				break
			}
			last = page[len(page)-1].contentRecordKey
		}
		payload, _ := json.Marshal(input)
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "notifications.batch_updated", AggregateID: user, Payload: payload, CreatedAt: now}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: payload, CreatedAt: now.Format(time.RFC3339Nano), WorkspaceKey: workspace}); err != nil {
			return err
		}
		return tx.Commit()
	}, nil)
	if err != nil {
		return 0, err
	}
	if sink := s.realtime(); sink != nil {
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: user, ActorID: user, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
	return updated, nil
}
