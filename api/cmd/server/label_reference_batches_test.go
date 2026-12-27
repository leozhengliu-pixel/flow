package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLabelDeletionAcrossReferenceBatches(t *testing.T) {
	for _, route := range []string{"labels", "label-groups", "team/labels", "team/label-groups"} {
		t.Run(route, func(t *testing.T) {
			db := newScaleDatabase(t)
			const remove, keep = "batch-remove", "batch-keep"
			path := "/api/"
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
				team := data.Teams[0].ID
				scope, group := "Workspace", ""
				path = "/api/"
				if strings.HasPrefix(route, "team/") {
					scope = team
					path += "teams/" + team + "/"
				}
				if strings.HasSuffix(route, "label-groups") {
					group = "batch-group"
					data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: group, Scope: scope, Name: group, ResourceType: "project"})
					path += "label-groups/" + group
				} else {
					path += "labels/" + remove
				}
				data.Labels = append(data.Labels,
					domain.IssueLabel{ID: remove, Name: remove, GroupID: group, Scope: scope, ResourceType: "project"},
					domain.IssueLabel{ID: keep, Name: keep, Scope: scope, ResourceType: "project"})
				for i := range 60 {
					id := fmt.Sprintf("batch-ref-%02d", i)
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}, LabelIDs: []string{remove, keep}})
					data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: id, Name: id, TeamIDs: []string{team}, LabelIDs: []string{keep, remove}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			requestJSON[any](t, db.handler(t, true), "DELETE", path, nil, 204)
			for _, state := range []string{"installed", "reloaded"} {
				if state == "reloaded" {
					if err := db.repo.ReloadWorkspaceFromSQLForTesting(t.Context(), db.key); err != nil {
						t.Fatal(err)
					}
				}
				data, ok := db.repo.WorkspaceMetadata(db.key)
				if !ok || slices.ContainsFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == remove }) ||
					slices.ContainsFunc(data.LabelGroups, func(g domain.LabelGroup) bool { return g.ID == "batch-group" }) {
					t.Fatalf("%s label directory was not updated", state)
				}
				count := func(id string, labels []string) int {
					if !strings.HasPrefix(id, "batch-ref-") {
						return 0
					}
					if !slices.Equal(labels, []string{keep}) {
						t.Fatalf("%s %s labels = %v", state, id, labels)
					}
					return 1
				}
				projects, templates := 0, 0
				for _, project := range data.Projects {
					projects += count(project.ID, project.LabelIDs)
				}
				for _, template := range data.ProjectTemplates {
					templates += count(template.ID, template.LabelIDs)
				}
				if projects != 60 || templates != 60 {
					t.Fatalf("%s projects = %d, templates = %d", state, projects, templates)
				}
			}
		})
	}
}
