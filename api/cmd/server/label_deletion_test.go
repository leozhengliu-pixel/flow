package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func TestLabelDeletionEscapedIDs(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "label.created", "label/one", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "label/one", Name: "One", Scope: "Workspace", ResourceType: "issue"})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "a/default-favorites", Name: "Favorites", Scope: "Workspace", ResourceType: "issue"})
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "group/two", Name: "Two", Scope: team, ResourceType: "issue"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/labels/label%2Fone", "/api/labels/a%2Fdefault-favorites", "/api/teams/" + team + "/label-groups/group%2Ftwo"} {
		w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodDelete, path, ws)
		if w.Code != http.StatusNoContent {
			t.Errorf("delete %s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestLabelDeletionPreservesScopeAndMissingResourceResponses(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "labels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	teamID := data.Teams[0].ID
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), data.Workspace.URLKey, "label.created", "scoped-label", nil, func(next *domain.Bootstrap) error {
		next.Labels = append(next.Labels, domain.IssueLabel{ID: "scoped-label", Name: "Team label", Scope: teamID}, domain.IssueLabel{ID: "workspace-label", Name: "Workspace label", Scope: "Workspace", ResourceType: "project"})
		next.LabelGroups = append(next.LabelGroups, domain.LabelGroup{ID: "private-group", Name: "Private group", Scope: teamID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
	requestJSON[any](t, handler, http.MethodDelete, "/api/labels/scoped-label", nil, http.StatusNotFound)
	requestJSON[any](t, handler, http.MethodDelete, "/api/label-groups/private-group", nil, http.StatusNotFound)
	requestJSON[any](t, handler, http.MethodDelete, "/api/teams/"+teamID+"/labels/workspace-label", nil, http.StatusNotFound)
	requestJSON[any](t, handler, http.MethodDelete, "/api/labels/workspace-label", nil, http.StatusNoContent)
	requestJSON[any](t, handler, http.MethodDelete, "/api/labels/workspace-label", nil, http.StatusNotFound)
	requestJSON[any](t, handler, http.MethodDelete, "/api/teams/"+teamID+"/labels/scoped-label", nil, http.StatusNoContent)
	metadata, _ := repo.WorkspaceMetadata(data.Workspace.URLKey)
	if slices.ContainsFunc(metadata.Labels, func(label domain.IssueLabel) bool { return label.ID == "scoped-label" || label.ID == "workspace-label" }) {
		t.Fatal("deleted label is cached")
	}
}

func TestLabelDeletionRacesUnarchive(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "labels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	handler := newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
	label := requestJSON[domain.IssueLabel](t, handler, http.MethodPost, "/api/labels", map[string]string{"name": "Disposable"}, http.StatusCreated)
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Keeps its version until the cascade", "labelIds": []string{label.ID}}, http.StatusCreated)
	path := "/api/labels/" + label.ID
	requestJSON[domain.IssueLabel](t, handler, http.MethodPatch, path, map[string]string{"archivedAt": "2026-11-01T00:00:00Z"}, http.StatusOK)
	start := make(chan struct{})
	type result struct {
		method string
		status int
	}
	done := make(chan result, 2)
	for _, method := range []string{http.MethodDelete, http.MethodPatch} {
		go func() {
			<-start
			r := httptest.NewRequest(method, path, strings.NewReader(`{"archivedAt":""}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			done <- result{method, w.Code}
		}()
	}
	close(start)
	for range 2 {
		got := <-done
		if got.method == http.MethodDelete && got.status != http.StatusNoContent || got.method == http.MethodPatch && got.status != http.StatusOK && got.status != http.StatusNotFound {
			t.Fatalf("unexpected response: %+v", got)
		}
	}
	requestJSON[any](t, handler, http.MethodPatch, path, map[string]string{"archivedAt": ""}, http.StatusNotFound)
	requestJSON[any](t, handler, http.MethodGet, "/api/issue-labels/"+label.ID, nil, http.StatusNotFound)
	legacy := requestJSON[[]domain.IssueLabel](t, handler, http.MethodGet, "/api/labels?resourceType=issue", nil, http.StatusOK)
	paged := requestJSON[struct {
		Nodes []domain.IssueLabel `json:"nodes"`
	}](t, handler, http.MethodGet, "/api/issue-labels?first=100", nil, http.StatusOK)
	for _, directory := range [][]domain.IssueLabel{legacy, paged.Nodes} {
		if slices.ContainsFunc(directory, func(item domain.IssueLabel) bool { return item.ID == label.ID }) {
			t.Fatal("label directory returned the deleted label before cleanup")
		}
	}
	legacyIssues := requestJSON[issueQueryResponse](t, handler, http.MethodGet, "/api/issues?limit=100", nil, http.StatusOK)
	index := slices.IndexFunc(legacyIssues.Items, func(item domain.Issue) bool { return item.ID == issue.ID })
	if index < 0 {
		t.Fatal("legacy issue list lost the issue")
	}
	detail := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+issue.ID, nil, http.StatusOK)
	for _, visible := range []domain.Issue{legacyIssues.Items[index], detail} {
		if len(visible.Labels) != 0 || visible.Version != issue.Version {
			t.Fatalf("issue before cleanup: version %d labels %+v", visible.Version, visible.Labels)
		}
	}
}
