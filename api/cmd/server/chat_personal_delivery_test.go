package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func unreadablePersonalIdentity(t *testing.T, f *chatWorkflowFixture, db *scaleDatabase) {
	t.Helper()
	query := "UPDATE chat_identities SET payload=? WHERE connection_id=? AND user_id=?"
	if db.config.Driver == "postgres" || db.config.Driver == "postgresql" {
		query = "UPDATE chat_identities SET payload=$1 WHERE connection_id=$2 AND user_id=$3"
	}
	if _, err := db.sqlDB(t).ExecContext(t.Context(), query, []byte("{"), f.record.ConnectionID, f.identity.UserID); err != nil {
		t.Fatal(err)
	}
}

func TestChatPersonalFinalFailure(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "final-read", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	now := time.Now().Add(time.Second)
	var job domain.ChatJob
	for range 8 {
		job = personalClaim(t, db, now)
		now = job.LeaseUntil.Add(time.Second)
	}
	unreadablePersonalIdentity(t, f, db)
	if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	rows := db.query(t, "SELECT status FROM chat_jobs WHERE id=?", job.ID)
	var status string
	if !rows.Next() || rows.Scan(&status) != nil {
		rows.Close()
		t.Fatal("missing personal job")
	}
	rows.Close()
	d, _ := chatPersonalDelivery(t, f, "final-read")
	if status != "failed" || d.Status != "failed" || d.Attempts != 1 || d.Error != chatPersonalDeliveryFailure || len(f.sent) != 0 {
		t.Fatalf("job=%s delivery=%s attempts=%d reason=%q sends=%d", status, d.Status, d.Attempts, d.Error, len(f.sent))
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
	personalDue(t, f, db, "last-attempt", 0)
	chatPersonalRun(t, f)
	d, ok := chatPersonalDelivery(t, f, "last-attempt")
	if !ok || d.Status != "failed" || d.Error != "chat_delivery_unconfirmed" || len(f.sent) != 0 {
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

func TestChatPersonalClaimRollback(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "rollback", "assignments", issue.ID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "INSERT INTO chat_jobs") {
			cancel()
		}
	})
	f.s.dispatchChatNotifications(ctx, db.key)
	d, _ := chatPersonalDelivery(t, f, "rollback")
	if ctx.Err() == nil || d.Status != "pending" {
		t.Fatalf("interrupted insert: context=%v status=%s", ctx.Err(), d.Status)
	}
	chatPersonalRun(t, f)
	if len(f.sent) != 1 {
		t.Fatal("sends after restart", len(f.sent))
	}
}

func TestChatPersonalReplacedClaim(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "updated", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	first := personalClaim(t, db, time.Now().Add(time.Second))
	d0, _ := chatPersonalDelivery(t, f, "updated")
	if err := db.repo.MutateNotificationDelivery(t.Context(), db.key, d0.ID, func(d *domain.NotificationDelivery) error {
		later := time.Now().UTC().Add(time.Minute)
		d.NextAttemptAt = &later
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.chat_personal", "updated", nil, func(data *domain.Bootstrap) error {
		for i := range data.Notifications {
			n := &data.Notifications[i]
			if n.ID == "updated" {
				n.Actor = domain.User{ID: "latest", Name: "Latest sender"}
				n.UpdatedAt = time.Now().UTC()
				enqueueNotificationDeliveries(data, *n, data.NotificationPreferences[n.RecipientID])
				return nil
			}
		}
		return fmt.Errorf("missing notice")
	}); err != nil {
		t.Fatal(err)
	}
	if d, _ := chatPersonalDelivery(t, f, "updated"); d.NextAttemptAt != nil {
		t.Fatal("new occurrence retained recovery time")
	}
	f.s.dispatchChatNotifications(t.Context(), db.key)
	if err := f.s.processChatClaimedJob(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	d, _ := chatPersonalDelivery(t, f, "updated")
	if len(f.sent) != 0 || d.Status != "delivering" {
		t.Fatalf("superseded sends=%d status=%s", len(f.sent), d.Status)
	}
	second := personalClaim(t, db, time.Now().Add(time.Second))
	if first.DedupKey == second.DedupKey {
		t.Fatal("claims share a message key")
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		response, err := previous.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
			response.StatusCode = 500
		}
		return response, err
	})
	if err := f.s.processChatClaimedJob(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = previous
	retry := personalClaim(t, db, time.Now().Add(time.Minute))
	if err := f.s.processChatClaimedJob(t.Context(), retry); err != nil {
		t.Fatal(err)
	}
	d, _ = chatPersonalDelivery(t, f, "updated")
	if d.Status != "delivered" || len(f.sent) != 2 || len(f.responseIDs) != 1 || f.sent[0]["uuid"] != chatKey(second.DedupKey, "personal")[:32] || f.sent[1]["uuid"] != f.sent[0]["uuid"] || !strings.Contains(fmt.Sprint(f.sent[1]["content"]), "Latest sender") {
		t.Fatalf("status=%s sends=%d message IDs=%d latest sender=%v", d.Status, len(f.sent), len(f.responseIDs), len(f.sent) > 1 && strings.Contains(fmt.Sprint(f.sent[1]["content"]), "Latest sender"))
	}
}

func personalClaim(t *testing.T, db *scaleDatabase, now time.Time) domain.ChatJob {
	t.Helper()
	jobs, err := db.repo.ClaimChatJobs(t.Context(), db.key, chatPersonalJobKind, 2, now)
	if err != nil || len(jobs) != 1 {
		t.Fatal("expected one claim", len(jobs), err)
	}
	return jobs[0]
}

func TestChatPersonalTwoWorkers(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "workers", "assignments", issue.ID)
	peer := &server{store: openScaleServerTestStore(t, db.config), authDisabled: true}
	if _, ok := peer.store.BootstrapFor(db.key); !ok {
		t.Fatal("missing workspace")
	}
	start, done := make(chan struct{}), make(chan struct{}, 2)
	for _, worker := range []*server{peer, f.s} {
		go func() {
			<-start
			worker.dispatchChatNotifications(t.Context(), db.key)
			done <- struct{}{}
		}()
	}
	close(start)
	<-done
	<-done
	first := personalClaim(t, db, time.Now().Add(time.Second))
	next := personalClaim(t, db, first.LeaseUntil.Add(time.Second))
	if err := f.s.processChatClaimedJob(t.Context(), first); err == nil {
		t.Fatal("expected old lease refusal")
	}
	d, _ := chatPersonalDelivery(t, f, "workers")
	if d.Status != "delivering" || len(f.sent) != 0 {
		t.Fatalf("prior lease status=%s sends=%d", d.Status, len(f.sent))
	}
	if err := f.s.processChatClaimedJob(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	d, _ = chatPersonalDelivery(t, f, "workers")
	if d.Status != "delivered" || len(f.sent) != 1 {
		t.Fatalf("current lease status=%s sends=%d", d.Status, len(f.sent))
	}
}

func personalSecondMember(t *testing.T, f *chatWorkflowFixture, db *scaleDatabase) string {
	t.Helper()
	user := db.register(t, "Notice member")
	data, _ := db.repo.BootstrapFor(db.key)
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.UpdateMemberRole(t.Context(), data.Workspace.ID, user.ID, "member"); err != nil {
		t.Fatal(err)
	}
	id := f.identity
	id.UserID, id.OpenID = user.ID, "ou_notice_member"
	if err := db.repo.PutChatIdentity(t.Context(), db.key, f.record.ConnectionID, id); err != nil {
		t.Fatal(err)
	}
	chatPersonalPreferences(t, f, user.ID, &domain.NotificationChannelPreferences{Enabled: true})
	return user.ID
}

func TestChatPersonalAccessAfterClaim(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	userID := personalSecondMember(t, f, db)
	chatPersonalNotify(t, f, userID, "access", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	job := personalClaim(t, db, time.Now().Add(time.Second))
	data, _ := db.repo.BootstrapFor(db.key)
	if err := db.repo.SuspendMember(t.Context(), data.Workspace.ID, userID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	d, _ := chatPersonalDelivery(t, f, "access")
	if d.Status != "failed" || d.Error != chatPersonalNoAccess || len(f.sent) != 0 {
		t.Fatalf("status=%s reason=%s sends=%d", d.Status, d.Error, len(f.sent))
	}
}

func TestChatPersonalRecoveryPage(t *testing.T) {
	f, db, _ := personalNoticeFixture(t)
	now := time.Now().UTC().Add(-time.Hour)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.chat_personal", "page", nil, func(data *domain.Bootstrap) error {
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("stale-%02d", i)
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + id + "_chat", NotificationID: id, RecipientID: f.identity.UserID, Channel: "chat", Status: "delivering", CreatedAt: now, UpdatedAt: now})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{64, 65} {
		chatPersonalRun(t, f)
		data, _ := db.repo.BootstrapFor(db.key)
		closed := 0
		for _, d := range data.NotificationDeliveries {
			if strings.HasPrefix(d.NotificationID, "stale-") && d.Status == "failed" && d.Error == "chat_delivery_unconfirmed" {
				closed++
			}
		}
		if closed != want || len(f.sent) != 0 {
			t.Fatalf("closed=%d want=%d sends=%d", closed, want, len(f.sent))
		}
	}
}

func TestChatPersonalIdentityOutage(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	other := personalSecondMember(t, f, db)
	chatPersonalNotify(t, f, f.identity.UserID, "a-waiting", "assignments", issue.ID)
	chatPersonalNotify(t, f, other, "b-ready", "assignments", issue.ID)
	// Keep the first identity row present but unreadable across two ticks.
	unreadablePersonalIdentity(t, f, db)
	for tick, want := range []int{2, 0, 1} {
		reads := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "FROM chat_identities") && strings.Contains(query, "user_id=?") {
				reads++
			}
		})
		f.s.dispatchChatNotifications(ctx, db.key)
		if reads != want {
			t.Fatalf("tick %d identity reads=%d want=%d", tick, reads, want)
		}
		if err := f.s.processChatJobs(t.Context(), db.key); err != nil {
			t.Fatal(err)
		}
		d, _ := chatPersonalDelivery(t, f, "a-waiting")
		otherDelivery, _ := chatPersonalDelivery(t, f, "b-ready")
		if d.Status != "pending" || d.Attempts != 0 || d.Error != "" || otherDelivery.Status != "delivered" || len(f.sent) != 1 {
			t.Fatalf("tick %d waiting=%s attempts=%d reason=%s ready=%s sends=%d", tick, d.Status, d.Attempts, d.Error, otherDelivery.Status, len(f.sent))
		}
		if d.NextAttemptAt == nil || time.Until(*d.NextAttemptAt) < 50*time.Second {
			t.Fatal("lookup was not deferred for a minute")
		}
		if tick == 1 {
			personalDue(t, f, db, "a-waiting", time.Minute)
		}
	}
	personalDue(t, f, db, "a-waiting", 2*time.Minute)
	if err := db.repo.PutChatIdentity(t.Context(), db.key, f.record.ConnectionID, f.identity); err != nil {
		t.Fatal(err)
	}
	chatPersonalRun(t, f)
	if d, _ := chatPersonalDelivery(t, f, "a-waiting"); d.Status != "delivered" || len(f.sent) != 2 {
		t.Fatalf("after recovery delivery=%s sends=%d", d.Status, len(f.sent))
	}
}

func TestChatPersonalLegacyLookup(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "legacy", "assignments", issue.ID)
	d, _ := chatPersonalDelivery(t, f, "legacy")
	markOpen := func() {
		if err := db.repo.MutateNotificationDelivery(t.Context(), db.key, d.ID, func(current *domain.NotificationDelivery) error {
			current.Status, current.UpdatedAt = "delivering", time.Now().UTC().Add(-2*time.Minute)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	markOpen()
	dedup := chatKey(f.record.ConnectionID, d.ID)
	payload, _ := json.Marshal(chatPersonalJob{DeliveryID: d.ID, NotificationID: d.NotificationID, UserID: d.RecipientID, OpenID: f.identity.OpenID})
	job := domain.ChatJob{ID: "chat_job_" + dedup, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatPersonalJobKind, DedupKey: dedup, Payload: payload}
	if inserted, err := db.repo.EnqueueChatJob(t.Context(), job); err != nil || !inserted {
		t.Fatal("legacy job", inserted, err)
	}
	chatPersonalRun(t, f)
	if got, _ := chatPersonalDelivery(t, f, "legacy"); got.Status != "delivered" || len(f.sent) != 1 || f.sent[0]["uuid"] != chatKey(dedup, "personal")[:32] {
		t.Fatalf("resumed status=%s sends=%d", got.Status, len(f.sent))
	}
	// A prior completion does not confirm the next occurrence.
	markOpen()
	chatPersonalRun(t, f)
	if got, _ := chatPersonalDelivery(t, f, "legacy"); got.Status != "failed" || got.Error != "chat_delivery_unconfirmed" || len(f.sent) != 1 {
		t.Fatalf("next status=%s reason=%s sends=%d", got.Status, got.Error, len(f.sent))
	}
}

// Move the next check into the past without changing an active claim.
func personalDue(t *testing.T, f *chatWorkflowFixture, db *scaleDatabase, id string, age time.Duration) {
	t.Helper()
	d, _ := chatPersonalDelivery(t, f, id)
	if err := db.repo.MutateNotificationDelivery(t.Context(), db.key, d.ID, func(current *domain.NotificationDelivery) error {
		past := time.Now().UTC().Add(-time.Second)
		current.NextAttemptAt = &past
		if age > 0 {
			current.UpdatedAt = past.Add(-age)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChatPersonalRename(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "rename", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	data, _ := db.repo.BootstrapFor(db.key)
	data.Workspace.URLKey = db.key + "-new"
	ctx, scope := store.WithColdScope(t.Context(), "PATCH /api/workspaces/{workspaceKey}")
	defer scope.Close()
	if _, err := db.repo.UpdateWorkspace(ctx, db.key, data.Workspace); err != nil {
		t.Fatal(err)
	}
	db.key = data.Workspace.URLKey
	db.workspaces[0], f.record.WorkspaceKey = db.key, db.key
	job := personalClaim(t, db, time.Now().Add(time.Second))
	if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if d, _ := chatPersonalDelivery(t, f, "rename"); d.Status != "delivered" || len(f.sent) != 1 {
		t.Fatalf("after rename status=%s sends=%d", d.Status, len(f.sent))
	}
}

func TestChatPersonalReceipt(t *testing.T) {
	for _, mode := range []string{"timeout", "window", "actions"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue := personalNoticeFixture(t)
			chatPersonalNotify(t, f, f.identity.UserID, "receipt", "assignments", issue.ID)
			f.s.dispatchChatNotifications(t.Context(), db.key)
			job := personalClaim(t, db, time.Now().Add(time.Second))
			if mode != "window" {
				for job.Attempts < 8 {
					job = personalClaim(t, db, job.LeaseUntil.Add(time.Second))
				}
			}
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			calls := 0
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
					return transport.RoundTrip(r)
				}
				calls++
				if mode == "timeout" {
					return nil, context.DeadlineExceeded
				}
				if mode == "window" {
					res := chatTestResponse(503, `{"code":503}`)
					res.Header.Set("Retry-After", "3600")
					return res, nil
				}
				res, err := transport.RoundTrip(r)
				if err == nil {
					res.Body.Close()
					// The message was accepted, but the controls cannot be attached without a chat ID.
					res.Body = io.NopCloser(strings.NewReader(`{"code":0,"data":{"message_id":"accepted"}}`))
				}
				return res, err
			})
			if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			d, _ := chatPersonalDelivery(t, f, "receipt")
			if calls != 1 || d.Attempts != 1 {
				t.Errorf("calls=%d delivery attempts=%d", calls, d.Attempts)
			}
			if mode == "actions" {
				if len(f.sent) != 1 || chatCardActionIDs(t, f, fmt.Sprint(f.sent[0]["content"]))[chatQuickAssign] == "" {
					t.Fatal("expected controls")
				}
				if d.Status != "delivered" || d.DeliveredAt == nil {
					t.Fatalf("accepted card status=%s reason=%s", d.Status, d.Error)
				}
			} else if d.Status != "failed" || d.Error != "chat_delivery_unconfirmed" {
				t.Fatalf("status=%s reason=%s", d.Status, d.Error)
			}
		})
	}
}

func TestChatPersonalRecoverySchedule(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "schedule", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	d, _ := chatPersonalDelivery(t, f, "schedule")
	if d.NextAttemptAt == nil || d.NextAttemptAt.Sub(d.UpdatedAt) != time.Minute {
		t.Error("claim needs a recovery time one minute ahead")
	}
	personalDue(t, f, db, "schedule", 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "SELECT status FROM chat_jobs") {
			cancel()
		}
	})
	f.s.dispatchChatNotifications(ctx, db.key)
	current, _ := chatPersonalDelivery(t, f, "schedule")
	if ctx.Err() == nil || current.NextAttemptAt == nil || time.Until(*current.NextAttemptAt) < 50*time.Second || !current.UpdatedAt.Equal(d.UpdatedAt) || current.Status != "delivering" {
		t.Fatalf("job read=%v status=%s next=%v", ctx.Err(), current.Status, current.NextAttemptAt)
	}
}

func TestChatPersonalLookupLimit(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "hour", "assignments", issue.ID)
	unreadablePersonalIdentity(t, f, db)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	// An hour of unsuccessful account reads ends the delivery without sending.
	personalDue(t, f, db, "hour", time.Hour)
	chatPersonalRun(t, f)
	d, _ := chatPersonalDelivery(t, f, "hour")
	if d.Status != "failed" || d.Error != "chat_account_lookup_failed" || len(f.sent) != 0 {
		t.Fatalf("after one hour status=%s reason=%s sends=%d", d.Status, d.Error, len(f.sent))
	}
}

func TestChatPersonalSecondProvider(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "second-provider", "assignments", issue.ID)
	second := f.record
	second.Provider = "lark"
	second.ConnectionID += "-second"
	second.AppID += "-second"
	if err := db.repo.PutChatIntegration(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.PutChatIdentity(t.Context(), db.key, second.ConnectionID, f.identity); err != nil {
		t.Fatal(err)
	}
	if chatPersonalProviders()[0] != f.record.Provider {
		t.Fatal("expected fixture provider first")
	}
	unreadablePersonalIdentity(t, f, db)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	if job := personalClaim(t, db, time.Now().Add(time.Second)); job.ConnectionID != second.ConnectionID {
		t.Fatal("expected second account")
	}
}

func TestChatPersonalOccurrenceDue(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "due", "assignments", issue.ID)
	d, _ := chatPersonalDelivery(t, f, "due")
	later := time.Now().UTC().Add(time.Minute)
	if err := db.repo.MutateNotificationDelivery(t.Context(), db.key, d.ID, func(d *domain.NotificationDelivery) error {
		d.NextAttemptAt = &later
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.chat_personal", "due", nil, func(data *domain.Bootstrap) error {
		for _, n := range data.Notifications {
			if n.ID == "due" {
				n.UpdatedAt = time.Now().UTC()
				enqueueNotificationDeliveries(data, n, data.NotificationPreferences[n.RecipientID])
				return nil
			}
		}
		return fmt.Errorf("missing notice")
	}); err != nil {
		t.Fatal(err)
	}
	if d, _ := chatPersonalDelivery(t, f, "due"); d.Status != "pending" || d.NextAttemptAt != nil {
		t.Fatalf("new occurrence status=%s due=%v", d.Status, d.NextAttemptAt)
	}
}

func TestChatPersonalFinishAfterCancellation(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "finish", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	job := personalClaim(t, db, time.Now().Add(time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "UPDATE chat_jobs SET status=?") {
			cancel()
		}
	})
	if err := f.s.processChatClaimedJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	d, _ := chatPersonalDelivery(t, f, "finish")
	if ctx.Err() == nil || d.Status != "delivered" || len(f.sent) != 1 {
		t.Fatalf("cancellation=%v delivery=%s posts=%d", ctx.Err(), d.Status, len(f.sent))
	}
	rows := db.query(t, "SELECT status FROM chat_jobs WHERE id=?", job.ID)
	var status string
	if !rows.Next() || rows.Scan(&status) != nil || status != "completed" {
		rows.Close()
		t.Fatal("job status", status)
	}
	rows.Close()
	if err := db.repo.ReloadWorkspace(t.Context(), db.key); err != nil {
		t.Fatal(err)
	}
	data, _ := db.repo.WorkspaceMetadataFields(db.key, "integrationConnections")
	for _, connection := range data.IntegrationConnections {
		if connection.ID == f.record.ConnectionID && connection.LastDeliveryAt != nil {
			return
		}
	}
	t.Fatal("missing delivery health")
}

func TestChatPersonalUnconfirmedRetry(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "retry", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	calls := 0
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
			return transport.RoundTrip(r)
		}
		calls++
		switch calls {
		case 1:
			return nil, context.DeadlineExceeded
		case 2:
			return chatTestResponse(503, `{"code":503}`), nil
		default:
			return chatTestResponse(400, `{"code":230001}`), nil
		}
	})
	for i := range 3 {
		job := personalClaim(t, db, time.Now().Add(time.Duration(i+1)*time.Minute))
		if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := chatPersonalDelivery(t, f, "retry")
	if calls != 3 || d.Status != "failed" || d.Error != chatPersonalUnconfirmed {
		t.Fatalf("posts=%d status=%s reason=%s", calls, d.Status, d.Error)
	}
}

func TestChatPersonalFinalReceipt(t *testing.T) {
	for _, mode := range []string{"refused", "unavailable", "stop", "last-lease"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue := personalNoticeFixture(t)
			chatPersonalNotify(t, f, f.identity.UserID, "final", "assignments", issue.ID)
			f.s.dispatchChatNotifications(t.Context(), db.key)
			job := personalClaim(t, db, time.Now().Add(time.Second))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			calls := 0
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
					return transport.RoundTrip(r)
				}
				calls++
				if mode == "stop" {
					cancel()
					return nil, context.Canceled
				}
				if calls == 1 {
					return nil, context.DeadlineExceeded
				}
				if mode == "unavailable" {
					return chatTestResponse(400, `{"code":230013}`), nil
				}
				return chatTestResponse(400, `{"code":230001}`), nil
			})
			if mode == "stop" {
				for job.Attempts < 8 {
					job = personalClaim(t, db, job.LeaseUntil.Add(time.Second))
				}
			} else {
				if err := f.s.processChatClaimedJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				job = personalClaim(t, db, time.Now().Add(time.Minute))
			}
			if mode == "last-lease" {
				for job.Attempts < 8 {
					job = personalClaim(t, db, job.LeaseUntil.Add(time.Second))
				}
				if jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatPersonalJobKind, 1, job.LeaseUntil.Add(time.Second)); err != nil || len(jobs) != 0 {
					t.Fatal("lease", err)
				}
				current, _ := chatPersonalDelivery(t, f, "final")
				f.s.recoverChatPersonalDelivery(ctx, db.key, current, time.Now())
			} else if err := f.s.processChatClaimedJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			rows := db.query(t, "SELECT status,last_error FROM chat_jobs WHERE id=?", job.ID)
			var status, message string
			if !rows.Next() || rows.Scan(&status, &message) != nil {
				rows.Close()
				t.Fatal("job missing")
			}
			rows.Close()
			d, _ := chatPersonalDelivery(t, f, "final")
			if status != "failed" || !strings.Contains(message, "unconfirmed") || d.Status != "failed" || d.Error != chatPersonalUnconfirmed || d.Attempts != 1 {
				t.Errorf("job=%s %s delivery=%s %s attempts=%d", status, message, d.Status, d.Error, d.Attempts)
			}
			if err := db.repo.ReloadWorkspace(t.Context(), db.key); err != nil {
				t.Fatal(err)
			}
			data, _ := db.repo.WorkspaceMetadataFields(db.key, "integrationConnections")
			for _, c := range data.IntegrationConnections {
				if c.ID == f.record.ConnectionID {
					if mode == "stop" && c.LastError != "Chat delivery: previous failure" || mode != "stop" && mode != "last-lease" && chatErrorCode(c.LastError) != chatPersonalUnconfirmed {
						t.Error("health", c.LastError)
					}
					return
				}
			}
			t.Fatal("connection missing")
		})
	}
}

func TestChatPersonalSharedRetryAfter(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	calls := 0
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
			return transport.RoundTrip(r)
		}
		calls++
		res := chatTestResponse(429, `{"code":99991400}`)
		res.Header.Set("Retry-After", "300")
		return res, nil
	})
	for _, id := range []string{"first", "next"} {
		chatPersonalNotify(t, f, f.identity.UserID, id, "assignments", issue.ID)
		f.s.dispatchChatNotifications(t.Context(), db.key)
		job := personalClaim(t, db, time.Now().Add(time.Second))
		start := time.Now()
		if err := f.s.processChatClaimedJob(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		rows := db.query(t, "SELECT run_at FROM chat_jobs WHERE id=?", job.ID)
		var due int64
		if !rows.Next() || rows.Scan(&due) != nil || due < start.Add(299*time.Second).UnixMilli() {
			rows.Close()
			t.Fatal("next attempt", due)
		}
		rows.Close()
	}
	if calls != 1 {
		t.Fatal("requests during platform wait", calls)
	}
}

func personalCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestChatPersonalDisconnectDuringDelivery(t *testing.T) {
	for _, tc := range []struct {
		mode, reason string
		posts        int
	}{
		{"before post", chatPersonalNotLinked, 0}, {"before retry", chatPersonalNotLinked, 1},
		{"after post", chatPersonalUnavailable, 1}, {"replaced", chatPersonalUnavailable, 1}, {"renewed", chatPersonalNotLinked, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, db, issue := personalNoticeFixture(t)
			ctx, conn := t.Context(), f.record.ConnectionID
			chatPersonalNotify(t, f, f.identity.UserID, "disconnect", "assignments", issue.ID)
			f.s.dispatchChatNotifications(ctx, db.key)
			next := f.identity
			next.AuthenticatedAt = next.AuthenticatedAt.Add(time.Second)
			relinked := tc.mode == "replaced" || tc.mode == "renewed"
			disconnect := func() {
				personalCheck(t, db.repo.DeleteChatIdentity(ctx, db.key, conn, next.UserID))
				if relinked {
					personalCheck(t, db.repo.PutChatIdentity(ctx, db.key, conn, next))
				}
			}
			switch tc.mode {
			case "renewed":
				disconnect()
			case "replaced":
				next.OpenID += "_next"
			}
			posts, transport := 0, http.DefaultTransport
			mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
				if tc.mode == "before post" && strings.Contains(r.URL.Path, "tenant_access_token") {
					disconnect()
				}
				if strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
					posts++
					switch tc.mode {
					case "before retry":
						disconnect()
						return chatTestResponse(401, `{"code":99991663}`), nil
					case "after post", "replaced":
						disconnect()
						return chatTestResponse(400, `{"code":230013}`), nil
					}
				}
				return transport.RoundTrip(r)
			})
			personalCheck(t, f.s.processChatClaimedJob(ctx, personalClaim(t, db, time.Now().Add(time.Second))))
			if d, _ := chatPersonalDelivery(t, f, "disconnect"); posts != tc.posts || d.Status != "failed" || d.Error != tc.reason {
				t.Errorf("posts=%d status=%s reason=%s", posts, d.Status, d.Error)
			}
			current, err := db.repo.ChatIdentityForUser(ctx, db.key, conn, next.UserID)
			if relinked && (err != nil || current.OpenID != next.OpenID || !current.AuthenticatedAt.Equal(next.AuthenticatedAt) || current.PersonalDelivery != "") {
				t.Error("replacement link changed", err)
			} else if !relinked && !errors.Is(err, sql.ErrNoRows) {
				t.Error("expected link to stay disconnected", err)
			}
		})
	}
}

func TestChatPersonalLegacyIdentityState(t *testing.T) {
	f, db, _ := personalNoticeFixture(t)
	raw, _ := json.Marshal(map[string]string{"tenantKey": f.identity.TenantKey, "openId": f.identity.OpenID, "userId": f.identity.UserID, "extra": "kept"})
	_, err := replayLimitDB(t, db).Exec("UPDATE chat_identities SET payload=? WHERE connection_id=? AND user_id=?", raw, f.record.ConnectionID, f.identity.UserID)
	personalCheck(t, err)
	for _, state := range []string{chatPersonalStateUnavailable, ""} {
		link, err := db.repo.ChatIdentityForUser(t.Context(), db.key, f.record.ConnectionID, f.identity.UserID)
		personalCheck(t, err)
		f.s.setChatPersonalDeliveryState(t.Context(), f.record, link, state)
		personalCheck(t, replayLimitDB(t, db).QueryRow("SELECT payload FROM chat_identities WHERE connection_id=? AND user_id=?", f.record.ConnectionID, f.identity.UserID).Scan(&raw))
		var fields map[string]string
		if json.Unmarshal(raw, &fields) != nil || fields["personalDelivery"] != state || fields["extra"] != "kept" {
			t.Fatal("legacy delivery state", state)
		}
	}
}

func TestChatPersonalTurnAcrossShortTicks(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "turn", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	payload, _ := json.Marshal(chatNotificationJob{BindingID: f.binding.ID, BindingScope: "old"})
	for i, kind := range []string{"card", "card", "card", "notification"} {
		id := store.ChatRecordID(f.record.ConnectionID, fmt.Sprint(i))
		if ok, err := db.repo.EnqueueChatJob(t.Context(), domain.ChatJob{ID: id, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: kind, DedupKey: id, Payload: payload}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	for i, want := range []string{"inbound card", "personal personal dm_reply inbound card card card notification notification", "inbound card notification personal dm_reply"} {
		ctx, cancel := context.WithCancel(t.Context())
		var kinds []string
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT id,connection_id,dedup_key,payload,status,attempts") {
				kinds = append(kinds, args[1].(string))
			}
			if i == 0 && len(kinds) == 2 && strings.HasPrefix(q, "UPDATE chat_jobs SET status='failed'") {
				cancel()
			}
		})
		err := f.s.processChatJobs(ctx, db.key)
		cancel()
		if strings.Join(kinds, " ") != want || i == 0 && !errors.Is(err, context.Canceled) || i > 0 && err != nil {
			t.Fatalf("round %d order %v error %v", i, kinds, err)
		}
		if d, _ := chatPersonalDelivery(t, f, "turn"); i == 1 && (d.Status != "delivered" || len(f.sent) != 1) {
			t.Fatal("personal delivery", d.Status, len(f.sent))
		}
	}
}

func TestChatPersonalDeferralBackoff(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	ctx := t.Context()
	chatPersonalNotify(t, f, f.identity.UserID, "waiting", "assignments", issue.ID)
	f.s.dispatchChatNotifications(ctx, db.key)
	d, _ := chatPersonalDelivery(t, f, "waiting")
	clock := d.UpdatedAt
	transport := http.DefaultTransport
	failures := 0
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "tenant_access_token") {
			failures++
			return chatTestResponse(http.StatusServiceUnavailable, "{}"), nil
		}
		return transport.RoundTrip(r)
	})
	reader := replayLimitDB(t, db)
	for i, seconds := range []int{5, 10, 20, 40, 60, 60, 5} {
		if i == 6 {
			// With any job jitter, only the short delay fits at 21 minutes.
			clock = d.UpdatedAt.Add(21 * time.Minute)
		}
		job := personalClaim(t, db, clock)
		personalCheck(t, f.s.processChatClaimedJobWithClock(ctx, job, func() time.Time { return clock }))
		clock = clock.Add(time.Duration(seconds) * time.Second)
		var due int64
		var attempts int
		personalCheck(t, reader.QueryRow("SELECT run_at,attempts FROM chat_jobs WHERE id=? AND status='pending'", job.ID).Scan(&due, &attempts))
		if failures != i+1 || len(f.sent) != 0 || attempts != 0 || due != clock.UnixMilli() {
			t.Fatalf("refusal %d: token failures %d sends %d attempts %d due %v, want %v", i+1, failures, len(f.sent), attempts, time.UnixMilli(due), clock)
		}
	}
	http.DefaultTransport = transport
	chatPersonalNotify(t, f, f.identity.UserID, "ready", "assignments", issue.ID)
	chatPersonalRun(t, f)
	if ready, _ := chatPersonalDelivery(t, f, "ready"); ready.Status != "delivered" || len(f.sent) != 1 {
		t.Fatal("sibling delivery", ready.Status, len(f.sent))
	}
}

func TestChatPersonalPageBudgetConsumesAttempt(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	ctx := t.Context()
	chatPersonalNotify(t, f, f.identity.UserID, "page", "assignments", issue.ID)
	f.s.dispatchChatNotifications(ctx, db.key)
	job := personalClaim(t, db, time.Now().Add(time.Second))
	for range 7 {
		job = personalClaim(t, db, job.LeaseUntil.Add(time.Second))
	}
	view, err := db.repo.BoundedMetadataViewForWorkspacesForTesting(ctx, db.key)
	personalCheck(t, err)
	f.s.store = view
	// The notification's live team check exceeds one page after JSON encoding.
	team := fmt.Sprintf(`{"id":%q,"key":%q}`, issue.Team.ID, strings.Repeat("<", 50000))
	_, err = replayLimitDB(t, db).Exec("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='teams' AND record_key=?", []byte(team), db.key, issue.Team.ID)
	personalCheck(t, err)
	if err := f.s.processChatJob(store.WithDeliveryWorkspace(ctx, db.workspaceID), job); !errors.Is(err, store.ErrMetadataPageBudget) {
		t.Fatalf("expected a page budget error, got %v", err)
	}
	personalCheck(t, f.s.processChatClaimedJob(ctx, job))
	f.s.store = db.repo
	status, err := db.repo.PersonalChatJobStatus(ctx, db.key, job.ID)
	personalCheck(t, err)
	d, _ := chatPersonalDelivery(t, f, "page")
	if job.Attempts != 8 || status != "failed" || d.Status != "failed" || d.Error != chatPersonalDeliveryFailure || len(f.sent) != 0 {
		t.Fatalf("attempt %d job=%s delivery=%s reason=%q sends=%d", job.Attempts, status, d.Status, d.Error, len(f.sent))
	}
}

func TestChatPersonalDeferredAttempt(t *testing.T) {
	for _, mode := range []string{"rate", "memory", "canceled", "claim deadline", "send deadline"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue := personalNoticeFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			chatPersonalNotify(t, f, f.identity.UserID, "defer", "assignments", issue.ID)
			d, _ := chatPersonalDelivery(t, f, "defer")
			// Seven abandoned worker leases can leave an eighth claim inside the
			// postponement window. Ordinary sends use the full schedule below.
			now := time.Now().UTC().Truncate(time.Millisecond)
			at := now.Add(-7 * time.Minute)
			if mode == "claim deadline" {
				at = now.Add(-21 * time.Minute)
			}
			id := store.PersonalChatJobID(d.ID, at)
			raw, _ := json.Marshal(chatPersonalJob{WorkspaceID: db.workspaceID, DeliveryID: d.ID, NotificationID: d.NotificationID, UserID: d.RecipientID, OpenID: f.identity.OpenID})
			personalCheck(t, db.repo.ClaimPersonalChatDelivery(ctx, d, domain.ChatJob{ID: id, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatPersonalJobKind, DedupKey: id, Payload: raw, RunAt: at}))
			var job domain.ChatJob
			for i := range 8 {
				job = personalClaim(t, db, now.Add(time.Duration(i-7)*time.Minute))
			}
			if job.Attempts != 8 {
				t.Fatal("expected final claim", job.Attempts)
			}
			var release func()
			var until time.Time
			transport := http.DefaultTransport
			switch mode {
			case "rate", "claim deadline", "send deadline":
				if mode == "send deadline" {
					_, err := db.repo.ChatMessageRetryDeadline(ctx, id, chatKey(id, "personal")[:32], now.Add(-55*time.Minute+30*time.Second))
					personalCheck(t, err)
				}
				scope := store.ChatRecordID("rate", f.record.Provider, f.record.AppID, f.record.TenantKey)
				until = time.Now().Add(time.Minute).Truncate(time.Millisecond)
				_, err := db.repo.ReserveChatRequest(ctx, scope, time.Minute, time.Now())
				personalCheck(t, err)
			case "canceled":
				ctx = store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "FROM chat_jobs WHERE id=? AND workspace_key=? AND kind='personal'") {
						cancel()
					}
				})
			case "memory":
				view, err := db.repo.BoundedMetadataViewForWorkspacesForTesting(ctx, db.key)
				personalCheck(t, err)
				f.s.store = view
				mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
					res, err := transport.RoundTrip(r)
					if strings.Contains(r.URL.Path, "tenant_access_token") {
						var holdErr error
						release, holdErr = f.s.store.HoldMetadataReadWorkForTesting(f.s.store.MetadataWorkReadRoomForTesting())
						personalCheck(t, holdErr)
					}
					return res, err
				})
			}
			personalCheck(t, f.s.processChatClaimedJob(ctx, job))
			if release != nil {
				release()
			}
			f.s.store = db.repo
			http.DefaultTransport = transport
			d, _ = chatPersonalDelivery(t, f, "defer")
			if strings.HasSuffix(mode, "deadline") {
				if d.Status != "failed" || len(f.sent) != 0 {
					t.Fatal("last post", d.Status, len(f.sent))
				}
				return
			}
			if mode == "memory" && release == nil || mode == "canceled" && ctx.Err() == nil {
				t.Fatal("missing final send check")
			}
			if d.Status != "delivering" || d.Attempts != 0 || len(f.sent) != 0 {
				t.Fatal("deferral", d.Status, d.Attempts, len(f.sent))
			}
			next := personalClaim(t, db, time.Now().Add(time.Minute))
			if next.Attempts != 8 || next.RunAt.Before(until) {
				t.Fatal("next attempt", next.Attempts, next.RunAt, until)
			}
			if mode != "rate" {
				personalCheck(t, f.s.processChatClaimedJob(t.Context(), next))
				if d, _ := chatPersonalDelivery(t, f, "defer"); d.Status != "delivered" || len(f.sent) != 1 {
					t.Fatal("after deferral", d.Status, len(f.sent))
				}
			}
		})
	}
}

func TestChatReplyTurnAfterPersonalSend(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	chatPersonalNotify(t, f, f.identity.UserID, "slow", "assignments", issue.ID)
	f.s.dispatchChatNotifications(t.Context(), db.key)
	raw, _ := json.Marshal(chatDMReplyJob{
		Command: chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request"},
		UserID:  f.identity.UserID, Workspace: db.key, CardID: "reply", Started: true,
		Final: &chatDMReplyView{Status: "done", Text: "Saved answer"},
	})
	id := store.ChatRecordID(f.record.ConnectionID, "reply")
	if ok, err := db.repo.EnqueueChatJob(t.Context(), domain.ChatJob{ID: id, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatDMReplyJobKind, DedupKey: id, Payload: raw}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for i := range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		var kinds []string
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT id,connection_id,dedup_key,payload,status,attempts") {
				kinds = append(kinds, args[1].(string))
				if i == 0 && len(kinds) > 1 && kinds[len(kinds)-2] == chatPersonalJobKind {
					cancel()
				}
			}
		})
		err := f.s.processChatJobs(ctx, db.key)
		chatDMReplies.Wait()
		cancel()
		if i == 0 && (!errors.Is(err, context.Canceled) || len(f.sent) != 1) || i == 1 && (err != nil || len(kinds) == 0 || kinds[0] != chatDMReplyJobKind || len(f.patched) != 1) {
			t.Fatalf("round %d kinds %v sends %d replies %d error %v", i, kinds, len(f.sent), len(f.patched), err)
		}
	}
}

func TestChatPersonalOrdinaryRetry(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	ctx := t.Context()
	chatPersonalNotify(t, f, f.identity.UserID, "ordinary", "assignments", issue.ID)
	f.s.dispatchChatNotifications(ctx, db.key)
	job := personalClaim(t, db, time.Now().Add(time.Second))
	transport := http.DefaultTransport
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
			response := chatTestResponse(http.StatusServiceUnavailable, "{}")
			response.Header.Set("Retry-After", "1400")
			return response, nil
		}
		return transport.RoundTrip(r)
	})
	before := time.Now().Truncate(time.Millisecond)
	personalCheck(t, f.s.processChatClaimedJob(ctx, job))
	next := personalClaim(t, db, before.Add(25*time.Minute))
	if next.Attempts != 2 || next.RunAt.Before(before.Add(1400*time.Second)) {
		t.Fatal("ordinary retry", next.Attempts, next.RunAt)
	}
}

func TestChatPersonalDatabaseRefusal(t *testing.T) {
	f, db, issue := personalNoticeFixture(t)
	ctx := t.Context()
	chatPersonalNotify(t, f, f.identity.UserID, "db", "assignments", issue.ID)
	f.s.dispatchChatNotifications(ctx, db.key)
	job := personalClaim(t, db, time.Now().Add(time.Second))
	closed, err := store.OpenDatabase(db.config)
	personalCheck(t, err)
	defer closed.Close()
	personalCheck(t, closed.CloseDatabasePoolForTesting())
	// Each query already has its receiver. Only the identity read uses the closed pool.
	failed := false
	fault := store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM chat_integrations WHERE provider=? AND connection_id=?") {
			f.s.store = closed
		} else if f.s.store == closed && strings.Contains(q, "FROM chat_identities") {
			f.s.store, failed = db.repo, true
		}
	})
	personalCheck(t, f.s.processChatClaimedJob(fault, job))
	if !failed || len(f.sent) != 0 {
		t.Fatal("identity read", failed, len(f.sent))
	}
	retry := personalClaim(t, db, time.Now().Add(time.Minute))
	if retry.Attempts != 1 {
		t.Fatalf("first send is attempt %d", retry.Attempts)
	}
	personalCheck(t, f.s.processChatClaimedJob(ctx, retry))
	if d, _ := chatPersonalDelivery(t, f, "db"); d.Status != "delivered" || len(f.sent) != 1 {
		t.Fatal("recovered", d.Status, len(f.sent))
	}
}

func TestChatPersonalEighthAttempt(t *testing.T) {
	for _, final := range []string{"delivered", "failed"} {
		t.Run(final, func(t *testing.T) {
			f, db, issue := personalNoticeFixture(t)
			ctx := t.Context()
			chatPersonalNotify(t, f, f.identity.UserID, "eight", "assignments", issue.ID)
			f.s.dispatchChatNotifications(ctx, db.key)
			d, _ := chatPersonalDelivery(t, f, "eight")
			clock := d.UpdatedAt.Truncate(time.Millisecond)
			now := func() time.Time { return clock }
			transport := http.DefaultTransport
			mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
				res, err := transport.RoundTrip(r)
				if err == nil && strings.HasSuffix(r.URL.Path, "/im/v1/messages") {
					clock = clock.Add(time.Second)
					if len(f.sent) < 8 || final == "failed" {
						res.StatusCode = http.StatusServiceUnavailable
					}
				}
				return res, err
			})
			for attempt := 1; attempt <= 8; attempt++ {
				if early, err := db.repo.ClaimChatJobs(ctx, db.key, chatPersonalJobKind, 1, clock.Add(-time.Millisecond)); err != nil || len(early) != 0 {
					t.Fatal("early claim", attempt, len(early), err)
				}
				job := personalClaim(t, db, clock)
				if job.Attempts != attempt || !job.RunAt.Equal(clock) {
					t.Fatalf("claim %d due %v, got %d at %v", attempt, clock, job.Attempts, job.RunAt)
				}
				personalCheck(t, f.s.processChatClaimedJobWithClock(ctx, job, now))
				if len(f.sent) != attempt {
					t.Fatal("post count", attempt, len(f.sent))
				}
				clock = clock.Add(((5 << attempt) + time.Duration(job.ID[len(job.ID)-1]%5)) * time.Second)
			}
			if d, _ := chatPersonalDelivery(t, f, "eight"); d.Status != final {
				t.Fatal("eighth post", d.Status, final)
			}
			if more, err := db.repo.ClaimChatJobs(ctx, db.key, chatPersonalJobKind, 1, clock); err != nil || len(more) != 0 {
				t.Fatal("after eighth post", len(more), err)
			}
		})
	}
}
