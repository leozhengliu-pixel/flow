package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type scaleDocRoutesOutcome struct {
	code int
	body string
}

// scaleDocRoutesServe runs one request through the real authentication and
// workspace authorization (a session cookie, or an API key) and the mux, as
// the server does.
func scaleDocRoutesServe(f policyDifferentialFixture, source *store.SQLiteStore, token string, user domain.User, key *domain.APIKey, method, path string, body any) scaleDocRoutesOutcome {
	service := &server{store: source, realtime: newRealtimeHub(), uploadPath: f.testingT.TempDir()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/documents/{id}", service.getDocument)
	mux.HandleFunc("PATCH /api/documents/{id}", service.updateDocument)
	mux.HandleFunc("PATCH /api/projects/{id}", service.updateProject)
	w := httptest.NewRecorder()
	if key == nil {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		service.withColdMetadataRouteMux(mux, service.authenticate(mux)).ServeHTTP(w, r)
	} else {
		r := f.literalRequest(user, key, body)
		r.Method, r.URL.Path = method, path
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		service.withColdMetadataRouteMux(mux, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if service.authorizeWorkspaceRequest(w, r, user) {
				mux.ServeHTTP(w, r)
			}
		})).ServeHTTP(w, r)
	}
	return scaleDocRoutesOutcome{w.Code, normalizeDocRoutesBody(w.Body.String())}
}

// normalizeDocRoutesBody drops the request id and the clock fields of a
// successful write response; permission answers and bodies compare exactly.
func normalizeDocRoutesBody(raw string) string {
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return raw
	}
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, item := range t {
				switch k {
				case "requestId", "updatedAt", "createdAt":
					delete(t, k)
				default:
					walk(item)
				}
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(value)
	out, _ := json.Marshal(value)
	return string(out)
}

func TestScaleDocRoutesGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")

	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("docroutes-")
		var private string
		if err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.doc_routes_seed", "", nil, func(data *domain.Bootstrap) error {
			for _, team := range data.Teams {
				if strings.HasPrefix(team.ID, "m2-private-") {
					private = team.ID
				}
			}
			data.Documents = []domain.Document{
				{ID: prefix + "team", Title: "Team document", Content: "body", Creator: data.Viewer, Version: 3, TeamIDs: []string{f.public}, ProjectIDs: []string{prefix + "project", prefix + "listed"}},
				{ID: prefix + "editor", Title: "Editor grant", Content: "body", Creator: data.Viewer, Version: 3, TeamIDs: []string{f.public}, Permissions: []domain.DocumentPermission{
					{SubjectType: "user", SubjectID: f.principals[1].user.ID, Role: "editor"},
					{SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "viewer"},
					{SubjectType: "user", SubjectID: f.principals[3].user.ID, Role: "commenter"},
				}},
				{ID: prefix + "private", Title: "Private document", Content: "body", Creator: data.Viewer, Version: 3, TeamIDs: []string{private}},
				{ID: prefix + "workspace", Title: "Workspace viewer", Content: "body", Creator: data.Viewer, Version: 3, Permissions: []domain.DocumentPermission{{SubjectType: "workspace", Role: "viewer"}}},
				{ID: prefix + "inherited", Title: "Inherited", Content: "body", Creator: data.Viewer, Version: 3, InheritedTeamIDs: []string{private}},
			}
			data.Projects = append(data.Projects,
				domain.Project{ID: prefix + "project", Name: "Doc routes project", TeamIDs: []string{f.public}, Summary: "before"},
				domain.Project{ID: prefix + "listed", Name: "Listed project", TeamIDs: []string{private}, Resources: []domain.ProjectResource{{ID: prefix + "team", Title: "Team document"}}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		tokens := map[string]string{}
		for _, principal := range f.principals {
			_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			tokens[principal.user.ID] = token
		}
		serve := func(source *store.SQLiteStore, user domain.User, key *domain.APIKey, method, path string, body any) scaleDocRoutesOutcome {
			return scaleDocRoutesServe(f, source, tokens[user.ID], user, key, method, path, body)
		}
		keys := []*domain.APIKey{nil,
			{ID: prefix + "all", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"},
			{ID: prefix + "selected", Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{ID: prefix + "empty", Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{}},
			{ID: prefix + "readonly", Scopes: []string{"read"}, TeamRestriction: "all"},
		}
		refs := []string{"team", "editor", "private", "workspace", "inherited", "missing"}
		visible := map[string][]string{
			"admin-private-outsider":  {"team", "editor", "workspace"},
			"admin":                   {"team", "editor", "private", "workspace", "inherited"},
			"member-private-outsider": {"team", "editor", "workspace"},
			"guest-explicit":          {"team", "editor", "workspace"},
			"sub-team-inheritance":    {"private", "workspace", "inherited"},
		}
		state := "warm"
		check := func(user domain.User, key *domain.APIKey, method, path string, body any, want int) scaleDocRoutesOutcome {
			t.Helper()
			got := serve(f.probe, user, key, method, path, body)
			if got.code != want {
				name := "session"
				if key != nil {
					name = strings.TrimPrefix(key.ID, prefix)
				}
				t.Fatalf("%s/%s/%s %s %s returned %d, want %d", state, user.DisplayName, name, method, strings.ReplaceAll(path, prefix, ""), got.code, want)
			}
			return got
		}
		for _, state = range []string{"warm", "reloaded"} {
			if state == "reloaded" {
				if err := f.probe.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			for _, principal := range f.principals {
				for _, key := range keys {
					for _, ref := range refs {
						id := prefix + ref
						// Reload adds an explicit owner grant to the seeded legacy rows.
						creatorGrant := state == "reloaded" && principal.user.ID == f.data.Viewer.ID && (ref == "private" || ref == "inherited")
						// With an explicit ACL, the inherited-only document needs a grant or a filing team.
						legacyInheritance := state == "warm" || ref != "inherited" || principal.name != "sub-team-inheritance"
						readable := creatorGrant || legacyInheritance && slices.Contains(visible[principal.name], ref)
						if key != nil && key.TeamRestriction == "selected" {
							readable = readable && len(key.TeamIDs) != 0 && (ref == "team" || ref == "editor")
						}
						status := http.StatusNotFound
						if readable {
							status = http.StatusOK
						}
						result := check(principal.user, key, http.MethodGet, "/api/documents/"+id, nil, status)
						if readable {
							doc := decodeInto[domain.Document](t, []byte(result.body))
							if doc.ID != id || doc.Version != 3 || doc.Content != "body" || doc.Creator.ID != f.data.Viewer.ID {
								t.Fatalf("%s lost document identity, version, body or creator", ref)
							}
							if creatorGrant && !slices.ContainsFunc(doc.Permissions, func(p domain.DocumentPermission) bool {
								return p.SubjectType == "user" && p.SubjectID == doc.Creator.ID && p.Role == "owner"
							}) {
								t.Fatalf("%s reload lost the creator grant", ref)
							}
							if ref == "team" {
								links := []string{prefix + "project"}
								if key == nil || key.TeamRestriction == "all" {
									links = append(links, prefix+"listed")
								}
								if !slices.Equal(doc.ProjectIDs, links) {
									t.Errorf("%s team document links=%v, want %v", principal.name, doc.ProjectIDs, links)
								}
							}
						}
						status = http.StatusForbidden
						if readable && (principal.name == "admin" || principal.name == "admin-private-outsider") {
							status = http.StatusConflict
						}
						result = check(principal.user, key, http.MethodPatch, "/api/documents/"+id, map[string]any{"title": "Conflict", "expectedVersion": 99}, status)
						if status == http.StatusConflict {
							receipt := decodeInto[struct {
								Code    string
								Current domain.Document
							}](t, []byte(result.body))
							if receipt.Code != "VERSION_CONFLICT" || receipt.Current.ID != id || receipt.Current.Version != 3 {
								t.Fatalf("%s unexpected conflict receipt: %.300s", ref, result.body)
							}
						}
					}
				}
			}
		}
		for _, principal := range f.principals {
			for _, key := range keys {
				status, invalid := http.StatusOK, http.StatusBadRequest
				if key != nil && key.TeamRestriction == "selected" && len(key.TeamIDs) == 0 {
					status, invalid = http.StatusForbidden, http.StatusForbidden
				}
				check(principal.user, key, http.MethodPatch, "/api/projects/"+prefix+"project", map[string]any{"summary": "before"}, status)
				check(principal.user, key, http.MethodPatch, "/api/projects/"+prefix+"nope", map[string]any{"summary": "x"}, http.StatusForbidden)
				check(principal.user, key, http.MethodPatch, "/api/projects/"+prefix+"project", map[string]any{"statusId": prefix + "nostatus"}, invalid)
			}
		}
		// Pin the version and author across an allowed edit or refusal and a SQL reload.
		for _, principal := range f.principals {
			id := prefix + "editor"
			before := mustDocument(t, repo, workspace, id)
			title := "Edited by " + principal.name
			status := http.StatusForbidden
			if principal.name == "admin" || principal.name == "admin-private-outsider" {
				status = http.StatusOK
			}
			check(principal.user, nil, http.MethodPatch, "/api/documents/"+id, map[string]any{"title": title}, status)
			got := mustDocument(t, repo, workspace, id)
			if status == http.StatusOK {
				if got.Title != title || got.Version != before.Version+1 || got.Creator.ID != f.data.Viewer.ID || got.UpdatedBy == nil || got.UpdatedBy.ID != principal.user.ID {
					t.Fatalf("%s edit lost its title, authors or version", principal.name)
				}
			} else if got.Title != before.Title || got.Version != before.Version {
				t.Fatalf("%s refused edit committed", principal.name)
			}
		}
		for _, principal := range f.principals {
			id, summary := prefix+"project", "by "+principal.name
			check(principal.user, nil, http.MethodPatch, "/api/projects/"+id, map[string]any{"summary": summary}, http.StatusOK)
			if got := mustProject(t, repo, workspace, id); got.Summary != summary || !slices.Equal(got.TeamIDs, []string{f.public}) {
				t.Fatalf("%s project edit did not persist its summary and team", principal.name)
			}
		}
		if got := mustDocument(t, repo, workspace, prefix+"private"); got.Title != "Private document" || got.Version != 3 {
			t.Fatal("a refused or conflicting edit changed the private document")
		}
	}
}

func mustDocument(t *testing.T, repo *store.SQLiteStore, workspace, id string) domain.Document {
	t.Helper()
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	data, _ := repo.BootstrapFor(workspace)
	for _, document := range data.Documents {
		if document.ID == id {
			return document
		}
	}
	t.Fatalf("document %s missing", id)
	return domain.Document{}
}

func mustProject(t *testing.T, repo *store.SQLiteStore, workspace, id string) domain.Project {
	t.Helper()
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	data, _ := repo.BootstrapFor(workspace)
	for _, project := range data.Projects {
		if project.ID == id {
			return project
		}
	}
	t.Fatalf("project %s missing", id)
	return domain.Project{}
}
