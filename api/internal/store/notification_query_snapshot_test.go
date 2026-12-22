package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestNotificationQuerySnapshot(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const owner = "notification-query-user"
	add := func(id, recipient string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := writeContentRecord(ctx, tx, ws, "notification", "source", domain.Notification{ID: id, RecipientID: recipient, Actor: domain.User{ID: "notice-actor"}, Type: "comment", CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	add("initial-notice", owner)
	add("other-notice", "other")
	if f.dialect == "sqlite" {
		f.db.SetMaxOpenConns(1)
	}
	read, err := view.BeginIssueReadSnapshot(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	pinned := read.Context()
	q := NotificationQuery{Workspace: ws, UserID: owner}
	check := func(c context.Context, want int) {
		t.Helper()
		page, err := view.QueryNotifications(c, q)
		if err != nil || len(page.Notifications) != want || page.UnreadCount != want {
			t.Fatalf("rows=%d unread=%d want=%d err=%v", len(page.Notifications), page.UnreadCount, want, err)
		}
		for _, n := range page.Notifications {
			if n.RecipientID != owner {
				t.Fatal("wrong recipient")
			}
		}
	}
	check(pinned, 1)
	wrong := q
	wrong.Workspace += "-other"
	if _, err := view.QueryNotifications(pinned, wrong); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("wrong workspace: %v", err)
	}
	changed := pinned.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	changed.stamp.revision++
	for _, bad := range []context.Context{context.WithValue(pinned, workspaceReadKey{}, workspaceRead{}), context.WithValue(pinned, issueRecordSQLSnapshotKey{}, changed)} {
		if _, err := view.QueryNotifications(bad, q); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("wrong binding: %v", err)
		}
	}
	if f.dialect != "sqlite" {
		add("later-notice", owner)
		check(pinned, 1)
	}
	live, err := read.End()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := view.QueryNotifications(pinned, q); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("released transaction: %v", err)
	}
	if f.dialect == "sqlite" {
		add("later-notice", owner)
	}
	check(live, 2)
}
