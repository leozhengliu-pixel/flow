package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentWindowsAcrossProjectBatches(t *testing.T) {
	db := newScaleDatabase(t)
	peer := openScaleServerTestStore(t, db.config)
	const id = "linked-document"
	const path = "/api/documents/" + id + "/history"
	var projects []string
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		projects = nil
		for i := range 60 {
			key := fmt.Sprintf("linked-project-%02d", i)
			projects = append(projects, key)
			data.Projects = append(data.Projects, domain.Project{ID: key, Name: key, TeamIDs: []string{data.Teams[0].ID}})
		}
		data.Documents = append(data.Documents, domain.Document{
			ID: id, Title: "Linked", Creator: data.Viewer, ProjectIDs: projects, Content: "Current",
			Revisions: []domain.DocumentRevision{{ID: "previous", DocumentID: id, Author: data.Viewer, Content: "Earlier"}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"installed", "peer"} {
		repo := db.repo
		if source == "peer" {
			repo = peer
		}
		handler := db.handlerFor(t, &server{store: repo, uploadPath: t.TempDir()}, true)
		t.Run(source+"/summary", func(t *testing.T) {
			page := requestJSON[struct{ Nodes []scaleRevisionHeader }](t, handler, "GET", path+"?projection=summary", nil, 200)
			if len(page.Nodes) != 1 || page.Nodes[0].ID != "previous" || !page.Nodes[0].BodyOmitted {
				t.Fatal("expected the previous revision header")
			}
		})
		t.Run(source+"/revision", func(t *testing.T) {
			revision := requestJSON[domain.DocumentRevision](t, handler, "GET", path+"/previous", nil, 200)
			if revision.ID != "previous" || revision.Content != "Earlier" {
				t.Fatal("expected the previous revision body")
			}
		})
		t.Run(source+"/batch", func(t *testing.T) {
			batch := requestJSON[store.RecordBatch](t, handler, "POST", "/api/sync/batch?surface=resource-window", map[string]any{
				"keys": []store.RecordKey{{Kind: "documents", ID: id}}, "projection": "detail",
			}, 200)
			var doc domain.Document
			if len(batch.Items) != 1 || json.Unmarshal(batch.Items[0].Data, &doc) != nil || doc.ID != id || !slices.Equal(doc.ProjectIDs, projects) {
				t.Fatalf("document projects = %v", doc.ProjectIDs)
			}
		})
	}
}
