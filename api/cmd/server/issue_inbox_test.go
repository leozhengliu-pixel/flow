package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func oneUnreadNotice(t *testing.T, f *scaleServerFixture, recipient *http.Client, resource string) domain.Notification {
	t.Helper()
	page := authRequest[domain.NotificationList](t, recipient, "GET", f.host.URL+"/api/notifications?includeDeleted=true&includeArchived=true", nil, f.data.Workspace.URLKey, 200)
	var matches []domain.Notification
	for _, n := range page.Notifications {
		if n.IssueID == resource || n.ProjectID == resource {
			matches = append(matches, n)
		}
	}
	if len(matches) != 1 || matches[0].ReadAt != nil || matches[0].ArchivedAt != nil || matches[0].DeletedAt != nil {
		t.Fatalf("want one unread notification for %s, got %+v", resource, matches)
	}
	return matches[0]
}

func TestIssueInboxMergedActivity(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api/"
	// The creator subscribes automatically. A different person's edits
	// enter the activity history even in the first three minutes.
	recipient, _ := f.join(t, "Subscriber", "member", team)
	create := func(t *testing.T, title string) domain.Issue {
		t.Helper()
		return authRequest[domain.Issue](t, recipient, "POST", api+"issue-records", map[string]string{"title": title, "teamId": team}, workspace, 201)
	}
	for _, action := range []string{"read", "archived", "deleted", "batch", "outside window", "snoozed"} {
		t.Run(action, func(t *testing.T) {
			issue := create(t, action)
			edit := func(title string) {
				t.Helper()
				update := map[string]string{"title": title}
				if action == "batch" {
					authRequest[[]domain.Issue](t, f.admin, "POST", api+"issues/batch", map[string]any{"issueIds": []string{issue.ID}, "update": update}, workspace, 200)
				} else {
					authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+issue.ID, update, workspace, 200)
				}
			}
			edit("First edit")
			first := oneUnreadNotice(t, f, recipient, issue.ID)
			if action == "snoozed" {
				until := time.Now().UTC().Add(time.Hour)
				changed := authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+first.ID, map[string]any{"read": true, "favorite": true, "snoozedUntil": until}, workspace, 200)
				if changed.ReadAt == nil || changed.SnoozedUntil == nil || !changed.Favorite || changed.FavoritedAt == nil {
					t.Fatal("expected a read, snoozed favorite")
				}
			} else if action == "outside window" {
				// Only the newest 1,000 notifications for the issue are loaded.
				if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.notifications", issue.ID, nil, func(data *domain.Bootstrap) error {
					for i := range 1000 {
						n := first
						n.ID, n.RecipientID = fmt.Sprintf("newer-%d", i), f.data.Viewer.ID
						n.CreatedAt = first.CreatedAt.Add(time.Second)
						data.Notifications = append(data.Notifications, n)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				field := action
				if field == "batch" {
					field = "read"
				}
				changed := authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+first.ID, map[string]bool{field: true}, workspace, 200)
				if field == "read" && changed.ReadAt == nil || field == "archived" && changed.ArchivedAt == nil || field == "deleted" && changed.DeletedAt == nil {
					t.Fatalf("notification did not become %s", field)
				}
			}
			edit("Second edit")
			if got := oneUnreadNotice(t, f, recipient, issue.ID); got.ID != first.ID || !got.UpdatedAt.After(first.UpdatedAt) || got.SnoozedUntil != nil || got.Favorite || got.FavoritedAt != nil {
				t.Fatalf("expected a new occurrence of %s, got %+v", first.ID, got)
			}
		})
	}
	t.Run("parent", func(t *testing.T) {
		authRequest[any](t, f.admin, "PATCH", api+"teams/"+team+"/settings", map[string]bool{"autoCloseParents": true}, workspace, 200)
		states := authRequest[[]domain.WorkflowState](t, f.admin, "GET", api+"teams/"+team+"/states", nil, workspace, 200)
		state := map[string]string{}
		for _, s := range states {
			if !s.Reserved {
				state[s.Type] = s.ID
			}
		}
		parent := create(t, "Parent")
		child := authRequest[domain.Issue](t, recipient, "POST", api+"issue-records", map[string]string{"teamId": team, "title": "Child", "parentId": parent.ID}, workspace, 201)
		authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+parent.ID, map[string]string{"stateId": state["started"]}, workspace, 200)
		first := oneUnreadNotice(t, f, recipient, parent.ID)
		authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+child.ID, map[string]string{"stateId": state["completed"]}, workspace, 200)
		closed := authRequest[domain.Issue](t, f.admin, "GET", api+"issue-records/"+parent.ID, nil, workspace, 200)
		got := oneUnreadNotice(t, f, recipient, parent.ID)
		if closed.State.Type != "completed" || got.ID != first.ID || !got.UpdatedAt.After(first.UpdatedAt) {
			t.Fatalf("parent state %s, expected updated notice %s, got %+v", closed.State.Type, first.ID, got)
		}
	})
}

func TestAdvancedScheduleKeepsDeletedReminder(t *testing.T) {
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
	project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{
		"name": "Scheduled", "updateCadence": "weekly", "teamIds": []string{f.data.Teams[0].ID}, "leadId": f.data.Viewer.ID,
	}, workspace, 201)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	now := project.CreatedAt.Add(8 * 24 * time.Hour)
	if err := f.srv.maintainAdvancedSchedulesAt(ctx, workspace, now); err != nil {
		t.Fatal(err)
	}
	first := oneUnreadNotice(t, f, f.admin, project.ID)
	if first.Type != "projectUpdateReminder" {
		t.Fatal(first.Type)
	}
	deleted := authRequest[domain.Notification](t, f.admin, "PATCH", api+"notifications/"+first.ID, map[string]bool{"deleted": true}, workspace, 200)
	if deleted.DeletedAt == nil {
		t.Fatal("reminder still active")
	}
	if err := f.srv.maintainAdvancedSchedulesAt(ctx, workspace, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	page := authRequest[domain.NotificationList](t, f.admin, "GET", api+"notifications?includeDeleted=true&includeArchived=true", nil, workspace, 200)
	var reminders []domain.Notification
	for _, item := range page.Notifications {
		if item.ProjectID == project.ID {
			reminders = append(reminders, item)
		}
	}
	if len(reminders) != 1 || reminders[0].ID != first.ID || reminders[0].DeletedAt == nil {
		t.Fatalf("expected the deleted reminder %s to stay deleted, got %+v", first.ID, reminders)
	}
}

// Delivery selection follows the notice read and precedes the first issue
// write. Commit a read on a second connection at exactly that point.
func TestIssueInboxReadBeforeEditLock(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	cfg := scaleTestDatabaseConfig(t, store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "inbox.db")}, 4)
	open := func() *store.SQLiteStore {
		repo, err := store.OpenDatabase(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	f := scaleNewServerFixture(t, open())
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	recipient, user := f.join(t, "Subscriber", "member", team)
	peer := open()
	api := f.host.URL + "/api/"
	for _, action := range []string{"single", "markRead", "markAllRead", "favorite", "snooze", "reread", "rereadAll", "rereadArchive"} {
		t.Run(action, func(t *testing.T) {
			issue := authRequest[domain.Issue](t, recipient, "POST", api+"issue-records", map[string]string{"teamId": team, "title": action}, workspace, 201)
			path := api + "issue-records/" + issue.ID
			authRequest[domain.Issue](t, f.admin, "PATCH", path, map[string]string{"title": "First"}, workspace, 200)
			first := oneUnreadNotice(t, f, recipient, issue.ID)
			switch action {
			case "reread", "rereadAll", "rereadArchive":
				input := domain.NotificationBatchInput{Action: "markRead", IDs: []string{first.ID}}
				if count, err := peer.BatchNotificationRecords(t.Context(), workspace, user.ID, input, nil); err != nil || count != 1 {
					t.Fatalf("initial read matched %d: %v", count, err)
				}
			case "favorite":
				authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+first.ID, map[string]bool{"favorite": true}, workspace, 200)
			case "snooze":
				authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+first.ID, map[string]time.Time{"snoozedUntil": time.Now().UTC().Add(time.Hour)}, workspace, 200)
			}
			method, body := "PATCH", `{"title":"Second"}`
			if action == "markAllRead" || action == "rereadAll" {
				method, path, body = "POST", api+"issues/batch", fmt.Sprintf(`{"issueIds":[%q],"update":{"title":"Second"}}`, issue.ID)
			}
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", workspace)
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			read, locks := false, 0
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.HasPrefix(q, "SELECT id,data") && len(args) > 1 && args[1] == "notification" {
					locks++
				}
				if read || !strings.Contains(q, "kind='delivery' AND parent_id IN (") {
					return
				}
				read = true
				if action == "single" || action == "favorite" || strings.HasPrefix(action, "reread") {
					n, err := peer.UpdateNotificationRecord(t.Context(), workspace, user.ID, first.ID, "notification.updated", nil, func(n *domain.Notification) {
						now := time.Now().UTC()
						n.ReadAt, n.UpdatedAt = &now, now
					})
					if err != nil || n.ReadAt == nil {
						t.Errorf("single read: %v", err)
					}
					if !strings.HasPrefix(action, "reread") {
						return
					}
				}
				input := domain.NotificationBatchInput{Action: action}
				if action == "rereadAll" {
					input.Action = "markAllRead"
				} else if action == "markRead" || action == "snooze" || action == "reread" || action == "rereadArchive" {
					input.Action = "markRead"
					input.IDs = []string{first.ID}
				}
				if count, err := peer.BatchNotificationRecords(t.Context(), workspace, user.ID, input, nil); err != nil || count < 1 {
					t.Errorf("batch matched %d: %v", count, err)
				}
				if action == "rereadArchive" {
					input.Action = "archive"
					if count, err := peer.BatchNotificationRecords(t.Context(), workspace, user.ID, input, nil); err != nil || count != 1 {
						t.Errorf("archive matched %d: %v", count, err)
					}
				}
			})
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			expected := 1
			if action == "favorite" || action == "snooze" || action == "rereadArchive" {
				expected = 2
			}
			// SQLite may restart before taking the late lock when promoting
			// its snapshot. The repeated read must pass the first comparison.
			checkLocks := cfg.Driver != "sqlite" || action == "reread" || action == "rereadAll"
			if w.Code != 200 || !read || locks == 0 || checkLocks && locks != expected {
				t.Fatalf("status %d, read %t, locks %d", w.Code, read, locks)
			}
			got := oneUnreadNotice(t, f, recipient, issue.ID)
			if got.ID != first.ID || got.OccurrenceCount != 1 || !got.CreatedAt.After(first.CreatedAt) || got.Favorite || got.FavoritedAt != nil || got.SnoozedUntil != nil {
				t.Fatal("expected one fresh unread occurrence without old recipient settings")
			}
			next := authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+got.ID, map[string]bool{"read": true}, workspace, 200)
			if next.ReadAt == nil {
				t.Fatal("later read missing")
			}
		})
	}
}

func TestIssueInboxAutoCloseGroups(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api/"
	recipient, _ := f.join(t, "Subscriber", "member", team)
	authRequest[any](t, f.admin, "PATCH", api+"teams/"+team+"/settings", map[string]bool{"autoCloseSubIssues": true}, workspace, 200)
	states := authRequest[[]domain.WorkflowState](t, f.admin, "GET", api+"teams/"+team+"/states", nil, workspace, 200)
	state := map[string]string{}
	for _, s := range states {
		if !s.Reserved {
			state[s.Type] = s.ID
		}
	}
	create := func(title, parent string) domain.Issue {
		input := map[string]string{"title": title, "teamId": team, "stateId": state["unstarted"]}
		if parent != "" {
			input["parentId"] = parent
		}
		return authRequest[domain.Issue](t, recipient, "POST", api+"issue-records", input, workspace, 201)
	}
	parent := create("Parent", "")
	child := create("Child", parent.ID)
	authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+child.ID, map[string]string{"stateId": state["started"]}, workspace, 200)
	first := oneUnreadNotice(t, f, recipient, child.ID)
	authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+first.ID, map[string]bool{"favorite": true}, workspace, 200)
	// Keep the subscriber's group older than a thousand other unread rows.
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.notifications", child.ID, nil, func(data *domain.Bootstrap) error {
		for i := range 1001 {
			n := first
			n.ID = fmt.Sprintf("other-%d_comments", i)
			n.Type, n.Category = "comment", "comments"
			n.GroupKey = n.RecipientID + ":" + child.ID + ":comments"
			n.CreatedAt = first.CreatedAt.Add(time.Second)
			data.Notifications = append(data.Notifications, n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+parent.ID, map[string]string{"stateId": state["completed"]}, workspace, 200)
	closed := authRequest[domain.Issue](t, f.admin, "GET", api+"issue-records/"+child.ID, nil, workspace, 200)
	got, err := f.repo.NotificationRecord(t.Context(), workspace, first.RecipientID, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if closed.State.Type != "completed" || got.ReadAt != nil || got.ArchivedAt != nil || got.DeletedAt != nil || got.ID != first.ID || got.OccurrenceCount != first.OccurrenceCount+1 || !got.Favorite || !got.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("child state %s, notice %s count %d favorite %t", closed.State.Type, got.ID, got.OccurrenceCount, got.Favorite)
	}
}

func TestIssueInboxGroupSelection(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api/"
	recipient, user := f.join(t, "Subscriber", "member", team)
	states := authRequest[[]domain.WorkflowState](t, f.admin, "GET", api+"teams/"+team+"/states", nil, workspace, 200)
	state := map[string]string{}
	for _, s := range states {
		if !s.Reserved {
			state[s.Type] = s.ID
		}
	}
	authRequest[any](t, f.admin, "PATCH", api+"teams/"+team+"/settings", map[string]any{
		"autoCloseSubIssues": true, "autoCloseStale": true, "staleMonths": 1, "staleStatusId": state["completed"],
	}, workspace, 200)
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	for _, test := range []struct {
		name             string
		snoozeA, snoozeB *time.Time
	}{
		{"newer snoozed", nil, &until},
		{"older snoozed", &until, nil},
	} {
		for _, path := range []string{"ordinary", "family", "scheduled"} {
			t.Run(test.name+"/"+path, func(t *testing.T) {
				create := func(title, parent string) domain.Issue {
					input := map[string]string{"title": title, "teamId": team, "stateId": state["unstarted"]}
					if parent != "" {
						input["parentId"] = parent
					}
					return authRequest[domain.Issue](t, recipient, "POST", api+"issue-records", input, workspace, 201)
				}
				target := ""
				if path != "ordinary" {
					target = create("Parent", "").ID
				}
				issue := create("Status", target)
				if target == "" {
					target = issue.ID
				}
				a := domain.Notification{ID: "a-" + issue.ID + "_statusChanges", IssueID: issue.ID, RecipientID: user.ID, Actor: f.data.Viewer,
					GroupKey: user.ID + ":" + issue.ID + ":statusChanges", Category: "statusChanges", Type: "activity",
					SourceType: "activity", SourceID: "a", ActivityID: "a", OccurrenceCount: 2, CreatedAt: now.Add(-24 * time.Hour), UpdatedAt: now.Add(-time.Minute), ReadAt: &now, SnoozedUntil: test.snoozeA}
				b := a
				b.ID, b.SourceID, b.ActivityID = "b-"+issue.ID+"_statusChanges", "b", "b"
				b.CreatedAt, b.ReadAt, b.SnoozedUntil = now.Add(-time.Hour), nil, test.snoozeB
				if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.notifications", issue.ID, nil, func(data *domain.Bootstrap) error {
					data.Notifications = append(data.Notifications, a, b)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				authRequest[domain.Notification](t, recipient, "PATCH", api+"notifications/"+a.ID, map[string]bool{"read": false}, workspace, 200)
				if path == "scheduled" {
					ctx := store.WithIssueRecordMutations(workspaceFixtureContext(t.Context()), target)
					if err := f.repo.MutateWorkspace(ctx, workspace, "test.stale", target, nil, func(data *domain.Bootstrap) error {
						parent, err := issueByID(data, target)
						if err != nil {
							return err
						}
						parent.UpdatedAt = now.AddDate(0, -2, 0)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if err := f.srv.maintainTeamSettings(t.Context(), workspace, now); err != nil {
						t.Fatal(err)
					}
				} else {
					authRequest[domain.Issue](t, f.admin, "PATCH", api+"issue-records/"+target, map[string]string{"stateId": state["completed"]}, workspace, 200)
				}
				closed := authRequest[domain.Issue](t, f.admin, "GET", api+"issue-records/"+issue.ID, nil, workspace, 200)
				if closed.State.Type != "completed" {
					t.Fatalf("state %s", closed.State.Type)
				}
				a.OccurrenceCount++
				for _, want := range []domain.Notification{a, b} {
					got, err := f.repo.NotificationRecord(t.Context(), workspace, user.ID, want.ID)
					if err != nil || got.ReadAt != nil || got.OccurrenceCount != want.OccurrenceCount || (got.SnoozedUntil == nil) != (want.SnoozedUntil == nil) {
						t.Errorf("%s count %d, want %d, read %v, snooze %v, err %v", want.ID, got.OccurrenceCount, want.OccurrenceCount, got.ReadAt, got.SnoozedUntil, err)
					}
				}
			})
		}
	}
}
