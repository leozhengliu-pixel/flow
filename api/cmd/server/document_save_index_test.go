package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentSaveProjectIndexTitle(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	api := f.host.URL + "/api/"
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, api+"documents", map[string]string{"title": "Original"}, ws, http.StatusCreated)
	var imported, trash string
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	if err := repo.MutateWorkspace(ctx, ws, "test.project_links", "", nil, func(data *domain.Bootstrap) error {
		project := domain.Project{ID: "prior", Name: "Imported", TeamIDs: []string{"scope-public"}, Resources: []domain.ProjectResource{{ID: doc.ID, ProjectID: "prior", Type: "document", Title: doc.Title}}}
		if err := applyFlowMigration(data, &domain.MigrationJob{}, domain.MigrationBundle{Projects: []domain.Project{project}}, "scope-public"); err != nil {
			return err
		}
		imported = data.Projects[len(data.Projects)-1].ID
		project.ID, project.Name = "restored-project", "Restored"
		project.Resources = slices.Clone(project.Resources)
		project.Resources[0].ProjectID = project.ID
		if err := appendTrash(data, "project", project.ID, project.Name, deletedProjectPayload{Project: project}); err != nil {
			return err
		}
		trash = data.Trash[0].ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.Project](t, f.admin, http.MethodPost, api+"trash/"+trash+"/restore", nil, ws, http.StatusOK)
	check := func(linked bool) {
		t.Helper()
		for _, id := range []string{imported, "restored-project"} {
			project := authRequest[domain.Project](t, f.admin, http.MethodGet, api+"projects/"+id, nil, ws, http.StatusOK)
			if project.ID != id || slices.ContainsFunc(project.Resources, func(r domain.ProjectResource) bool { return r.ID == doc.ID }) != linked {
				t.Fatalf("%s: expected linked=%v", id, linked)
			}
		}
	}
	check(true)
	// Only a coordinated, authenticated PATCH uses the SQL editor save.
	peer := documentDetailPeer(t, config, ws)
	if err := peer.store.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/documents/{id}", peer.updateDocument)
	editor := httptest.NewServer(peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))))
	defer editor.Close()
	before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
	edited := authRequest[domain.Document](t, f.admin, http.MethodPatch, editor.URL+"/api/documents/"+doc.ID, map[string]string{"title": "Renamed"}, ws, http.StatusOK)
	if edited.Title != "Renamed" || len(edited.ProjectIDs) != 0 {
		t.Fatal("unexpected document after rename")
	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	check(false)
	if store.ResidentWriteStatsForTesting()["installed-copy.used"] != before+1 {
		t.Fatalf("expected a save from the installed copy, counters %v", store.ResidentWriteStatsForTesting())
	}
}
