package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// sourceNotices adds a private team with a project, an initiative it leads, an
// initiative known only through the project, and a review of its issue. It
// returns the team and one notification about each.
func (p *noticePeers) sourceNotices(t *testing.T) (string, map[string]domain.Notification) {
	t.Helper()
	issue := p.issue(t, noticeMarker+" issue", "private", p.data.Viewer)
	project, led, through, review := idgen.New("notice_project_"), idgen.New("notice_initiative_"), idgen.New("notice_initiative_"), idgen.New("notice_review_")
	open := p.issue(t, "Open issue", "public", p.data.Viewer)
	shown := idgen.New("notice_project_")
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: noticeMarker + " project", TeamIDs: []string{issue.Team.ID}},
			domain.Project{ID: shown, SlugID: shown, Name: "Open project", TeamIDs: []string{open.Team.ID}})
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: led, SlugID: led, Name: noticeMarker + " led initiative", LeadTeamID: issue.Team.ID},
			domain.Initiative{ID: through, SlugID: through, Name: noticeMarker + " initiative", ProjectIDs: []string{project}})
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: review, SlugID: review, Title: noticeMarker + " review", IssueIDs: []string{issue.ID}})
	})
	update := func(kind, id string) *domain.NotificationPayload {
		return &domain.NotificationPayload{Updates: []domain.PulseUpdateRef{{ID: id + "-u", Kind: kind, SourceID: id, Source: noticeMarker + " " + kind}}, UpdateIDs: []string{id + "-u"}}
	}
	mixed := update("project", shown)
	mixed.Updates = append(mixed.Updates, update("initiative", led).Updates...)
	mixed.UpdateIDs = append(mixed.UpdateIDs, led+"-u")
	pulse := func(payload *domain.NotificationPayload) domain.Notification {
		return domain.Notification{Type: "pulseSummary", Category: "pulse", SourceType: "pulse", SourceID: "2026-12-22T09:00:00Z", Title: "Daily Pulse", Text: "Update from " + noticeMarker, Payload: payload}
	}
	return issue.Team.ID, map[string]domain.Notification{
		"Pulse summary of the project":     pulse(update("project", project)),
		"Pulse summary of open and hidden": pulse(mixed),
		"review":                           {Type: "codeReview", Category: "reviews", SourceType: "codeReview", SourceID: "event", ReviewID: review},
		// Reminders have a title only here: the app writes them without one, and no
		// single mail can be built then. With it, access alone decides.
		"project":                             {Type: "projectReminder", Category: "reminders", SourceType: "project", SourceID: project, ProjectID: project, Title: noticeMarker + " project"},
		"agent reply in a project thread":     {Type: agentReplyNotificationType, Category: "comments", SourceType: "project", SourceID: project, ProjectID: project, Title: noticeMarker + " project", Text: "Flow replied: " + noticeMarker},
		"initiative led by the team":          {Type: "initiativeReminder", Category: "reminders", SourceType: "initiative", SourceID: led, Title: noticeMarker + " led initiative"},
		"initiative with the team's project":  {Type: "initiativeReminder", Category: "reminders", SourceType: "initiative", SourceID: through, Title: noticeMarker + " initiative"},
		"comment on a project update":         {Type: "updateComment", Category: "updates", SourceType: "projectUpdate", SourceID: project + "-u", ProjectID: project, Title: noticeMarker + " project", Text: "Ada commented on your update", Payload: update("project", project)},
		"comment on an initiative update":     {Type: "updateComment", Category: "updates", SourceType: "initiativeUpdate", SourceID: led + "-u", Title: noticeMarker + " led initiative", Text: "Ada commented on your update", Payload: update("initiative", led)},
		"comment on an update without source": {Type: "updateComment", Category: "updates", SourceType: "initiativeUpdate", SourceID: "gone-u", Title: noticeMarker + " gone", Text: "Ada commented on your update"},
	}
}

func (p *noticePeers) queueNotice(t *testing.T, recipient domain.User, mode string, notice domain.Notification) domain.Notification {
	t.Helper()
	now := time.Now().UTC()
	due := now.Add(-time.Minute)
	notice.ID, notice.RecipientID, notice.Actor, notice.CreatedAt, notice.UpdatedAt = idgen.New("notice_"), recipient.ID, p.data.Viewer, now, now
	p.seed(t, func(data *domain.Bootstrap) {
		data.Notifications = append(data.Notifications, notice)
		data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + notice.ID, NotificationID: notice.ID, RecipientID: recipient.ID, Channel: "email", Status: map[string]string{"single": "pending", "digest": "digest"}[mode], NextAttemptAt: &due, CreatedAt: now, UpdatedAt: now})
	})
	return notice
}

// delivery is the stored state of a notification's mail.
func (p *noticePeers) delivery(t *testing.T, notice string) (found domain.NotificationDelivery) {
	t.Helper()
	p.seed(t, func(data *domain.Bootstrap) {
		for _, item := range data.NotificationDeliveries {
			if item.NotificationID == notice {
				found = item
			}
		}
	})
	return found
}

// sendQueued sends one queued notification. A server that has not seen a new
// person yet keeps their digest for its next attempt.
func (p *noticePeers) sendQueued(t *testing.T, index int, mode string, notice domain.Notification) []parsedMail {
	t.Helper()
	mails := p.send(t, index, mode)
	for attempt := 1; attempt <= 5 && mode == "digest" && p.delivery(t, notice.ID).Status == "digest"; attempt++ {
		time.Sleep(200 * time.Millisecond)
		p.peers.servers[index].dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC().Add(time.Duration(attempt)*5*time.Minute))
		mails = append(mails, p.sent(index)...)
	}
	return mails
}

// Mail about a review, a project, an initiative or an update thread stops
// with the recipient's access, like mail about an issue.
func TestNotificationDeliveryFollowsSourceAccess(t *testing.T) {
	p := newNoticePeers(t)
	host := p.peers.first.URL
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Source reader", idgen.New("source-reader")+"@example.com", "member")
	team, notices := p.sourceNotices(t)
	if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, team, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	for _, member := range []bool{true, false} {
		if !member {
			authRequest[any](t, p.admin, http.MethodPut, host+"/api/workspaces/"+p.workspace+"/teams/"+team+"/members/"+user.ID, map[string]any{"member": false}, "", http.StatusNoContent)
		}
		for name, notice := range notices {
			for sender, mode := range []string{"single", "digest"} {
				t.Run(fmt.Sprintf("%s/member %v/%s", name, member, mode), func(t *testing.T) {
					queued := p.queueNotice(t, user, mode, notice)
					mails := p.sendQueued(t, sender, mode, queued)
					want := 0
					if member && name != "comment on an update without source" {
						want = 1
					}
					if len(mails) != want {
						t.Fatalf("%d mails, want %d", len(mails), want)
					}
					if want == 0 && strings.Contains(fmt.Sprint(mails), noticeMarker) {
						t.Fatal("the mail names the source")
					}
				})
			}
		}
	}
}

// A person who became a guest gets no Pulse summary, like they get no Pulse.
func TestPulseSummaryIsNotDeliveredToGuests(t *testing.T) {
	p := newNoticePeers(t)
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Pulse reader", idgen.New("pulse-reader")+"@example.com", "member")
	issue := p.issue(t, "Open issue", "public", p.data.Viewer)
	project := idgen.New("notice_project_")
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: "Open project", TeamIDs: []string{issue.Team.ID}})
	})
	if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	notice := domain.Notification{Type: "pulseSummary", Category: "pulse", SourceType: "pulse", SourceID: "2026-12-22T09:00:00Z", Title: "Daily Pulse", Text: "Update from Open project",
		Payload: &domain.NotificationPayload{Updates: []domain.PulseUpdateRef{{ID: "u", Kind: "project", SourceID: project, Source: "Open project"}}, UpdateIDs: []string{"u"}}}
	for _, tc := range []struct {
		role string
		want int
	}{{"member", 1}, {"guest", 0}} {
		if tc.role != "member" {
			authRequest[any](t, p.admin, http.MethodPatch, p.peers.first.URL+"/api/workspaces/"+p.workspace+"/members/"+user.ID, map[string]any{"role": tc.role}, "", http.StatusOK)
		}
		for sender, mode := range []string{"single", "digest"} {
			queued := p.queueNotice(t, user, mode, notice)
			if mails := p.sendQueued(t, sender, mode, queued); len(mails) != tc.want {
				t.Errorf("%s, %s: %d mails, want %d, delivery %+v", tc.role, mode, len(mails), tc.want, p.delivery(t, queued.ID))
			}
		}
	}
}

// An agent's answer creates no notification for a person of its thread who can
// no longer open the issue or project.
func TestAgentReplyNotifiesOnlyCurrentReaders(t *testing.T) {
	p := newNoticePeers(t)
	host, repo := p.peers.first.URL, p.peers.stores[0]
	_, leaver := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reply leaver", idgen.New("reply-leaver")+"@example.com", "member")
	_, stayer := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reply stayer", idgen.New("reply-stayer")+"@example.com", "member")
	// This person is in the threads but no longer in the team when they are answered.
	_, gone := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reply gone", idgen.New("reply-gone")+"@example.com", "member")
	issue := p.issue(t, noticeMarker+" issue", "private", leaver, leaver.ID, gone.ID)
	project := idgen.New("reply_project_")
	for _, person := range []domain.User{leaver, stayer} {
		if err := repo.SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, person.ID, "member", true); err != nil {
			t.Fatal(err)
		}
	}
	app, err := repo.InstallApplication(store.ContextWithActor(t.Context(), p.data.Viewer), p.workspace, domain.ApplicationInstallation{
		ClientID: idgen.New("reply-app-"), Name: "Reply agent", Active: true, InstalledBy: p.data.Viewer.ID, TeamIDs: []string{issue.Team.ID}, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	root := "reply-root"
	thread := func(prefix string) []domain.Comment {
		id := prefix + root
		return []domain.Comment{{ID: id, Version: 1, Body: "Root", User: leaver, CreatedAt: now}, {ID: prefix + "reply", Version: 1, Body: "Reply", ParentID: &id, User: stayer, CreatedAt: now}, {ID: prefix + "gone", Version: 1, Body: "Bye", ParentID: &id, User: gone, CreatedAt: now}}
	}
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: noticeMarker + " project", TeamIDs: []string{issue.Team.ID}, Comments: thread("p-")})
		data.Comments[issue.ID] = append(data.Comments[issue.ID], thread("i-")...)
	})
	tasks := map[string]domain.AgentTask{
		"issue":   {ID: idgen.New("mention_"), WorkspaceKey: p.workspace, AppUserID: app.UserID, CreatorID: leaver.ID, ResourceType: "issue", IssueID: issue.ID, CommentID: "i-" + root},
		"project": {ID: idgen.New("mention_"), WorkspaceKey: p.workspace, AppUserID: app.UserID, CreatorID: p.data.Viewer.ID, ResourceType: "project", ResourceID: project, CommentID: "p-" + root},
	}
	versions := map[string]int64{}
	for kind, task := range tasks {
		if err := repo.CreateMentionTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		versions[kind] = 1
	}
	add := func(kind, actor, activity, body string) {
		t.Helper()
		saved, err := repo.AppendAgentActivity(t.Context(), p.workspace, tasks[kind].ID, versions[kind], domain.AgentActivity{ID: idgen.New("reply_"), ActorID: actor, Type: activity, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		versions[kind] = saved.Version
	}
	answer := func(kind, body string) {
		t.Helper()
		add(kind, app.UserID, "response", body)
	}
	// notice is the person's row about the thread, if they have one.
	notice := func(person domain.User, kind string) (domain.Notification, bool) {
		t.Helper()
		for _, item := range agentThreadNotifications(t, p.peers.servers[0], p.workspace, person.ID) {
			if (item.IssueID == issue.ID) == (kind == "issue") && (item.ProjectID == project) == (kind == "project") {
				return item, true
			}
		}
		return domain.Notification{}, false
	}
	for kind := range tasks {
		answer(kind, "First answer")
		for _, person := range []domain.User{leaver, stayer} {
			if item, found := notice(person, kind); !found || !strings.Contains(item.Text, "First answer") {
				t.Fatalf("%s: a reader has no notification: %+v", kind, item)
			}
		}
	}
	authRequest[any](t, p.admin, http.MethodPut, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID+"/members/"+leaver.ID, map[string]any{"member": false}, "", http.StatusNoContent)
	for kind := range tasks {
		add(kind, p.data.Viewer.ID, "prompt", "And now?")
		answer(kind, "Second answer")
		if item, found := notice(stayer, kind); !found || !strings.Contains(item.Text, "Second answer") || item.OccurrenceCount != 2 {
			t.Errorf("%s: the remaining reader was not told: %+v", kind, item)
		}
		if item, _ := notice(leaver, kind); strings.Contains(fmt.Sprintf("%+v %+v", item, item.Payload), "Second answer") || item.OccurrenceCount > 1 {
			t.Errorf("%s: a person without access was told: %+v", kind, item)
		}
		if item, found := notice(gone, kind); found {
			t.Errorf("%s: a notification was created without access: %+v", kind, item)
		}
	}
}

// People who join a thread while its readers are judged do not keep an agent's
// answer from the readers already judged.
func TestAgentReplyReachesReadersOfAGrowingThread(t *testing.T) {
	p := newNoticePeers(t)
	repo := p.peers.stores[0]
	issue := p.issue(t, noticeMarker+" issue", "public", p.data.Viewer)
	joining := []domain.User{}
	for i := range agentReplyRounds {
		_, person := resourceAccessScaleJoin(t, p.scalePlatformFixture, fmt.Sprintf("Joining %d", i), idgen.New("reply-joining")+"@example.com", "member")
		joining = append(joining, person)
	}
	app, err := repo.InstallApplication(store.ContextWithActor(t.Context(), p.data.Viewer), p.workspace, domain.ApplicationInstallation{
		ClientID: idgen.New("reply-app-"), Name: "Reply agent", Active: true, InstalledBy: p.data.Viewer.ID, TeamIDs: []string{issue.Team.ID}, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	root := idgen.New("reply_root_")
	comment := func(id string, parent *string, person domain.User) {
		p.seed(t, func(data *domain.Bootstrap) {
			data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: id, Version: 1, Body: "Hello", ParentID: parent, User: person, CreatedAt: time.Now().UTC()})
		})
	}
	comment(root, nil, p.data.Viewer)
	task := domain.AgentTask{ID: idgen.New("mention_"), WorkspaceKey: p.workspace, AppUserID: app.UserID, CreatorID: p.data.Viewer.ID, ResourceType: "issue", IssueID: issue.ID, CommentID: root}
	if err := repo.CreateMentionTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	// One more person comments whenever a person's access is read.
	judged := 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "SELECT i.id FROM issue_records i") {
			judged++
			if judged <= len(joining) {
				comment(idgen.New("reply_joined_"), &root, joining[judged-1])
			}
		}
	})
	p.peers.servers[0].notifyAgentReply(ctx, task, domain.AgentActivity{ID: idgen.New("reply_"), ActorID: app.UserID, Type: "response", Body: "An answer"})
	if judged != agentReplyRounds {
		t.Fatalf("access was read for %d people, want %d", judged, agentReplyRounds)
	}
	last := len(joining) - 1
	for i, person := range append([]domain.User{p.data.Viewer}, joining[:last]...) {
		if items := agentThreadNotifications(t, p.peers.servers[0], p.workspace, person.ID); len(items) != 1 {
			t.Errorf("judged reader %d has %d notifications", i, len(items))
		}
	}
	if items := agentThreadNotifications(t, p.peers.servers[0], p.workspace, joining[last].ID); len(items) != 0 {
		t.Errorf("a person whose access was not read was told: %+v", items)
	}
}
