package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestProjectUpdateReminderChangedCadence(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team, api := f.data.Workspace.URLKey, f.data.Teams[0].ID, f.host.URL+"/api/"
	member, user := f.join(t, "Project member", "member", team)
	project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{
		"name": "Scheduled", "updateCadence": "weekly", "teamIds": []string{team},
		"leadId": f.data.Viewer.ID, "memberIds": []string{user.ID},
	}, workspace, 201)
	tick := func() {
		t.Helper()
		if err := f.srv.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, project.CreatedAt.AddDate(0, 0, 15)); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	first := oneUnreadNotice(t, f, f.admin, project.ID)
	other := oneUnreadNotice(t, f, member, project.ID)
	authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+first.ID, map[string]bool{"deleted": true}, workspace, 200)

	// Both dates are overdue. The member still has the earlier reminder.
	authRequest[domain.Project](t, f.admin, "PATCH", api+"projects/"+project.ID, map[string]string{"updateCadence": "biweekly"}, workspace, 200)
	tick()
	head := journalHead(t, f.repo, f.data.Workspace.ID)
	tick()
	if journalHead(t, f.repo, f.data.Workspace.ID) != head {
		t.Fatal("the second pass wrote again after the cadence change")
	}
	for client, old := range map[*http.Client]domain.Notification{f.admin: first, member: other} {
		page := authRequest[domain.NotificationList](t, client, "GET", api+"notifications", nil, workspace, 200)
		want := fmt.Sprintf("%s:project:%s:update-missing:%d", old.RecipientID, project.ID, project.CreatedAt.AddDate(0, 0, 14).Unix())
		count := 0
		for _, item := range page.Notifications {
			if item.ProjectID == project.ID && item.Type == "projectUpdateReminder" {
				count++
				if item.ID == old.ID || item.GroupKey != want || item.ReadAt != nil {
					t.Errorf("got reminder %s for %q, want a new unread reminder for %q", item.ID, item.GroupKey, want)
				}
			}
		}
		if count != 1 {
			t.Errorf("%s has %d current reminders, want one", old.RecipientID, count)
		}
	}
}

func TestIssueReminderSetAgainAfterDismissal(t *testing.T) {
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
	issue := authRequest[domain.Issue](t, f.admin, "POST", api+"issue-records", map[string]string{"title": "Scheduled", "teamId": f.data.Teams[0].ID}, workspace, 201)
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	remind := func() domain.Notification {
		return authRequest[domain.Notification](t, f.admin, "POST", api+"issue-records/"+issue.ID+"/reminders", map[string]time.Time{"remindAt": at}, workspace, 201)
	}
	first := remind()
	authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+first.ID, map[string]bool{"deleted": true}, workspace, 200)
	next := remind()
	page := authRequest[domain.NotificationList](t, f.admin, "GET", api+"notifications?includeSnoozed=true&id="+next.ID, nil, workspace, 200)
	if next.ID == first.ID || len(page.Notifications) != 1 || page.Notifications[0].SnoozedUntil == nil || !page.Notifications[0].SnoozedUntil.Equal(at) {
		t.Fatal("expected a new reminder in the scheduled inbox at the same time")
	}
}

func TestProjectUpdateReminderMaintenanceSettles(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, api, lead := f.data.Workspace.URLKey, f.host.URL+"/api/", f.data.Viewer.ID
	team := authRequest[domain.Team](t, f.admin, "POST", api+"workspaces/"+workspace+"/teams", map[string]any{"name": "Private", "key": "PRV", "private": true}, "", 201)
	member, user := f.join(t, "Project reader", "member", team.ID)
	overdue := remindProject(t, f.srv, workspace, team.ID, true, lead, user.ID)
	soon := remindProject(t, f.srv, workspace, team.ID, false, lead)
	first := oneUnreadNotice(t, f, f.admin, overdue.ID)
	second := oneUnreadNotice(t, f, f.admin, soon.ID)
	other := oneUnreadNotice(t, f, member, overdue.ID)

	// Keep the stored keys compatible with reminders from v0.1.0.
	if first.GroupKey != fmt.Sprintf("%s:project:%s:update-missing:%d", lead, overdue.ID, overdue.CreatedAt.AddDate(0, 0, 1).Unix()) ||
		second.GroupKey != fmt.Sprintf("%s:project:%s:update-due:%d", lead, soon.ID, soon.CreatedAt.AddDate(0, 0, 1).Unix()) {
		t.Fatal("project reminder keys changed")
	}
	at := time.Now().UTC()
	checkIdle := func(reason string) {
		t.Helper()
		before := journalHead(t, f.repo, f.data.Workspace.ID)
		at = at.Add(15 * time.Second)
		if err := f.srv.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, at); err != nil {
			t.Fatal(err)
		}
		if after := journalHead(t, f.repo, f.data.Workspace.ID); after != before {
			t.Fatalf("%s: maintenance advanced the journal from %s to %s", reason, before, after)
		}
	}
	checkIdle("unchanged dates")
	for _, notice := range []domain.Notification{first, second} {
		authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+notice.ID, map[string]bool{"deleted": true}, workspace, 200)
		checkIdle("dismissed " + notice.Type)
	}
	if err := f.repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, team.ID, user.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	allowed, err := f.srv.deliverableNotifications(t.Context(), workspace, user.ID, []domain.Notification{other})
	if err != nil || allowed[other.ID] {
		t.Fatalf("delivery after leaving the private team: %v, %v", allowed, err)
	}
	checkIdle("lost access")

	authRequest[any](t, f.admin, "PATCH", api+"notification-preferences", map[string]any{"inbox": map[string]bool{"enabled": false}}, workspace, 200)
	off := remindProject(t, f.srv, workspace, team.ID, true, lead)
	checkIdle("inbox off")
	authRequest[any](t, f.admin, "PUT", api+"project-update-settings", map[string]bool{"missingNotifications": false, "reminders": false}, workspace, 200)
	checkIdle("workspace reminders off")
	page := authRequest[domain.NotificationList](t, f.admin, "GET", api+"notifications", nil, workspace, 200)
	for _, item := range page.Notifications {
		if item.ProjectID == off.ID || item.ProjectID == overdue.ID || item.ProjectID == soon.ID {
			t.Errorf("unexpected reminder %s", item.ID)
		}
	}
}
