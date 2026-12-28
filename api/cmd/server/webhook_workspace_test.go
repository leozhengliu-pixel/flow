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

func TestApplicationWebhookRevocationCommit(t *testing.T) {
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	workspace := repo.DefaultWorkspaceKey()
	hook := domain.Webhook{ID: "retired-hook", ManagedBy: "application", ApplicationClientID: "flow_client_retired", URL: "https://example.test/retired", Enabled: true, CreatedAt: time.Now().UTC()}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.webhook", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, hook)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registry := &applicationWebhookRegistry{}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, "INSERT INTO webhook_deliveries") {
			stop()
		}
	})
	err := s.reconcileApplicationWebhooksWith(ctx, workspace, registry)
	if ctx.Err() == nil {
		t.Fatal("revocation insert was not attempted")
	}
	if _, readErr := repo.WebhookForDelivery(t.Context(), workspace, hook.ID); readErr != nil || err == nil {
		t.Fatalf("refused insert must preserve hook: read=%v save=%v", readErr, err)
	}
	check := func(want int) {
		t.Helper()
		page, err := repo.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID})
		if err != nil || len(page.Items) != want {
			t.Fatalf("revocations=%d want=%d err=%v", len(page.Items), want, err)
		}
		if want == 1 {
			d := page.Items[0]
			if d.Kind != domain.WebhookDeliveryKindLifecycle || d.Action != "revoked" || d.Status != domain.WebhookDeliveryPending || d.URL != hook.URL || d.MaxAttempts != webhookMaxAttempts() {
				t.Fatal("unexpected pending revocation")
			}
		}
	}
	check(0)
	published := false
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "webhook.updated" {
			published = true
			check(1)
		}
	})
	for range 2 {
		if err := s.reconcileApplicationWebhooksWith(t.Context(), workspace, registry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.WebhookForDelivery(t.Context(), workspace, hook.ID); !errors.Is(err, sql.ErrNoRows) || !published {
		t.Fatalf("hook after committed revocation: read=%v published=%t", err, published)
	}
	check(1)
}

func TestApplicationWebhookReplacementDuringRevocation(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	_, data := realtimeScaleOwnedWorkspace(t, repo)
	workspace := data.Workspace.URLKey
	s := &server{store: repo, authDisabled: true}
	registry := &applicationWebhookRegistry{}
	receiver := newWebhookReceiver(t, 200)
	client := "flow_client_retired"
	hook := domain.Webhook{ID: managedWebhookID(workspace, client), ManagedBy: "application", ApplicationClientID: client, URL: receiver.server.URL, Enabled: true, CreatedAt: time.Now().UTC()}
	install := func(h domain.Webhook) {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.webhook", h.ID, nil, func(next *domain.Bootstrap) error {
			next.Webhooks = append(next.Webhooks, h)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	install(hook)
	peer := &server{store: openScaleServerTestStore(t, config), authDisabled: true}
	if err := s.reconcileApplicationWebhooksWith(t.Context(), workspace, registry); err != nil {
		t.Fatal(err)
	}
	deliver := func(h domain.Webhook, want int) {
		t.Helper()
		id := webhookDeliveryID(h.ID, "revoked:"+h.CreatedAt.String())
		d, ok := s.runWebhookDelivery(t.Context(), id, time.Now().UTC())
		if !ok || d.Action != "revoked" || d.Status != domain.WebhookDeliverySucceeded || receiver.count() != want {
			t.Fatalf("revocation %d claimed=%t status=%s received=%d", want, ok, d.Status, receiver.count())
		}
	}
	deliver(hook, 1)

	// The peer read the original hook. Install its successor before the peer writes.
	replacement := hook
	replacement.CreatedAt = hook.CreatedAt.Add(time.Second)
	replaced := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if !replaced && strings.Contains(query, "FROM application_installations WHERE") {
			replaced = true
			install(replacement)
		}
	})
	err := peer.reconcileApplicationWebhooksWith(ctx, workspace, registry)
	current, readErr := repo.WebhookForDelivery(t.Context(), workspace, hook.ID)
	if !replaced || readErr != nil || !current.CreatedAt.Equal(replacement.CreatedAt) || !errors.Is(err, store.ErrResourceAccessChanged) {
		t.Fatalf("replacement=%t read=%v created=%v stale save=%v", replaced, readErr, current.CreatedAt, err)
	}
	t.Run("lost commit reply", func(t *testing.T) {
		repo.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
		if err := s.reconcileApplicationWebhooksWith(t.Context(), workspace, registry); !store.MayHaveCommitted(err) {
			t.Fatalf("expected an uncertain revocation, got %v", err)
		}
	})
	deliver(replacement, 2)
	if err := peer.reconcileApplicationWebhooksWith(t.Context(), workspace, registry); err != nil {
		t.Fatal(err)
	}
	page, err := repo.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("deliveries=%d err=%v", len(page.Items), err)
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

func TestApplicationWebhookRevocationQueue(t *testing.T) {
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	ws := repo.Bootstrap().Workspace
	client := "flow_client_retired"
	hook := domain.Webhook{ID: managedWebhookID(ws.URLKey, client), ManagedBy: "application", ApplicationClientID: client, URL: "https://example.test/events", Enabled: true, CreatedAt: time.Now().UTC()}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.webhook", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, hook)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	enqueue := func(event string) {
		t.Helper()
		payload, err := json.Marshal(map[string]string{"organizationId": ws.ID, "eventId": event})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.EnqueueWebhookDelivery(t.Context(), domain.WebhookDelivery{
			ID: webhookDeliveryID(hook.ID, event), EventID: event, EventType: "Issue", Kind: domain.WebhookDeliveryKindEvent,
			WebhookID: hook.ID, WorkspaceKey: ws.URLKey, URL: hook.URL, Payload: payload,
		}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	enqueue("old")
	// Publication follows commit. A new installation uses the same hook ID.
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "webhook.updated" {
			enqueue("replacement")
		}
	})
	if err := s.reconcileApplicationWebhooksWith(t.Context(), ws.URLKey, &applicationWebhookRegistry{}); err != nil {
		t.Fatal(err)
	}
	for event, want := range map[string]string{"old": domain.WebhookDeliveryCanceled, "replacement": domain.WebhookDeliveryPending} {
		d, err := repo.WebhookDelivery(t.Context(), ws.URLKey, webhookDeliveryID(hook.ID, event))
		if err != nil || d.Status != want {
			t.Fatalf("%s delivery status=%s want=%s err=%v", event, d.Status, want, err)
		}
	}
}

func TestApplicationWebhookMissingHome(t *testing.T) {
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	data := repo.Bootstrap()
	ws := data.Workspace.URLKey
	home, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), data.Viewer), "Hook home", "hook-home", "us")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	app := domain.OAuthApplication{ID: "app_home", ClientID: "flow_client_home", Name: "Home", WebhookEnabled: true, WebhookURL: "https://example.test/new", WebhookResourceTypes: []string{"Issue"}, CreatedAt: now, UpdatedAt: now}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), home.Workspace.URLKey, "test.app", app.ID, nil, func(next *domain.Bootstrap) error {
		next.OAuthApplications = append(next.OAuthApplications, app)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hook := domain.Webhook{ID: "original", ManagedBy: "application", ApplicationClientID: app.ClientID, URL: "https://example.test/old", Enabled: true, CreatedAt: now}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.hook", hook.ID, nil, func(next *domain.Bootstrap) error {
		next.Webhooks = append(next.Webhooks, hook)
		next.OAuthAuthorizations = append(next.OAuthAuthorizations, domain.OAuthAuthorization{ID: "grant_home", ClientID: app.ClientID, UserID: data.Viewer.ID, CreatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	var writes int
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "webhook.updated" {
			writes++
		}
	})
	for i, index := range []*store.SQLiteStore{view, view, repo, repo} {
		registry, err := (&server{store: index}).applicationWebhookClients(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		if i == 0 {
			ctx = refusedHookRead(t, "ConfirmWebhookClientRemoval")
		}
		err = s.reconcileApplicationWebhooksWith(ctx, ws, registry)
		registry.close()
		got, readErr := repo.WebhookForDelivery(t.Context(), ws, hook.ID)
		if i < 2 {
			want := store.ErrResourceAccessChanged
			if i == 0 {
				want = context.DeadlineExceeded
			}
			if !errors.Is(err, want) || readErr != nil || got.URL != hook.URL || writes != 0 {
				t.Fatalf("incomplete index: reconcile=%v read=%v writes=%d", err, readErr, writes)
			}
		} else if err != nil || readErr != nil || got.URL != app.WebhookURL || writes != 1 {
			t.Fatalf("recovered index: reconcile=%v read=%v writes=%d", err, readErr, writes)
		}
	}
}
