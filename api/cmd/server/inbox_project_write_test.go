package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Both writers load all notifications for the resource before selecting
// deliveries. Commit recipient edits on another connection at that boundary.
func TestInboxProjectWritersKeepEdits(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	repo, ws, owner := f.repository, f.data.Workspace.URLKey, f.data.Viewer
	project, update := f.projects[0], "inbox-update"
	app, err := repo.InstallApplication(store.ContextWithActor(t.Context(), owner), ws, domain.ApplicationInstallation{
		ClientID: idgen.New("reply-"), Name: "Reply agent", Active: true,
		InstalledBy: owner.ID, TeamIDs: []string{f.public}, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	task := domain.AgentTask{ID: idgen.New("mention_inbox_"), WorkspaceKey: ws, AppUserID: app.UserID, CreatorID: owner.ID, ResourceType: "project", ResourceID: project}
	if err := repo.CreateMentionTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	f.seedWriter(t, func(data *domain.Bootstrap) {
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		data.ProjectUpdates[project] = append(data.ProjectUpdates[project], domain.ProjectUpdate{ID: update, ProjectID: project, User: owner, Body: "Status", Health: "onTrack", CreatedAt: now})
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		data.NotificationPreferences[owner.ID] = domain.NotificationPreferences{UserID: owner.ID, Inbox: domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}}
		for _, resource := range []string{project, update} {
			data.Notifications = append(data.Notifications, domain.Notification{ID: "old-" + resource, RecipientID: owner.ID, Actor: owner, SourceID: resource, SourceType: "project", ProjectID: project, CreatedAt: now, UpdatedAt: now})
		}
	})
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws); err != nil {
		t.Fatal(err)
	}
	peer, err := store.OpenDatabaseContext(t.Context(), f.reader.config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	for _, resource := range []string{project, update} {
		t.Run(resource, func(t *testing.T) {
			id := "old-" + resource
			edited := false
			watch := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if edited || !strings.Contains(q, "kind='delivery'") || !slices.Contains(args, any(id)) {
					return
				}
				edited = true
				n, err := peer.BatchNotificationRecords(t.Context(), ws, owner.ID, domain.NotificationBatchInput{Action: "markRead", IDs: []string{id}}, nil)
				if err != nil || n != 1 {
					t.Fatalf("batch matched %d: %v", n, err)
				}
				_, err = peer.UpdateNotificationRecord(t.Context(), ws, owner.ID, id, "notification.updated", nil, func(n *domain.Notification) {
					n.Favorite, n.ArchivedAt, n.SnoozedUntil = true, &now, &now
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			if resource == project {
				service := &server{store: f.probe}
				activity := domain.AgentActivity{ID: "inbox-reply", ActorID: app.UserID, Type: "response", Body: "Done"}
				service.notifyAgentReply(watch, task, activity)
				waitForCondition(t, func() bool { return !service.notificationEmailPending.Load() })
				reply, err := peer.NotificationRecord(t.Context(), ws, owner.ID, "notification_agent_"+task.ID+"_"+owner.ID)
				if err != nil || reply.ActivityID != activity.ID {
					t.Fatalf("saved reply activity %q: %v", reply.ActivityID, err)
				}
			} else {
				path := "/api/projects/" + project + "/updates/" + update + "/reactions"
				req := httptest.NewRequestWithContext(watch, http.MethodPost, f.host.URL+path, strings.NewReader(`{"emoji":"heart"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Workspace-Key", ws)
				for _, cookie := range f.admin.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, req)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "heart") {
					t.Fatalf("reaction returned %d: %s", w.Code, w.Body)
				}
			}
			got, err := peer.NotificationRecord(t.Context(), ws, owner.ID, id)
			if !edited || err != nil || got.ReadAt == nil || !got.Favorite || got.ArchivedAt == nil || got.SnoozedUntil == nil {
				t.Fatalf("competed=%t read=%v favorite=%t archived=%v snoozed=%v: %v", edited, got.ReadAt, got.Favorite, got.ArchivedAt, got.SnoozedUntil, err)
			}
		})
	}
}
