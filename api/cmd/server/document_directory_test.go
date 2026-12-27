package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleDocumentDirectoryHTTPTable(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("p21-directory-http-")
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.directory_http", "", nil, func(data *domain.Bootstrap) error {
			private, child := "", ""
			for _, team := range data.Teams {
				if strings.HasPrefix(team.ID, "m2-private-") {
					private = team.ID
				}
				if strings.HasPrefix(team.ID, "m2-child-") {
					child = team.ID
				}
			}
			at := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
			data.Documents = []domain.Document{
				{ID: prefix + "first", Title: "Boundary", Content: "Start \u03a9 \u1e9e body-only", ContentState: "state-only", ContentData: map[string]any{"data-only": true}, Creator: data.Viewer, TeamIDs: []string{f.public}, UpdatedAt: at},
				{ID: prefix + "second", Title: "Second", Content: "Second body", Creator: data.Viewer, TeamIDs: []string{f.public}, UpdatedAt: at},
				{ID: prefix + "first", Title: "Duplicate", Content: "Other occurrence", Creator: data.Viewer, TeamIDs: []string{f.public}, UpdatedAt: at},
				{ID: prefix + "private", Title: "Private", Content: "Private body", Creator: data.Viewer, TeamIDs: []string{private}, UpdatedAt: at.Add(time.Hour)},
				{ID: prefix + "inherited", Title: "Inherited", Content: "Inherited body", Creator: data.Viewer, InheritedTeamIDs: []string{private}, UpdatedAt: at},
				{ID: prefix + "child", Title: "Child", Creator: data.Viewer, TeamIDs: []string{child}, UpdatedAt: at},
				{ID: prefix + "grant", Title: "Granted", Creator: data.Viewer, InheritedTeamIDs: []string{private}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: f.principals[3].user.ID, Role: "viewer"}}, UpdatedAt: at},
				{ID: prefix + "archived", Title: "Archived", Creator: data.Viewer, TeamIDs: []string{f.public}, ArchivedAt: &at, UpdatedAt: at},
				{ID: prefix + "large", Title: "Large", Content: strings.Repeat("legal body ", 7000), Creator: data.Viewer, TeamIDs: []string{f.public}, UpdatedAt: at},
			}
			for index := range data.Documents {
				data.Documents[index].Revisions = []domain.DocumentRevision{{ID: data.Documents[index].ID + "-history", Content: "Complete history", Author: data.Viewer, CreatedAt: at}}
			}
			data.Favorites = append(data.Favorites, domain.Favorite{ID: prefix + "-favorite", UserID: data.Viewer.ID, ResourceType: "document", ResourceID: prefix + "first"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		keys := []*domain.APIKey{nil,
			{ID: prefix + "unrestricted", Scopes: []string{"read"}},
			{ID: prefix + "empty", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}},
			{ID: prefix + "selected", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{ID: prefix + "app", Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
		}
		queries := []string{"", "archived=true", "archived=all", "teamId=" + f.public, "q=body-only", "q=" + url.QueryEscape("boundary start"), "q=" + url.QueryEscape("\u03c9"), "q=state-only", "q=data-only", "q=missing"}
		cases := 0
		for _, state := range []string{"warm", "reloaded", "canonical"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if state == "canonical" {
				if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, principal := range f.principals {
				for _, key := range keys {
					for _, query := range queries {
						serve := func(service *server) *httptest.ResponseRecorder {
							r := f.literalRequest(principal.user, key, nil)
							r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, "/api/documents", query
							w := httptest.NewRecorder()
							service.listDocuments(w, r)
							return w
						}
						want, got := serve(&server{store: repo}), serve(&server{store: f.probe})
						var before, after any
						beforeErr, afterErr := json.Unmarshal(want.Body.Bytes(), &before), json.Unmarshal(got.Body.Bytes(), &after)
						a, _ := json.Marshal(before)
						b, _ := json.Marshal(after)
						if want.Code != got.Code || beforeErr != nil || afterErr != nil || string(a) != string(b) {
							t.Fatalf("list differential state=%s principal=%s key=%+v query=%s status=%d/%d\nliteral=%s\nbounded=%s", state, principal.user.ID, key, query, want.Code, got.Code, a, b)
						}
						if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
							t.Fatal("list retained output work or decoded complete metadata")
						}
						cases++
					}
				}
			}
		}
		t.Logf("document directory exact HTTP cases=%d", cases)
	}
}

func TestScaleDocumentDirectoryEncodingLifetime(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.directory_encoder", "", nil, func(data *domain.Bootstrap) error {
			data.Documents = []domain.Document{{ID: idgen.New("p21-directory-encoder-"), Title: "Owned", Content: strings.Repeat("full body ", 10000), Creator: data.Viewer, TeamIDs: []string{f.public}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, f.data.Workspace.URLKey); err != nil {
			t.Fatal(err)
		}
		for _, spool := range []string{"0", "10485760"} {
			for _, exit := range []string{"normal", "canceled", "panic"} {
				t.Run(spool+"/"+exit, func(t *testing.T) {
					t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", spool)
					r := f.literalRequest(f.data.Viewer, nil, nil)
					r.Method, r.URL.Path = http.MethodGet, "/api/documents"
					ctx, cancel := context.WithCancel(r.Context())
					defer cancel()
					r = r.WithContext(ctx)
					w := &scaleResourceRequestWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{})}
					if exit == "canceled" {
						w.err = ctx.Err
					}
					if exit == "panic" {
						w.panicAt = "directory encoder panic"
					}
					done := make(chan any, 1)
					go func() {
						defer func() { done <- recover() }()
						(&server{store: f.probe}).listDocuments(w, r)
					}()
					select {
					case <-w.entered:
					case value := <-done:
						t.Fatalf("list did not reach writer: %v status=%d", value, w.Code)
					case <-time.After(20 * time.Second):
						t.Fatal("list writer did not start")
					}
					work := f.probe.MetadataWorkUsedForTesting()
					if spool == "0" && work == 0 || spool != "0" && work != 0 {
						close(w.resume)
						<-done
						t.Fatalf("producer/transport ownership differs: spool=%s work=%d", spool, work)
					}
					if exit == "canceled" {
						cancel()
						if f.probe.MetadataWorkUsedForTesting() != work {
							close(w.resume)
							<-done
							t.Fatal("cancellation released a still-active body encoder")
						}
					}
					close(w.resume)
					<-done
					if f.probe.MetadataWorkUsedForTesting() != 0 {
						t.Fatal("directory encoder retained work after completion")
					}
				})
			}
		}
	}
}

func TestScaleDocumentDirectoryUnknownDevelopmentWorkspace(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		r := f.literalRequest(f.data.Viewer, nil, nil)
		r.Method, r.URL.Path = http.MethodGet, "/api/documents"
		r.Header.Set("X-Workspace-Key", idgen.New("p21-directory-unknown-"))
		want, got := httptest.NewRecorder(), httptest.NewRecorder()
		(&server{store: repo, authDisabled: true}).listDocuments(want, r.Clone(r.Context()))
		(&server{store: f.probe, authDisabled: true}).listDocuments(got, r.Clone(r.Context()))
		if want.Code != http.StatusOK || got.Code != want.Code || want.Body.String() != "[]\n" || got.Body.String() != want.Body.String() {
			t.Fatalf("unknown development workspace differs: literal=%d %q bounded=%d %q", want.Code, want.Body.String(), got.Code, got.Body.String())
		}
		if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("unknown development workspace retained work or decoded metadata")
		}
	}
}

func TestDocumentDirectoryKeepsChildTeamLinks(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		ownerID, sharedID, child := idgen.New("child-document-"), idgen.New("shared-document-"), ""
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.document.child", ownerID, nil, func(data *domain.Bootstrap) error {
			for _, team := range data.Teams {
				if strings.HasPrefix(team.ID, "m2-child-") {
					child = team.ID
				}
			}
			if child == "" || data.TeamSettings[child].ParentTeamID == "" {
				return errors.New("expected a child team with a parent")
			}
			// Loading adds the creator's owner grant to both documents.
			data.Documents = []domain.Document{
				{ID: ownerID, Title: "Owner only", Creator: data.Viewer, InheritedTeamIDs: []string{child, f.public}},
				{ID: sharedID, Title: "Shared", Creator: data.Viewer, InheritedTeamIDs: []string{child, f.public},
					Permissions: []domain.DocumentPermission{{SubjectType: "workspace", Role: "viewer"}}},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		user := f.principals[4].user // member of the private parent
		key := &domain.APIKey{ID: idgen.New("child-key-"), Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{child}}
		service := &server{store: f.probe}
		get := func(ref string, req *http.Request) *httptest.ResponseRecorder {
			r, release := beginRequestResourceReads(req.Clone(req.Context()))
			defer release()
			r.Method, r.URL.Path = http.MethodGet, "/api/documents/"+ref
			r.SetPathValue("id", ref)
			w := httptest.NewRecorder()
			service.getDocument(w, r)
			return w
		}
		for _, credential := range []*domain.APIKey{nil, key} {
			r := f.request(user, credential, nil)
			if w := get(ownerID, r); w.Code != http.StatusNotFound {
				t.Fatalf("selected=%t owner-only detail status %d, want 404", credential != nil, w.Code)
			}
			want := []string{child, f.public}
			if credential != nil {
				want = credential.TeamIDs
			}
			w := get(sharedID, r)
			var detail domain.Document
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &detail) != nil || detail.ID != sharedID || !slices.Equal(detail.InheritedTeamIDs, want) {
				t.Fatalf("selected=%t shared detail status %d, teams %v, want %v", credential != nil, w.Code, detail.InheritedTeamIDs, want)
			}
			r.Method, r.URL.Path = http.MethodGet, "/api/documents"
			w = httptest.NewRecorder()
			service.listDocuments(w, r)
			var rows []domain.Document
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].ID != detail.ID || !slices.Equal(rows[0].InheritedTeamIDs, detail.InheritedTeamIDs) {
				t.Fatalf("selected=%t list differs from detail, status %d, rows %d", credential != nil, w.Code, len(rows))
			}
		}
	}
}

func TestDocumentListHeaderFilters(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		admin, member := f.principals[1].user, f.principals[2].user
		key := scaleKey(t, f.scalePlatformFixture, []string{"read"}, []string{f.public})
		at := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.document_filters", "", nil, func(data *domain.Bootstrap) error {
			private := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return strings.HasPrefix(team.ID, "m2-private-") })
			data.Documents = []domain.Document{
				{ID: "note", Icon: "diary", Creator: admin, TeamIDs: []string{f.public}},
				{ID: "member", Icon: "Diary", Creator: member, TeamIDs: []string{f.public}},
				{ID: "legacy", Icon: "Diary", TeamIDs: []string{f.public}},
				{ID: "private", Icon: "Diary", Creator: admin, TeamIDs: []string{data.Teams[private].ID}},
				{ID: "other-team", Icon: "Diary", Creator: admin, TeamIDs: []string{f.data.Teams[0].ID}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: member.ID, Role: "viewer"}}},
				{ID: "archived", Icon: "Diary", Creator: admin, TeamIDs: []string{f.public}, ArchivedAt: &at},
				{ID: "admin", Icon: "Diary", Creator: admin, TeamIDs: []string{f.public}, UpdatedAt: at.Add(time.Hour)},
			}
			for i := range data.Documents {
				d := &data.Documents[i]
				d.Title, d.Content, d.CreatedAt = d.ID, "body "+d.ID, at
				if d.UpdatedAt.IsZero() {
					d.UpdatedAt = at
				}
				d.Revisions = []domain.DocumentRevision{{ID: d.ID + "-revision", Content: "prior " + d.ID, Author: admin, CreatedAt: at}}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { documentListLoadHook = nil }()
		check := func(viewer domain.User, token, query string, want ...string) {
			t.Helper()
			var loaded, got []string
			documentListLoadHook = func(id string) { loaded = append(loaded, id) }
			w := resourceAccessScaleRead(t, f.scalePlatformFixture, f.principalClients[viewer.ID], token, http.MethodGet, "/api/documents?"+query, workspace)
			for _, d := range decodeRecorder[[]domain.Document](t, w, http.StatusOK) {
				got = append(got, d.ID)
				if d.Content != "body "+d.ID || len(d.Revisions) != 1 || d.Revisions[0].Content != "prior "+d.ID {
					t.Fatalf("wrong body or history for %s", d.ID)
				}
			}
			if !slices.Equal(got, want) || !slices.Equal(loaded, want) {
				t.Fatalf("%s: returned %v, loaded %v, want %v", query, got, loaded, want)
			}
		}
		creator := "creatorId=" + url.QueryEscape(" "+admin.ID+" ")
		filter := creator + "&icon=Diary"
		check(member, "", "creatorId="+url.QueryEscape(member.ID)+"&icon=Diary&includeMissingCreator=true", "member", "legacy")
		check(member, "", filter, "admin", "other-team")
		check(admin, "", "archived=false", "admin", "note", "member", "legacy", "private", "other-team")
		check(admin, "", filter, "admin", "private", "other-team")
		check(admin, "", filter+"&includeMissingCreator=true&archived=false", "admin", "legacy", "private", "other-team")
		check(admin, "", filter+"&archived=true", "archived")
		check(admin, "", filter+"&archived=all&q=body+admin", "admin")
		check(admin, "", creator, "admin", "note", "private", "other-team")
		check(admin, "", "icon=diary", "note")
		check(domain.User{}, key, filter, "admin")
		check(admin, "", "icon=unknown")
	}
}
