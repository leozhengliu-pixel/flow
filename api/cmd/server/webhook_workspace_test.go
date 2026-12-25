package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

func TestDeliveryWorkspaceChat(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	id := "chat-" + ws
	record := domain.ChatIntegrationRecord{WorkspaceKey: ws, Provider: chatPersonalProviders()[0], ConnectionID: id, TenantKey: id, AppID: id, Connected: true}
	if err := repo.PutChatIntegration(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.DeleteChatIntegration(context.Background(), ws, id); err != nil {
			t.Error(err)
		}
	})
	identity := domain.ChatIdentity{UserID: f.data.Viewer.ID, OpenID: id, TenantKey: id}
	if err := repo.PutChatIdentity(t.Context(), ws, id, identity); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"previous-workspace", f.data.Workspace.ID} {
		ctx := store.WithDeliveryWorkspace(t.Context(), owner)
		match := owner == f.data.Workspace.ID
		check := func(err error) {
			t.Helper()
			if match && err != nil || !match && !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("match=%v: %v", match, err)
			}
		}
		_, err := repo.ChatIntegration(ctx, ws, record.Provider)
		check(err)
		_, err = repo.ChatIntegrationByID(ctx, record.Provider, id)
		check(err)
		_, err = repo.ChatIdentityForUser(ctx, ws, id, identity.UserID)
		check(err)
		queued, err := repo.EnqueueChatJob(ctx, domain.ChatJob{ID: id, WorkspaceKey: ws, ConnectionID: id, Kind: chatPersonalJobKind, DedupKey: id, Payload: json.RawMessage("{}")})
		if err != nil || queued != match {
			t.Errorf("match=%v queued=%v err=%v", match, queued, err)
		}
	}
}
