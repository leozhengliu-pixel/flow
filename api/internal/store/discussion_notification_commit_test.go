package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Interleave the peer change synchronously at the end of the business callback.
// No sleeps, no externally held database lock and no test-only write hooks.
func TestNativeCommentNotificationBoundary(t *testing.T) {
	for _, name := range []string{"self", "64", "65", "reopen", "departure", "grow", "revoked", "delivery", "worker", "native-delivery"} {
		t.Run(name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			if name == "worker" && f.dialect == "sqlite" {
				t.Skip("requires a peer commit during the issue write transaction")
			}
			const channel = "delivery_group_000_email"
			deliveryCase := name == "worker" || name == "delivery"
			actor, ws := f.data.Viewer, f.data.Workspace.URLKey
			_, token, err := f.createSession(t.Context(), actor)
			if err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UTC().Add(-time.Minute)
			recipient := "other-subscriber"
			if name == "departure" {
				recipient = scaleUser(t, f.SQLiteStore).ID
			}
			issue := domain.Issue{ID: idgen.New("discussion-"), Identifier: "DISC-1", Number: 1, Title: "History", Version: 1, Team: f.data.Teams[0], Creator: actor, CreatedAt: stamp, UpdatedAt: stamp, SubscriberIDs: []string{actor.ID}}
			if name != "self" {
				issue.SubscriberIDs = append(issue.SubscriberIDs, recipient)
			}
			if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
				t.Fatal(err)
			}
			seed := func(ctx context.Context, start, end int) {
				t.Helper()
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for i := start; i < end; i++ {
					n := domain.Notification{ID: fmt.Sprintf("group_%03d", i), IssueID: issue.ID, RecipientID: recipient, Category: "comments", GroupKey: recipient + ":" + issue.ID + ":comments", Type: "comment", Actor: actor, OccurrenceCount: 1, ReadAt: &stamp, CreatedAt: stamp, UpdatedAt: stamp}
					if (deliveryCase || name == "native-delivery") && i == 0 {
						n.ReadAt = nil
						d := domain.NotificationDelivery{ID: channel, NotificationID: n.ID, RecipientID: recipient, Channel: "email", Attempts: 1, Status: "pending", CreatedAt: stamp, UpdatedAt: stamp}
						if err := writeContentRecord(ctx, tx, ws, "delivery", "", d); err != nil {
							t.Fatal(err)
						}
					}
					if err := writeContentRecord(ctx, tx, ws, "notification", issue.ID, n); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			count := 1
			switch name {
			case "64", "grow":
				count = 64
			case "65", "self", "worker", "delivery":
				count = 65
			}
			seed(t.Context(), 0, count)
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare: %+v %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			_, access, err := view.IssueQueryAccess(t.Context(), ws, actor.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
			read, err := view.BeginIssueWriteAuthorizationRead(ctx, actor.ID, nil, IssueWriteAuthorizationRequest{Query: IssueRecordQuery{Workspace: ws, Access: &access}, IDs: []string{issue.ID}, CommentCreationIssueID: issue.ID})
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			ctx, err = read.Context(ctx)
			if err != nil {
				t.Fatal(err)
			}
			input := domain.CommentCreateInput{Body: "Plain business callback"}
			merges := 0
			ctx, declared := read.WithNativeCommentNotifications(ctx, token, issue.ID, input, func(data *domain.Bootstrap) {
				merges++
				if name == "departure" && !data.FormerMembers()[recipient] {
					t.Fatal("notification merge did not see the latest departure")
				}
				if data.IssueReaders == nil || !data.IssueReaders(issue, []domain.User{actor})[actor.ID] {
					t.Fatal("the notification merge must be able to check the issue reader")
				}
				if deliveryCase {
					if len(data.NotificationDeliveries) != 1 || data.NotificationDeliveries[0].ID != channel {
						t.Fatal("missing email delivery")
					}
					// Requeue the channel as the production merge does. The
					// attempts counter belongs to the delivery worker.
					data.NotificationDeliveries[0].Status = "digest"
					data.Notifications[0].OccurrenceCount++
				}
				if name == "reopen" {
					if len(data.Notifications) != 1 || data.Notifications[0].ID != "group_000" || data.Notifications[0].ReadAt != nil {
						t.Fatal("did not re-read the reopened group")
					}
					data.Notifications[0].OccurrenceCount++
					data.Notifications[0].CommentID = data.Comments[issue.ID][0].ID
				}
			})
			if !declared {
				t.Fatal("native declaration refused")
			}
			var probes, comparisons atomic.Int64
			var lockOrder []string
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if name == "native-delivery" && strings.Contains(q, "SELECT data,record_version FROM workspace_content_records") && len(args) > 1 && (args[1] == "notification" || args[1] == "delivery") {
					t.Errorf("unchanged %s entered the content writer", args[1])
				}
				if strings.Contains(q, "FOR UPDATE") && strings.Contains(q, "workspace_content_records") {
					if strings.Contains(q, "kind='delivery'") {
						lockOrder = append(lockOrder, "delivery")
					} else if strings.Contains(q, "kind='notification'") {
						lockOrder = append(lockOrder, "notification")
					}
				}
				if strings.Contains(q, "SELECT id,data FROM workspace_content_records") && strings.Contains(q, "WHERE workspace_key=? AND kind=? AND resource_id=? AND ") {
					comparisons.Add(1)
					lockOrder = append(lockOrder, args[1].(string))
				}
				if strings.Contains(q, "kind='notification' AND resource_id=? ORDER BY id LIMIT 65") {
					if view.dialect == "postgres" && strings.Contains(q, "FOR UPDATE") && !strings.HasSuffix(q, `ORDER BY id COLLATE "C" FOR UPDATE OF workspace_content_records`) {
						t.Errorf("unexpected notification lock %s", q)
					}
					probes.Add(1)
				}
			})
			var held []bool
			var hooks []domain.DomainEvent
			view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
			payload := map[string]string{"body": input.Body}
			err = view.MutateIssueCommentCreation(ctx, ws, issue.ID, input, payload, func(data *domain.Bootstrap) error {
				locked := !view.writeMu.TryLock()
				if !locked {
					view.writeMu.Unlock()
				}
				held = append(held, locked)
				if name == "worker" && len(held) == 1 {
					if !locked || len(data.NotificationDeliveries) != 1 || data.NotificationDeliveries[0].Attempts != 1 {
						t.Fatal("expected the original delivery on fallback")
					}
					probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					if err := f.MutateNotificationDelivery(probe, ws, channel, func(d *domain.NotificationDelivery) error { d.Attempts++; return nil }); err != nil {
						t.Fatal(err)
					}
				}
				if len(held) == 1 && !locked {
					probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					switch name {
					case "departure":
						at := formatStoredTime(stamp)
						if _, err := f.db.ExecContext(probe, "INSERT INTO workspace_departures(workspace_id,user_id,role,joined_at,left_at) VALUES(?,?,?,?,?)", f.data.Workspace.ID, recipient, "member", at, at); err != nil {
							t.Fatal(err)
						}
					case "reopen":
						_, err := f.UpdateNotificationRecord(probe, ws, recipient, "group_000", "notification.updated", nil, func(n *domain.Notification) { n.ReadAt = nil; n.UpdatedAt = time.Now().UTC() })
						if err != nil {
							t.Fatal(err)
						}
					case "grow":
						seed(probe, 64, 65)
					case "revoked":
						if err := f.Logout(probe, token); err != nil {
							t.Fatal(err)
						}
					}
				}
				id := fmt.Sprintf("comment_%d", len(held))
				payload["commentId"] = id
				data.Comments[issue.ID] = []domain.Comment{{ID: id, User: actor, Body: input.Body, Version: 1, CreatedAt: stamp}}
				RecordIssueActivity(data, issue.ID, domain.ActivityEvent{ID: "activity_" + id, Type: "comment.created", Actor: actor, Metadata: map[string]string{"commentId": id}, CreatedAt: stamp})
				return nil
			})
			wantHeld, wantMerges, wantCalls, wantProbes := []bool{false}, 1, 1, int64(2)
			switch name {
			case "self":
				wantMerges, wantProbes = 0, 0
			case "worker":
				wantHeld, wantProbes = []bool{true, true}, 1
			case "65", "delivery":
				wantHeld, wantProbes = []bool{true}, 1
			case "grow":
				wantHeld = []bool{false, true}
			case "revoked":
				wantMerges, wantCalls, wantProbes = 0, 0, 1
				if !errors.Is(err, ErrAuthForbidden) {
					t.Fatalf("revoked session: %v", err)
				}
			}
			if name != "revoked" && err != nil {
				t.Fatal(err)
			}
			if (name == "native-delivery" && f.dialect != "sqlite" || name == "delivery") && !slices.Equal(lockOrder, []string{"delivery", "notification"}) {
				t.Fatalf("inbox lock order %v", lockOrder)
			}
			if deliveryCase {
				var raw []byte
				var d domain.NotificationDelivery
				if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?", ws, channel).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &d); err != nil || d.Attempts != len(wantHeld) || d.Status != "digest" {
					t.Fatalf("worker state lost: attempts=%d status=%q err=%v", d.Attempts, d.Status, err)
				}
				if comparisons.Load() != int64(2*len(wantHeld)) {
					t.Fatalf("expected notification and delivery preimage checks, got %d", comparisons.Load())
				}
			}
			if !slices.Equal(held, wantHeld) || merges != wantMerges || len(hooks) != wantCalls || probes.Load() != wantProbes {
				t.Fatalf("locks=%v merges=%d publications=%d probes=%d", held, merges, len(hooks), probes.Load())
			}
			for _, kind := range []string{"comment", "activity"} {
				var count int
				var saved string
				err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*),COALESCE(MAX(id),'') FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?`, ws, kind, issue.ID).Scan(&count, &saved)
				want := payload["commentId"]
				if kind == "activity" {
					want = "activity_" + want
				}
				if err != nil || count != wantCalls || count != 0 && saved != want {
					t.Fatalf("stored %s=%d id=%q: %v", kind, count, saved, err)
				}
			}
			if name == "reopen" {
				var raw []byte
				var saved domain.Notification
				if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id='group_000'`, ws, issue.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &saved); err != nil || saved.OccurrenceCount != 2 || saved.ReadAt != nil || saved.CommentID != payload["commentId"] {
					t.Fatalf("reopened group was lost: %v", err)
				}
			}
		})
	}
}

// Upgraded SQLite databases can still hold notification rows stored as TEXT.
// lockFallbackPreimages must match those preimages instead of failing with 409.
func TestNativeCommentFallbackPreimageAcceptsSQLiteTextNotification(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "sqlite" {
		t.Skip("SQLite TEXT/BLOB affinity check")
	}
	actor, ws := f.data.Viewer, f.data.Workspace.URLKey
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-time.Minute)
	recipient := "other-subscriber"
	issue := domain.Issue{
		ID: idgen.New("discussion-"), Identifier: "DISC-1", Number: 1, Title: "History", Version: 1,
		Team: f.data.Teams[0], Creator: actor, CreatedAt: stamp, UpdatedAt: stamp,
		SubscriberIDs: []string{actor.ID, recipient},
	}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range commentHistoryLimit + 1 {
		n := domain.Notification{
			ID: fmt.Sprintf("group_%03d", i), IssueID: issue.ID, RecipientID: recipient,
			Category: "comments", GroupKey: recipient + ":" + issue.ID + ":comments", Type: "comment",
			Actor: actor, OccurrenceCount: 1, CreatedAt: stamp, UpdatedAt: stamp,
		}
		if i > 0 {
			n.ReadAt = &stamp
		}
		if err := writeContentRecord(t.Context(), tx, ws, "notification", issue.ID, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_content_records SET data=CAST(data AS TEXT) WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id='group_000'`, ws, issue.ID); err != nil {
		t.Fatal(err)
	}
	var storage string
	if err := f.db.QueryRowContext(t.Context(), `SELECT typeof(data) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id='group_000'`, ws, issue.ID).Scan(&storage); err != nil || storage != "text" {
		t.Fatalf("storage=%q err=%v", storage, err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	_, access, err := view.IssueQueryAccess(t.Context(), ws, actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
	read, err := view.BeginIssueWriteAuthorizationRead(ctx, actor.ID, nil, IssueWriteAuthorizationRequest{
		Query: IssueRecordQuery{Workspace: ws, Access: &access}, IDs: []string{issue.ID}, CommentCreationIssueID: issue.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx, err = read.Context(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := domain.CommentCreateInput{Body: "Plain comment over TEXT notification"}
	ctx, declared := read.WithNativeCommentNotifications(ctx, token, issue.ID, input, func(data *domain.Bootstrap) {
		if len(data.Notifications) != 1 || data.Notifications[0].ID != "group_000" {
			t.Fatalf("unexpected loaded notifications: %+v", data.Notifications)
		}
		data.Notifications[0].OccurrenceCount++
		data.Notifications[0].CommentID = data.Comments[issue.ID][0].ID
	})
	if !declared {
		t.Fatal("native declaration refused")
	}
	payload := map[string]string{"body": input.Body, "commentId": "comment_text"}
	err = view.MutateIssueCommentCreation(ctx, ws, issue.ID, input, payload, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = []domain.Comment{{ID: "comment_text", User: actor, Body: input.Body, Version: 1, CreatedAt: stamp}}
		RecordIssueActivity(data, issue.ID, domain.ActivityEvent{ID: "activity_comment_text", Type: "comment.created", Actor: actor, Metadata: map[string]string{"commentId": "comment_text"}, CreatedAt: stamp})
		return nil
	})
	if err != nil {
		t.Fatalf("fallback comment over TEXT notification failed: %v", err)
	}
	var raw []byte
	var saved domain.Notification
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id='group_000'`, ws, issue.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &saved); err != nil || saved.OccurrenceCount != 2 || saved.CommentID != "comment_text" {
		t.Fatalf("updated notification=%+v err=%v", saved, err)
	}
}

const discussionNoticePointLock = `SELECT id FROM workspace_content_records FORCE INDEX (PRIMARY) WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=? FOR UPDATE`

func holdFirstDiscussionNotice(t *testing.T, f scaleFixture, issue string) *sqlTx {
	t.Helper()
	holder, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	var held string
	if err := holder.QueryRowContext(t.Context(), discussionNoticePointLock, f.data.Workspace.URLKey, issue, "notif_a").Scan(&held); err != nil {
		holder.Rollback()
		t.Fatal(err)
	}
	return holder
}

// On MySQL, workspace_content_records orders PRIMARY by utf8mb4_0900_ai_ci
// ("notif_a" < "notif_B"), opposite to Go ASCII order ("notif_B" < "notif_a").
// lockFallbackPreimages must lock in PRIMARY order so it does not deadlock with
// inbox erasure or batch notification updates.
func TestNativeCommentFallbackPreimageLocksInMySQLPrimaryOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL PRIMARY collation lock order")
	}
	actor, ws := f.data.Viewer, f.data.Workspace.URLKey
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-time.Minute)
	recipient := "other-subscriber"
	issue := domain.Issue{
		ID: idgen.New("discussion-"), Identifier: "DISC-2", Number: 2, Title: "Collation", Version: 1,
		Team: f.data.Teams[0], Creator: actor, CreatedAt: stamp, UpdatedAt: stamp,
		SubscriberIDs: []string{actor.ID, recipient},
	}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range commentHistoryLimit - 1 {
		n := domain.Notification{
			ID: fmt.Sprintf("old_%03d", i), IssueID: issue.ID, RecipientID: recipient,
			Category: "comments", GroupKey: fmt.Sprintf("%s:%s:old:%03d", recipient, issue.ID, i), Type: "comment",
			Actor: actor, OccurrenceCount: 1, ReadAt: &stamp, CreatedAt: stamp, UpdatedAt: stamp,
		}
		if err := writeContentRecord(t.Context(), tx, ws, "notification", issue.ID, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"notif_B", "notif_a"} {
		n := domain.Notification{
			ID: id, IssueID: issue.ID, RecipientID: recipient,
			Category: "comments", GroupKey: recipient + ":" + issue.ID + ":" + id, Type: "comment",
			Actor: actor, OccurrenceCount: 1, CreatedAt: stamp, UpdatedAt: stamp,
		}
		if err := writeContentRecord(t.Context(), tx, ws, "notification", issue.ID, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	_, access, err := view.IssueQueryAccess(t.Context(), ws, actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
	read, err := view.BeginIssueWriteAuthorizationRead(ctx, actor.ID, nil, IssueWriteAuthorizationRequest{
		Query: IssueRecordQuery{Workspace: ws, Access: &access}, IDs: []string{issue.ID}, CommentCreationIssueID: issue.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx, err = read.Context(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := domain.CommentCreateInput{Body: "Plain comment over mixed-case notifications"}
	ctx, declared := read.WithNativeCommentNotifications(ctx, token, issue.ID, input, func(data *domain.Bootstrap) {
		if len(data.Notifications) != 2 {
			t.Errorf("expected 2 unread notifications, got %d", len(data.Notifications))
			return
		}
		data.Notifications[0].OccurrenceCount++
	})
	if !declared {
		t.Fatal("native declaration refused")
	}
	holder := holdFirstDiscussionNotice(t, f, issue.ID)
	defer holder.Rollback()
	firstLock, secondLock := make(chan struct{}), make(chan struct{})
	var firstOnce, secondOnce sync.Once
	var lockQueries atomic.Int64
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "workspace_content_records") && strings.Contains(q, "FOR UPDATE") && !strings.Contains(q, "LIMIT 65") {
			if lockQueries.Add(1) == 1 {
				firstOnce.Do(func() { close(firstLock) })
			} else {
				secondOnce.Do(func() { close(secondLock) })
			}
		}
	})
	var calls atomic.Int64
	done := make(chan error, 1)
	go func() {
		payload := map[string]string{"body": input.Body, "commentId": "comment_collation"}
		done <- view.MutateIssueCommentCreation(ctx, ws, issue.ID, input, payload, func(data *domain.Bootstrap) error {
			calls.Add(1)
			data.Comments[issue.ID] = []domain.Comment{{ID: "comment_collation", User: actor, Body: input.Body, Version: 1, CreatedAt: stamp}}
			RecordIssueActivity(data, issue.ID, domain.ActivityEvent{ID: "activity_comment_collation", Type: "comment.created", Actor: actor, Metadata: map[string]string{"commentId": "comment_collation"}, CreatedAt: stamp})
			return nil
		})
	}()
	select {
	case <-firstLock:
	case err := <-done:
		t.Fatalf("comment write exited before locking preimages: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for fallback preimage lock")
	}
	select {
	case <-secondLock:
		// Old code acquired notif_B first and is now requesting notif_a.
		time.Sleep(50 * time.Millisecond)
	case <-time.After(150 * time.Millisecond):
		// Fixed code issued one PRIMARY-ordered lock and is waiting on notif_a.
	}
	var secondHeld string
	holderErr := holder.QueryRowContext(t.Context(), discussionNoticePointLock, ws, issue.ID, "notif_B").Scan(&secondHeld)
	_ = holder.Rollback()
	writeErr := <-done
	if holderErr != nil || writeErr != nil || calls.Load() != 1 {
		t.Fatalf("MySQL lock order deadlock/retry: holderErr=%v writeErr=%v calls=%d", holderErr, writeErr, calls.Load())
	}
}
