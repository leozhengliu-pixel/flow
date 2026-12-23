package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCycleResourceDocumentAccess(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
		member, user := resourceAccessScaleJoin(t, f, "Cycle reader", idgen.New("reader-")+"@example.test", "member", team)
		now := time.Now().UTC()
		cycle := domain.Cycle{ID: "cycle_planning", TeamID: team, Name: "Planning", Status: "upcoming", StartsAt: now.AddDate(0, 0, 2), EndsAt: now.AddDate(0, 0, 7)}
		doc := domain.Document{ID: "document_plan", SlugID: "planning-notes", Title: "Planning notes", Creator: f.data.Viewer, Restricted: true,
			Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}}
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_documents", cycle.ID, nil, func(data *domain.Bootstrap) error {
			data.Cycles = []domain.Cycle{cycle}
			data.ExportJobs = []domain.ExportJob{{ID: "plan", UserID: user.ID, Format: "json", Status: "completed", Filename: "plan.json"}}
			data.Documents = append(data.Documents, doc)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		base := f.host.URL + "/api/cycles/" + cycle.ID
		link := authRequest[domain.CycleResource](t, member, http.MethodPost, base+"/resources", map[string]string{"type": "link", "title": "Runbook", "url": "https://example.com/runbook"}, workspace, http.StatusCreated)
		input := map[string]string{"type": "document", "documentId": doc.ID}
		resource := authRequest[domain.CycleResource](t, member, http.MethodPost, base+"/resources", input, workspace, http.StatusCreated)
		if resource.Title != doc.Title || resource.URL != documentPathForResource(workspace, doc.SlugID) || resource.DocumentID != doc.ID {
			t.Fatal("unexpected document resource")
		}
		// Also exercise the complete metadata handler used by in-process readers.
		complete := func(viewer domain.User) []domain.Cycle {
			t.Helper()
			req := (policyDifferentialFixture{scalePlatformFixture: f}).literalRequest(viewer, nil, nil)
			req.Method, req.URL.Path = http.MethodGet, "/api/issue-records/bootstrap"
			ctx, scope := store.WithColdScope(req.Context(), "GET /api/issue-records/bootstrap")
			defer scope.Close()
			view, err := f.repository.ColdRequestView(ctx, workspace)
			if err != nil || view.BoundedMetadataEnabled() {
				t.Fatalf("complete workspace view: %v", err)
			}
			rec := httptest.NewRecorder()
			(&server{store: view}).issueRecordsBootstrap(rec, req.WithContext(ctx))
			var data domain.Bootstrap
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("complete bootstrap %d: %v", rec.Code, err)
			}
			return data.Cycles
		}
		check := func(client *http.Client, viewer domain.User, want ...domain.CycleResource) {
			t.Helper()
			point := authRequest[domain.Cycle](t, client, http.MethodGet, base, nil, workspace, http.StatusOK)
			page := authRequest[connection[domain.Cycle]](t, client, http.MethodGet, f.host.URL+"/api/cycles", nil, workspace, http.StatusOK)
			bootstrap := authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+"/api/bootstrap", nil, workspace, http.StatusOK)
			edited := authRequest[domain.Cycle](t, client, http.MethodPut, base+"/capacity", map[string]int{"capacity": 12}, workspace, http.StatusOK)
			patched := authRequest[domain.Cycle](t, client, http.MethodPatch, base, map[string]string{"description": "Plan for " + viewer.ID}, workspace, http.StatusOK)
			results := map[string][]domain.Cycle{"detail": {point}, "list": page.Nodes, "bootstrap": bootstrap.Cycles, "capacity": {edited}, "patch": {patched}, "complete issue bootstrap": complete(viewer)}
			for _, path := range []string{"/api/issue-records/bootstrap", "/api/issue-records/bootstrap?projection=project-list", "/api/bootstrap?projection=project-list"} {
				results[path] = authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+path, nil, workspace, http.StatusOK).Cycles
			}
			if client == member {
				results["export"] = authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+"/api/exports/plan/download", nil, workspace, http.StatusOK).Cycles
			} else {
				results["migration"] = authRequest[domain.MigrationBundle](t, client, http.MethodGet, f.host.URL+"/api/migrations/bundle", nil, workspace, http.StatusOK).Cycles
			}
			actor := mcpActor{User: viewer, WorkspaceKey: workspace, APIKey: domain.APIKey{Scopes: []string{"read"}}}
			listed, err := f.service.callFlowTool(t.Context(), actor, "list_cycles", map[string]any{"teamId": team})
			if err != nil {
				t.Fatal(err)
			}
			results["list_cycles"] = listed.([]domain.Cycle)
			for name, items := range results {
				if len(items) != 1 || !slices.Equal(items[0].Resources, want) {
					t.Errorf("%s: want %d resources in order, got %d cycles with different content", name, len(want), len(items))
				}
			}
		}
		started := authRequest[domain.Cycle](t, member, http.MethodPost, base+"/start", nil, workspace, http.StatusOK)
		if started.Status != "current" || !slices.Equal(started.Resources, []domain.CycleResource{link, resource}) {
			t.Error("starting the cycle changed its resources")
		}
		check(member, user, link, resource)
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_document_access", doc.ID, nil, func(data *domain.Bootstrap) error {
			item, err := documentByID(data, doc.ID)
			if err != nil {
				return err
			}
			item.Permissions = []domain.DocumentPermission{{SubjectType: "user", SubjectID: doc.Creator.ID, Role: "owner"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		check(member, user, link)
		check(f.admin, f.data.Viewer, link, resource)
		authRequest[any](t, member, http.MethodPost, base+"/resources", input, workspace, http.StatusBadRequest)
	})
}
