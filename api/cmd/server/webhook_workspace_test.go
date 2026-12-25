package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestWebhookDeliveryWorkspaceIdentity(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	s := &server{store: repo, authDisabled: true}
	now := time.Now().UTC()
	since := now.Add(-webhookDisableAfter)
	hook := domain.Webhook{ID: "webhook_shared", Enabled: true, TeamRestriction: "all", URL: "", FailingSince: &since}
	set := func() {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.webhook", hook.ID, nil, func(data *domain.Bootstrap) error {
			data.Webhooks = []domain.Webhook{hook}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	set()
	payload := json.RawMessage(`{"organizationId":"earlier-workspace","id":"execution"}`)
	d := domain.WebhookDelivery{WorkspaceKey: ws, Kind: domain.WebhookDeliveryKindEvent, WebhookID: hook.ID, Payload: payload, PublicTeamIDs: []string{}, Status: domain.WebhookDeliveryFailed}
	var canceled bool
	_, err := s.sendWebhookAttempt(t.Context(), d, now, func(_ context.Context, delivery domain.WebhookDelivery, outcome store.WebhookDeliveryOutcome) (domain.WebhookDelivery, error) {
		canceled = outcome.Canceled
		return delivery, nil
	})
	if err != nil || !canceled {
		t.Errorf("canceled=%v err=%v", canceled, err)
	}
	hook.URL = "https://example.test/event"
	set()
	s.recordWebhookHealth(ws, hook, d, now)
	d.Status = domain.WebhookDeliverySucceeded
	s.recordWebhookHealth(ws, hook, d, now)
	var envelope flowWebhookEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	s.recordWebhookFailure(ws, hook, envelope, 503, "unavailable")
	if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	data, ok := repo.BootstrapFor(ws)
	if !ok || len(data.Webhooks) != 1 || !data.Webhooks[0].Enabled || data.Webhooks[0].FailingSince == nil || len(data.WebhookFailureEvents) != 0 {
		t.Fatal("a delivery result changed another workspace")
	}
}
