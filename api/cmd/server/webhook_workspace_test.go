package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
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

func TestWebhookDeliveryCompletionAfterRename(t *testing.T) {
	repo := selectedFixtureStore(t)
	ws := repo.Bootstrap().Workspace
	ctx := store.WithDeliveryWorkspace(t.Context(), ws.ID)
	now := time.Now().UTC()
	body, err := json.Marshal(map[string]string{"organizationId": ws.ID})
	if err != nil {
		t.Fatal(err)
	}
	d := domain.WebhookDelivery{ID: "rename-delivery", WorkspaceKey: ws.URLKey, WebhookID: "rename-hook", Kind: domain.WebhookDeliveryKindEvent, Payload: body, NextAttemptAt: &now}
	if ok, err := repo.EnqueueWebhookDelivery(ctx, d); err != nil || !ok {
		t.Fatal("enqueue", ok, err)
	}
	claim, ok, err := repo.ClaimWebhookDelivery(ctx, d.ID, now, time.Minute)
	if err != nil || !ok {
		t.Fatal("claim", ok, err)
	}
	outcome := store.WebhookDeliveryOutcome{Succeeded: true, ResponseStatus: 200, At: now}
	ws.URLKey = "renamed-delivery"
	if _, err := repo.UpdateWorkspace(workspaceFixtureContext(t.Context()), d.WorkspaceKey, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CompleteWebhookDeliveryAttempt(store.WithDeliveryWorkspace(ctx, "another-workspace"), claim, outcome); !errors.Is(err, store.ErrIssueVersion) {
		t.Fatalf("other workspace completion = %v", err)
	}
	if _, err := repo.CompleteWebhookDeliveryAttempt(ctx, claim, outcome); err != nil {
		t.Fatal("record success after rename", err)
	}
	if _, ok, err := repo.ClaimWebhookDelivery(ctx, d.ID, now.Add(time.Minute), time.Minute); err != nil || ok {
		t.Fatal("claim after success", ok, err)
	}
	saved, err := repo.WebhookDelivery(ctx, ws.URLKey, d.ID)
	if err != nil || saved.Status != domain.WebhookDeliverySucceeded || saved.Attempt != 1 || saved.ResponseStatus != 200 {
		t.Fatalf("saved status=%s attempt=%d response=%d err=%v", saved.Status, saved.Attempt, saved.ResponseStatus, err)
	}
}

func TestWebhookClaimFollowsWorkspaceRename(t *testing.T) {
	t.Run("before lookup", func(t *testing.T) { checkWebhookClaimRename(t, false) })
	t.Run("before team check", func(t *testing.T) { checkWebhookClaimRename(t, true) })
}

func checkWebhookClaimRename(t *testing.T, beforeTeamCheck bool) {
	repo := selectedFixtureStore(t)
	seed := repo.Bootstrap()
	ws := seed.Workspace
	ctx := t.Context()
	receiver := newWebhookReceiver(t, 200)
	hook := domain.Webhook{ID: "rename-hook", Enabled: true, URL: receiver.server.URL}
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.webhook", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks = []domain.Webhook{hook}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"organizationId": ws.ID})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	d := domain.WebhookDelivery{ID: "rename-claim", WorkspaceKey: ws.URLKey, WebhookID: hook.ID, Kind: domain.WebhookDeliveryKindEvent, Payload: body, PublicTeamIDs: []string{}, NextAttemptAt: &now}
	if beforeTeamCheck {
		d.PublicTeamIDs = []string{seed.Teams[0].ID}
	}
	if ok, err := repo.EnqueueWebhookDelivery(ctx, d); err != nil || !ok {
		t.Fatal("enqueue", ok, err)
	}
	claim, ok, err := repo.ClaimWebhookDelivery(ctx, d.ID, now, webhookDeliveryLease)
	if err != nil || !ok {
		t.Fatal("claim", ok, err)
	}
	s := &server{store: repo, authDisabled: true}
	rename := func() {
		ws.URLKey = "renamed-claim"
		if _, err := repo.UpdateWorkspace(workspaceFixtureContext(ctx), d.WorkspaceKey, ws); err != nil {
			t.Fatal(err)
		}
	}
	if beforeTeamCheck {
		observed := store.WithSQLStatementObserver(ctx, func(query string) {
			if ws.URLKey == d.WorkspaceKey && strings.Contains(query, "t.field='teams'") {
				rename()
			}
		})
		got, err := s.attemptWebhookDelivery(observed, claim, now)
		if ws.URLKey == d.WorkspaceKey || !errors.Is(err, store.ErrIssueVersion) || receiver.count() != 0 {
			t.Fatalf("workspace=%s status=%s sends=%d err=%v", ws.URLKey, got.Status, receiver.count(), err)
		}
		now = now.Add(webhookDeliveryLease)
		claim, ok, err = repo.ClaimWebhookDelivery(ctx, d.ID, now, webhookDeliveryLease)
		if err != nil || !ok || claim.Attempt != 0 {
			t.Fatal("reclaim", ok, claim.Attempt, err)
		}
	} else {
		rename()
	}
	got, err := s.attemptWebhookDelivery(ctx, claim, now)
	if err != nil || got.WorkspaceKey != ws.URLKey || got.Status != domain.WebhookDeliverySucceeded || receiver.count() != 1 {
		t.Fatalf("workspace=%s status=%s sends=%d err=%v", got.WorkspaceKey, got.Status, receiver.count(), err)
	}
	saved, err := repo.WebhookDelivery(ctx, ws.URLKey, d.ID)
	if err != nil || saved.Status != domain.WebhookDeliverySucceeded || saved.Attempt != 1 {
		t.Fatalf("saved status=%s attempt=%d err=%v", saved.Status, saved.Attempt, err)
	}
}
