package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// TestScaleProjectLinkedDocumentHTTPBudget creates, edits and deletes a
// document linked to a project, and adds, edits and removes a project link,
// through the API with bounded metadata on, in a workspace with one project
// and in one with 400 more projects that carry progress history. Each request
// issues the same SQL statements at both sizes and answers the same shapes:
// the linked project's row is a point write. Before, a project-linked
// document create read every project of the workspace several times and took
// 10-28 s with about 4,600 projects; a team document took under 0.5 s.
func TestScaleProjectLinkedDocumentHTTPBudget(t *testing.T) {
	for _, name := range []string{"FLOW_RECORD_HYDRATION", "FLOW_RECORD_JOURNAL", "FLOW_SYNC_V2", "FLOW_INDEXED_READS", "FLOW_SYNC_MANIFEST", "FLOW_METADATA_CATALOG"} {
		t.Setenv(name, "on")
	}
	const target = "project-00000"
	type cost struct {
		statements int
		elapsed    time.Duration
	}
	measure := func(t *testing.T, size int) map[string]cost {
		// A shared external database holds both sizes' workspaces.
		workspace := fmt.Sprintf("linkbudget-%d-%d", size, time.Now().UnixNano()%1_000_000_000)
		t.Setenv("FLOW_BOUNDED_METADATA", "off")
		config := platformDatabaseFixtureScaleDatabaseConfig(t)
		repo, err := store.OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		var handler http.Handler
		statements := 0
		call := func(method, path string, input any, want int, output any) cost {
			t.Helper()
			var body []byte
			if input != nil {
				body, _ = json.Marshal(input)
			}
			r := httptest.NewRequest(method, path, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", workspace)
			statements = 0
			r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements++ }))
			w := httptest.NewRecorder()
			began := time.Now()
			handler.ServeHTTP(w, r)
			elapsed := time.Since(began)
			if w.Code != want {
				t.Fatalf("%s %s: status %d, want %d: %.300s", method, path, w.Code, want, w.Body.String())
			}
			if output != nil {
				if err := json.Unmarshal(w.Body.Bytes(), output); err != nil {
					t.Fatal(err)
				}
			}
			return cost{statements, elapsed}
		}
		handler = newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
		call(http.MethodPost, "/api/workspaces", map[string]any{"name": "Link budget", "urlKey": workspace, "region": "us"}, http.StatusCreated, nil)
		var team string
		at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		for start := 0; start < size; start += 100 {
			if err := repo.MutateWorkspace(t.Context(), workspace, "seed.projects", "", nil, func(data *domain.Bootstrap) error {
				team = data.Teams[0].ID
				for index := start; index < min(size, start+100); index++ {
					id := fmt.Sprintf("project-%05d", index)
					history := make([]domain.ProjectProgressHistoryPoint, 60)
					for point := range history {
						history[point] = domain.ProjectProgressHistoryPoint{Date: at.AddDate(0, 0, point), Value: float64(point)}
					}
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Project " + id, Description: strings.Repeat("Unrelated description. ", 80),
						TeamIDs: []string{team}, Status: data.ProjectStatuses[0], ProgressHistory: history, ScopeHistory: history,
						Resources: []domain.ProjectResource{{ID: id + "-link", ProjectID: id, Type: "link", Title: "Link", URL: "https://example.com/" + id, PinnedTeamIDs: []string{}}}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		_ = repo.Close()
		t.Setenv("FLOW_BOUNDED_METADATA", "on")
		if repo, err = store.OpenDatabase(config); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := repo.DeleteWorkspace(ctx, workspace); err != nil {
				t.Errorf("clean up the workspace: %v", err)
			}
			_ = repo.Close()
		})
		if !repo.BoundedMetadataEnabled() {
			t.Fatal("bounded metadata is off")
		}
		handler = newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
		resources := func() []domain.ProjectResource {
			var project domain.Project
			call(http.MethodGet, "/api/projects/"+target, nil, http.StatusOK, &project)
			return project.Resources
		}
		linkedTo := func(id string) bool {
			return slices.ContainsFunc(resources(), func(resource domain.ProjectResource) bool { return resource.ID == id && resource.Type == "document" })
		}
		// Warm both create shapes.
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Warm team", "teamIds": []string{team}}, http.StatusCreated, nil)
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Warm linked", "projectIds": []string{target}}, http.StatusCreated, nil)
		costs := map[string]cost{}
		costs["team document create"] = call(http.MethodPost, "/api/documents", map[string]any{"title": "Team document", "teamIds": []string{team}}, http.StatusCreated, nil)
		var linked domain.Document
		costs["linked document create"] = call(http.MethodPost, "/api/documents", map[string]any{"title": "Linked document", "projectIds": []string{target}}, http.StatusCreated, &linked)
		if linked.ID == "" || !slices.Equal(linked.ProjectIDs, []string{target}) || linked.Title != "Linked document" {
			t.Fatalf("the linked create answered %+v", linked)
		}
		if !linkedTo(linked.ID) {
			t.Fatal("the linked document is not a resource of its project")
		}
		var resource domain.ProjectResource
		costs["project link create"] = call(http.MethodPost, "/api/projects/"+target+"/resources", map[string]any{"url": "https://example.com/spec", "title": "Spec"}, http.StatusCreated, &resource)
		if resource.ID == "" || resource.ProjectID != target || resource.Title != "Spec" {
			t.Fatalf("the link create answered %+v", resource)
		}
		costs["project link edit"] = call(http.MethodPatch, "/api/projects/"+target+"/resources/"+resource.ID, map[string]any{"title": "Spec v2"}, http.StatusOK, &resource)
		if resource.Title != "Spec v2" {
			t.Fatalf("the link edit answered %+v", resource)
		}
		costs["project link delete"] = call(http.MethodDelete, "/api/projects/"+target+"/resources/"+resource.ID, nil, http.StatusNoContent, nil)
		var team2 domain.Document
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Relinked", "teamIds": []string{team}}, http.StatusCreated, &team2)
		var relinked domain.Document
		costs["document link edit"] = call(http.MethodPatch, "/api/documents/"+team2.ID, map[string]any{"projectIds": []string{target}}, http.StatusOK, &relinked)
		if !slices.Equal(relinked.ProjectIDs, []string{target}) || !linkedTo(team2.ID) {
			t.Fatal("the document link edit did not link the project")
		}
		costs["linked document delete"] = call(http.MethodDelete, "/api/documents/"+linked.ID, nil, http.StatusNoContent, nil)
		if linkedTo(linked.ID) || slices.ContainsFunc(resources(), func(item domain.ProjectResource) bool { return item.ID == resource.ID }) {
			t.Fatal("a deleted document or link is still a project resource")
		}
		return costs
	}
	small, large := measure(t, 1), measure(t, 401)
	names := make([]string, 0, len(small))
	for name := range small {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Logf("%s, 1 -> 401 projects: SQL %d -> %d, time %s -> %s", name, small[name].statements, large[name].statements, small[name].elapsed, large[name].elapsed)
		if small[name].statements != large[name].statements {
			t.Errorf("%s issued %d SQL statements with 400 unrelated projects, %d without", name, large[name].statements, small[name].statements)
		}
	}
}
