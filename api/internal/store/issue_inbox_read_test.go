package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

func TestNotificationReadBatchKeepsFirstRead(t *testing.T) {
	f := issueRows(t, true, 2)
	ctx := f.context(t)
	read := func() []byte {
		var b []byte
		if err := f.edit.db.QueryRowContext(ctx, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", f.workspace, f.issue.ID, f.notice(0)).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	var first []byte
	for i, action := range []string{"markRead", "markRead", "markAllRead"} {
		input := domain.NotificationBatchInput{Action: action}
		if action == "markRead" {
			input.IDs = []string{f.notice(0)}
		}
		events, writes := 0, 0
		traced := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "INSERT INTO domain_events") {
				events++
			}
			if strings.HasPrefix(q, "UPDATE workspace_content_records") {
				writes++
			}
		})
		count, err := f.edit.BatchNotificationRecords(traced, f.workspace, f.viewer.ID, input, nil)
		if err != nil || count != max(1, i) || events != 1 {
			t.Fatalf("%s matched %d, events %d: %v", action, count, events, err)
		}
		if i == 0 {
			first = read()
			if !bytes.Contains(first, []byte(`"readAt"`)) {
				t.Fatal("first read missing")
			}
		} else if !bytes.Equal(first, read()) || i == 1 && writes != 0 {
			t.Errorf("%s changed the first read, %d writes", action, writes)
		}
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

func TestIssueRowInboxReadDuringOccurrence(t *testing.T) {
	f := issueRows(t, true, 1)
	for _, change := range []string{"read", "favorite", "snooze"} {
		t.Run(change, func(t *testing.T) {
			ctx, plan := WithPostCommitPlan(f.context(t), "issue.updated")
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			inbox, err := loadIssueInbox(ctx, tx, f.workspace, f.issue.ID)
			if err != nil || len(inbox.notifications) != 1 {
				t.Fatalf("loaded %d notifications: %v", len(inbox.notifications), err)
			}
			merged := inbox.notifications[0]
			merged.UpdatedAt = time.Now().UTC()
			merged.OccurrenceCount++
			if change == "favorite" {
				merged.Favorite = true
			}
			if change == "snooze" {
				until := merged.UpdatedAt.Add(time.Hour)
				merged.SnoozedUntil = &until
			}
			plan.Reset()
			plan.RecordIssueOccurrence(merged, freshOccurrence(merged))
			stamp := merged.UpdatedAt.Format(time.RFC3339Nano)
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET data="+f.edit.jsonPatchExpression("readAt")+" WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", stamp, stamp, f.workspace, f.issue.ID, merged.ID); err != nil {
				t.Fatal(err)
			}
			got, deliveries, err := inbox.lockChanged(ctx, tx, f.workspace, []domain.Notification{merged}, inbox.deliveries)
			if change != "read" {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("expected retry, got %v", err)
				}
				return
			}
			if err != nil || len(deliveries) != 0 || len(got) != 1 || got[0].OccurrenceCount != 1 || got[0].ReadAt != nil || !got[0].CreatedAt.Equal(merged.UpdatedAt) {
				t.Fatalf("expected one fresh occurrence and no deliveries: %v", err)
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
	for i := range 502 {
		resource := "A"
		id := f.notice(i + 1)
		read := &now
		switch i {
		case 0:
			resource = "a1"
			id = "z"
			read = nil
		case 1:
			resource = "Z"
			id = "z"
			read = nil
		case 2:
			resource = "Z"
			id = "B"
			read = nil
		}
		row, err := contentRecordRowFor(f.workspace, "notification", resource, domain.Notification{ID: id, IssueID: resource, RecipientID: f.viewer.ID, CreatedAt: now, UpdatedAt: now, ReadAt: read})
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
	wantOrder := "Z/B,Z/z,a1/z"
	if f.edit.dialect == "mysql" {
		// Existing workspaces may use either a binary or a linguistic collation.
		var first string
		if err := f.edit.db.QueryRowContext(ctx, "SELECT resource_id FROM workspace_content_records FORCE INDEX (PRIMARY) WHERE workspace_key=? AND kind='notification' AND id='z' ORDER BY resource_id LIMIT 1", f.workspace).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if first == "a1" {
			wantOrder = "a1/z,Z/B,Z/z"
		}
	}
	var locked []string
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "n.resource_id=? AND n.id=? AND n.owner_id=?") {
			locked = append(locked, args[1].(string)+"/"+args[2].(string))
		}
		if len(args) > 0 && strings.Contains(q, "(resource_id,id) IN (") {
			start := 2
			if f.edit.dialect == "sqlite" {
				if strings.Contains(q, "FOR UPDATE") {
					t.Error("SQLite locking read")
				}
				start = 4
			} else if !strings.HasSuffix(q, "FOR UPDATE") {
				return
			}
			for i := start; i < len(args); i += 2 {
				locked = append(locked, args[i].(string)+"/"+args[i+1].(string))
			}
		}
	})
	count, err := f.edit.BatchReadableNotificationRecords(ctx, NotificationQuery{Workspace: f.workspace, UserID: f.viewer.ID}, []string{f.notice(0)}, domain.NotificationBatchInput{Action: "markAllRead"}, nil)
	if err != nil || count != 502 || strings.Join(locked, ",") != wantOrder {
		t.Fatalf("matched %d, locked %v, error %v", count, locked, err)
	}
	locked = nil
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
	for _, action := range []string{"single", "markRead", "markAllRead"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			n := domain.Notification{ID: action, RecipientID: user, IssueID: "issue", Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now, OccurrenceCount: 1}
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
			observed := context.WithValue(ctx, notificationPageHookKey{}, replace)
			if action == "single" {
				observed = WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "n.resource_id=? AND n.id=? AND n.owner_id=?") {
						replace()
					}
				})
				_, err = f.UpdateNotificationRecord(observed, workspace, user, n.ID, "notification.updated", nil, func(current *domain.Notification) { current.ReadAt = &now })
			} else {
				input := domain.NotificationBatchInput{Action: action}
				if action == "markRead" {
					input.IDs = []string{n.ID}
				}
				var updated int
				updated, err = f.BatchNotificationRecords(observed, workspace, user, input, nil)
				if action == "markRead" && updated != 0 {
					t.Errorf("counted %d replaced notifications", updated)
				}
			}
			if err != nil || !changed {
				t.Fatalf("replacement committed=%t, read error=%v", changed, err)
			}
			got, err := f.NotificationRecord(ctx, workspace, user, n.ID)
			if err != nil || got.ReadAt != nil || got.OccurrenceCount != 2 {
				t.Fatalf("replacement count=%d read=%v error=%v", got.OccurrenceCount, got.ReadAt, err)
			}
		})
	}
}

func TestNotificationBatchPageStatements(t *testing.T) {
	fixture := issueRows(t, true, 0)
	f := fixture.edit
	ctx := fixture.context(t)
	workspace, user := fixture.workspace, fixture.viewer.ID
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	// The issue fixture brings an inbox row of its own.
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", workspace); err != nil {
		t.Fatal(err)
	}
	const total = 1200
	rows := make([]contentRecordRow, 0, total)
	for i := range total {
		resource := fmt.Sprintf("issue-%04d", i/5)
		n := domain.Notification{ID: fmt.Sprintf("notice-%04d", i), IssueID: resource, RecipientID: user, CreatedAt: now, UpdatedAt: now, OccurrenceCount: 1}
		row, err := contentRecordRowFor(workspace, "notification", resource, n)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	for _, tc := range []struct {
		action, field, status string
		snooze                *time.Time
	}{
		{"markAllRead", "readAt", "read", nil},
		{"archiveAll", "archivedAt", "archived", nil},
		{"deleteAll", "deletedAt", "deleted", nil},
		{"snoozeAll", "snoozedUntil", "unread", &until},
	} {
		t.Run(tc.action, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := writeContentRecordRows(ctx, tx, rows); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			pages := []int{}
			watch := WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "workspace_content_records") {
					return
				}
				if strings.HasSuffix(q, "LIMIT 500") {
					pages = append(pages, 0)
				}
				if len(pages) == 0 {
					t.Errorf("statement before page selection")
					return
				}
				pages[len(pages)-1]++
			})
			input := domain.NotificationBatchInput{Action: tc.action}
			check := func(limit int) {
				pages = nil
				count, err := f.BatchNotificationRecords(watch, workspace, user, input, tc.snooze)
				if err != nil || count != total || len(pages) != 3 {
					t.Fatalf("matched %d, statements %v: %v", count, pages, err)
				}
				for _, n := range pages {
					if n > limit {
						t.Fatalf("statements per page %v, limit %d", pages, limit)
					}
				}
			}
			check(4) // Allow one locking read per page.
			var stored int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND owner_id=? AND status=? AND "+f.jsonText("data", tc.field)+" IS NOT NULL", workspace, user, tc.status).Scan(&stored); err != nil || stored != total {
				t.Fatalf("stored %d: %v", stored, err)
			}
			check(1)
		})
	}
}

// Capture the edit's preimage before opening its write transaction. This lets
// SQLite see the committed timestamp change at the same comparison as the servers.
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
					// Bulk reads preserve the first timestamp. A single read can change it.
					if _, err := f.other.UpdateNotificationRecord(ctx, f.workspace, f.viewer.ID, id, "notification.updated", nil, func(n *domain.Notification) {
						now := time.Now().UTC()
						n.ReadAt, n.UpdatedAt = &now, now
					}); err != nil {
						return err
					}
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

func TestIssueInboxFamilyPeerOccurrence(t *testing.T) {
	for _, writer := range []string{"row", "row-same-key", "fallback"} {
		t.Run(writer, func(t *testing.T) {
			f := newIssueRowCopyFixture(t, false)
			parent := f.seedIssue(t, "parent", 9201, nil)
			child := f.seedIssue(t, "child", 9202, func(i *domain.Issue) { i.ParentID = &parent.ID })
			f.reloadView(t)
			ctx := f.authCtxLiveEpoch(t)
			if writer == "fallback" {
				ctx = ContextWithActor(priorityTestPolicy(t, f.view, f.workspace), f.member)
				ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead).pointPolicyNeutral = false
			}
			recipient := f.data.Viewer.ID
			now := time.Now().UTC()
			fresh := domain.Notification{ID: "new_statusChanges", IssueID: child.ID, RecipientID: recipient, GroupKey: recipient + ":" + child.ID + ":statusChanges",
				Category: "statusChanges", Type: "activity", ActivityID: "close", SourceType: "activity", SourceID: "close", Actor: f.member,
				LatestActorIDs: []string{f.member.ID}, OccurrenceCount: 1, CreatedAt: now, UpdatedAt: now}
			delivery := func(id string) domain.NotificationDelivery {
				return domain.NotificationDelivery{ID: "delivery_" + id + "_chat", NotificationID: id, RecipientID: recipient, Channel: "chat", Status: "pending", CreatedAt: now, UpdatedAt: now}
			}
			old := fresh
			old.ID, old.ActivityID, old.SourceID = "previous_statusChanges", "previous", "previous"
			if writer == "row-same-key" {
				old.ID = fresh.ID
			}
			old.OccurrenceCount, old.Favorite = 3, true
			old.CreatedAt, old.UpdatedAt = now.Add(-time.Hour), now.Add(-time.Minute)
			posted := false
			post := func() {
				posted = true
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				d := delivery(old.ID)
				d.Status, d.Attempts, d.CreatedAt = "failed", 2, old.CreatedAt
				if err := writeContentRecord(t.Context(), tx, f.workspace, "delivery", "", d); err != nil {
					t.Fatal(err)
				}
				if err := writeContentRecord(t.Context(), tx, f.workspace, "notification", child.ID, old); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			// SQLite reserves the writer before the callback. On the other
			// engines commit just before the first Inbox lock or insert.
			if f.dialect == "sqlite" {
				post()
			}
			epoch, lastKind := false, ""
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.Contains(q, "FROM workspace_authz_epochs") && (strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE")) {
					epoch = true
				}
				if len(args) > 1 && strings.HasPrefix(q, "SELECT id,data") && strings.Contains(q, "workspace_content_records") {
					if kind, ok := args[1].(string); ok && (kind == "delivery" || kind == "notification") {
						if epoch || kind < lastKind || kind == "notification" && lastKind == "" {
							t.Errorf("Inbox lock %s after %s, epoch locked %t", kind, lastKind, epoch)
						}
						lastKind = kind
					}
				}
				if !posted && len(args) > 1 && strings.Contains(q, "workspace_content_records") &&
					(strings.HasPrefix(q, "SELECT id,data") && args[1] == "delivery" || strings.HasPrefix(q, "INSERT INTO") && args[1] == "notification") {
					post()
				}
			})
			scope := IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &f.stateA2.ID}}
			_, err := f.view.UpdateIssueRecord(ctx, f.workspace, parent.ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
				lastKind = ""
				target.State = f.stateA2
				for i := range data.Issues {
					if data.Issues[i].ID == child.ID {
						data.Issues[i].State = f.stateA2
						data.Issues[i].Version++
					}
				}
				data.Notifications = append(data.Notifications, fresh)
				data.NotificationDeliveries = append(data.NotificationDeliveries, delivery(fresh.ID))
				return nil
			})
			if err != nil || !posted {
				t.Fatalf("peer committed %t, update: %v", posted, err)
			}
			if lastKind != "notification" || f.dialect != "sqlite" && !epoch {
				t.Errorf("last Inbox lock %q, epoch locked %t", lastKind, epoch)
			}
			rows := issueRowsFixture{other: f.SQLiteStore, workspace: f.workspace}
			var n domain.Notification
			var d domain.NotificationDelivery
			if !rows.row(t, "notification", old.ID, &n) || n.OccurrenceCount != 4 || !n.Favorite || n.ActivityID != fresh.ActivityID ||
				!rows.row(t, "delivery", delivery(old.ID).ID, &d) || d.Status != "pending" || d.Attempts != 2 || !d.CreatedAt.Equal(old.CreatedAt) {
				t.Errorf("count %d favorite %t activity %s, delivery %s attempts %d", n.OccurrenceCount, n.Favorite, n.ActivityID, d.Status, d.Attempts)
			}
			if old.ID != fresh.ID && (rows.row(t, "notification", fresh.ID, &n) || rows.row(t, "delivery", delivery(fresh.ID).ID, &d)) {
				t.Error("expected just the existing group and channel")
			}
		})
	}
}

func TestIssueInboxFamilyGroupLookup(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	parent := f.seedIssue(t, "parent", 9201, nil)
	child := f.seedIssue(t, "child", 9202, func(i *domain.Issue) { i.ParentID = &parent.ID })
	f.reloadView(t)
	now := time.Now().UTC()
	var fresh []domain.Notification
	tx := beginFenceTx(t, f.SQLiteStore)
	for i := range 4 {
		recipient := fmt.Sprintf("recipient-%d", i)
		n := domain.Notification{ID: "before-" + recipient + "_statusChanges", Category: "statusChanges", IssueID: child.ID, RecipientID: recipient, GroupKey: recipient + ":" + child.ID + ":statusChanges", Actor: f.member, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute), OccurrenceCount: 1}
		if err := writeContentRecord(t.Context(), tx, f.workspace, "notification", child.ID, n); err != nil {
			t.Fatal(err)
		}
		n.ID, n.CreatedAt, n.UpdatedAt = "next-"+recipient+"_statusChanges", now, now
		fresh = append(fresh, n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	queries := 0
	ctx := WithSQLStatementArgsObserverForTesting(f.authCtxLiveEpoch(t), func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "status='unread'") {
			queries++
			if !strings.Contains(q, "resource_id") {
				t.Error("group lookup needs an issue scope")
			}
			if !strings.Contains(q, "id LIKE") || !slices.Contains(args, any("%statusChanges")) {
				t.Error("group lookup must skip other categories through the index")
			}
		}
	})
	scope := IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &f.stateA2.ID}}
	_, err := f.view.UpdateIssueRecord(ctx, f.workspace, parent.ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
		target.State = f.stateA2
		for i := range data.Issues {
			if data.Issues[i].ID == child.ID {
				data.Issues[i].State = f.stateA2
				data.Issues[i].Version++
			}
		}
		data.Notifications = append(data.Notifications, fresh...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if queries != 1 {
		t.Errorf("got %d group lookups for four recipients, want one", queries)
	}
	rows := issueRowsFixture{other: f.SQLiteStore, workspace: f.workspace}
	for _, n := range fresh {
		var got domain.Notification
		if !rows.row(t, "notification", "before-"+n.RecipientID+"_statusChanges", &got) || got.OccurrenceCount != 2 {
			t.Errorf("recipient %s count %d", n.RecipientID, got.OccurrenceCount)
		}
	}
}

func TestIssueInboxReplacementSignal(t *testing.T) {
	f := issueRows(t, true, 1)
	var n domain.Notification
	if !f.row(t, "notification", f.notice(0), &n) {
		t.Fatal("missing notice")
	}
	tx := beginFenceTx(t, f.other)
	write := func(want int) {
		t.Helper()
		if err := writeContentRecord(t.Context(), tx, f.workspace, "notification", n.IssueID, n); err != nil {
			t.Fatal(err)
		}
		if len(tx.signals) != want {
			t.Fatalf("got %d signals, want %d", len(tx.signals), want)
		}
	}
	now := time.Now().UTC()
	n.ReadAt = &now
	write(0)
	n.ReadAt = nil
	n.UpdatedAt = now
	write(0)
	n.ArchivedAt = &now
	write(0)
	n.ArchivedAt = nil
	n.CreatedAt = now
	write(1)
}

func TestIssueInboxFamilyRepeatedIDs(t *testing.T) {
	// Start with the issue alone. Each case seeds its own two Inbox rows.
	fixture, issue := scaleIssuePersistenceFixture(t, nil, nil)
	f := issueRowsFixture{
		edit: scaleIssuePersistenceView(t, fixture, true, true), issue: issue,
		workspace: fixture.data.Workspace.URLKey, viewer: fixture.data.Viewer,
	}
	now := time.Now().UTC()
	notice := func(issue, id string) domain.Notification {
		return domain.Notification{ID: id, IssueID: issue, RecipientID: f.viewer.ID, Actor: f.viewer,
			GroupKey: f.viewer.ID + ":" + issue + ":statusChanges", Category: "statusChanges", OccurrenceCount: 1,
			CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)}
	}
	delivery := func(id, channel string) domain.NotificationDelivery {
		return domain.NotificationDelivery{ID: "delivery_" + id + "_" + channel, NotificationID: id, RecipientID: f.viewer.ID,
			Channel: channel, Status: "pending", CreatedAt: now, UpdatedAt: now}
	}
	for _, test := range []string{"separate counts", "shared email key", "reused activity"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			tx := beginFenceTx(t, f.edit)
			defer tx.Rollback()
			parent, child := notice(f.issue.ID, "shared_statusChanges"), notice("child", "shared_statusChanges")
			next := notice(child.IssueID, "new-child_statusChanges")
			next.CreatedAt, next.UpdatedAt = now, now
			if test == "reused activity" {
				child.ID, child.GroupKey = next.ID, strings.ToUpper(next.GroupKey)+" "
			}
			for _, n := range []domain.Notification{parent, child} {
				if err := writeContentRecord(ctx, tx, f.workspace, "notification", n.IssueID, n); err != nil {
					t.Fatal(err)
				}
			}
			tx.beginIssueInbox()
			load := func(issue string) issueInbox {
				t.Helper()
				inbox, err := loadIssueInbox(ctx, tx, f.workspace, issue)
				if err != nil {
					t.Fatal(err)
				}
				return inbox
			}
			inbox := load(parent.IssueID)
			if len(inbox.notifications) != 1 || inbox.notifications[0].ID != parent.ID || len(inbox.deliveries) != 0 {
				t.Fatalf("expected only parent notification %q, got %d notifications and %d deliveries", parent.ID, len(inbox.notifications), len(inbox.deliveries))
			}
			data := domain.Bootstrap{Notifications: inbox.notifications}
			if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
				t.Fatal(err)
			}
			data.Notifications[0].OccurrenceCount++
			data.Notifications = append(data.Notifications, next)
			if test == "shared email key" {
				data.NotificationDeliveries = []domain.NotificationDelivery{delivery(next.ID, "push"), delivery(next.ID, "email"), delivery(parent.ID, "email")}
			}
			if err := f.edit.writeFamilyInbox(ctx, tx, f.workspace, data); err != nil {
				t.Fatal(err)
			}
			gotParent, gotChild := load(parent.IssueID), load(child.IssueID)
			if len(gotParent.notifications) != 1 || gotParent.notifications[0].OccurrenceCount != 2 {
				t.Errorf("parent entries %v", gotParent.notifications)
			}
			counts := map[string]int{}
			for _, n := range gotChild.notifications {
				counts[n.ID] = n.OccurrenceCount
				if n.GroupKey != next.GroupKey {
					t.Errorf("child group %q, want %q", n.GroupKey, next.GroupKey)
				}
			}
			switch test {
			case "separate counts":
				if len(counts) != 1 || counts[child.ID] != 2 {
					t.Errorf("child counts %v", counts)
				}
			case "shared email key":
				if len(counts) != 2 || counts[child.ID] != 1 || counts[next.ID] != 1 {
					t.Errorf("child counts %v", counts)
				}
				for _, want := range []domain.NotificationDelivery{delivery(parent.ID, "email"), delivery(next.ID, "email"), delivery(next.ID, "push")} {
					var id, owner string
					if err := tx.QueryRowContext(ctx, `SELECT parent_id,owner_id FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?`, f.workspace, want.ID).Scan(&id, &owner); err != nil || id != want.NotificationID || owner != want.RecipientID {
						t.Errorf("delivery %s parent %q owner %q: %v", want.ID, id, owner, err)
					}
				}
			case "reused activity":
				if len(counts) != 1 || counts[next.ID] != 1 || !gotChild.notifications[0].CreatedAt.Equal(now) {
					t.Errorf("child entries %v", gotChild.notifications)
				}
			}
		})
	}
}
