package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueInboxPayloadChangedAfterHeader(t *testing.T) {
	f := issueRows(t, true, 1)
	ctx := f.context(t)
	tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.beginIssueInbox()
	rows := f.edit.newIssueMutationRows(tx, f.workspace)
	defer rows.Close()
	if err := rows.beginDiscussion(ctx, f.workspace); err != nil {
		t.Fatal(err)
	}
	headers, err := rows.discussionHeaders(ctx, "workspace_key=? AND kind=? AND id=?", []any{f.workspace, "notification", f.notice(0)}, "", 0)
	if err != nil || len(headers) != 1 {
		t.Fatal(headers, err)
	}
	// Change the payload between the two statements, including on a single SQLite connection.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET data="+f.edit.jsonPatchExpression("readAt")+" WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", now, now, f.workspace, f.issue.ID, f.notice(0)); err != nil {
		t.Fatal(err)
	}
	err = rows.discussionPayloads(ctx, "notification", headers, headers[0].size, func([]byte) error { t.Fatal("visited stale payload"); return nil })
	if !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("expected a fresh attempt, got %v", err)
	}
}

func TestIssueInboxUsesLockedRows(t *testing.T) {
	f := issueRows(t, false, 1)
	reads, locks := 0, 0
	ctx := WithSQLStatementArgsObserverForTesting(f.context(t), func(q string, args []any) {
		if len(args) < 2 || (args[1] != "notification" && args[1] != "delivery") {
			return
		}
		if strings.Contains(q, "SELECT id,data") && strings.Contains(q, "FROM workspace_content_records") {
			locks++
		}
		if locks > 0 && strings.Contains(q, "SELECT data,record_version FROM workspace_content_records") {
			reads++
		}
	})
	err := issueRowsWriters()[1].run(t, f, ctx, func(data *domain.Bootstrap) {
		data.Notifications[0].OccurrenceCount++
		for i := range data.NotificationDeliveries {
			data.NotificationDeliveries[i].Attempts++
		}
	})
	if err != nil || reads != 0 || locks < 2 {
		t.Fatalf("extra point reads %d: %v", reads, err)
	}
	var n domain.Notification
	var d domain.NotificationDelivery
	if !f.row(t, "notification", f.notice(0), &n) || n.OccurrenceCount != 2 || !f.row(t, "delivery", f.delivery(0, "chat"), &d) || d.Attempts != 1 {
		t.Fatal("missing changed rows")
	}
}

// Exercise both sides of the late comparison in one transaction so SQLite
// sees exactly the same SQL patch as the two read-committed engines.
func TestIssueInboxReadDuringOccurrence(t *testing.T) {
	f := issueRows(t, true, 1)
	for _, change := range []string{"readAt", "favorite", "archivedAt", "unregistered", "different ID", "later change"} {
		t.Run(change, func(t *testing.T) {
			ctx, plan := WithPostCommitPlan(f.context(t), "issue.updated")
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			tx.beginIssueInbox()
			var raw []byte
			const where = " WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?"
			args := []any{f.workspace, f.issue.ID, f.notice(0)}
			if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_content_records"+where, args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var old domain.Notification
			if err := json.Unmarshal(raw, &old); err != nil {
				t.Fatal(err)
			}
			tx.recordInboxRow("notification", f.issue.ID, old.ID, raw)
			data := domain.Bootstrap{Notifications: []domain.Notification{old}}
			if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
				t.Fatal(err)
			}
			plan.Reset()
			now := time.Now().UTC()
			merged := &data.Notifications[0]
			merged.UpdatedAt = now
			merged.OccurrenceCount++
			fresh := *merged
			fresh.CreatedAt = now
			fresh.OccurrenceCount = 1
			if change == "different ID" {
				fresh.ID += "new"
			}
			if change != "unregistered" {
				plan.RecordIssueOccurrence(*merged, fresh)
			}
			if change == "later change" {
				merged.Favorite = true
			}
			field := "readAt"
			if change == "archivedAt" {
				field = change
			}
			stamp := now.Format(time.RFC3339Nano)
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET data="+f.edit.jsonPatchExpression(field)+where, append([]any{stamp, stamp}, args...)...); err != nil {
				t.Fatal(err)
			}
			if change == "favorite" {
				old.Favorite = true
				old.ReadAt = &now
				old.UpdatedAt = now
				if err := writeContentRecord(ctx, tx, f.workspace, "notification", f.issue.ID, old); err != nil {
					t.Fatal(err)
				}
			}
			err = tx.writeIssueInbox(ctx, f.workspace, data)
			if change != "readAt" {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("expected retry, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("read required another attempt: %v", err)
			}
			if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_content_records"+where, args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var got domain.Notification
			if err := json.Unmarshal(raw, &got); err != nil || got.ReadAt != nil || got.OccurrenceCount != 1 || !got.CreatedAt.Equal(now) || len(got.LatestActorIDs) != 1 || got.LatestActorIDs[0] != old.Actor.ID {
				t.Fatal("expected one new unread occurrence", err)
			}
		})
	}
}

func TestNotificationReadPhysicalOrder(t *testing.T) {
	f := issueRows(t, true, 1)
	ctx := f.context(t)
	tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var rows []contentRecordRow
	now := time.Now().UTC()
	for _, resource := range []string{"a1", "Z"} {
		row, err := contentRecordRowFor(f.workspace, "notification", resource, domain.Notification{ID: "z", IssueID: resource, RecipientID: f.viewer.ID, CreatedAt: now, UpdatedAt: now, ReadAt: &now})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := writeContentRecordRows(ctx, tx, rows); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var locked []string
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "n.resource_id=? AND n.id=? AND n.owner_id=?") {
			locked = append(locked, args[1].(string)+"/"+args[2].(string))
		}
	})
	got, err := f.edit.UpdateNotificationRecord(ctx, f.workspace, f.viewer.ID, "z", "notification.updated", nil, func(n *domain.Notification) { n.Favorite = true })
	if err != nil || got.IssueID != "Z" || got.ReadAt == nil || strings.Join(locked, ",") != "Z/z" {
		t.Fatalf("single record locked %v, error %v", locked, err)
	}
}

func TestNotificationReadKeepsReplacementUnread(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	peer, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	workspace, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	ctx := t.Context()
	now := time.Now().UTC()
	n := domain.Notification{ID: "single", RecipientID: user, IssueID: "issue", Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now, OccurrenceCount: 1}
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeContentRecord(ctx, tx, workspace, "notification", n.IssueID, n); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	changed := false
	replace := func() {
		if changed {
			return
		}
		changed = true
		_, err := peer.UpdateNotificationRecord(ctx, workspace, user, n.ID, "notification.updated", nil, func(current *domain.Notification) {
			current.OccurrenceCount++
			current.UpdatedAt = now.Add(time.Second)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "n.resource_id=? AND n.id=? AND n.owner_id=?") {
			replace()
		}
	})
	_, err = f.UpdateNotificationRecord(observed, workspace, user, n.ID, "notification.updated", nil, func(current *domain.Notification) { current.ReadAt = &now })
	if err != nil || !changed {
		t.Fatalf("replacement committed=%t, read error=%v", changed, err)
	}
	got, err := f.NotificationRecord(ctx, workspace, user, n.ID)
	if err != nil || got.ReadAt != nil || got.OccurrenceCount != 2 {
		t.Fatalf("replacement count=%d read=%v error=%v", got.OccurrenceCount, got.ReadAt, err)
	}
}

// Capture the edit's preimage before opening its write transaction. This lets
// SQLite see the committed bulk patch at the same comparison as the servers.
func TestIssueInboxRepeatedRead(t *testing.T) {
	for _, action := range []string{"markRead", "markAllRead", "archive"} {
		t.Run(action, func(t *testing.T) {
			f := issueRows(t, true, 2)
			ctx, id := f.context(t), f.notice(0)
			bulk := func(action string) {
				input := domain.NotificationBatchInput{Action: action}
				if action != "markAllRead" {
					input.IDs = []string{id}
				}
				if count, err := f.other.BatchNotificationRecords(ctx, f.workspace, f.viewer.ID, input, nil); err != nil || count < 1 {
					t.Fatalf("%s matched %d: %v", action, count, err)
				}
			}
			bulk("markRead")
			var locked domain.Notification
			attempts := 0
			err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
				attempts++
				var raw []byte
				if err := f.other.db.QueryRowContext(ctx, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", f.workspace, f.issue.ID, id).Scan(&raw); err != nil {
					return err
				}
				var old domain.Notification
				if err := json.Unmarshal(raw, &old); err != nil {
					return err
				}
				if attempts == 1 {
					bulk("markRead")
					if action != "markRead" {
						bulk(action)
					}
					if !f.row(t, "notification", id, &locked) || locked.ReadAt == nil || old.ReadAt == nil || old.ReadAt.Equal(*locked.ReadAt) {
						t.Fatal("missing repeated read")
					}
				}
				tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
				tx.beginIssueInbox()
				tx.recordInboxRow("notification", f.issue.ID, id, raw)
				data := domain.Bootstrap{Notifications: []domain.Notification{old}}
				if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
					return err
				}
				data.Notifications[0].Text = "Edited"
				err = tx.writeIssueInbox(ctx, f.workspace, data)
				if action == "archive" && attempts == 1 && !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("expected archive conflict, got %v", err)
				}
				if err != nil {
					return err
				}
				return tx.Commit()
			}, nil)
			want := 1
			if action == "archive" {
				want = 2
			}
			var got, other domain.Notification
			if err != nil || attempts != want || !f.row(t, "notification", id, &got) || !f.row(t, "notification", f.notice(1), &other) ||
				got.Text != "Edited" || got.ReadAt == nil || !got.ReadAt.Equal(*locked.ReadAt) || !got.UpdatedAt.Equal(locked.UpdatedAt) ||
				(got.ArchivedAt != nil) != (action == "archive") || (other.ReadAt != nil) != (action == "markAllRead") {
				t.Fatalf("attempts=%d read=%v updated=%v archive=%v error=%v", attempts, got.ReadAt, got.UpdatedAt, got.ArchivedAt, err)
			}
		})
	}
}
