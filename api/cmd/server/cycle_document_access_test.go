package main

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCycleResourceDocumentAccess(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
		member, user := resourceAccessScaleJoin(t, f, "Cycle reader", idgen.New("reader-")+"@example.test", "member", team)
		now := time.Now().UTC()
		cycle := domain.Cycle{ID: "cycle_planning", TeamID: team, Name: "Planning", StartsAt: now, EndsAt: now.AddDate(0, 0, 7)}
		doc := domain.Document{ID: "document_plan", SlugID: "planning-notes", Title: "Planning notes", Creator: f.data.Viewer, Restricted: true,
			Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}}
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_documents", cycle.ID, nil, func(data *domain.Bootstrap) error {
			data.Cycles = []domain.Cycle{cycle}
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
		check := func(client *http.Client, want ...domain.CycleResource) {
			t.Helper()
			point := authRequest[domain.Cycle](t, client, http.MethodGet, base, nil, workspace, http.StatusOK)
			page := authRequest[connection[domain.Cycle]](t, client, http.MethodGet, f.host.URL+"/api/cycles", nil, workspace, http.StatusOK)
			bootstrap := authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+"/api/bootstrap", nil, workspace, http.StatusOK)
			edited := authRequest[domain.Cycle](t, client, http.MethodPut, base+"/capacity", map[string]int{"capacity": 12}, workspace, http.StatusOK)
			for name, items := range map[string][]domain.Cycle{"detail": {point}, "list": page.Nodes, "bootstrap": bootstrap.Cycles, "edit": {edited}} {
				if len(items) != 1 || !slices.Equal(items[0].Resources, want) {
					t.Errorf("%s: want %d resources in order, got %d cycles with different content", name, len(want), len(items))
				}
			}
		}
		check(member, link, resource)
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
		check(member, link)
		check(f.admin, link, resource)
		authRequest[any](t, member, http.MethodPost, base+"/resources", input, workspace, http.StatusBadRequest)
	})
}
