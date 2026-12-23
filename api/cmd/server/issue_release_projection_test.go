package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestIssueReleaseProjection(t *testing.T) {
	f := newCommentToolFixture(t)
	private, _ := f.privateIssue(t)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": "Private project", "teamIds": []string{private}}, f.key, http.StatusCreated)
	f.secrets["selected"] = scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.data.Teams[0].ID})
	for _, kind := range []string{"issue-records", "issues"} {
		t.Run(kind, func(t *testing.T) {
			path := "/api/" + kind + "/" + f.issue + "/releases"
			hidden, visible := idgen.New("rel_"), idgen.New("rel_")
			f.change(t, func(data *domain.Bootstrap) {
				data.Releases = append(data.Releases,
					domain.Release{ID: hidden, Name: "Independent", ProjectIDs: []string{project.ID}, CreatedAt: project.CreatedAt, UpdatedAt: project.UpdatedAt},
					domain.Release{ID: visible, Name: "Shared", ProjectIDs: []string{f.project}, CreatedAt: project.CreatedAt, UpdatedAt: project.UpdatedAt})
			})
			status, view := f.send(t, "selected", http.MethodGet, "/api/releases", nil)
			if status != 200 || strings.Contains(view, hidden) || !strings.Contains(view, visible) {
				t.Fatalf("GET %d: unexpected project selection", status)
			}
			put := func(caller, id string, want int) {
				t.Helper()
				status, _ := f.send(t, caller, http.MethodPut, path, map[string]any{"releaseIds": []string{id}})
				if status != want {
					t.Errorf("%s PUT %d, want %d", caller, status, want)
				}
			}
			put("selected", visible, 200)
			put("selected", hidden, 403)
			data, ok := f.repository.WorkspaceMetadataFields(f.key, "releases")
			if !ok || slices.ContainsFunc(data.Releases, func(r domain.Release) bool { return r.ID == hidden && slices.Contains(r.IssueIDs, f.issue) }) {
				t.Error("expected original project links")
			}
			put("admin", hidden, 200)
			put("app", visible, 403)
		})
	}
}
