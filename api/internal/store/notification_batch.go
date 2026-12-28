package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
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
	if s.dialect == "mysql" {
		return "BINARY n.resource_id", "BINARY n.id"
	}
	return rowLockOrder(s.dialect, "n.resource_id"), rowLockOrder(s.dialect, "n.id")
}

type notificationPageHookKey struct{}

type notificationTarget struct {
	contentRecordKey
	occurrence      notificationOccurrence
	needed, covered bool
}

func notificationPage(ctx context.Context, tx *sqlTx, query string, args []any, markRead, checkThrough bool, snooze *time.Time) ([]notificationTarget, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []notificationTarget
	for rows.Next() {
		var n notificationTarget
		if markRead {
			dest := []any{&n.resource, &n.id, &n.occurrence.created, &n.occurrence.activity, &n.occurrence.count, &n.needed}
			if checkThrough {
				dest = append(dest, &n.covered)
			}
			err = rows.Scan(dest...)
		} else if snooze != nil {
			var next string
			err = rows.Scan(&n.resource, &n.id, &next)
			n.needed = next != snooze.UTC().Format(issueRecordTimestamp)
		} else {
			err = rows.Scan(&n.resource, &n.id, &n.needed)
		}
		if err != nil {
			return nil, err
		}
		page = append(page, n)
	}
	return page, errors.Join(rows.Err(), rows.Close())
}

// The workspace and kind are fixed by both callers. Keep the two remaining
// key columns paired even when a notification ID occurs under two resources.
func notificationPageKeys(page []notificationTarget, dialect string) (string, []any) {
	if len(page) == 0 {
		return "", nil
	}
	args := make([]any, 0, 2*len(page))
	for _, n := range page {
		args = append(args, n.resource, n.id)
	}
	values := "VALUES "
	if dialect == "mysql" {
		values = ""
	}
	return "(resource_id,id) IN (" + values + strings.TrimSuffix(strings.Repeat("(?,?),", len(page)), ",") + ")", args
}

// Status is indexed separately from the JSON patch. A higher priority
// lifecycle state survives a change to the underlying read or archive flag.
func (s *SQLiteStore) notificationStatusPatch(field string, clear bool) string {
	switch field {
	case "deletedAt":
		return ",status='deleted'"
	case "archivedAt":
		next := "'archived'"
		if clear {
			next = "CASE WHEN " + s.jsonUnset("data", "readAt") + " THEN 'unread' ELSE 'read' END"
		}
		return ",status=CASE WHEN status='deleted' THEN status ELSE " + next + " END"
	case "readAt":
		next := "'read'"
		if clear {
			next = "'unread'"
		}
		return ",status=CASE WHEN status IN ('deleted','archived') THEN status ELSE " + next + " END"
	}
	return ""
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
	resourceOrder, idOrder := rowLockOrder(s.dialect, "n.resource_id"), rowLockOrder(s.dialect, "n.id")
	columns := "n.resource_id,n.id"
	if markRead {
		columns += "," + s.notificationGeneration()
	}
	if field != "snoozedUntil" || clear {
		snooze = nil
	}
	switch {
	case snooze != nil:
		columns += ",n.next_attempt_at"
	case input.Action == "archive":
		columns += "," + s.jsonUnset("n.data", field) + " OR " + s.jsonText("n.data", "scheduleArchive") + " IS NOT NULL"
	case clear:
		columns += ",NOT (" + s.jsonUnset("n.data", field) + ")"
	default:
		columns += "," + s.jsonUnset("n.data", field)
	}
	selectPage := rows.prefix + "SELECT " + columns + rows.from + where
	order := " ORDER BY " + resourceOrder + "," + idOrder
	table := "workspace_content_records n"
	if s.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	filter := " WHERE workspace_key=? AND kind='notification' AND owner_id=? AND "
	lockColumns := columns
	if strings.HasPrefix(input.Action, "deleteRead") {
		lockColumns += " AND " + s.jsonText("n.data", "readAt") + " IS NOT NULL"
	}
	lockPage := "SELECT " + lockColumns + " FROM " + table + filter
	// A read row can become unread before we lock it. Remember its occurrence
	// too, so a retry still excludes new occurrences and keys in this range.
	observed := map[contentRecordKey]notificationOccurrence{}
	var through contentRecordKey
	var work *ResourceRead
	if markRead && s.BoundedMetadataEnabled() {
		work = &ResourceRead{store: s}
		defer work.Close()
	}
	err := mutationAttempts(withCriticalAdmission(ctx), fullMutationAttempts, func(ctx context.Context) error {
		updated = 0
		// The ordered page locks protect the SQL rows. SQLite reserves its
		// writer through the transaction, and neither path edits the image.
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		tx.batchIssueJournal = true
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
		if field == "archivedAt" {
			statement = "UPDATE workspace_content_records SET data=" + strings.Replace(s.jsonPatchExpression(field), "data", recordWithoutFieldsSQL(s.dialect, []string{"scheduleArchive"}), 1)
		}
		next := ""
		if field == "snoozedUntil" {
			statement += ",next_attempt_at=?"
			if snooze != nil && !clear {
				value = snooze.UTC().Format(time.RFC3339Nano)
				next = snooze.UTC().Format(issueRecordTimestamp)
			}
		}
		statement += s.notificationStatusPatch(field, clear) + filter
		patch := []any{value, stamp}
		if field == "snoozedUntil" {
			patch = append(patch, next)
		}
		patch = append(patch, workspace, user)
		// Compare a previous attempt's high water mark in the same collation
		// as the primary index. Within this attempt each page advances strictly.
		selection, bindings := selectPage, args
		checkThrough := s.dialect == "mysql" && markRead && through != (contentRecordKey{})
		if checkThrough {
			selection = rows.prefix + "SELECT " + columns + ",(n.resource_id<? OR (n.resource_id=? AND n.id<=?))" + rows.from + where
			bindings = slices.Insert(slices.Clip(args), len(rows.prefixArgs), []any{through.resource, through.resource, through.id}...)
		}
		var last contentRecordKey
		for {
			query, params := selection, bindings
			if last != (contentRecordKey{}) {
				query += " AND (" + resourceOrder + ">? OR (" + resourceOrder + "=? AND " + idOrder + ">?))"
				params = append(slices.Clip(bindings), last.resource, last.resource, last.id)
			}
			page, err := notificationPage(ctx, tx, query+order+" LIMIT 500", params, markRead, checkThrough, snooze)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			last = page[len(page)-1].contentRecordKey
			if testing.Testing() {
				if hook, _ := ctx.Value(notificationPageHookKey{}).(func()); hook != nil {
					hook()
				}
			}
			// Retain the whole selection before the locking read can abort this try.
			if markRead {
				var cost uint64
				for _, n := range page {
					if n.covered || s.dialect != "mysql" && (n.resource < through.resource || n.resource == through.resource && n.id <= through.id) {
						continue
					}
					through = n.contentRecordKey
					if !leaveOut[n.id] {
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
			targets := slices.DeleteFunc(page, func(n notificationTarget) bool { return leaveOut[n.id] })
			updated += len(targets)
			skip := func(n notificationTarget) bool {
				if markRead && n.needed && observed[n.contentRecordKey] != n.occurrence {
					updated--
					return true
				}
				return !n.needed
			}
			if s.dialect == "sqlite" {
				targets = slices.DeleteFunc(targets, skip)
			}
			if len(targets) > 0 {
				keys, values := notificationPageKeys(targets, s.dialect)
				// SQLite either promotes this snapshot or retries. On the
				// other engines lock the entire page before any capture or patch.
				if s.dialect != "sqlite" {
					locked, err := notificationPage(ctx, tx, lockPage+keys+order+" FOR UPDATE", append([]any{workspace, user}, values...), markRead, false, snooze)
					if err != nil {
						return err
					}
					ready := slices.DeleteFunc(locked, skip)
					if len(ready) != len(targets) {
						keys, values = notificationPageKeys(ready, s.dialect)
					}
				}
				if len(values) > 0 {
					if _, err := tx.ExecContext(ctx, statement+keys, append(patch, values...)...); err != nil {
						return err
					}
				}
			}
			if len(page) < 500 {
				break
			}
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
