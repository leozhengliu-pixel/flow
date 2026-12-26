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
	reader, archivedUser := f.join(t, "Project reader", "member", team)
	authRequest[any](t, member, "PATCH", api+"notification-preferences", map[string]any{"email": map[string]bool{"enabled": true}, "emailFormat": "immediate"}, workspace, 200)
	project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{
		"name": "Scheduled", "updateCadence": "weekly", "teamIds": []string{team},
		"leadId": f.data.Viewer.ID, "memberIds": []string{user.ID, archivedUser.ID},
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
	archived := oneUnreadNotice(t, f, reader, project.ID)
	authRequest[domain.Notification](t, reader, "PATCH", api+"notifications/"+archived.ID, map[string]bool{"archived": true}, workspace, 200)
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
	// Returning to the first date restores only the member's inbox entry.
	email := "delivery_" + other.ID + "_email"
	if err := f.repo.MutateNotificationDelivery(t.Context(), workspace, email, func(d *domain.NotificationDelivery) error {
		d.Status = "sent"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.Project](t, f.admin, "PATCH", api+"projects/"+project.ID, map[string]string{"updateCadence": "weekly"}, workspace, 200)
	tick()
	for _, client := range []*http.Client{member, f.admin, reader} {
		page := authRequest[domain.NotificationList](t, client, "GET", api+"notifications", nil, workspace, 200)
		count := 0
		for _, item := range page.Notifications {
			if item.ProjectID == project.ID && projectUpdateReminder(item) {
				count++
				if client != member || item.ID != other.ID || item.ReadAt != nil {
					t.Errorf("unexpected reminder after restoring weekly updates: %+v", item)
				}
			}
		}
		if client == member && count != 1 {
			t.Fatalf("member has %d reminders after returning to weekly updates, want one", count)
		}
	}
	sent, err := f.repo.NotificationDeliveries(t.Context(), workspace, store.NotificationDeliverySelection{Statuses: []string{"sent"}, Channel: "email"}, project.CreatedAt.AddDate(0, 0, 30))
	if err != nil || len(sent.NotificationDeliveries) != 1 || sent.NotificationDeliveries[0].ID != email {
		t.Fatalf("weekly delivery did not stay sent: %+v, %v", sent.NotificationDeliveries, err)
	}
}

func TestProjectUpdateReminderLegacyResource(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			f := scaleNewServerFixture(t, scaleServerStore(t))
			workspace, lead := f.data.Workspace.URLKey, f.data.Viewer
			now := time.Now().UTC()
			project := deliveryMaintenanceProject("legacy-project", lead, now.AddDate(0, 0, -15))
			project.UpdateCadence, project.Health = "biweekly", "noUpdate"
			project.TeamIDs = []string{f.data.Teams[0].ID}
			old := domain.Notification{
				ID: "weekly", Type: "projectUpdateReminder", RecipientID: lead.ID, ProjectID: project.ID,
				GroupKey: fmt.Sprintf("%s:project:%s:update-missing:%d", lead.ID, project.ID, project.CreatedAt.AddDate(0, 0, 7).Unix()),
				Actor:    lead, CreatedAt: now, UpdatedAt: now,
			}
			if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, project)
				data.Notifications = append(data.Notifications, old)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			repo := f.repo
			if bounded {
				view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				repo = view
			}
			svc := &server{store: repo}
			tick := func(at time.Time) {
				t.Helper()
				if err := svc.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, at); err != nil {
					t.Fatal(err)
				}
			}
			tick(now)
			archived, err := repo.NotificationRecord(t.Context(), workspace, lead.ID, old.ID)
			if err != nil || archived.ArchivedAt == nil || archived.ReadAt == nil {
				t.Fatalf("expected the legacy reminder to be archived and read: %+v, %v", archived, err)
			}
			flags, err := repo.ProjectReminderFlags(t.Context(), workspace, []string{project.ID})
			want := store.ProjectUpdateReminderFlags{Missing: true, DueUnix: fmt.Sprint(project.CreatedAt.AddDate(0, 0, 14).Unix())}
			if err != nil || flags[project.ID] != want {
				t.Fatalf("active reminders after one pass: %+v, want %+v, %v", flags, want, err)
			}
			head := journalHead(t, repo, f.data.Workspace.ID)
			tick(now.Add(time.Minute))
			if journalHead(t, repo, f.data.Workspace.ID) != head {
				t.Fatal("second pass wrote again")
			}
		})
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
