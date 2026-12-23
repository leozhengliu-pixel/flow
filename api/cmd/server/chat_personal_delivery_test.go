package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func personalNoticeFixture(t *testing.T) (*chatWorkflowFixture, *scaleDatabase, domain.Issue) {
	t.Helper()
	f, db, issue := chatFixture(t)
	t.Logf("personal delivery database=%s", db.config.Driver)
	chatPersonalPreferences(t, f, f.identity.UserID, &domain.NotificationChannelPreferences{Enabled: true})
	return f, db, issue
}

func TestChatPersonalAggregatedDelivery(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	issue.SubscriberIDs = nil
	recipient := f.identity.UserID
	now := time.Now().UTC().Add(-time.Minute)
	var noticeID, deliveryID string
	for i, activityID := range []string{"first-assignment", "second-assignment"} {
		err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.chat_personal", activityID, nil, func(data *domain.Bootstrap) error {
			// Issue notifications require the inbox as well as the chat channel.
			preferences := data.NotificationPreferences[recipient]
			preferences.Inbox.Enabled = true
			data.NotificationPreferences[recipient] = preferences
			appendIssueNotifications(data, issue, domain.ActivityEvent{
				ID: activityID, Type: "issue.updated", CreatedAt: now.Add(time.Duration(i) * time.Second),
				Actor: domain.User{ID: "sender", Name: "Sender"}, Metadata: domain.ActivityMetadata{"assignee": recipient},
			}, nil)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		data, ok := db.repo.BootstrapFor(db.key)
		if !ok {
			t.Fatal("workspace missing")
		}
		var notice domain.Notification
		for _, n := range data.Notifications {
			if n.RecipientID == recipient && n.ActivityID == activityID {
				notice = n
			}
		}
		if notice.ID == "" || notice.OccurrenceCount != i+1 || i > 0 && notice.ID != noticeID {
			t.Fatalf("expected one notice with %d occurrences, got %d", i+1, notice.OccurrenceCount)
		}
		noticeID = notice.ID
		d, ok := chatPersonalDelivery(t, f, noticeID)
		if !ok || d.Status != "pending" || i > 0 && d.ID != deliveryID {
			t.Fatalf("expected the same pending delivery, got %q", d.Status)
		}
		deliveryID = d.ID
		chatPersonalRun(t, f)
		chatPersonalRun(t, f)
		d, _ = chatPersonalDelivery(t, f, noticeID)
		rows := db.query(t, "SELECT COUNT(*) FROM chat_jobs WHERE workspace_key=? AND kind='personal' AND status='completed'", db.key)
		var jobs int
		if !rows.Next() || rows.Scan(&jobs) != nil {
			rows.Close()
			t.Fatal("cannot count personal jobs")
		}
		rows.Close()
		if d.Status != "delivered" || jobs != i+1 || len(f.sent) != i+1 || len(f.responseIDs) != i+1 {
			t.Fatalf("occurrences=%d status=%s completed jobs=%d sends=%d message IDs=%d", i+1, d.Status, jobs, len(f.sent), len(f.responseIDs))
		}
	}
}

func TestChatPersonalFinalLease(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "last-attempt", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	now := time.Now().Add(time.Second)
	var job domain.ChatJob
	for attempt := 1; attempt <= 8; attempt++ {
		jobs, err := db.repo.ClaimChatJobs(t.Context(), db.key, chatPersonalJobKind, 1, now)
		if err != nil || len(jobs) != 1 || jobs[0].Attempts != attempt {
			t.Fatal("claim attempt", attempt, len(jobs), err)
		}
		job = jobs[0]
		now = job.LeaseUntil.Add(time.Second)
	}
	jobs, err := db.repo.ClaimChatJobs(t.Context(), db.key, chatPersonalJobKind, 1, now)
	if err != nil || len(jobs) != 0 {
		t.Fatal("expected no ninth claim", len(jobs), err)
	}
	rows := db.query(t, "SELECT status FROM chat_jobs WHERE id=?", job.ID)
	var status string
	if !rows.Next() || rows.Scan(&status) != nil {
		rows.Close()
		t.Fatal("missing personal job")
	}
	rows.Close()
	if status != "failed" {
		t.Fatal("expired job status", status)
	}
	chatPersonalRun(t, f)
	d, ok := chatPersonalDelivery(t, f, "last-attempt")
	if !ok || d.Status != "failed" || d.Error == "" || len(f.sent) != 0 {
		t.Fatalf("after eight claims job=%s delivery=%s error=%q sends=%d", status, d.Status, d.Error, len(f.sent))
	}
}

func TestChatPersonalIdentityReadRetry(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "identity-read", "assignments", issue.ID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM chat_identities") && strings.Contains(query, "user_id=?") {
			cancel()
		}
	})
	f.s.dispatchChatNotifications(ctx, db.key)
	identity, err := db.repo.ChatIdentityForUser(t.Context(), db.key, f.record.ConnectionID, f.identity.UserID)
	if ctx.Err() == nil || err != nil || identity.OpenID != f.identity.OpenID {
		t.Fatal("expected a canceled read of a linked identity", ctx.Err(), err)
	}
	d, ok := chatPersonalDelivery(t, f, "identity-read")
	if !ok || d.Status != "pending" || d.Error == chatPersonalNotLinked || len(f.sent) != 0 {
		t.Fatalf("linked identity after canceled read: delivery=%s error=%q sends=%d", d.Status, d.Error, len(f.sent))
	}
	chatPersonalRun(t, f)
	if d, _ := chatPersonalDelivery(t, f, "identity-read"); d.Status != "delivered" || len(f.sent) != 1 {
		t.Fatalf("after lookup recovered: delivery=%s sends=%d", d.Status, len(f.sent))
	}
}

func TestChatPersonalRestartBeforeEnqueue(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "restart", "assignments", issue.ID)
	d, ok := chatPersonalDelivery(t, f, "restart")
	if !ok || d.Status != "pending" {
		t.Fatal("missing pending delivery")
	}
	// Reopen at the persisted boundary between claim and job insertion.
	if err := db.repo.MutateNotificationDelivery(t.Context(), db.key, d.ID, func(current *domain.NotificationDelivery) error {
		current.Status, current.UpdatedAt = "delivering", time.Now().UTC().Add(-2*time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	restarted := &server{store: openScaleServerTestStore(t, db.config), authDisabled: true}
	if _, ok := restarted.store.BootstrapFor(db.key); !ok {
		t.Fatal("workspace missing after reopen")
	}
	restarted.dispatchChatNotifications(t.Context(), db.key)
	if err := restarted.processChatJobs(t.Context(), db.key); err != nil {
		t.Fatal(err)
	}
	d, ok = chatPersonalDelivery(t, f, "restart")
	if !ok || d.Status != "failed" || d.Error == "" || len(f.sent) != 0 {
		t.Errorf("after restart delivery=%s error=%q sends=%d", d.Status, d.Error, len(f.sent))
	}
	r := httptest.NewRequestWithContext(workspaceFixtureContext(t.Context()), http.MethodPost, "/api/notification-deliveries/"+d.ID+"/retry", nil)
	r.SetPathValue("id", d.ID)
	r.Header.Set("X-Workspace-Key", db.key)
	w := httptest.NewRecorder()
	restarted.retryNotificationDelivery(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("manual retry after recovery returned HTTP %d", w.Code)
	}
}
