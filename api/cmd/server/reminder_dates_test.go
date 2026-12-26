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

func TestIssueReminderDismissalByDate(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team, api := f.data.Workspace.URLKey, f.data.Teams[0].ID, f.host.URL+"/api/"
	member, user := f.join(t, "Issue member", "member", team)
	issue := authRequest[domain.Issue](t, f.admin, "POST", api+"issue-records", map[string]string{"title": "Scheduled", "teamId": team}, workspace, 201)
	remind := func(client *http.Client, at time.Time) domain.Notification {
		t.Helper()
		return authRequest[domain.Notification](t, client, "POST", api+"issue-records/"+issue.ID+"/reminders", map[string]string{"remindAt": at.Format(time.RFC3339Nano)}, workspace, 201)
	}
	at := time.Now().UTC().Add(24 * time.Hour)
	first := remind(f.admin, at)
	authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+first.ID, map[string]bool{"deleted": true}, workspace, 200)
	if retry := remind(f.admin, at.In(time.FixedZone("offset", 3600))); retry.ID != first.ID || retry.DeletedAt == nil {
		t.Errorf("same instant returned %s, want dismissed %s", retry.ID, first.ID)
	}
	if other := remind(member, at); other.RecipientID != user.ID || other.DeletedAt != nil || other.ID == first.ID {
		t.Error("the other recipient did not get a separate reminder")
	}
	later := at.Add(time.Hour)
	next := remind(f.admin, later)
	if next.ID == first.ID || next.GroupKey == first.GroupKey || next.DeletedAt != nil || next.SnoozedUntil == nil || !next.SnoozedUntil.Equal(later) {
		t.Error("expected a fresh reminder at the new time")
	}
	if retry := remind(f.admin, later); retry.ID != next.ID {
		t.Errorf("repeat request returned %s, want %s", retry.ID, next.ID)
	}
	page := authRequest[domain.NotificationList](t, f.admin, "GET", api+"notifications?includeSnoozed=true", nil, workspace, 200)
	count := 0
	for _, item := range page.Notifications {
		if item.IssueID == issue.ID && item.Type == "issueReminder" {
			count++
			if item.ID != next.ID {
				t.Errorf("unexpected active reminder %s", item.ID)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d active issue reminders, want one", count)
	}
}
