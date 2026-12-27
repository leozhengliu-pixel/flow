package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Both replicas start with the old hooks. Pause the first publication while a
// member edits through a lagging replica and maintenance completes two links.
func TestApplicationWebhookStartup(t *testing.T) {
	p := newIssueUpdatePeers(t)
	ctx, ws := t.Context(), p.workspace
	<-p.service.backgroundWork().stop()
	p.seed(t, "edit-team", [2]string{"during-startup"})
	teams, err := p.writer.ApplicationGrantTeams(ctx, ws, []string{p.data.Viewer.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	const changed = store.MetadataRecordBatchMaxKeys + 1
	client := func(i int) string { return fmt.Sprintf("startup-%03d", i) }
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(ctx), ws, "test.startup", "", nil, func(b *domain.Bootstrap) error {
		for i := range 2500 {
			project := domain.Project{ID: fmt.Sprintf("project_startup_%d", i), Name: "Startup project"}
			if i < 2 {
				id := fmt.Sprintf("initiative_startup_%d", i)
				project.Initiatives = []string{id}
				b.Initiatives = append(b.Initiatives, domain.Initiative{ID: id, Name: "Startup", Creator: b.Viewer, ProjectIDs: []string{}})
			}
			b.Projects = append(b.Projects, project)
		}
		for i := range changed + 1 {
			id := client(i)
			app := domain.OAuthApplication{ID: "app-" + id, ClientID: id, CreatorID: p.data.Viewer.ID, Name: id,
				WebhookEnabled: true, WebhookURL: "https://example.test/" + id, WebhookResourceTypes: []string{"Issue"}}
			b.OAuthApplications = append(b.OAuthApplications, app)
			b.OAuthAuthorizations = append(b.OAuthAuthorizations, domain.OAuthAuthorization{ID: "grant-" + id, ClientID: id, UserID: p.data.Viewer.ID, Scopes: []string{"read"}})
			if i == changed-1 {
				continue // The last batch creates a hook.
			}
			hook := domain.Webhook{ID: managedWebhookID(ws, id), ApplicationID: app.ID, ApplicationClientID: id, ManagedBy: "application",
				URL: app.WebhookURL, Enabled: true, Name: id, TeamRestriction: "selected", TeamIDs: teams[p.data.Viewer.ID], ResourceTypes: []string{"issues"}}
			if i < changed {
				hook.Name = "Previous"
			}
			b.Webhooks = append(b.Webhooks, hook)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < 20000; start += 500 {
		batch := make([]domain.Issue, 500)
		for i := range batch {
			n := start + i + 10000
			batch[i] = domain.Issue{ID: fmt.Sprintf("startup-%d", n), Number: n, Identifier: fmt.Sprintf("START-%d", n),
				Title: "Other issue", Team: p.data.Teams[0], Creator: p.data.Viewer, State: domain.WorkflowState{Type: "backlog"}, Version: 1}
		}
		if err := p.writer.ImportIssues(ctx, ws, batch); err != nil {
			t.Fatal(err)
		}
	}
	for {
		progress, err := p.writer.BackfillMetadataCatalog(ctx, ws, "webhooks")
		if err != nil {
			t.Fatal(err)
		}
		if progress.Complete {
			break
		}
	}
	linkCount := func(repo *store.SQLiteStore) int {
		data, ok, err := repo.WorkspaceMetadataFieldsScoped(ctx, ws, store.MetadataRecordScope{Fields: []string{"initiatives"}}, "initiatives")
		if !ok || err != nil {
			t.Fatal("read committed initiatives", err)
		}
		n := 0
		for _, item := range data.Initiatives {
			if strings.HasPrefix(item.ID, "initiative_startup_") && len(item.ProjectIDs) == 1 && item.ProjectIDs[0] == strings.Replace(item.ID, "initiative_", "project_", 1) {
				n++
			}
		}
		return n
	}
	var locks, roots, writes, events, rowLocks, batches atomic.Int64
	observe := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.Contains(q, "record_key IN (") && len(args) > 2 && args[1] == "webhooks" {
			batches.Add(1)
			if len(args)-2 > store.MetadataRecordBatchMaxKeys && p.config.Driver != "sqlite" {
				t.Error("oversized hook batch")
			}
		}
		if strings.Contains(q, "FOR UPDATE") {
			if strings.Contains(q, "FROM workspace_states ") {
				roots.Add(1)
			}
			if strings.Contains(q, "FROM workspace_metadata_records") {
				rowLocks.Add(1)
			}
		}
		if strings.HasPrefix(q, "INSERT INTO workspace_metadata_records") || strings.HasPrefix(q, "UPDATE workspace_metadata_records ") || strings.HasPrefix(q, "DELETE FROM workspace_metadata_records ") {
			writes.Add(1)
			if len(args) > 2 && args[2] == managedWebhookID(ws, client(changed)) {
				t.Error("wrote unchanged webhook")
			}
		}
	})
	started, resume := make(chan struct{}), make(chan struct{})
	done := make(chan struct{}, 2)
	replicas := []*store.SQLiteStore{openScaleServerTestStore(t, p.config), openScaleServerTestStore(t, p.config)}
	if linkCount(replicas[0]) != 0 {
		t.Fatal("expected pending initiative links")
	}
	for _, repo := range replicas {
		if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
			t.Fatal("expected journaled bounded metadata")
		}
		repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, run func() error) error {
			locks.Add(1)
			return run()
		}))
		repo.SetWebhookSink(func(string, domain.DomainEvent) {})
		repo.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
			if key == ws && e.Type == "webhook.updated" && e.AggregateID == "application_webhooks" && events.Add(1) == 1 {
				close(started)
				<-resume
			}
		})
	}
	plans, holds := store.ColdPublishFieldPlansForTesting(), store.WriteLockHoldsSnapshot()
	for _, repo := range replicas {
		go func() {
			(&server{store: repo}).reconcileApplicationWebhookBatch(observe, []string{ws}, false, true)
			done <- struct{}{}
		}()
	}
	select {
	case <-started:
	case <-done:
		select {
		case <-started:
			done <- struct{}{}
		case <-done:
			t.Fatal("no changed hooks were published")
		}
	}
	if applicationWebhookReconcile.TryLock() {
		applicationWebhookReconcile.Unlock()
	} else {
		t.Error("startup held the process reconcile mutex during publication")
	}
	hook, err := p.writer.WebhookForDelivery(ctx, ws, managedWebhookID(ws, client(0)))
	if err != nil || hook.Name != client(0) {
		t.Errorf("first batch invisible at publication: %v", err)
	}
	w := p.patch(t, p.peer, p.admin, "during-startup", `{"title":"Edited during startup"}`, nil)
	if w.Code != http.StatusOK || p.refreshes.Load() != 0 {
		t.Errorf("edit status=%d refreshes=%d", w.Code, p.refreshes.Load())
	}
	if err := p.writer.RepairInitiativeLinks(ctx); err != nil {
		t.Error(err)
	}
	close(resume)
	<-done
	<-done
	var process int64
	for name, now := range store.WriteLockHoldsSnapshot() {
		if strings.Contains(name, "mutateWorkspaceScopedWithAggregate") || strings.Contains(name, "ApplicationWebhook") {
			process += now[0] - holds[name][0]
		}
	}
	t.Logf("process=%d coordinator=%d root=%d record locking statements=%d writes=%d events=%d", process, locks.Load(), roots.Load(), rowLocks.Load(), writes.Load(), events.Load())
	if batches.Load() < 2 || p.config.Driver != "sqlite" && rowLocks.Load() < 2 {
		t.Error("expected record locks for both batches")
	}
	if process != 0 || locks.Load() != 0 || roots.Load() != 0 || writes.Load() != changed || events.Load() != 2 {
		t.Error("expected two record batches with no workspace lock")
	}
	for field, after := range store.ColdPublishFieldPlansForTesting() {
		if (field == "issues" || field == "labels") && after[1] != plans[field][1] {
			t.Errorf("%s rebuilt %d times", field, after[1]-plans[field][1])
		}
	}
	fresh := openScaleServerTestStore(t, p.config)
	linked, current := linkCount(fresh), 0
	hooks, found, err := fresh.BeginApplicationWebhookReconcileRead(ctx, ws, true)
	if err != nil || !found {
		t.Fatal("read committed hooks", err)
	}
	defer hooks.Close()
	for _, hook := range hooks.Data.Webhooks {
		if strings.HasPrefix(hook.Name, "startup-") && hook.Name == hook.ApplicationClientID {
			current++
		}
	}
	if linked != 2 || current != changed+1 {
		t.Fatalf("linked=%d current=%d", linked, current)
	}
	fresh.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
		t.Error("clean pass took workspace lock")
		return store.ErrConcurrentWrite
	}))
	var mutations, grants int
	clean := store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users") {
			grants++
		}
		if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") || strings.HasPrefix(q, "INSERT ") || strings.HasPrefix(q, "UPDATE ") || strings.HasPrefix(q, "DELETE ") {
			mutations++
		}
	})
	service := &server{store: fresh}
	registry, err := service.applicationWebhookClients(clean)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	if err := service.reconcileApplicationWebhooksWith(clean, ws, registry); err != nil || mutations != 0 || grants == 0 {
		t.Fatalf("clean pass: membership reads=%d locking or writing statements=%d err=%v", grants, mutations, err)
	}
}
