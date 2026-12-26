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
	tick()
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
