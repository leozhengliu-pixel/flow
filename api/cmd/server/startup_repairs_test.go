package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestStartupRepairsDuringIssueEdits(t *testing.T) {
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	seed := openScaleServerTestStore(t, config)
	base := resourceAccessScaleFixture(t, seed)
	ws, team := base.data.Workspace.URLKey, base.data.Teams[0].ID
	f := initiativeLinkFixture{scalePlatformFixture: base, key: ws, public: team}
	issue := f.issueOf(t, team)
	client := idgen.New("flow_client_")
	hookID := managedWebhookID(ws, client)
	seed.SetWebhookSink(nil)
	if err := seed.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.startup", "", nil, func(data *domain.Bootstrap) error {
		at, owner := data.Workspace.CreatedAt, f.data.Viewer
		for i := range 200 {
			data.Labels = append(data.Labels, domain.IssueLabel{ID: fmt.Sprintf("label_%03d", i), Name: fmt.Sprintf("Label %d", i),
				Scope: "Workspace", ResourceType: "issue", Color: "#112233", CreatedAt: at})
		}
		for i := range 2500 {
			project := domain.Project{ID: fmt.Sprintf("project_%04d", i), Name: fmt.Sprintf("Project %d", i),
				TeamIDs: []string{team}, Status: data.ProjectStatuses[0], LabelIDs: []string{fmt.Sprintf("label_%03d", i%200)},
				SlugID: fmt.Sprintf("project-%d-%012x", i, i), CreatedAt: at, UpdatedAt: at}
			if i == 0 {
				project.Initiatives = []string{"initiative_one"}
				data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "initiative_one", Name: "First", Creator: owner, LabelIDs: []string{"label_000"}, ProjectIDs: []string{}})
			}
			data.Projects = append(data.Projects, project)
		}
		app := domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: "Current", Scopes: []string{"read"},
			WebhookEnabled: true, WebhookURL: "https://example.test/hook", WebhookResourceTypes: []string{"Issue"},
			CreatorID: owner.ID, CreatedAt: at, UpdatedAt: at}
		data.OAuthApplications = append(data.OAuthApplications, app)
		data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{
			ID: "grant-" + client, ClientID: client, UserID: owner.ID, Scopes: app.Scopes, CreatedAt: at})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: hookID, Name: "Old", URL: app.WebhookURL,
			ManagedBy: "application", ApplicationID: app.ID, ApplicationClientID: client, TeamRestriction: "selected",
			TeamIDs: []string{team}, ResourceTypes: []string{"issues"}, Enabled: true, CreatorID: owner.ID, CreatedAt: at, UpdatedAt: at})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Start from SQL with both repairs pending. Drive the first maintenance
	// and scheduler passes directly so neither depends on a timer.
	repo := openScaleServerTestStore(t, config)
	s := &server{store: repo, uploadPath: t.TempDir()}
	f.host = httptest.NewServer(newTestHandler(t, s))
	t.Cleanup(f.host.Close)
	var marker domain.DomainEvent
	repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
		if key == ws && event.Type == "webhook.updated" {
			marker = event
		}
	})
	edit := func(title string) {
		t.Helper()
		w, waits := issueWriteWithoutWaiting(t, f.scalePlatformFixture, http.MethodPatch, "/api/issue-records/"+issue, fmt.Sprintf(`{"title":%q}`, title))
		saved, err := repo.IssueRecord(t.Context(), ws, issue)
		if w.Code != http.StatusOK || waits != 0 || err != nil || saved.Title != title {
			t.Fatalf("%s: status=%d waits=%d stored=%q err=%v", title, w.Code, waits, saved.Title, err)
		}
	}
	plans := store.ColdPublishFieldPlansForTesting()
	_, full, _ := store.ColdPublishCountsForTesting()
	var inc int64
	crossed := false
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if crossed || len(args) != 2 || args[0] != ws || args[1] != "initiatives" ||
			!strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field=?") {
			return
		}
		crossed = true
		edit("Before webhook repair")
		counts := store.CountAggregateResolutionForTesting()
		scheduler := store.WithSQLStatementObserver(store.WithColdWork(t.Context(), "delivery-scheduler"), func(q string) {
			q = strings.Join(strings.Fields(q), " ")
			if strings.Contains(q, "FROM domain_events ") && !strings.Contains(q, " id IN (") && !strings.Contains(q, " id=?") {
				t.Error("unbounded event read during webhook repair")
			}
		})
		s.reconcileApplicationWebhookBatch(scheduler, []string{ws}, false, true)
		if got := counts(); got != (store.AggregateResolutionCounts{}) {
			t.Errorf("batch marker searched workspace records: %+v", got)
		}
		hook, err := repo.WebhookForDelivery(t.Context(), ws, hookID)
		if err != nil || hook.Name != "Current" || marker.AggregateID != "application_webhooks" || marker.ID == "" {
			t.Fatalf("webhook name=%q marker=%q err=%v", hook.Name, marker.AggregateID, err)
		}
		var reads int
		lookup := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			reads++
			if !strings.Contains(q, "WHERE e.id=? AND w.workspace_key=?") || len(args) != 2 || args[0] != marker.ID || args[1] != ws {
				t.Error("expected the published event by ID")
			}
		})
		kind, aggregate, err := repo.WebhookDeliveryEventReference(lookup, ws, marker.ID)
		if err != nil || kind != marker.Type || aggregate != marker.AggregateID || reads != 1 {
			t.Errorf("stored marker=%q/%q statements=%d err=%v", kind, aggregate, reads, err)
		}
		edit("Between repairs")
		afterWebhook := store.ColdPublishFieldPlansForTesting()
		for field, totals := range afterWebhook {
			if field != "webhooks" && totals[1] != plans[field][1] {
				t.Errorf("webhook repair rebuilt %s", field)
			}
		}
		plans = afterWebhook
		inc, _, _ = store.ColdPublishCountsForTesting()
	})
	s.repairInitiativeLinks(ctx)
	next, reloads, _ := store.ColdPublishCountsForTesting()
	fields := store.ColdPublishFieldPlansForTesting()
	if !crossed || next-inc != 1 || reloads != full || fields["initiatives"] == plans["initiatives"] {
		t.Fatalf("pending=%t initiative publications=%d full reloads=%d", crossed, next-inc, reloads-full)
	}
	for field, totals := range fields {
		if field != "initiatives" && totals[1] != plans[field][1] {
			t.Errorf("unrelated %s rebuilt %d times", field, totals[1]-plans[field][1])
		}
	}
	data, ok := repo.BootstrapFor(ws)
	if !ok {
		t.Fatal("missing workspace after repair")
	}
	checkInitiativeLink(t, "after startup", data, "project_0000", "initiative_one", true)
}
