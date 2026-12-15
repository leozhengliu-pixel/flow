package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The issue-detail projection of a read served from the workspace's resident
// image clears project and document bodies in its own copy: the shared image
// keeps them for the next reader.
func TestIssueDetailProjectionLeavesResidentImageIntact(t *testing.T) {
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := issueBootstrapRoutesSeed(t, repo)
	workspace, owner := f.data.Workspace.URLKey, f.data.Viewer
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "268435456")
	s := &server{store: view}
	read := func(t *testing.T, projection string) domain.Bootstrap {
		t.Helper()
		r := f.literalRequest(owner, nil, nil)
		r.Method, r.URL.Path = http.MethodGet, "/api/issue-records/bootstrap"
		r.Header.Set("X-Flow-Projection", projection)
		r, closeRead := beginRequestResourceReads(r)
		defer closeRead()
		w := httptest.NewRecorder()
		serveDetachedLegacyJSON(w, r, http.HandlerFunc(s.issueRecordsBootstrap))
		var data domain.Bootstrap
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatalf("projection %q: status %d", projection, w.Code)
		}
		return data
	}
	// Prime the complete image before checking that detail omits bodies on a copy.
	read(t, "project-list")
	image, err := view.ResidentImageForTesting(store.WithResidentBootstrap(t.Context()), workspace)
	if err != nil || image == nil {
		t.Fatal("no resident image", err)
	}
	project := slices.IndexFunc(image.Projects, func(item domain.Project) bool { return item.ID == f.project })
	document := slices.IndexFunc(image.Documents, func(item domain.Document) bool { return item.ID == f.document })
	if project < 0 || document < 0 || image.Projects[project].Description == "" || image.Documents[document].Content == "" {
		t.Fatal("the resident image lacks the fixture's bodies")
	}
	hits := store.ResidentImageStatsForTesting()["hits"]
	for range 2 {
		detail := read(t, "issue-detail")
		if !detail.ResourceDetailsOmitted {
			t.Fatal("the issue-detail read was not projected")
		}
		for _, item := range detail.Projects {
			if item.Description != "" {
				t.Fatal("the issue-detail read sent a project description")
			}
		}
		for _, item := range detail.Documents {
			if item.Content != "" {
				t.Fatal("the issue-detail read sent a document body")
			}
		}
	}
	if store.ResidentImageStatsForTesting()["hits"] < hits+2 {
		t.Fatal("the issue-detail reads did not come from the resident image")
	}
	if cached, err := view.ResidentImageCheckForTesting(store.WithResidentBootstrap(t.Context()), workspace); err != nil || !cached {
		t.Fatal("the issue-detail projection changed the shared image", cached, err)
	}
	if image.Projects[project].Description == "" || image.Documents[document].Content == "" {
		t.Fatal("the issue-detail projection cleared bodies in the shared image")
	}
	// Flag off, signed in and in development mode: the installed copy keeps them too.
	for _, development := range []bool{false, true} {
		s = &server{store: repo, authDisabled: development}
		for range 2 {
			if detail := read(t, "issue-detail"); !detail.ResourceDetailsOmitted {
				t.Fatal("the flag-off issue-detail read was not projected", development)
			}
		}
		installed, ok := repo.WorkspaceMetadataForRead(t.Context(), workspace)
		project := slices.IndexFunc(installed.Projects, func(item domain.Project) bool { return item.ID == f.project })
		document := slices.IndexFunc(installed.Documents, func(item domain.Document) bool { return item.ID == f.document })
		if !ok || project < 0 || document < 0 || installed.Projects[project].Description == "" || installed.Documents[document].Content == "" {
			t.Fatal("the flag-off issue-detail projection cleared bodies in the installed workspace", development)
		}
	}
}
