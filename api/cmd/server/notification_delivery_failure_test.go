package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// movingAccess runs act while a delivery check of ctx is being decided: after
// it has read the access and before it confirms that nothing changed.
func movingAccess(ctx context.Context, act func()) context.Context {
	read := false
	return store.WithSQLStatementObserver(ctx, func(query string) {
		if !strings.Contains(query, "FROM workspace_states") || !strings.Contains(query, "workspace_authz_epochs") {
			return
		}
		confirms := strings.Contains(query, "WHERE w.workspace_id=")
		if read && confirms {
			act()
		}
		read = !confirms
	})
}

// joinTeam returns a change of access that concerns none of the recipients.
func (p *noticePeers) joinTeam(t *testing.T, team string) func() {
	t.Helper()
	_, other := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Bystander", idgen.New("bystander")+"@example.com", "member")
	member := false
	return func() {
		member = !member
		if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, team, other.ID, "member", member); err != nil {
			t.Error(err)
		}
	}
}

// A chat message whose access cannot be decided now is sent later. When its
// job ends without it, its delivery ends too.
func TestPersonalChatMessageWaitsForItsAccessCheck(t *testing.T) {
	f, p := newChatWorkflowFixture(t), newNoticePeers(t)
	service, repo := p.peers.servers[0], p.peers.stores[0]
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Chat reader", idgen.New("chat-reader")+"@example.com", "member")
	issue := p.issue(t, "Open issue", "public", p.data.Viewer)
	project := idgen.New("notice_project_")
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: "Open project", TeamIDs: []string{issue.Team.ID}})
	})
	if err := repo.EnsureChatIntegrationsSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.record.WorkspaceKey, f.record.ConnectionID, f.record.AppID, f.record.TenantKey = p.workspace, idgen.New("notice-connection-"), idgen.New("cli_notice_"), idgen.New("notice-tenant-")
	f.identity.UserID, f.identity.TenantKey = user.ID, f.record.TenantKey
	secret, _ := json.Marshal(f.credentials)
	if err := errors.Join(repo.PutChatIntegration(t.Context(), f.record), repo.PutChatIdentity(t.Context(), p.workspace, f.record.ConnectionID, f.identity),
		repo.PutConnectorSecret(t.Context(), chatCredentialID(f.record), secret, time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = repo.DeleteConnectorSecret(context.Background(), chatCredentialID(f.record))
		_ = repo.DeleteChatIntegration(context.Background(), p.workspace, f.record.ConnectionID)
	})
	queue := func(t *testing.T) (domain.ChatJob, string) {
		t.Helper()
		notice := p.queueNotice(t, user, "single", domain.Notification{Type: "projectReminder", Category: "reminders", SourceType: "project", SourceID: project, ProjectID: project, Title: "Open project"})
		if err := repo.MutateNotificationDelivery(t.Context(), p.workspace, "delivery_"+notice.ID, func(item *domain.NotificationDelivery) error {
			item.Channel, item.Status = "chat", "delivering"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(chatPersonalJob{DeliveryID: "delivery_" + notice.ID, NotificationID: notice.ID, UserID: user.ID, OpenID: f.identity.OpenID})
		job := domain.ChatJob{ID: idgen.New("notice-job-"), WorkspaceKey: p.workspace, ConnectionID: f.record.ConnectionID, Kind: chatPersonalJobKind, DedupKey: idgen.New("notice-dedup-"), Payload: payload}
		if added, err := repo.EnqueueChatJob(t.Context(), job); err != nil || !added {
			t.Fatal(added, err)
		}
		return job, notice.ID
	}
	// claim takes the job for its next attempt, or reports that it has ended.
	claim := func(t *testing.T) (domain.ChatJob, bool) {
		t.Helper()
		jobs, err := repo.ClaimChatJobs(t.Context(), p.workspace, chatPersonalJobKind, 1, time.Now().Add(24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 0 {
			return domain.ChatJob{}, false
		}
		return jobs[0], true
	}
	moves := 0
	join := p.joinTeam(t, issue.Team.ID)
	moving := func() context.Context { return movingAccess(t.Context(), func() { moves++; join() }) }

	t.Run("access changes during the first attempt", func(t *testing.T) {
		_, notice := queue(t)
		sent := len(f.sent)
		job, _ := claim(t)
		if err := service.processChatClaimedJob(moving(), job); err != nil {
			t.Fatal(err)
		}
		if moves == 0 {
			t.Fatal("the access did not change during the check")
		}
		job, waiting := claim(t)
		if !waiting {
			t.Fatalf("the job has ended; its delivery is %q", p.delivery(t, notice).Status)
		}
		if err := service.processChatClaimedJob(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		if got := p.delivery(t, notice); got.Status != "delivered" || len(f.sent) != sent+1 {
			t.Errorf("%d messages, delivery %+v", len(f.sent)-sent, got)
		}
	})
	t.Run("access changes during every attempt", func(t *testing.T) {
		_, notice := queue(t)
		sent, attempts := len(f.sent), 0
		for job, waiting := claim(t); waiting; job, waiting = claim(t) {
			if attempts++; attempts > 20 {
				t.Fatal("the job does not end")
			}
			if err := service.processChatClaimedJob(moving(), job); err != nil {
				t.Fatal(err)
			}
		}
		if got := p.delivery(t, notice); got.Status != "failed" || attempts != notificationAccessAttempts || len(f.sent) != sent {
			t.Errorf("%d attempts, %d messages, delivery %+v", attempts, len(f.sent)-sent, got)
		}
	})
	t.Run("the recipient cannot be read", func(t *testing.T) {
		job, notice := queue(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "FROM auth_users WHERE id=?") {
				cancel()
			}
		})
		err := service.processChatPersonalNotification(ctx, f.record, job)
		if ctx.Err() == nil {
			t.Fatal("the recipient was not read")
		}
		if got := p.delivery(t, notice); err == nil || got.Status != "delivering" {
			t.Errorf("error %v, delivery %+v", err, got)
		}
	})
}

// An agent's answer reaches its reader when access changes while theirs is
// being read.
func TestAgentReplyReadsChangedAccessAgain(t *testing.T) {
	p := newNoticePeers(t)
	repo := p.peers.stores[0]
	issue := p.issue(t, "Open issue", "public", p.data.Viewer)
	project := idgen.New("reply_project_")
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: "Open project", TeamIDs: []string{issue.Team.ID}})
	})
	app, err := repo.InstallApplication(store.ContextWithActor(t.Context(), p.data.Viewer), p.workspace, domain.ApplicationInstallation{
		ClientID: idgen.New("reply-app-"), Name: "Reply agent", Active: true, InstalledBy: p.data.Viewer.ID, TeamIDs: []string{issue.Team.ID}, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	task := domain.AgentTask{ID: idgen.New("mention_"), WorkspaceKey: p.workspace, AppUserID: app.UserID, CreatorID: p.data.Viewer.ID, ResourceType: "project", ResourceID: project}
	if err := repo.CreateMentionTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	moves := 0
	join := p.joinTeam(t, issue.Team.ID)
	ctx := movingAccess(t.Context(), func() {
		if moves++; moves == 1 {
			join()
		}
	})
	p.peers.servers[0].notifyAgentReply(ctx, task, domain.AgentActivity{ID: idgen.New("reply_"), ActorID: app.UserID, Type: "response", Body: "An answer"})
	if moves == 0 {
		t.Fatal("the access did not change during the check")
	}
	if items := agentThreadNotifications(t, p.peers.servers[0], p.workspace, p.data.Viewer.ID); len(items) != 1 {
		t.Errorf("the reader has %d notifications", len(items))
	}
}

// A digest tells an entry that is gone from one that could not be read: the
// first ends, the second waits. Its subject counts what the mail shows.
func TestNotificationDigestKeepsUnreadEntries(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver != "sqlite" {
		t.Skip("only SQLite stores a row that cannot be read")
	}
	path := filepath.Join(t.TempDir(), "digest.db")
	t.Setenv("FLOW_TEST_DATABASE_DRIVER", "sqlite")
	t.Setenv("FLOW_TEST_DATABASE_URL", path)
	p := newNoticePeers(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Digest reader", idgen.New("digest-reader")+"@example.com", "member")
	shown, unread, missing := p.issue(t, "Shown issue", "public", p.data.Viewer), p.issue(t, "Unread issue", "public", p.data.Viewer), p.issue(t, "Later issue", "public", p.data.Viewer)
	notices := p.queue(t, user, "digest", shown, shown, unread, missing)
	if _, err := db.Exec(`DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?`, p.workspace, notices[1].ID); err != nil {
		t.Fatal(err)
	}
	// breakRow makes one row unreadable and returns its repair.
	breakRow := func(table, where string, args ...any) func() {
		t.Helper()
		var raw string
		if err := db.QueryRow(`SELECT data FROM `+table+` WHERE `+where, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE `+table+` SET data='{' WHERE `+where, args...); err != nil {
			t.Fatal(err)
		}
		return func() {
			t.Helper()
			if _, err := db.Exec(`UPDATE `+table+` SET data=? WHERE `+where, append([]any{raw}, args...)...); err != nil {
				t.Fatal(err)
			}
		}
	}
	repairNotice := breakRow("workspace_content_records", "workspace_key=? AND kind='notification' AND id=?", p.workspace, notices[2].ID)
	repairIssue := breakRow("issue_records", "workspace_key=? AND id=?", p.workspace, missing.ID)
	mails := p.send(t, 0, "digest")
	repairIssue()
	repairNotice()
	if len(mails) != 1 || mails[0].header.Get("Subject") != "Flow: 1 notifications" || !strings.Contains(fmt.Sprint(mails), "Shown issue") {
		t.Errorf("the first digest: %+v", mails)
	}
	states := map[string]string{}
	for index, name := range []string{"shown", "gone", "unread", "issue unread"} {
		states[name] = p.delivery(t, notices[index].ID).Status
	}
	if want := map[string]string{"shown": "delivered", "gone": "failed", "unread": "digest", "issue unread": "digest"}; !maps.Equal(states, want) {
		t.Errorf("the deliveries are %v, want %v", states, want)
	}
	p.peers.servers[0].dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC().Add(time.Hour))
	mails = p.sent(0)
	if text := fmt.Sprint(mails); len(mails) != 1 || mails[0].header.Get("Subject") != "Flow: 2 notifications" || !strings.Contains(text, "Unread issue") || !strings.Contains(text, "Later issue") {
		t.Errorf("the next digest: %+v", mails)
	}
}
