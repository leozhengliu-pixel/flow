package main

import (
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCycleWebhookRetriesDocumentRead(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace := f.data.Workspace.URLKey
		hook := domain.Webhook{ID: idgen.New("hook_"), Enabled: true, URL: "https://example.test", ResourceTypes: []string{"cycles"}, CreatorID: f.data.Viewer.ID, PayloadVersion: 2}
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_hook", "", nil, func(data *domain.Bootstrap) error {
			data.Webhooks = []domain.Webhook{hook}
			data.Documents = append(data.Documents, domain.Document{ID: "guide", Title: "Guide", Creator: f.data.Viewer})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cycle := domain.Cycle{ID: "cycle_plan", TeamID: f.data.Teams[0].ID, Resources: []domain.CycleResource{{ID: "guide", Type: "document", DocumentID: "guide", Title: "Guide"}}}
		event := domain.DomainEvent{ID: idgen.New("event_"), Type: "cycle.resource_created", AggregateID: cycle.ID}
		event.Snapshot, _ = json.Marshal(map[string]any{"entity": cycle})
		e := &routedEvent{workspace: workspace, event: event}
		var release func()
		observed := store.WithSQLStatementObserver(t.Context(), func(string) {
			if release == nil && calledFrom(".WebhookTeamsArePublic") {
				var err error
				release, err = f.repository.HoldMetadataReadWorkForTesting(f.repository.MetadataWorkReadRoomForTesting())
				if err != nil {
					t.Fatal(err)
				}
			}
		})
		ctx, _ := f.repository.WithMetadataReadDemand(observed)
		err := f.service.routeEvent(ctx, e, false)
		if release == nil {
			t.Fatalf("no team check: %v", err)
		}
		release()
		// Assignment notifications are done, the webhooks are not.
		if !store.MetadataWorkContended(err) || e.step != 1 {
			t.Fatalf("routing error=%v step=%d", err, e.step)
		}
		if !f.service.waitForRoom(e) {
			t.Fatal("event not queued")
		}
		if err := f.service.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		page, err := f.repository.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID, Limit: 10})
		if err != nil || len(page.Items) != 1 || page.Items[0].EventID != event.ID {
			t.Fatalf("deliveries=%d err=%v", len(page.Items), err)
		}
	})
}
