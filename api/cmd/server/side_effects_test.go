package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestScaleDocumentSideEffectsGolden(t *testing.T) {
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	db := newScaleDatabase(t)
	handler := db.handler(t, true)
	initial, _ := db.repo.BootstrapFor(db.key)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "p17.fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "p17-webhook", Name: "P17", URL: "https://example.test/p17", Enabled: true, ResourceTypes: []string{"Document"}})
		preferences := defaultPreferences(db.users[1].ID)
		preferences.Email.Enabled, preferences.Desktop.Enabled = true, true
		data.NotificationPreferences[db.users[1].ID] = preferences
		data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "p17-push", UserID: db.users[1].ID, Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var events []domain.RealtimeEvent
	var webhooks []domain.DomainEvent
	db.repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
	db.repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { webhooks = append(webhooks, event) })
	project := requestJSON[domain.Project](t, handler, "POST", "/api/projects", map[string]any{"name": "P17 side effects", "teamIds": []string{initial.Teams[0].ID}}, http.StatusCreated)
	document := requestJSON[domain.Document](t, handler, "POST", "/api/documents", map[string]any{"title": "P17 source", "content": "Original P17 text", "projectIds": []string{project.ID}, "subscriberIds": []string{db.users[1].ID}}, http.StatusCreated)
	requestJSON[any](t, handler, "PUT", "/api/favorites/document/"+document.ID, nil, http.StatusOK)
	requestJSON[any](t, handler, "PUT", "/api/subscriptions/document/"+document.ID, nil, http.StatusOK)
	root := requestJSON[domain.Comment](t, handler, "POST", "/api/documents/"+document.ID+"/comments", map[string]any{"body": "P17 root"}, http.StatusCreated)
	reply := requestJSON[domain.Comment](t, handler, "POST", "/api/documents/"+document.ID+"/comments", map[string]any{"body": "P17 reply", "parentId": root.ID}, http.StatusCreated)
	requestJSON[domain.Comment](t, handler, "POST", "/api/documents/"+document.ID+"/comments/"+root.ID+"/reactions", map[string]string{"emoji": "+1"}, http.StatusOK)
	requestJSON[domain.ThreadSubscription](t, handler, "PUT", "/api/documents/"+document.ID+"/comments/"+root.ID+"/subscription", map[string]string{"state": "subscribed"}, http.StatusOK)
	saved := requestJSON[domain.Document](t, handler, "PATCH", "/api/documents/"+document.ID, map[string]any{"title": "P17 edited", "content": "Edited P17 text"}, http.StatusOK)
	requestJSON[[]domain.DocumentPermission](t, handler, "PUT", "/api/documents/"+document.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "workspace", "role": "editor"}, {"subjectType": "user", "subjectId": db.users[1].ID, "role": "owner"}}}, http.StatusOK)
	requestJSON[any](t, handler, "DELETE", "/api/documents/"+document.ID, nil, http.StatusNoContent)
	data, _ := db.repo.WorkspaceMetadata(db.key)
	entry := slices.IndexFunc(data.Trash, func(item domain.TrashEntry) bool { return item.ResourceID == document.ID })
	if entry < 0 {
		t.Fatal("document was not trashed")
	}
	trashID := data.Trash[entry].ID
	requestJSON[domain.Document](t, handler, "POST", "/api/trash/"+trashID+"/restore", nil, http.StatusOK)
	data, _ = db.repo.BootstrapFor(db.key)

	var documentEvents []string
	for _, event := range events {
		if event.AggregateID == document.ID {
			documentEvents = append(documentEvents, event.Type)
		}
	}
	var documentWrites []string
	for _, kind := range documentEvents {
		switch kind {
		case "document.created", "document.updated", "document.comment_created", "document.comment_reaction_toggled", "document.comment_thread_subscription", "document.deleted":
			documentWrites = append(documentWrites, kind)
		}
	}
	if want := []string{"document.created", "document.comment_created", "document.comment_created", "document.comment_reaction_toggled", "document.comment_thread_subscription", "document.updated", "document.deleted"}; !slices.Equal(documentWrites, want) {
		t.Fatalf("document realtime writes %v, want %v", documentWrites, want)
	}
	updates := 0
	for _, event := range webhooks {
		if event.AggregateID != document.ID || event.Type != "document.updated" {
			continue
		}
		updates++
		if !json.Valid(event.PreviousValues) || len(event.PreviousValues) <= 2 || event.ActorID != db.users[0].ID {
			t.Fatal("edit webhook lost its previous values or author")
		}
	}
	if updates != 1 || !slices.ContainsFunc(events, func(event domain.RealtimeEvent) bool {
		return event.Type == "trash.restored" && event.AggregateID == trashID
	}) {
		t.Fatalf("missing edit webhook or restore event: edits=%d", updates)
	}
	if !slices.ContainsFunc(data.Notifications, func(item domain.Notification) bool {
		return item.RecipientID == db.users[1].ID && item.SourceID == document.ID
	}) || !slices.ContainsFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool {
		return item.RecipientID == db.users[1].ID && item.Channel == "push"
	}) {
		t.Fatal("document edit lost notification or push delivery intents")
	}
	persisted := mustDocument(t, db.repo, db.key, document.ID)
	if persisted.ID != document.ID || persisted.Title != saved.Title || persisted.Content != saved.Content || persisted.Version <= saved.Version || len(persisted.Revisions) != len(saved.Revisions) {
		t.Fatal("restored document differs from the saved record")
	}
	if !slices.ContainsFunc(data.Comments[document.ID], func(comment domain.Comment) bool {
		return comment.ID == reply.ID && comment.ParentID != nil && *comment.ParentID == root.ID && comment.User.ID == db.users[0].ID
	}) {
		t.Fatal("restored reply lost its parent or author")
	}
}
