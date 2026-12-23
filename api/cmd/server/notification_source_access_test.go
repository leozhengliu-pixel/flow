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
	p.seed(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: noticeMarker + " project", TeamIDs: []string{issue.Team.ID}})
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: led, SlugID: led, Name: noticeMarker + " led initiative", LeadTeamID: issue.Team.ID},
			domain.Initiative{ID: through, SlugID: through, Name: noticeMarker + " initiative", ProjectIDs: []string{project}})
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: review, SlugID: review, Title: noticeMarker + " review", IssueIDs: []string{issue.ID}})
	})
	update := func(kind, id string) *domain.NotificationPayload {
		return &domain.NotificationPayload{Updates: []domain.PulseUpdateRef{{ID: id + "-u", Kind: kind, SourceID: id, Source: noticeMarker + " " + kind}}, UpdateIDs: []string{id + "-u"}}
	}
	return issue.Team.ID, map[string]domain.Notification{
		"review": {Type: "codeReview", Category: "reviews", SourceType: "codeReview", SourceID: "event", ReviewID: review},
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
					p.queueNotice(t, user, mode, notice)
					mails := p.send(t, sender, mode)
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
