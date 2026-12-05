package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type mutationScriptResult struct {
	events   []string
	webhooks []string
	state    map[string]string
	cleaned  bool
}

func TestMutationFastPathsGolden(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newTestHandler(t, service)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	var realtime []domain.RealtimeEvent
	var webhooks []domain.DomainEvent
	repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		realtime = append(realtime, event)
	})
	repository.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		webhooks = append(webhooks, event)
	})
	call := func(method, path string, input any, want int) map[string]any {
		t.Helper()
		value := requestJSON[any](t, handler, method, path, input, want)
		object, _ := value.(map[string]any)
		return object
	}
	id := func(value map[string]any) string { text, _ := value["id"].(string); return text }
	fixture := repository.Bootstrap()
	head, err := repository.WorkspaceChangeHead(t.Context(), fixture.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	team, project, user := fixture.Teams[0], fixture.Projects[0], fixture.Users[0]
	doneState := ""
	for _, state := range requestJSON[[]domain.WorkflowState](t, handler, http.MethodGet, "/api/teams/"+team.ID+"/states", nil, http.StatusOK) {
		if state.Type == "completed" && doneState == "" {
			doneState = state.ID
		}
	}
	// An event-triggered loop makes every mutation compute webhook previous values.
	call(http.MethodPost, "/api/loops", map[string]any{"name": "Watcher", "status": "published", "triggerType": "issue", "triggerConfig": map[string]any{"event": "created"}, "instructions": "Watch"}, http.StatusCreated)
	// Pending update reminders that posting an update, and later turning
	// reminders off, must archive.
	seedReminder := func(id, kind string) {
		t.Helper()
		if err := repository.MutateWorkspace(workspaceFixtureContext(context.Background()), fixture.Workspace.URLKey, "test.reminder_seeded", project.ID, nil, func(data *domain.Bootstrap) error {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: user.ID, Type: kind, SourceType: "project", SourceID: project.ID, ProjectID: project.ID, Actor: user, Category: "reminders", GroupKey: id, OccurrenceCount: 1, LatestActorIDs: []string{user.ID}, CreatedAt: now, UpdatedAt: now})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedReminder("notification_reminder_seed", "projectUpdateReminder")
	call(http.MethodPatch, "/api/teams/"+team.ID+"/settings", map[string]any{"releaseAutomations": []map[string]any{{"id": "rule_done", "name": "Done", "trigger": "*", "action": doneState, "enabled": true}}}, http.StatusOK)

	projectPath := "/api/projects/" + project.ID
	call(http.MethodPatch, "/api/account/settings", map[string]any{"fontSize": "small", "homeView": "inbox"}, http.StatusOK)
	call(http.MethodPatch, "/api/account/settings", map[string]any{"fontSize": "large"}, http.StatusOK)
	call(http.MethodPatch, projectPath, map[string]any{"icon": "Rocket", "color": "#4ea7fc"}, http.StatusOK)
	milestone := call(http.MethodPost, projectPath+"/milestones", map[string]any{"name": "Beta"}, http.StatusCreated)
	issue := call(http.MethodPost, "/api/issues", map[string]any{"title": "Scoped", "teamId": team.ID, "projectId": project.ID, "projectMilestoneId": id(milestone)}, http.StatusCreated)
	other := call(http.MethodPost, "/api/issues", map[string]any{"title": "Other", "teamId": team.ID}, http.StatusCreated)
	call(http.MethodDelete, projectPath+"/milestones/"+id(milestone), nil, http.StatusNoContent)
	update := call(http.MethodPost, projectPath+"/updates", map[string]any{"body": "On track", "health": "onTrack"}, http.StatusCreated)
	if stored, _ := repository.BootstrapFor(fixture.Workspace.URLKey); !slices.ContainsFunc(stored.Notifications, func(item domain.Notification) bool {
		return item.ID == "notification_reminder_seed" && item.ArchivedAt != nil
	}) {
		t.Fatal("posting a project update did not archive the pending reminder")
	}
	call(http.MethodPatch, projectPath+"/updates/"+id(update), map[string]any{"body": "On track (edited)"}, http.StatusOK)
	call(http.MethodPost, projectPath+"/updates/"+id(update)+"/comments", map[string]any{"body": "Nice"}, http.StatusCreated)
	call(http.MethodPost, projectPath+"/updates/"+id(update)+"/reactions", map[string]any{"emoji": "👍"}, http.StatusOK)
	comment := call(http.MethodPost, projectPath+"/comments", map[string]any{"body": "Looks good"}, http.StatusCreated)
	call(http.MethodPatch, projectPath+"/comments/"+id(comment), map[string]any{"body": "Looks great"}, http.StatusOK)
	call(http.MethodPost, projectPath+"/comments/"+id(comment)+"/reactions", map[string]any{"emoji": "🎉"}, http.StatusOK)
	seedReminder("notification_due_reminder_seed", "projectUpdateDueReminder")
	call(http.MethodPatch, projectPath, map[string]any{"updateSchedule": map[string]any{"mode": "never", "frequencyDays": 7, "weekday": 1, "hour": 9, "timezone": "UTC"}}, http.StatusOK)
	document := call(http.MethodPost, "/api/documents", map[string]any{"title": "Spec", "issueId": id(issue)}, http.StatusCreated)
	call(http.MethodPatch, "/api/documents/"+id(document), map[string]any{"content": "Hello", "issueId": id(other)}, http.StatusOK)
	requestJSON[any](t, handler, http.MethodPatch, "/api/documents/"+id(document), map[string]any{"issueId": "issue_missing"}, http.StatusBadRequest)
	if len(fixture.Cycles) > 0 {
		call(http.MethodPatch, "/api/cycles/"+fixture.Cycles[0].ID, map[string]any{"description": "Focus"}, http.StatusOK)
	}
	initiative := call(http.MethodPost, "/api/initiatives", map[string]any{"name": "North star"}, http.StatusCreated)
	call(http.MethodPatch, "/api/initiatives/"+id(initiative), map[string]any{"summary": "Ship", "projectIds": []string{project.ID}}, http.StatusOK)

	pipeline := call(http.MethodPost, "/api/release-pipelines", map[string]any{"name": "Production"}, http.StatusCreated)
	release := call(http.MethodPost, "/api/releases", map[string]any{"name": "1.0", "pipelineId": id(pipeline), "issueIds": []string{id(issue)}}, http.StatusCreated)
	releasePath := "/api/releases/" + id(release)
	call(http.MethodPatch, releasePath, map[string]any{"name": "1.0.0", "targetDate": "2026-12-15"}, http.StatusOK)
	call(http.MethodPatch, releasePath, map[string]any{"issueIds": []string{id(issue), id(other)}}, http.StatusOK)
	requestJSON[any](t, handler, http.MethodPatch, releasePath, map[string]any{"issueIds": []string{"issue_missing"}}, http.StatusBadRequest)
	call(http.MethodPatch, releasePath, map[string]any{"stage": "In Progress"}, http.StatusOK)
	call(http.MethodPost, releasePath+"/notes", map[string]any{"title": "Notes", "body": "Body"}, http.StatusCreated)
	pinCreatedIssueAges(t, repository, fixture.Workspace.URLKey, false, id(issue), id(other))
	call(http.MethodPatch, releasePath, map[string]any{"stage": "Released"}, http.StatusOK)
	second := call(http.MethodPost, "/api/releases", map[string]any{"name": "1.1", "pipelineId": id(pipeline)}, http.StatusCreated)
	call(http.MethodDelete, "/api/releases/"+id(second), nil, http.StatusNoContent)

	moved := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+id(issue), nil, http.StatusOK)
	if moved.State.ID != doneState || moved.ProjectMilestoneID != nil {
		t.Fatal("release automation or milestone deletion did not update the issue")
	}
	reopened, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, ok := reopened.BootstrapFor(fixture.Workspace.URLKey)
	if !ok {
		t.Fatal("workspace missing")
	}
	row, err := reopened.IssueRecord(t.Context(), fixture.Workspace.URLKey, id(issue))
	if err != nil || row.State.ID != doneState || row.ProjectMilestoneID != nil || row.Title != "Scoped" {
		t.Fatal("release automation and milestone deletion did not persist", err)
	}
	if settings := stored.UserSettings[user.ID]; settings.FontSize != "large" || settings.HomeView != "inbox" {
		t.Fatal("account settings patches did not preserve both values", settings)
	}
	if p := projectFromStore(t, reopened, project.ID); p.Icon != "Rocket" || p.Color != "#4ea7fc" || p.UpdateSchedule == nil || p.UpdateSchedule.Mode != "never" {
		t.Fatal("project edits did not persist")
	}
	if updates := stored.ProjectUpdates[project.ID]; len(updates) != 1 || updates[0].ID != id(update) || updates[0].Body != "On track (edited)" {
		t.Fatal("project update postimage differs", updates)
	}
	if !slices.ContainsFunc(stored.Documents, func(d domain.Document) bool {
		return d.ID == id(document) && d.IssueID == id(other) && d.Content == "Hello"
	}) ||
		!slices.ContainsFunc(stored.Initiatives, func(i domain.Initiative) bool {
			return i.ID == id(initiative) && i.Summary == "Ship" && slices.Equal(i.ProjectIDs, []string{project.ID})
		}) {
		t.Fatal("document or initiative did not retain its committed links")
	}
	if !slices.ContainsFunc(stored.Releases, func(r domain.Release) bool {
		return r.ID == id(release) && r.Name == "1.0.0" && slices.Equal(r.IssueIDs, []string{id(issue), id(other)})
	}) || slices.ContainsFunc(stored.Releases, func(r domain.Release) bool { return r.ID == id(second) }) {
		t.Fatal("release edits or deletion did not persist")
	}
	archived := 0
	for _, notification := range stored.Notifications {
		if strings.HasPrefix(notification.ID, "notification_") && strings.HasSuffix(notification.ID, "reminder_seed") && notification.ArchivedAt != nil {
			archived++
		}
	}
	if archived != 2 {
		t.Fatalf("archived %d seeded reminders, want 2", archived)
	}
	changes, err := reopened.WorkspaceChanges(t.Context(), fixture.Workspace.ID, head, 100)
	if err != nil || changes.HasMore || changes.ResyncRequired {
		t.Fatal("could not replay mutation script", err)
	}
	var webhookTypes, realtimeTypes []string
	for _, event := range webhooks {
		webhookTypes = append(webhookTypes, event.Type)
	}
	for _, event := range realtime {
		realtimeTypes = append(realtimeTypes, event.Type)
	}
	wantWebhooks := strings.Fields(`
		loop.created test.reminder_seeded team.settings_updated user_settings.updated user_settings.updated
		project.updated project.milestone_created issue.created issue.created project.milestone_deleted
		project.update_created project.update_updated project.update_commented project.update_reaction_toggled
		project.commented project.comment_updated project.comment_reaction_toggled test.reminder_seeded
		project.updated document.created document.updated cycle.updated initiative.created initiative.updated
		release_pipeline.created release.created release.updated release.updated release.updated release.note_created
		test.issue_ages release.updated release.created release.deleted`)
	wantRealtime := slices.Insert(slices.Clone(wantWebhooks), 1, "notification.created")
	wantRealtime = slices.Insert(wantRealtime, 18, "notification.created")
	if !slices.Equal(webhookTypes, wantWebhooks) || !slices.Equal(realtimeTypes, wantRealtime) {
		t.Fatalf("publication order changed: hooks=%v realtime=%v", webhookTypes, realtimeTypes)
	}
	if len(changes.Records) != len(webhooks) {
		t.Fatalf("replayed %d changes for %d webhooks", len(changes.Records), len(webhooks))
	}
	for i, change := range changes.Records {
		event := webhooks[i]
		if change.Seq != head+int64(i)+1 || change.Event.ID != event.ID || change.Event.Type != event.Type || change.Event.AggregateID != event.AggregateID ||
			!reflect.DeepEqual(change.Event.Payload, event.Payload) {
			t.Fatalf("replay event %d differs from published event %s", i, event.Type)
		}
		rows, err := reopened.Events(t.Context(), event.AggregateID)
		if err != nil || !slices.ContainsFunc(rows, func(row domain.DomainEvent) bool {
			return row.ID == event.ID && reflect.DeepEqual(row.PreviousValues, event.PreviousValues)
		}) {
			t.Fatalf("SQL event %d lost webhook previous values: %v", i, err)
		}
	}
}

var (
	mutationTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
	// The time part of a generated id and its random tail (idgen stamps).
	mutationNanoID = regexp.MustCompile(`\d{12,}(?:_[0-9a-z]{10})?`)
)

// normalizeMutationJSON removes values that legitimately differ between two
// runs (clock readings and nanosecond ids). Realtime payloads also drop
// denormalized issue counts, which are recomputed on every read.
func normalizeMutationJSON(raw []byte, dropCounts bool) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	var walk func(any, string) any
	walk = func(value any, key string) any {
		switch typed := value.(type) {
		case map[string]any:
			result := map[string]any{}
			for field, item := range typed {
				// Weekly progress histories are refreshed by issue writes
				// and workspace reloads; project.updated has always skipped
				// them on its metadata-only path.
				if field == "slugId" || strings.HasSuffix(field, "History") || dropCounts && field == "issueCount" {
					continue
				}
				result[mutationNanoID.ReplaceAllString(field, "<n>")] = walk(item, field)
			}
			return result
		case []any:
			items := make([]any, len(typed))
			for index, item := range typed {
				items[index] = walk(item, key)
			}
			if key == "notifications" || key == "notificationDeliveries" || key == "auditLog" {
				sort.Slice(items, func(i, j int) bool { return fmt.Sprint(items[i]) < fmt.Sprint(items[j]) })
			}
			return items
		case string:
			if mutationTimestamp.MatchString(typed) {
				return "<time>"
			}
			return mutationNanoID.ReplaceAllString(typed, "<n>")
		}
		return value
	}
	encoded, _ := json.Marshal(walk(value, ""))
	return strings.TrimSpace(string(encoded))
}

// A delivery sweep can keep finding an overdue project whose lead has the
// inbox disabled. Only the first sweep should write and publish.
func TestScheduleMaintenanceSkipsNoOpWrites(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	maintained := 0
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newTestHandler(t, service)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "schedules.maintained" {
			maintained++
		}
	})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	project := bootstrap.Projects[0]
	now := time.Now().UTC().Truncate(time.Minute)
	requestJSON[map[string]any](t, handler, http.MethodPut, "/api/project-update-settings", map[string]any{"cadenceDays": 1}, http.StatusOK)
	if err := repository.MutateWorkspace(workspaceFixtureContext(context.Background()), bootstrap.Workspace.URLKey, "test.project_aged", project.ID, nil, func(data *domain.Bootstrap) error {
		for index := range data.Projects {
			if data.Projects[index].ID == project.ID {
				data.Projects[index].CreatedAt = now.Add(-72 * time.Hour)
				data.Projects[index].Health = "onTrack"
			}
		}
		delete(data.ProjectUpdates, project.ID)
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		for _, user := range data.Users {
			preferences := data.NotificationPreferences[user.ID]
			preferences.UserID = user.ID
			preferences.Inbox.Enabled = false
			data.NotificationPreferences[user.ID] = preferences
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if maintained != 0 {
		t.Fatal("bootstrap triggered schedule maintenance")
	}
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	if err := service.processDueDeliveries(ctx, now); err != nil {
		t.Fatal(err)
	}
	if maintained != 1 {
		t.Fatalf("first maintenance published %d events, want 1 (health %q)", maintained, projectFromStore(t, repository, project.ID).Health)
	}
	stored := projectFromStore(t, repository, project.ID)
	if stored.Health != "noUpdate" {
		t.Fatalf("overdue project health = %q", stored.Health)
	}
	for minute := 1; minute <= 3; minute++ {
		if err := service.processDueDeliveries(ctx, now.Add(time.Duration(minute)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if maintained != 1 {
		t.Fatalf("no-op maintenance kept publishing: %d events", maintained)
	}
}

// Personal settings writes rewrite only the actor's settings record; they
// must survive a restart like any other workspace write.
func TestUserSettingsRecordWritePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	events := 0
	repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "user_settings.updated" {
			events++
		}
	})
	updated := requestJSON[domain.UserSettings](t, handler, http.MethodPatch, "/api/account/settings", map[string]any{"fontSize": "large", "homeView": "inbox"}, http.StatusOK)
	if updated.FontSize != "large" || updated.HomeView != "inbox" || events != 1 {
		t.Fatalf("settings = %+v, events = %d", updated, events)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	repository, err = store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	data, _ := repository.WorkspaceMetadata("test-workspace")
	if settings := data.UserSettings[updated.UserID]; settings.FontSize != "large" || settings.HomeView != "inbox" {
		t.Fatalf("settings after restart = %+v", settings)
	}
}
