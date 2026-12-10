package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The paged issue bootstrap leaves project descriptions and document bodies
// to the record reads the project overview and the document page use; those
// reads return them only to people who may read the record.
func TestPagedIssueBootstrapLeavesBodiesToRecordReads(t *testing.T) {
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := issueBootstrapRoutesSeed(t, repo)
	workspace, owner, outsider := f.data.Workspace.URLKey, f.data.Viewer, f.principals[2].user
	private, privateDocument, description, content := "", idgen.New("bodies-private-document-"), "", ""
	const privateBody = "BODIES_PRIVATE_DOCUMENT_BODY"
	stamp := time.Date(2026, time.December, 10, 1, 2, 3, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "bodies.seed", "", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			if team.Private && strings.HasPrefix(team.ID, "m2-private-") {
				private = team.ID
			}
		}
		for _, project := range data.Projects {
			if project.ID == f.project {
				description = project.Description
			}
		}
		for _, document := range data.Documents {
			if document.ID == f.document {
				content = document.Content
			}
		}
		data.Documents = append(data.Documents, domain.Document{
			ID: privateDocument, SlugID: privateDocument, Title: "Private document", Content: privateBody,
			Creator: data.Viewer, ProjectIDs: []string{}, TeamIDs: []string{private}, CreatedAt: stamp, UpdatedAt: stamp,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(description) < 10000 || len(content) < 10000 || private == "" {
		t.Fatal("fixture lacks long bodies or a private team")
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(t *testing.T, s *server, handler http.HandlerFunc, user domain.User, method, path, id string, body any) *httptest.ResponseRecorder {
		t.Helper()
		r := f.literalRequest(user, nil, body)
		r.Method, r.URL.Path = method, path
		if id != "" {
			r.SetPathValue("id", id)
		}
		r, closeRead := beginRequestResourceReads(r)
		defer closeRead()
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	for _, mode := range []struct {
		name, cache string
		source      *store.SQLiteStore
	}{{"flag-off", "0", repo}, {"bounded", "0", view}, {"resident", "268435456", view}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", mode.cache)
			s := &server{store: mode.source}
			for _, projection := range []string{"", "project-list", "issue-detail"} {
				r := f.literalRequest(owner, nil, nil)
				r.Method, r.URL.Path = http.MethodGet, "/api/issue-records/bootstrap"
				r.Header.Set("X-Flow-Projection", projection)
				r, closeRead := beginRequestResourceReads(r)
				w := httptest.NewRecorder()
				serveDetachedLegacyJSON(w, r, http.HandlerFunc(s.issueRecordsBootstrap))
				closeRead()
				var data domain.Bootstrap
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil {
					t.Fatalf("projection %q: status %d", projection, w.Code)
				}
				if bytes.Contains(w.Body.Bytes(), []byte(strings.Repeat("whole bootstrap body ", 40))) || bytes.Contains(w.Body.Bytes(), []byte(strings.Repeat("document body ", 60))) {
					t.Fatalf("projection %q sent a project description or document body", projection)
				}
				index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == f.project })
				documentIndex := slices.IndexFunc(data.Documents, func(document domain.Document) bool { return document.ID == f.document })
				if projection != "" {
					// The directory projections keep their own shape.
					if index >= 0 && data.Projects[index].DescriptionOmitted || documentIndex >= 0 && data.Documents[documentIndex].ContentOmitted {
						t.Fatalf("projection %q marked bodies it never carried", projection)
					}
					continue
				}
				if index < 0 || documentIndex < 0 {
					t.Fatal("paged bootstrap lost the project or the document")
				}
				project, document := data.Projects[index], data.Documents[documentIndex]
				if project.Description != "" || !project.DescriptionOmitted || project.DescriptionRevisions != nil ||
					project.DescriptionPreview != string([]rune(description)[:store.ResourceBodyPreviewRunes]) {
					t.Fatalf("paged project kept its description or lost its preview: omitted=%t preview=%q", project.DescriptionOmitted, project.DescriptionPreview)
				}
				if document.Content != "" || document.ContentData != nil || !document.ContentOmitted ||
					document.ContentPreview != string([]rune(content)[:store.ResourceBodyPreviewRunes]) {
					t.Fatalf("paged document kept its body or lost its preview: omitted=%t preview=%q", document.ContentOmitted, document.ContentPreview)
				}
			}
			if mode.name == "bounded" {
				// The bounded projection leaves the bodies out itself: it marks
				// the rows and cuts the previews without tokenizing the bodies.
				for _, omit := range []bool{false, true} {
					ctx := t.Context()
					if omit {
						ctx = store.WithPagedBootstrapBodiesOmitted(ctx)
					}
					read, err := view.BeginIssueBootstrapRead(ctx, workspace, owner.ID, nil)
					if err != nil {
						t.Fatal(err)
					}
					index := slices.IndexFunc(read.Data.Projects, func(project domain.Project) bool { return project.ID == f.project })
					documentIndex := slices.IndexFunc(read.Data.Documents, func(document domain.Document) bool { return document.ID == f.document })
					if index < 0 || documentIndex < 0 {
						read.Close()
						t.Fatal("bounded read lost the project or the document")
					}
					project, document := read.Data.Projects[index], read.Data.Documents[documentIndex]
					read.Close()
					if omit && (project.Description != "" || !project.DescriptionOmitted || document.Content != "" || !document.ContentOmitted ||
						project.DescriptionPreview != string([]rune(description)[:store.ResourceBodyPreviewRunes]) ||
						document.ContentPreview != string([]rune(content)[:store.ResourceBodyPreviewRunes])) {
						t.Fatalf("bounded projection kept a body or lost a preview: omitted=%t/%t", project.DescriptionOmitted, document.ContentOmitted)
					}
					if !omit && (project.Description == "" || project.DescriptionOmitted || document.Content == "" || document.ContentOmitted) {
						t.Fatal("bounded projection omitted bodies its caller did not ask to omit")
					}
				}
			}
			// The project overview reads the description from the project's detail read.
			w := serve(t, s, s.getProjectRecord, owner, http.MethodGet, "/api/projects/"+f.project, f.project, nil)
			var record domain.Project
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &record) != nil || record.Description != description || record.DescriptionOmitted {
				t.Fatalf("project read did not return the description: status %d", w.Code)
			}
			// A member outside the private team gets neither its project nor its document.
			w = serve(t, s, s.getProjectRecord, outsider, http.MethodGet, "/api/projects/m2-unrelated", "m2-unrelated", nil)
			if w.Code == http.StatusOK || bytes.Contains(w.Body.Bytes(), []byte("unrelated body")) {
				t.Fatalf("outsider read a private team's project description: status %d", w.Code)
			}
			// The document page reads the body from the document.
			w = serve(t, s, s.getDocument, owner, http.MethodGet, "/api/documents/"+f.document, f.document, nil)
			var loaded domain.Document
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &loaded) != nil || loaded.Content != content || loaded.ContentOmitted {
				t.Fatalf("document read did not return the body: status %d", w.Code)
			}
			w = serve(t, s, s.getDocument, outsider, http.MethodGet, "/api/documents/"+privateDocument, privateDocument, nil)
			if w.Code == http.StatusOK || bytes.Contains(w.Body.Bytes(), []byte(privateBody)) {
				t.Fatalf("outsider read a private team's document body: status %d", w.Code)
			}
		})
	}
}
