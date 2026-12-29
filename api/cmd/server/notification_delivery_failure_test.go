package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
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

// newNoticeChat is a workspace with a member who gets personal chat messages.
// They are sent by its first server and arrive in the fixture's list.
func newNoticeChat(t *testing.T) (*chatWorkflowFixture, *noticePeers, domain.User) {
	t.Helper()
	f, p := newChatWorkflowFixture(t), newNoticePeers(t)
	repo := p.peers.stores[0]
	f.s = p.peers.servers[0]
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Chat reader", idgen.New("chat-reader")+"@example.com", "member")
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
	return f, p, user
}

// A chat message whose access cannot be decided now is sent later. When its
// job ends without it, its delivery ends too.
func TestPersonalChatMessageWaitsForItsAccessCheck(t *testing.T) {
	f, p, user := newNoticeChat(t)
	service, repo := p.peers.servers[0], p.peers.stores[0]
	issue := p.issue(t, "Open issue", "public", p.data.Viewer)
	project := idgen.New("notice_project_")
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: "Open project", TeamIDs: []string{issue.Team.ID}})
	})
	queue := func(t *testing.T) (domain.ChatJob, string) {
		t.Helper()
		notice := p.queueNotice(t, user, "single", domain.Notification{Type: "projectReminder", Category: "reminders", SourceType: "project", SourceID: project, ProjectID: project, Title: "Open project"})
		at := time.Now().UTC()
		if err := repo.MutateNotificationDelivery(t.Context(), p.workspace, "delivery_"+notice.ID, func(item *domain.NotificationDelivery) error {
			item.Channel, item.Status, item.UpdatedAt = "chat", "delivering", at
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(chatPersonalJob{DeliveryID: "delivery_" + notice.ID, NotificationID: notice.ID, UserID: user.ID, OpenID: f.identity.OpenID})
		id := store.PersonalChatJobID("delivery_"+notice.ID, at)
		job := domain.ChatJob{ID: id, WorkspaceKey: p.workspace, ConnectionID: f.record.ConnectionID, Kind: chatPersonalJobKind, DedupKey: id, Payload: payload}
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
	p := newMailRecoveryPeers(t)
	p.peers.deafen[1]() // Only the sender should repair the fixture edits.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Observe the committed row without publishing another workspace change.
	delivery := func(id string) (d domain.NotificationDelivery) {
		t.Helper()
		var raw []byte
		if err := db.QueryRow(`SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?`, p.workspace, "delivery_"+id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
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
	repairFixtureJournal(t, p.repository)
	mails := p.send(t, 0, "digest")
	repairIssue()
	repairNotice()
	repairFixtureJournal(t, p.repository)
	if len(mails) != 1 || mails[0].header.Get("Subject") != "Flow: 1 notifications" || !strings.Contains(fmt.Sprint(mails), "Shown issue") {
		t.Errorf("the first digest: %+v", mails)
	}
	states := map[string]string{}
	for index, name := range []string{"shown", "gone", "unread", "issue unread"} {
		states[name] = delivery(notices[index].ID).Status
	}
	if want := map[string]string{"shown": "delivered", "gone": "failed", "unread": "digest", "issue unread": "digest"}; !maps.Equal(states, want) {
		t.Errorf("the deliveries are %v, want %v", states, want)
	}
	p.peers.servers[0].dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC().Add(time.Hour))
	mails = p.sent(0)
	if text := fmt.Sprint(mails); len(mails) != 1 || mails[0].header.Get("Subject") != "Flow: 2 notifications" || !strings.Contains(text, "Unread issue") || !strings.Contains(text, "Later issue") {
		t.Errorf("the next digest: %+v", mails)
	}
	notice := p.queue(t, user, "single", unread)[0]
	repairNotice = breakRow("workspace_content_records", "workspace_key=? AND kind='notification' AND id=?", p.workspace, notice.ID)
	repairFixtureJournal(t, p.repository)
	mails = p.send(t, 0, "single")
	repairNotice()
	repairFixtureJournal(t, p.repository)
	if got := delivery(notice.ID); len(mails) != 0 || got.Status != "failed" || got.Attempts != 1 || got.Error != "notification source is unavailable" || got.NextAttemptAt == nil {
		t.Fatalf("unreadable immediate mail should retry: %+v", got)
	}
	if err := p.service.prepareDueNotificationDeliveries(t.Context(), p.workspace, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := delivery(notice.ID); got.Status != "pending" || got.NextAttemptAt != nil || got.Attempts != 1 {
		t.Fatalf("immediate mail after retry preparation: %+v", got)
	}
	if mails := p.send(t, 0, "single"); len(mails) != 1 || !strings.Contains(mails[0].text, "Unread issue") {
		t.Fatalf("immediate mail after read recovery: %+v, delivery: %+v", mails, delivery(notice.ID))
	}
}

// Notices without an issue, a project or an initiative follow the page that
// shows what they name.
func TestNotificationDeliveryFollowsSettingsAndSessions(t *testing.T) {
	p := newNoticePeers(t)
	host, repo := p.peers.first.URL, p.peers.stores[0]
	issue := p.issue(t, noticeMarker, "private", p.data.Viewer)
	project, now := idgen.New("notice_project_"), time.Now().UTC()
	hooks := map[string]domain.Webhook{
		"every team":       {TeamRestriction: "all"},
		"an archived team": {TeamRestriction: "selected", TeamIDs: []string{idgen.New("notice_team_")}},
	}
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: noticeMarker, TeamIDs: []string{issue.Team.ID}})
		archived := hooks["an archived team"].TeamIDs[0]
		data.Teams = append(data.Teams, domain.Team{ID: archived, Key: "ARC", Name: "Archived", ArchivedAt: &now})
		data.TeamSettings[archived] = domain.TeamSettings{TeamID: archived, Access: "public"}
		for name, hook := range hooks {
			hook.ID, hook.Name, hook.URL, hook.CreatedAt, hook.UpdatedAt = idgen.New("webhook_"), noticeMarker, "https://hooks.example.test/"+noticeMarker, now, now
			hooks[name] = hook
			data.Webhooks = append(data.Webhooks, hook)
		}
	})
	notices := map[string]domain.Notification{}
	hook := func(id string) domain.Notification {
		return domain.Notification{Type: "integration", Category: "integrations", SourceType: "webhook", SourceID: id, Title: "Webhook disabled: " + noticeMarker, Text: "Deliveries to https://hooks.example.test/" + noticeMarker + " kept failing"}
	}
	for name, item := range hooks {
		notices["webhook of "+name] = hook(item.ID)
	}
	notices["webhook that is gone"] = hook("webhook_gone")
	approval := func(id, issue string) domain.Notification {
		return domain.Notification{Type: "codingApproval", Category: "mentions", SourceType: "agentSession", SourceID: id, IssueID: issue, Title: noticeMarker, Text: "Approve a coding session requested from " + noticeMarker}
	}
	for name, task := range map[string]domain.AgentTask{
		"loop":        {ResourceType: codingAnchorLoop, ResourceID: "loop"},
		"agent chat":  {ResourceType: codingAnchorAgentChat, ResourceID: "chat"},
		"project":     {ResourceType: "project", ResourceID: project},
		"environment": {ResourceType: codingEnvironmentAnchorResource, ResourceID: "environment"},
		"issue":       {ResourceType: "issue", IssueID: issue.ID},
	} {
		task.ID, task.WorkspaceKey, task.AppUserID, task.CreatorID, task.CodingSessionID = idgen.New("mention_"), p.workspace, "agent", p.data.Viewer.ID, idgen.New("session_")
		if err := repo.CreateMentionTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		notices["session of a "+name] = approval(task.ID, task.IssueID)
	}
	notices["session that is gone"] = approval("mention_gone", "")
	notices["session without a thread"] = approval("", "")

	readable := map[string][]string{
		"admin":                {"webhook of every team", "session of a loop", "session of a agent chat", "session of a project", "session of a environment", "session of a issue", "session without a thread"},
		"member of the team":   {"session of a loop", "session of a project", "session of a issue"},
		"member":               {"session of a loop"},
		"guest of the project": {},
	}
	for person, role := range map[string]string{"admin": "admin", "member of the team": "member", "member": "member", "guest of the project": "guest"} {
		_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, person, idgen.New("page-reader")+"@example.com", "member")
		if person != "member" {
			if err := repo.SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
		}
		if role != "member" {
			authRequest[any](t, p.admin, http.MethodPatch, host+"/api/workspaces/"+p.workspace+"/members/"+user.ID, map[string]any{"role": role}, "", http.StatusOK)
		}
		stored := map[string]string{}
		for name, notice := range notices {
			for sender, mode := range []string{"single", "digest"} {
				want := 0
				if slices.Contains(readable[person], name) {
					want = 1
				}
				queued := p.queueNotice(t, user, mode, notice)
				stored[queued.ID] = name
				if mails := p.sendQueued(t, sender, mode, queued); len(mails) != want {
					t.Errorf("%s, %s, %s: %d mails, want %d", person, name, mode, len(mails), want)
				}
			}
		}
		// The Inbox lists the same ones. It shows a guest the rows about an
		// issue that is open to them, whatever their kind.
		page, err := p.peers.servers[0].queryReadableNotifications(t.Context(), store.NotificationQuery{Workspace: p.workspace, UserID: user.ID, Limit: 100})
		if err != nil {
			t.Fatal(person, err)
		}
		listed := map[string]bool{}
		for _, notice := range page.Notifications {
			listed[notice.ID] = true
		}
		for id, name := range stored {
			want := slices.Contains(readable[person], name) || role == "guest" && name == "session of a issue"
			if listed[id] != want {
				t.Errorf("%s, %s: listed %v, want %v", person, name, listed[id], want)
			}
		}
	}
}

// A notice about a document is mailed to those who can open its page, which is
// closed to administrators outside a private team.
func TestNotificationDeliveryFollowsTheDocumentPage(t *testing.T) {
	p := newNoticePeers(t)
	issue, now := p.issue(t, noticeMarker, "private", p.data.Viewer), time.Now().UTC()
	archived := idgen.New("notice_team_")
	documents := map[string]string{"of a private team": issue.Team.ID, "of an archived private team": archived, "of no team": ""}
	p.seed(t, func(data *domain.Bootstrap) {
		data.Teams = append(data.Teams, domain.Team{ID: archived, Key: "ARC", Name: "Archived", Private: true, ArchivedAt: &now})
		data.TeamSettings[archived] = domain.TeamSettings{TeamID: archived, Access: "private"}
		for name, team := range documents {
			document := domain.Document{ID: idgen.New("notice_document_"), Title: noticeMarker, Creator: p.data.Viewer, CreatedAt: now, UpdatedAt: now}
			if team != "" {
				document.TeamIDs = []string{team}
			}
			document.SlugID, documents[name] = document.ID, document.ID
			data.Documents = append(data.Documents, document)
		}
	})
	opened := map[bool]int{}
	for person, role := range map[string]string{"admin of the team": "admin", "admin outside the team": "admin", "member of the team": "member", "member outside the team": "member"} {
		client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, person, idgen.New("document-reader")+"@example.com", "member")
		if strings.HasSuffix(person, "of the team") {
			if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
		}
		if role != "member" {
			authRequest[any](t, p.admin, http.MethodPatch, p.peers.first.URL+"/api/workspaces/"+p.workspace+"/members/"+user.ID, map[string]any{"role": role}, "", http.StatusOK)
		}
		for name, id := range documents {
			want := 0
			if authRequestStatus(t, client, http.MethodGet, p.peers.first.URL+"/api/documents/"+id, nil, p.workspace) == http.StatusOK {
				want = 1
			}
			opened[want == 1]++
			for sender, mode := range []string{"single", "digest"} {
				notice := p.queueNotice(t, user, mode, domain.Notification{Type: "documentMention", Category: "mentions", SourceType: "document", SourceID: id, Title: noticeMarker})
				if mails := p.sendQueued(t, sender, mode, notice); len(mails) != want {
					t.Errorf("%s, document %s, %s: %d mails, the page opens %d times", person, name, mode, len(mails), want)
				}
			}
		}
	}
	if opened[true] == 0 || opened[false] == 0 {
		t.Errorf("the pages do not tell the people apart: %v", opened)
	}
}

// Every kind of source that a notification is created with is listed here with
// what decides about its mail. A new one needs its rule in sourcesOf: without
// one it is sent to every active member that it is addressed to.
func TestEveryNotificationSourceHasADeliveryRule(t *testing.T) {
	rules := map[string]string{
		`"issue"`:         "the issue it names",
		`"project"`:       "the project",
		`"initiative"`:    "the initiative",
		`"document"`:      "the document",
		`"codeReview"`:    "the review it names",
		`"pulse"`:         "every update it lists",
		`kind + "Update"`: "the project or initiative of the update",
		`"agentSession"`:  "the issue it names, or the coding session",
		`"webhook"`:       "the webhook settings",
		`"workflow"`:      "the issue it names; no mail is queued for it",
		`"integration"`:   "nothing: it has no text and no mail is queued for it",
		`"workspace"`:     "nothing: the workspace's own greeting",
		// Taken over from one of the above.
		"sourceType":        "an activity or a comment of the issue it names",
		"thread.sourceType": "an agent's answer: an issue, a document or a project",
		"values[13]":        "a stored notification",
		"row.SourceType":    "a stored notification, or the coding session it is about",
		"":                  "set after the notification was made",
	}
	found := map[string][]string{}
	for _, pattern := range []string{"*.go", "../../internal/*/*.go"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatal(pattern, err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			set := token.NewFileSet()
			file, err := parser.ParseFile(set, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			add := func(at token.Pos, source ast.Expr) {
				text := ""
				if source != nil {
					text = types.ExprString(source)
				}
				found[text] = append(found[text], set.Position(at).String())
			}
			// An element of a list of notifications does not repeat its type.
			literal := func(node *ast.CompositeLit) {
				if len(node.Elts) == 0 {
					return
				}
				var source ast.Expr
				for _, element := range node.Elts {
					if field, ok := element.(*ast.KeyValueExpr); ok && types.ExprString(field.Key) == "SourceType" {
						source = field.Value
					}
				}
				add(node.Pos(), source)
			}
			ast.Inspect(file, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.CompositeLit:
					switch kind := node.Type.(type) {
					case *ast.SelectorExpr:
						if types.ExprString(kind) == "domain.Notification" {
							literal(node)
						}
					case *ast.ArrayType:
						if types.ExprString(kind.Elt) == "domain.Notification" {
							for _, element := range node.Elts {
								if item, ok := element.(*ast.CompositeLit); ok && item.Type == nil {
									literal(item)
								}
							}
						}
					}
				case *ast.AssignStmt:
					for index, target := range node.Lhs {
						if types.ExprString(target) == "notification.SourceType" || types.ExprString(target) == "existing.SourceType" {
							add(target.Pos(), node.Rhs[index])
						}
					}
				}
				return true
			})
		}
	}
	for source, places := range found {
		if rules[source] == "" {
			t.Errorf("no rule for a notification whose source is %s, made at %v", source, places)
		}
	}
	for source := range rules {
		if len(found[source]) == 0 {
			t.Errorf("no notification is made with the source %s any more", source)
		}
	}
}

func TestPersonalChatReviewRetriesDuringPeerLag(t *testing.T) {
	p := newNoticePeers(t)
	p.peers.stopListening(1)
	peer := p.peers.servers[1]
	user := p.data.Viewer
	issue := p.issue(t, "Review target", "public", user)
	review := domain.CodeReview{ID: idgen.New("review_"), SlugID: "new-review", Title: "Review details", IssueIDs: []string{issue.ID}}
	notice := p.queueNotice(t, user, "single", domain.Notification{Type: "codeReview", IssueID: issue.ID, ReviewID: review.ID})
	reload := func() {
		t.Helper()
		if err := peer.store.ReloadWorkspace(t.Context(), p.workspace); err != nil {
			t.Fatal(err)
		}
	}
	render := func() (notificationEmailItem, string, error) {
		ctx, done := beginIndependentMetadataOutputReads(t.Context())
		defer done()
		return peer.chatPersonalNotificationItem(ctx, domain.ChatIntegrationRecord{WorkspaceKey: p.workspace},
			chatPersonalJob{UserID: user.ID, NotificationID: notice.ID})
	}
	reload()
	if _, code, err := render(); err != nil || code != chatPersonalNoAccess {
		t.Fatalf("absent review: code=%q err=%v", code, err)
	}
	p.seed(t, func(data *domain.Bootstrap) { data.Reviews = append(data.Reviews, review) })
	if _, code, err := render(); code != "" || !errors.Is(err, errReviewUnavailable) || chatJobFinal(err, domain.ChatJob{Attempts: 1}) {
		t.Fatalf("expected a retry while the review is pending locally, got code=%q err=%v", code, err)
	}
	reload()
	if item, code, err := render(); err != nil || code != "" || item.Title != review.Title || !strings.HasSuffix(item.URL, "/review/"+review.SlugID) {
		t.Fatalf("after refresh: item=%+v code=%q err=%v", item, code, err)
	}
}
