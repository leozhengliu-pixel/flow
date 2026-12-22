package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A list response can share its authorized source with a later detail read.
// Removing history must never edit the source's milestone slice in place.
func TestProjectChildrenListIsolation(t *testing.T) {
	revisions := []domain.ProjectDescriptionRevision{{ID: "revision", ProjectID: "p", Description: "old"}}
	project := domain.Project{ID: "p", Description: "project", DescriptionRevisions: revisions,
		Comments:   []domain.Comment{{ID: "thread"}},
		Milestones: []domain.ProjectMilestone{{ID: "m", ProjectID: "p", Description: "milestone", DescriptionRevisions: revisions}},
	}
	before, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		project func(domain.Project) domain.Project
		body    string
	}{
		{"directory", store.ProjectListProjection, ""},
		{"public", lightweightProject, "milestone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := tc.project(project)
			if row.Comments != nil || row.DescriptionRevisions != nil || len(row.Milestones) != 1 || row.Milestones[0].ID != "m" || row.Milestones[0].DescriptionRevisions != nil || row.Milestones[0].Description != tc.body {
				t.Fatal("list did not preserve its child projection")
			}
			after, err := json.Marshal(project)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("list changed the project's source history: %v", err)
			}
		})
	}
}
