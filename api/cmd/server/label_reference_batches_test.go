package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestLabelDeletionAcrossReferenceBatches(t *testing.T) {
	for _, size := range []int{store.MetadataRecordPageMaxBytes, store.MetadataRecordPageMaxBytes + 1} {
		for _, group := range []bool{false, true} {
			t.Run(fmt.Sprintf("bytes-%d/group-%t", size, group), func(t *testing.T) {
				checkLabelReferenceBytes(t, size, group, false)
			})
		}
	}
	t.Run("oversized-last-template", func(t *testing.T) {
		checkLabelReferenceBytes(t, store.MetadataRecordPageMaxBytes+1, false, true)
	})
	for _, route := range []string{"labels", "label-groups", "team/labels", "team/label-groups", "large-projects"} {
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
					project := domain.Project{ID: id, Name: id, TeamIDs: []string{team}, LabelIDs: []string{remove, keep}}
					if route == "large-projects" {
						project.Description = strings.Repeat("x", 5<<10)
					}
					data.Projects = append(data.Projects, project)
					data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: id, Name: id, TeamIDs: []string{team}, LabelIDs: []string{keep, remove}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if route == "large-projects" {
				requestJSON[any](t, db.handler(t, true), "DELETE", path, nil, 204)
			} else {
				checkProjectLabelCatalogStatements(t, db, path)
			}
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

func checkProjectLabelCatalogStatements(t *testing.T, db *scaleDatabase, path string) {
	t.Helper()
	statements := map[string]int{}
	keys := map[string][]string{}
	observe := func(q string, args []any) {
		if len(args) < 3 || args[0] != db.key || args[1] != "projects" {
			return
		}
		shape, rows := labelDeletionShape(q, args)
		if shape != "catalog" && shape != "clearRelations" {
			return
		}
		stride := 1
		if shape == "catalog" {
			stride = 11
		}
		statements[shape]++
		for i := range rows {
			keys[shape] = append(keys[shape], args[2+i*stride].(string))
		}
	}
	handler := db.handler(t, true)
	requestJSON[any](t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementArgsObserverForTesting(r.Context(), observe)))
	}), "DELETE", path, nil, 204)
	var want []string
	for i := range 60 {
		want = append(want, fmt.Sprintf("batch-ref-%02d", i))
	}
	for _, shape := range []string{"catalog", "clearRelations"} {
		if statements[shape] != 2 || !slices.Equal(keys[shape], want) {
			t.Errorf("%s: got %d statements for %v, want two covering all 60 projects", shape, statements[shape], keys[shape])
		}
	}
}

func checkLabelReferenceBytes(t *testing.T, size int, group, oversizedLast bool) {
	const remove, keep = "wide-remove", "wide-keep"
	groupID, path := "", "/api/labels/"+remove
	if group {
		groupID, path = "wide-group", "/api/label-groups/wide-group"
	}
	// Charge the deleted keys and the two replacement rows exactly as published.
	rows := []domain.ProjectTemplate{
		{ID: "wide-a", Name: "A", Description: "a", LabelIDs: []string{keep}},
		{ID: "wide-b", Name: "B", Description: "b", LabelIDs: []string{keep}},
	}
	rowBytes := func(row domain.ProjectTemplate) int {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return len(row.ID) + len(raw)
	}
	if oversizedLast {
		rows[1].Description += strings.Repeat("b", size-rowBytes(rows[1]))
	} else {
		padding := size - len(remove) - len(groupID) - rowBytes(rows[0]) - rowBytes(rows[1])
		rows[0].Description += strings.Repeat("a", padding/2)
		rows[1].Description += strings.Repeat("b", padding-padding/2)
	}
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		if group {
			data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: groupID, Scope: "Workspace", Name: groupID, ResourceType: "project"})
		}
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: remove, Name: remove, GroupID: groupID, Scope: "Workspace", ResourceType: "project"},
			domain.IssueLabel{ID: keep, Name: keep, Scope: "Workspace", ResourceType: "project"})
		for _, row := range rows {
			row.LabelIDs = []string{remove, keep}
			data.ProjectTemplates = append(data.ProjectTemplates, row)
		}
	})
	s.authDisabled, s.uploadPath = false, t.TempDir()
	handler := db.handlerFor(t, s, true)
	var hooks, realtime []string
	s.store.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e.ID) })
	s.store.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e.ID) })
	status, events := 204, 1
	if oversizedLast {
		status, events = 500, 0
		for i := range rows {
			rows[i].LabelIDs = []string{remove, keep}
		}
	}
	requestJSON[any](t, handler, "DELETE", path, nil, status)
	if len(hooks) != events || !slices.Equal(hooks, realtime) {
		t.Fatalf("webhook ids %v, realtime ids %v", hooks, realtime)
	}
	for _, state := range []string{"installed", "reloaded"} {
		if state == "reloaded" {
			if err := s.store.ReloadWorkspaceFromSQLForTesting(t.Context(), db.key); err != nil {
				t.Fatal(err)
			}
		}
		data, ok := s.store.WorkspaceMetadata(db.key)
		if !ok || slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == remove }) != oversizedLast {
			t.Fatalf("%s label directory disagrees with deletion result", state)
		}
		for _, want := range rows {
			if !slices.ContainsFunc(data.ProjectTemplates, func(got domain.ProjectTemplate) bool {
				return got.ID == want.ID && got.Description == want.Description && slices.Equal(got.LabelIDs, want.LabelIDs)
			}) {
				t.Fatalf("%s template %s has unexpected description or labels", state, want.ID)
			}
		}
	}
}
