package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCycleWebhookDocumentAccess(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
		hook := domain.Webhook{ID: idgen.New("hook_"), Enabled: true, URL: "https://example.test", ResourceTypes: []string{"cycles"}, CreatorID: f.data.Viewer.ID, PayloadVersion: 2}
		resources := []domain.CycleResource{
			{ID: "runbook", Type: "link", Title: "Runbook", URL: "https://example.test/runbook"},
			{ID: "guide", Type: "document", DocumentID: "guide", Title: "Workspace guide", URL: "/document/guide"},
			{ID: "notes", Type: "document", DocumentID: "notes", Title: "Restricted notes", URL: "/document/private-notes"},
		}
		cycle := domain.Cycle{ID: "cycle_plan", Name: "Planning", TeamID: team, Resources: resources}
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_webhook", cycle.ID, nil, func(data *domain.Bootstrap) error {
			data.Webhooks = []domain.Webhook{hook}
			data.Documents = append(data.Documents, domain.Document{ID: "guide", SlugID: "guide", Title: "Workspace guide", Creator: f.data.Viewer,
				Permissions: []domain.DocumentPermission{{SubjectType: "workspace", SubjectID: f.data.Workspace.ID, Role: "viewer"}}},
				domain.Document{ID: "notes", SlugID: "private-notes", Title: "Restricted notes", Creator: domain.User{ID: "author"}, Restricted: true})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		event := domain.DomainEvent{ID: idgen.New("event_"), Type: "cycle.resource_created", AggregateID: cycle.ID}
		event.Snapshot, _ = json.Marshal(map[string]any{"entity": cycle})
		event.PreviousValues, _ = json.Marshal(map[string]any{"resources": resources})
		if err := f.service.dispatchWebhookEvent(t.Context(), &routedEvent{workspace: workspace, event: event}); err != nil {
			t.Fatal(err)
		}
		delivery, err := f.repository.WebhookDelivery(t.Context(), workspace, webhookDeliveryID(hook.ID, event.ID))
		if err != nil {
			t.Fatal(err)
		}
		check := func(name string, raw []byte) {
			t.Helper()
			if bytes.Contains(raw, []byte("Restricted notes")) || bytes.Contains(raw, []byte("private-notes")) || !bytes.Contains(raw, []byte("Runbook")) || !bytes.Contains(raw, []byte("Workspace guide")) {
				t.Errorf("%s should keep the link and workspace document", name)
			}
		}
		check("queued", delivery.Payload)
		for _, version := range []int{1, 2} {
			hook.PayloadVersion = version
			delivery.Payload, err = webhookEnvelopeBody(hook, f.data.Workspace.ID, webhookEvent{resource: "cycles", legacy: "cycles", action: "update", eventType: event.Type, payload: json.RawMessage(`{"type":"document","documentId":"notes","title":"Restricted notes","url":"/document/private-notes"}`), data: event.PreviousValues, previous: event.PreviousValues, updated: event.PreviousValues})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.service.projectWebhookDelivery(t.Context(), &delivery); err != nil {
				t.Fatal(err)
			}
			check("redelivery", delivery.Payload)
		}
	})
}
