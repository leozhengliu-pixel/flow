package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Each case starts with an existing managed hook due for a URL change.
func pendingApplicationHook(t *testing.T, installed bool) (store.DatabaseConfig, *store.SQLiteStore, domain.Bootstrap, domain.Webhook) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	owner, data := realtimeScaleOwnedWorkspace(t, repo)
	ws, client := data.Workspace.URLKey, idgen.New("batch-client-")
	app := domain.OAuthApplication{ID: "app-" + client, ClientID: client, CreatorID: owner.ID, Name: client,
		WebhookEnabled: true, WebhookURL: "https://example.test/current", WebhookResourceTypes: []string{"Issue"}}
	hook := domain.Webhook{ID: managedWebhookID(ws, client), ApplicationID: app.ID, ApplicationClientID: client,
		Name: client, URL: "https://example.test/previous", ManagedBy: "application", Enabled: true, TeamRestriction: "selected",
		TeamIDs: []string{data.Teams[0].ID}, ResourceTypes: []string{"issues"}, CreatedAt: data.Workspace.CreatedAt}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.hook", "", nil, func(b *domain.Bootstrap) error {
		b.OAuthApplications = append(b.OAuthApplications, app)
		if !installed {
			b.OAuthAuthorizations = append(b.OAuthAuthorizations, domain.OAuthAuthorization{ID: "grant-" + client, ClientID: client, UserID: owner.ID, Scopes: []string{"read"}})
		}
		b.Webhooks = []domain.Webhook{hook}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for {
		progress, err := repo.BackfillMetadataCatalog(t.Context(), ws, "webhooks")
		if err != nil {
			t.Fatal(err)
		}
		if progress.Complete {
			break
		}
	}
	return config, repo, data, hook
}

func TestApplicationWebhookUninstallDuringReconcile(t *testing.T) {
	_, repo, data, hook := pendingApplicationHook(t, true)
	ctx, ws := t.Context(), data.Workspace.URLKey
	app, err := repo.InstallApplication(ctx, ws, domain.ApplicationInstallation{ClientID: hook.ApplicationClientID, Name: hook.Name,
		InstalledBy: data.Viewer.ID, Active: true, TeamIDs: hook.TeamIDs, Scopes: []string{"read"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: repo}
	<-s.backgroundWork().stop()
	registry, err := s.applicationWebhookClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	done := make(chan struct{})
	paused := &webhookIndexContext{Context: ctx, operation: "MutateApplicationWebhooks", rename: func() {
		if _, err := repo.UninstallApplication(ctx, ws, app.ID); err != nil {
			t.Fatal(err)
		}
		// Let the uninstall's reconcile finish first whenever the mutex permits it.
		free := applicationWebhookReconcile.TryLock()
		if free {
			applicationWebhookReconcile.Unlock()
		}
		go func() {
			defer close(done)
			s.reconcileApplicationWebhooks(ctx, ws)
		}()
		if free {
			<-done
			t.Error("the first reconcile released its mutex before saving")
		}
	}}
	err = s.reconcileApplicationWebhooksWith(paused, ws, registry)
	if paused.rename != nil {
		t.Fatal("expected a paused managed hook write", err)
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.WebhookForDelivery(ctx, ws, hook.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected the uninstalled hook to be gone, got %v", err)
	}
}

func TestApplicationWebhookPhysicalKey(t *testing.T) {
	config, repo, data, hook := pendingApplicationHook(t, false)
	ctx, ws := t.Context(), data.Workspace.URLKey
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	query := "UPDATE workspace_metadata_records SET record_key='imported-hook' WHERE workspace_key=? AND field='webhooks'"
	if strings.HasPrefix(config.Driver, "postgres") {
		query = strings.Replace(query, "?", "$1", 1)
	}
	if _, err := db.ExecContext(ctx, query, ws); err != nil {
		t.Fatal(err)
	}
	for {
		more, err := repo.RepairRecordJournal(ctx, data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	peer := openScaleServerTestStore(t, config)
	read, found, err := peer.BeginApplicationWebhookReconcileRead(ctx, ws, true)
	if err != nil || !found {
		t.Fatal("read imported hook", err)
	}
	defer read.Close()
	if len(read.Data.Webhooks) != 1 || read.Data.Webhooks[0].ID != hook.ID {
		t.Fatal("expected one previously observed logical hook")
	}
	var locks int
	peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, run func() error) error {
		locks++
		return run()
	}))
	s := &server{store: peer}
	registry, err := s.applicationWebhookClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	if err := s.reconcileApplicationWebhooksWith(ctx, ws, registry); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.WebhookForDelivery(ctx, ws, hook.ID); !errors.Is(err, sql.ErrNoRows) || locks == 0 {
		t.Fatalf("expected complete-field reconciliation without a second row, locks=%d lookup=%v", locks, err)
	}
}

func TestApplicationWebhookAggregateOnLaggingPeer(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config, repo, data, hook := pendingApplicationHook(t, false)
	ctx, ws := t.Context(), data.Workspace.URLKey
	const marker = "application_webhooks"
	update := func(name string) {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws, "test.project", "", nil, func(b *domain.Bootstrap) error {
			b.Projects = []domain.Project{{ID: marker, Name: name}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	update("Before")
	peer := openScaleServerTestStore(t, config)
	update("After")
	before, ok, err := peer.WorkspaceMetadataFieldsScoped(ctx, ws, store.MetadataRecordScope{Fields: []string{"projects"}}, "projects")
	if err != nil || !ok || len(before.Projects) != 1 || before.Projects[0].Name != "Before" {
		t.Fatal("expected the earlier project on the peer", err)
	}
	var events []domain.RealtimeEvent
	peer.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if key == ws && e.Type == "webhook.updated" && e.AggregateID == marker {
			events = append(events, e)
		}
	})
	s := &server{store: peer}
	registry, err := s.applicationWebhookClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	if err := s.reconcileApplicationWebhooksWith(ctx, ws, registry); err != nil {
		t.Fatal(err)
	}
	if saved, err := repo.WebhookForDelivery(ctx, ws, hook.ID); err != nil || saved.URL != "https://example.test/current" || len(events) != 1 {
		t.Fatalf("expected one committed hook update, events=%d err=%v", len(events), err)
	}
	var payload struct{ Entity domain.Project }
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil || payload.Entity.ID != marker || payload.Entity.Name != "After" {
		t.Fatalf("expected current project in publication, got name=%q err=%v", payload.Entity.Name, err)
	}
}
