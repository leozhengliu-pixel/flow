package store

import (
	"bytes"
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
	ctx := WithSQLStatementObserver(f.context(t), func(q string) {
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
