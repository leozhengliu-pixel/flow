package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestPortfolioMutationsSelectRecordsAfterPeerWrite(t *testing.T) {
	repo, peer, workspace := residentRevisionPair(t)
	ctx := WithColdWork(scaleResourceOutputContext(t), "portfolio fixture")
	const projectID = "project_scope_target"
	const documentID = "document_scope_target"
	const createdID = "document_scope_created"
	const unrelatedID = "document_scope_unrelated"
	if err := repo.MutateWorkspace(ctx, workspace, "test.portfolio_fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Local project"})
		data.Documents = append(data.Documents, domain.Document{ID: documentID, ProjectIDs: []string{projectID}, Title: "Original"},
			domain.Document{ID: unrelatedID, Title: "Unrelated"})
		data.Drafts = append(data.Drafts, domain.Draft{ID: "unrelated-draft"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The next writer must refresh this change before it runs its callback.
	renameStoredProject(t, peer, workspace, projectID, "From peer")
	coordinating := false
	repo.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
		if key != workspace {
			t.Fatal("mutation locked a different workspace")
		}
		before := repo.WorkspaceMetadataDecodes()
		coordinating = true
		defer func() { coordinating = false }()
		err := apply()
		if repo.WorkspaceMetadataDecodes() != before {
			t.Error("workspace decoded under the coordinator lock")
		}
		return err
	}))
	var events []domain.RealtimeEvent
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if coordinating {
			t.Error("realtime delivery held the coordinator lock")
		}
		if repo.writeMu.TryLock() {
			repo.writeMu.Unlock()
		} else {
			t.Error("realtime delivery held the workspace writer lock")
		}
		events = append(events, event)
	})
	check := func(data *domain.Bootstrap, documents int) {
		t.Helper()
		if len(data.Documents) != documents || len(data.Projects) != 1 || data.Projects[0].ID != projectID ||
			len(data.Issues) != 0 || len(data.Drafts) != 0 {
			t.Fatalf("unexpected callback scope: %d documents, %d projects, %d issues, %d drafts", len(data.Documents), len(data.Projects), len(data.Issues), len(data.Drafts))
		}
	}
	name := "Edited project"
	if err := repo.UpdatePortfolioProject(ctx, workspace, projectID, domain.ProjectMutationInput{Name: &name}, func(data *domain.Bootstrap) error {
		check(data, 0)
		if data.Projects[0].Name != "From peer" {
			t.Fatal("callback saw a stale project")
		}
		data.Projects[0].Name = name
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	selection := PortfolioDocumentCreate{ProjectIDs: []string{projectID}}
	if err := repo.CreatePortfolioDocument(ctx, workspace, selection, map[string]string{"title": "Created"}, func(data *domain.Bootstrap) (string, error) {
		check(data, 0)
		data.Documents = append(data.Documents, domain.Document{ID: createdID, Title: "Created", ProjectIDs: selection.ProjectIDs})
		data.Projects[0].Resources = append(data.Projects[0].Resources, domain.ProjectResource{ID: createdID, ProjectID: projectID, Type: "document"})
		return createdID, nil
	}); err != nil {
		t.Fatal(err)
	}
	editCtx := WithDocumentUpdateWrite(WithMutationScope(ctx, MutationScope{Resources: []string{documentID}}), DocumentUpdateWriteRequest{Ref: documentID})
	if err := repo.MutateWorkspace(editCtx, workspace, "document.updated", documentID, map[string]string{"title": "Edited"}, func(data *domain.Bootstrap) error {
		check(data, 1)
		if data.Documents[0].ID != documentID {
			t.Fatal("callback received the wrong document")
		}
		data.Documents[0].Title = "Edited"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("rollback the edit")
	if err := repo.MutateWorkspace(editCtx, workspace, "document.updated", documentID, nil, func(data *domain.Bootstrap) error {
		data.Documents[0].Title = "Do not commit"
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("rollback returned %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("received %d committed events, want 3", len(events))
	}
	for i, id := range []string{projectID, createdID, documentID} {
		var payload struct{ Entity struct{ ID string } }
		if events[i].AggregateID != id || json.Unmarshal(events[i].Payload, &payload) != nil || payload.Entity.ID != id {
			t.Fatalf("event %d did not include its committed entity", i)
		}
	}
	if err := peer.ReloadWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	data, _ := peer.WorkspaceMetadataFields(workspace, "documents", "projects", "drafts")
	if len(data.Documents) == 0 || data.Documents[0].ID != createdID || !slices.ContainsFunc(data.Documents, func(doc domain.Document) bool { return doc.ID == documentID && doc.Title == "Edited" }) ||
		!slices.ContainsFunc(data.Documents, func(doc domain.Document) bool { return doc.ID == unrelatedID && doc.Title == "Unrelated" }) ||
		!slices.ContainsFunc(data.Drafts, func(draft domain.Draft) bool { return draft.ID == "unrelated-draft" }) {
		t.Fatal("stored document order, committed edits or unrelated records changed")
	}
	if !slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
		return project.ID == projectID && project.Name == name && slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == createdID })
	}) {
		t.Fatal("the committed project or its document resource is missing")
	}
}

func TestPortfolioMutationPreservesUnselectedProjectOnReload(t *testing.T) {
	repo, peer, workspace := residentRevisionPair(t)
	projectID := raceProject(t, repo, workspace)
	otherID := raceProject(t, repo, workspace)
	name := "Edited project"
	otherName := copyProjectName(t, repo, workspace, otherID)
	if err := repo.UpdatePortfolioProject(scaleResourceOutputContext(t), workspace, projectID, domain.ProjectMutationInput{Name: &name}, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == projectID {
				data.Projects[i].Name = name
				return nil
			}
		}
		return errors.New("project missing from callback")
	}); err != nil {
		t.Fatal(err)
	}
	if err := peer.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if copyProjectName(t, peer, workspace, projectID) != name || copyProjectName(t, peer, workspace, otherID) != otherName {
		t.Fatal("expected the project edit and unrelated project to persist")
	}
}

func TestProjectUnlinkInputs(t *testing.T) {
	data := domain.Bootstrap{
		Projects:    []domain.Project{{ID: "peer"}, {ID: "other"}, {ID: "target", Initiatives: []string{"launch"}}},
		Initiatives: []domain.Initiative{{ID: "launch", ProjectIDs: []string{"deleted", "target", "peer"}}},
	}
	profile := &portfolioProjectImage{ref: "target", input: domain.ProjectMutationInput{Initiatives: []string{}}}
	ctx := context.WithValue(t.Context(), portfolioProjectWriteKey{}, profile)
	scope, ok := legacyPortfolioRecords(ctx, data, "project.updated")
	if !ok || !slices.Contains(scope.Read, RecordKey{Kind: "projects", ID: "peer"}) {
		t.Errorf("missing peer in record selection: %+v", scope)
	}
	view, source := bootstrapBodyProjectionSource(t, data)
	owner := &ResourceRead{store: view}
	defer owner.Close()
	got, err := profile.inputs(ctx, owner, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Projects) != 2 || got.Projects[profile.projectIndex].ID != "target" || got.Projects[1-profile.projectIndex].ID != "peer" {
		t.Errorf("expected just the target and its live peer, got %v", got.Projects)
	}
}
