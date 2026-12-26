package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestProjectUpdateReminderReadRows(t *testing.T) {
	reader := &scaleDatabase{config: httpAllocationDatabaseFixtureScaleDatabaseConfig(t)}
	repo, err := store.OpenDatabase(reader.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := scaleNewServerFixture(t, repo)
	db := scaleDB{DB: reader.sqlDB(t), driver: reader.config.Driver}
	t.Cleanup(func() { _ = db.Close() })
	workspace, now := f.data.Workspace.URLKey, time.Now().UTC()
	project := deliveryMaintenanceProject("weekly", f.data.Viewer, now.AddDate(0, 0, -8))
	project.UpdateCadence, project.Health = "weekly", "noUpdate"
	later := deliveryMaintenanceProject("later", f.data.Viewer, now)
	later.UpdateCadence = "weekly"
	for i := range 199 {
		project.MemberIDs = append(project.MemberIDs, fmt.Sprintf("member-%d", i))
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, project, later)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	svc := &server{store: view}
	read, found, err := view.BeginAdvancedScheduleRead(t.Context(), workspace)
	if err != nil || !found {
		t.Fatal("missing schedule headers", err)
	}
	if read.Data.Users != nil || read.Data.NotificationPreferences != nil || read.Data.Viewer.ID != "" {
		t.Error("schedule headers eagerly loaded recipient metadata")
	}
	read.Close()
	insert := scaleInserter{t: t, db: db, columns: 7, prefix: "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,status)"}
	notice := func(projectID, id string, days int, archived bool) []byte {
		n := domain.Notification{RecipientID: id, Type: notificationProjectUpdateOverdue, ProjectID: projectID,
			GroupKey: fmt.Sprintf("%s:project:%s:update-missing:%d", id, projectID, now.AddDate(0, 0, -days).Unix())}
		if archived {
			n.ArchivedAt = &now
		}
		raw, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, id := range append(project.MemberIDs, f.data.Viewer.ID) {
		insert.add(workspace, "notification", project.ID, id, now.Format(time.RFC3339Nano), notice(project.ID, id, 1, false), "unread")
	}
	// The other project is in the active batch but has no missing recipient.
	insert.add(workspace, "notification", later.ID, "older", now.Format(time.RFC3339Nano), notice(later.ID, f.data.Viewer.ID, 2, true), "archived")
	insert.flush()
	check := func(name string, want ...int) {
		t.Helper()
		var queries []string
		var args [][]any
		var starts atomic.Int64
		ctx := store.WithSQLTransactionCountForTesting(store.WithColdWork(t.Context(), "delivery-scheduler"), &starts)
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, a []any) {
			queries = append(queries, q)
			args = append(args, append([]any(nil), a...))
		})
		if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, now); err != nil {
			t.Fatal(err)
		}
		// Replay the exact predicates against the unchanged fixture to count returned rows.
		var got []int
		for i, q := range queries {
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM ("+q+") reminders", args[i]...).Scan(&count); err != nil {
				t.Fatal(err)
			}
			got = append(got, count)
		}
		if !reflect.DeepEqual(got, want) || starts.Load() != 0 {
			t.Errorf("%s: rows per query %v, want %v, transaction starts %d, want zero", name, got, want, starts.Load())
		}
	}
	check("active", 200)
	setLead := func(resource, status string) {
		if _, err := db.Exec("UPDATE workspace_content_records SET resource_id=?,status=?,data=? WHERE workspace_key=? AND kind='notification' AND id=?",
			resource, status, notice(project.ID, f.data.Viewer.ID, 1, status == "archived"), workspace, f.data.Viewer.ID); err != nil {
			t.Fatal(err)
		}
	}
	setLead(project.ID, "archived")
	check("dismissed", 199, 1)
	setLead("", "archived")
	check("dismissed legacy", 199, 1)
	setLead(project.ID, "unread")
	for i := range 10000 {
		insert.add(workspace, "notification", "", fmt.Sprintf("old-%d", i), now.Format(time.RFC3339Nano), notice(project.ID, f.data.Viewer.ID, i+2, true), "archived")
	}
	insert.flush()
	check("legacy history", 200)
}

func checkReminderPassesIdle(t *testing.T, svc *server, workspace string, now time.Time) {
	t.Helper()
	// Settled preflight uses standalone reads. Even an ErrNoMutation
	// callback starts a writer transaction before it checks the inbox.
	var starts atomic.Int64
	ctx := store.WithSQLTransactionCountForTesting(store.WithColdWork(t.Context(), "delivery-scheduler"), &starts)
	for range 3 {
		now = now.Add(time.Minute)
		if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, now); err != nil {
			t.Fatal(err)
		}
	}
	if got := starts.Load(); got != 0 {
		t.Fatalf("three settled passes started %d transactions, want zero", got)
	}
}

func TestProjectUpdateReminderDismissedPasses(t *testing.T) {
	for _, action := range []string{"archived", "deleted"} {
		t.Run(action, func(t *testing.T) {
			f := scaleNewServerFixture(t, scaleServerStore(t))
			workspace := f.data.Workspace.URLKey
			project := remindProject(t, f.srv, workspace, f.data.Teams[0].ID, true, f.data.Viewer.ID)
			first := oneUnreadNotice(t, f, f.admin, project.ID)
			authRequest[domain.Notification](t, f.admin, "PATCH", f.host.URL+"/api/notifications/"+first.ID, map[string]bool{action: true}, workspace, 200)
			checkReminderPassesIdle(t, f.srv, workspace, time.Now().UTC())
			view, err := f.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			checkReminderPassesIdle(t, &server{store: view}, workspace, time.Now().UTC())
		})
	}
}

func TestProjectUpdateReminderMemberDate(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			f := scaleNewServerFixture(t, scaleServerStore(t))
			workspace, team, lead := f.data.Workspace.URLKey, f.data.Teams[0].ID, f.data.Viewer
			member, user := f.join(t, "Project member", "member", team)
			now := time.Now().UTC()
			project := deliveryMaintenanceProject("member-date", lead, now.AddDate(0, 0, -15))
			project.TeamIDs, project.MemberIDs = []string{team}, []string{user.ID}
			project.UpdateCadence, project.Health = "weekly", "noUpdate"
			// The lead kept a weekly reminder stored under the legacy empty resource.
			weekly := func(recipient, source string) domain.Notification {
				return domain.Notification{
					ID: "weekly_" + recipient, Type: notificationProjectUpdateOverdue, RecipientID: recipient, ProjectID: project.ID, SourceID: source,
					GroupKey: fmt.Sprintf("%s:project:%s:update-missing:%d", recipient, project.ID, project.CreatedAt.AddDate(0, 0, 7).Unix()),
					Actor:    lead, CreatedAt: now, UpdatedAt: now,
				}
			}
			first := weekly(user.ID, project.ID)
			if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, project)
				data.Notifications = append(data.Notifications, weekly(lead.ID, ""), first)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			api := f.host.URL + "/api/"
			authRequest[domain.Notification](t, member, "PATCH", api+"notifications/"+first.ID, map[string]bool{"archived": true}, workspace, 200)
			authRequest[domain.Project](t, f.admin, "PATCH", api+"projects/"+project.ID, map[string]string{"updateCadence": "biweekly"}, workspace, 200)
			svc := f.srv
			if bounded {
				view, err := f.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				svc = &server{store: view}
			}
			if err := svc.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, now); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("%s:project:%s:update-missing:%d", user.ID, project.ID, project.CreatedAt.AddDate(0, 0, 14).Unix())
			page := authRequest[domain.NotificationList](t, member, "GET", api+"notifications", nil, workspace, 200)
			count := 0
			for _, n := range page.Notifications {
				if n.ProjectID == project.ID && projectUpdateReminder(n) {
					count++
					if n.GroupKey != want || n.ReadAt != nil {
						t.Errorf("expected a new unread reminder for %s, got %+v", want, n)
					}
				}
			}
			if count != 1 {
				t.Fatalf("got %d current reminders for the member, want one", count)
			}
			checkReminderPassesIdle(t, svc, workspace, now)
		})
	}
}

func TestProjectUpdateReminderChangedCadence(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team, api := f.data.Workspace.URLKey, f.data.Teams[0].ID, f.host.URL+"/api/"
	member, user := f.join(t, "Project member", "member", team)
	reader, archivedUser := f.join(t, "Project reader", "member", team)
	authRequest[any](t, member, "PATCH", api+"notification-preferences", map[string]any{"inbox": map[string]bool{"enabled": true}, "email": map[string]bool{"enabled": true}, "emailFormat": "immediate"}, workspace, 200)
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
	sent, err := f.repo.BeginDueNotificationDeliveryRead(t.Context(), workspace, store.NotificationDeliverySelection{Statuses: []string{"sent"}, Channel: "email"}, project.CreatedAt.AddDate(0, 0, 30))
	if err != nil {
		t.Fatal(err)
	}
	defer sent.Close()
	if len(sent.Deliveries) != 1 || sent.Deliveries[0].ID != email {
		t.Fatalf("weekly delivery did not stay sent: %+v", sent.Deliveries)
	}
}

func TestProjectUpdateReminderPersonalArchive(t *testing.T) {
	for _, action := range []string{"read and archive", "archive after schedule", "batch archive after schedule"} {
		t.Run(action, func(t *testing.T) {
			f := scaleNewServerFixture(t, scaleServerStore(t))
			workspace, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
			project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{
				"name": "Scheduled", "updateCadence": "weekly", "teamIds": []string{f.data.Teams[0].ID}, "leadId": f.data.Viewer.ID,
			}, workspace, 201)
			now := project.CreatedAt.AddDate(0, 0, 15)
			tick := func() {
				t.Helper()
				now = now.Add(time.Minute)
				if err := f.srv.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, now); err != nil {
					t.Fatal(err)
				}
			}
			change := func(cadence string) {
				t.Helper()
				authRequest[domain.Project](t, f.admin, "PATCH", api+"projects/"+project.ID, map[string]string{"updateCadence": cadence}, workspace, 200)
				tick()
			}
			tick()
			weekly := oneUnreadNotice(t, f, f.admin, project.ID)
			checkArchived := func() {
				t.Helper()
				item, err := f.repo.NotificationRecord(t.Context(), workspace, weekly.RecipientID, weekly.ID)
				if err != nil || item.ArchivedAt == nil || item.ReadAt == nil {
					t.Fatalf("weekly reminder should stay archived and read: %+v, %v", item, err)
				}
			}
			if action != "read and archive" {
				change("biweekly")
				checkArchived()
			}
			if action == "batch archive after schedule" {
				authRequest[any](t, f.admin, "POST", api+"notifications/batch", domain.NotificationBatchInput{Action: "archive", IDs: []string{weekly.ID}}, workspace, 200)
			} else {
				authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+weekly.ID, map[string]bool{"read": true, "archived": true}, workspace, 200)
			}
			checkArchived()
			for range 2 {
				tick()
				checkArchived()
			}
			if action == "read and archive" {
				change("biweekly")
				checkArchived()
			}
			change("weekly")
			checkArchived()
			page := authRequest[domain.NotificationList](t, f.admin, "GET", api+"notifications", nil, workspace, 200)
			for _, n := range page.Notifications {
				if n.ProjectID == project.ID && projectUpdateReminder(n) {
					t.Fatalf("unexpected active reminder %s after returning to weekly updates", n.ID)
				}
			}
		})
	}
}

func TestProjectUpdateReminderLegacyDismissal(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			f := scaleNewServerFixture(t, scaleServerStore(t))
			workspace, team, lead := f.data.Workspace.URLKey, f.data.Teams[0].ID, f.data.Viewer
			member, covered := f.join(t, "Current member", "member", team)
			joined, newcomer := f.join(t, "New member", "member", team)
			now := time.Now().UTC()
			project := deliveryMaintenanceProject("weekly", lead, now.AddDate(0, 0, -8))
			project.UpdateCadence, project.Health = "weekly", "noUpdate"
			project.TeamIDs, project.MemberIDs = []string{team}, []string{covered.ID, newcomer.ID}
			notice := func(id, source string) domain.Notification {
				return domain.Notification{
					ID: "weekly_" + id, RecipientID: id, Type: notificationProjectUpdateOverdue, SourceID: source, ProjectID: project.ID,
					GroupKey: fmt.Sprintf("%s:project:%s:update-missing:%d", id, project.ID, project.CreatedAt.AddDate(0, 0, 7).Unix()),
					Actor:    lead, CreatedAt: now, UpdatedAt: now,
				}
			}
			old, active := notice(lead.ID, ""), notice(covered.ID, project.ID)
			old.ArchivedAt = &now
			if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, project)
				data.Notifications = append(data.Notifications, old, active)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			svc := f.srv
			if bounded {
				view, err := f.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				svc = &server{store: view}
			}
			if err := svc.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, now); err != nil {
				t.Fatal(err)
			}
			oneUnreadNotice(t, f, joined, project.ID)
			if got := oneUnreadNotice(t, f, member, project.ID); got.ID != active.ID {
				t.Errorf("expected the member's original reminder, got %s", got.ID)
			}
			page := authRequest[domain.NotificationList](t, f.admin, "GET", f.host.URL+"/api/notifications", nil, workspace, 200)
			for _, n := range page.Notifications {
				if n.ProjectID == project.ID && projectUpdateReminder(n) {
					t.Fatalf("expected the lead's reminder to stay archived, got %s", n.ID)
				}
			}
		})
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
			head := journalHead(t, repo, f.data.Workspace.ID)
			for i := range 2 {
				tick(now.Add(time.Duration(i) * time.Minute))
				if journalHead(t, repo, f.data.Workspace.ID) != head {
					t.Fatalf("pass %d wrote for a legacy reminder", i+1)
				}
				if notice := oneUnreadNotice(t, f, f.admin, project.ID); notice.ID != old.ID {
					t.Fatalf("pass %d replaced the legacy reminder with %s", i+1, notice.ID)
				}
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
