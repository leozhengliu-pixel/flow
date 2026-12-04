package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// documentAuthRoutesInWrapper reports whether the calling goroutine is inside one
// of the closed store wrappers. The SQL observer runs on the goroutine that
// issues the statement, so a statement a wrapper causes is attributed to it.
func documentAuthRoutesInWrapper() bool {
	pcs := make([]uintptr, 256)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "(*SQLiteStore).SelectedDocumentMetadata") {
			return true
		}
		if !more {
			return false
		}
	}
}

type documentAuthRoutesOutcome struct {
	Code   int
	Header http.Header
	Body   []byte
}

// documentAuthRoutesAuthorize runs workspace authorization and answers 204
// when a request would reach its handler. It also checks that the bounded
// authorizer leaves metadata work with no outstanding owner.
func documentAuthRoutesAuthorize(t *testing.T, f policyDifferentialFixture, source *store.SQLiteStore, user domain.User, key *domain.APIKey, token, method, path string, body any, development bool) (documentAuthRoutesOutcome, int) {
	t.Helper()
	var request *http.Request
	if key == nil && !development {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		request = httptest.NewRequest(method, path, bytes.NewReader(raw))
		request.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	} else {
		request = f.literalRequest(user, key, body)
		request.Method, request.URL.Path = method, path
	}
	inWrapper := 0
	request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) {
		if documentAuthRoutesInWrapper() {
			inWrapper++
		}
	}))
	decodes := source.WorkspaceMetadataDecodes()
	w := httptest.NewRecorder()
	func() {
		request, closeOutput := beginRequestResourceReads(request)
		defer closeOutput()
		service := &server{store: source, authDisabled: development}
		reached := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		if key == nil && !development {
			service.authenticate(reached).ServeHTTP(w, request)
		} else if service.authorizeWorkspaceRequest(w, request, user) {
			reached.ServeHTTP(w, request)
		}
	}()
	if source.BoundedMetadataEnabled() {
		if inWrapper != 0 {
			t.Fatalf("%s %s ran %d statements inside the unbounded wrapper", method, path, inWrapper)
		}
		if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes {
			t.Fatalf("%s %s leaked retained work or decoded the complete workspace", method, path)
		}
	}
	return documentAuthRoutesOutcome{Code: w.Code, Header: w.Header().Clone(), Body: slices.Clone(w.Body.Bytes())}, inWrapper
}

type documentAuthRoutesRoute struct {
	name, method, path string
	body               any
}

func documentAuthRoutesSeed(t *testing.T, f policyDifferentialFixture, repo *store.SQLiteStore) (private string, sessions map[string]string) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	stamp := time.Date(2025, time.March, 4, 5, 6, 7, 0, time.UTC)
	if err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.sw284_seed", "", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			if strings.HasPrefix(team.ID, "m2-private-") {
				private = team.ID
			}
		}
		archived := stamp
		data.Customers = append(data.Customers, domain.Customer{ID: "sw284-customer", Name: "SW284 customer"})
		data.Projects = append(data.Projects,
			domain.Project{ID: "sw284-public", Name: "Public", SlugID: "sw284-public-000000000284", TeamIDs: []string{f.public}, Initiatives: []string{"sw284-initiative"}},
			domain.Project{ID: "sw284-private", Name: "Private", SlugID: "sw284-private-000000000284", PreviousSlugIDs: []string{"sw284-old"}, TeamIDs: []string{private}},
			domain.Project{ID: "sw284-archived", Name: "Archived", TeamIDs: []string{f.public}, ArchivedAt: &archived},
			domain.Project{ID: "sw284-teamless", Name: "Teamless"},
		)
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: "sw284-initiative", Name: "Public initiative", LeadTeamID: f.public, ProjectIDs: []string{"sw284-public"}},
			domain.Initiative{ID: "sw284-private-initiative", Name: "Private initiative", LeadTeamID: private, ProjectIDs: []string{"sw284-private"}},
			domain.Initiative{ID: "sw284-empty-initiative", Name: "Empty initiative"},
		)
		data.ProjectRelations = append(data.ProjectRelations,
			domain.ProjectRelation{ID: "sw284-relation", ProjectID: "sw284-public", RelatedProjectID: "sw284-private", Type: "blocks", CreatedAt: stamp, UpdatedAt: stamp},
			domain.ProjectRelation{ID: "sw284-open-relation", ProjectID: "sw284-public", RelatedProjectID: "sw284-teamless", Type: "related", CreatedAt: stamp, UpdatedAt: stamp},
		)
		data.InitiativeRelations = append(data.InitiativeRelations,
			domain.InitiativeRelation{ID: "sw284-initiative-relation", InitiativeID: "sw284-initiative", RelatedInitiativeID: "sw284-private-initiative", Type: "related", CreatedAt: stamp, UpdatedAt: stamp},
		)
		project, err := json.Marshal(domain.Project{ID: "sw284-trashed", Name: "Trashed", TeamIDs: []string{private}})
		if err != nil {
			return err
		}
		document, err := json.Marshal(domain.Document{ID: "sw284-trashed-document", Title: "Trashed document", Creator: data.Viewer, TeamIDs: []string{f.public}})
		if err != nil {
			return err
		}
		secret, err := json.Marshal(domain.Document{ID: "sw284-secret-document", Title: "Secret document", Creator: data.Viewer, TeamIDs: []string{private}})
		if err != nil {
			return err
		}
		pipeline, err := json.Marshal(domain.ReleasePipeline{ID: "sw284-pipeline", Name: "Pipeline", TeamIDs: []string{f.public}})
		if err != nil {
			return err
		}
		data.Trash = append(data.Trash,
			domain.TrashEntry{ID: "sw284-trash-project", ResourceType: "project", ResourceID: "sw284-trashed", Title: "Trashed", Payload: project, TeamIDs: []string{private}, DeletedBy: data.Viewer, DeletedAt: stamp, ExpiresAt: stamp.Add(30 * 24 * time.Hour)},
			domain.TrashEntry{ID: "sw284-trash-document", ResourceType: "document", ResourceID: "sw284-trashed-document", Title: "Trashed document", Payload: document, TeamIDs: []string{f.public}, DeletedBy: data.Viewer, DeletedAt: stamp, ExpiresAt: stamp.Add(30 * 24 * time.Hour),
				Links: &domain.TrashLinks{ProjectResources: []domain.ProjectResource{{ID: "sw284-trashed-document", ProjectID: "sw284-public"}}}},
			domain.TrashEntry{ID: "sw284-trash-secret", ResourceType: "document", ResourceID: "sw284-secret-document", Title: "Secret document", Payload: secret, TeamIDs: []string{private}, DeletedBy: data.Viewer, DeletedAt: stamp, ExpiresAt: stamp.Add(30 * 24 * time.Hour)},
			domain.TrashEntry{ID: "sw284-trash-pipeline", ResourceType: "release_pipeline", ResourceID: "sw284-pipeline", Title: "Pipeline", Payload: pipeline, TeamIDs: []string{f.public}, DeletedBy: data.Viewer, DeletedAt: stamp, ExpiresAt: stamp.Add(30 * 24 * time.Hour)},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if private == "" {
		t.Fatal("private team missing")
	}
	sessions = map[string]string{}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		sessions[principal.user.ID] = token
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
		t.Fatal(err)
	}
	return private, sessions
}

func documentAuthRoutesCredentials(f policyDifferentialFixture, visit func(name string, user domain.User, key *domain.APIKey)) {
	for _, principal := range f.principals {
		for _, credential := range []struct {
			name string
			key  *domain.APIKey
		}{
			{"session", nil},
			{"unrestricted", &domain.APIKey{ID: "sw284-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"}},
			{"selected-empty", &domain.APIKey{ID: "sw284-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{}}},
			{"selected-set", &domain.APIKey{ID: "sw284-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
			{"app", &domain.APIKey{ID: "sw284-app", Actor: "app", Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
		} {
			visit(principal.name+"/"+credential.name, principal.user, credential.key)
		}
	}
}

func TestPortfolioWriteAuthorizationGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		_, sessions := documentAuthRoutesSeed(t, f, repo)
		writes := []documentAuthRoutesRoute{
			{"create-project", http.MethodPost, "/api/projects", map[string]any{"name": "SW284", "teamIds": []string{f.public}, "initiatives": []string{"sw284-private-initiative"}, "customers": []string{"sw284-customer"}, "dependencyIds": []string{"sw284-private"}}},
			{"edit-public", http.MethodPatch, "/api/projects/sw284-public", map[string]any{"name": "Renamed"}},
			{"edit-private", http.MethodPatch, "/api/projects/sw284-private", map[string]any{"name": "Renamed"}},
			{"edit-old-slug", http.MethodPatch, "/api/projects/sw284-old", map[string]any{"name": "Renamed"}},
			{"edit-slug", http.MethodPatch, "/api/projects/sw284-public-000000000284", map[string]any{"initiatives": []string{"sw284-private-initiative"}}},
			{"edit-archived", http.MethodPatch, "/api/projects/sw284-archived", map[string]any{"name": "Renamed"}},
			{"edit-teamless", http.MethodPatch, "/api/projects/sw284-teamless", map[string]any{"name": "Renamed"}},
			{"delete-trashed", http.MethodDelete, "/api/projects/sw284-trashed", nil},
			{"delete-missing", http.MethodDelete, "/api/projects/sw284-missing", nil},
			{"comment", http.MethodPost, "/api/projects/sw284-public/comments", map[string]any{"body": "hello"}},
			{"relation-create", http.MethodPost, "/api/projects/sw284-public/relations", map[string]any{"relatedProjectId": "sw284-private", "type": "blocks"}},
			{"relation-update", http.MethodPatch, "/api/projects/sw284-public/relations/sw284-relation", map[string]any{"type": "related"}},
			{"relation-delete-open", http.MethodDelete, "/api/projects/sw284-public/relations/sw284-open-relation", nil},
			{"create-initiative", http.MethodPost, "/api/initiatives", map[string]any{"name": "SW284", "projectIds": []string{"sw284-private"}, "parentInitiativeIds": []string{"sw284-initiative"}}},
			{"edit-initiative", http.MethodPatch, "/api/initiatives/sw284-initiative", map[string]any{"projectIds": []string{"sw284-public", "sw284-private"}}},
			{"edit-private-initiative", http.MethodPatch, "/api/initiatives/sw284-private-initiative", map[string]any{"name": "Renamed"}},
			{"delete-empty-initiative", http.MethodDelete, "/api/initiatives/sw284-empty-initiative", nil},
			{"initiative-relation-create", http.MethodPost, "/api/initiatives/sw284-initiative/relations", map[string]any{"relatedInitiativeId": "sw284-private-initiative", "type": "related"}},
			{"initiative-relation-delete", http.MethodDelete, "/api/initiatives/sw284-initiative/relations/sw284-initiative-relation", nil},
		}
		reads := []documentAuthRoutesRoute{
			{"read-public", http.MethodGet, "/api/projects/sw284-public", nil},
			{"read-private", http.MethodGet, "/api/projects/sw284-private", nil},
			{"read-old-slug", http.MethodHead, "/api/projects/sw284-old", nil},
			{"read-initiative", http.MethodGet, "/api/initiatives/sw284-private-initiative", nil},
			{"read-missing", http.MethodGet, "/api/initiatives/sw284-missing", nil},
		}
		routes := append(writes, reads...)
		const public = "edit-public edit-archived edit-teamless comment relation-delete-open read-public"
		const private = "create-project edit-private edit-old-slug edit-slug relation-create relation-update create-initiative edit-initiative edit-private-initiative initiative-relation-create initiative-relation-delete read-private read-old-slug read-initiative"
		documentAuthRoutesCredentials(f, func(name string, user domain.User, key *domain.APIKey) {
			t.Run(name, func(t *testing.T) {
				principal, credential, _ := strings.Cut(name, "/")
				allowed := public
				if credential == "selected-empty" {
					allowed = "edit-teamless"
				}
				if principal != "guest-explicit" {
					allowed += " delete-empty-initiative"
				}
				if principal == "admin" || principal == "sub-team-inheritance" {
					switch credential {
					case "session", "unrestricted":
						allowed += " " + private
					case "selected-set", "app":
						allowed += " edit-slug"
					}
				}
				for _, route := range routes {
					want := http.StatusForbidden
					if slices.Contains(strings.Fields(allowed), route.name) {
						want = http.StatusNoContent
					}
					checkDocumentAuthorization(t, f, sessions[user.ID], user, key, false, route, want)
				}
			})
		})
		t.Run("development", func(t *testing.T) {
			for _, route := range routes {
				checkDocumentAuthorization(t, f, "", f.data.Viewer, nil, true, route, http.StatusNoContent)
			}
		})
	}
}

func TestTrashRestoreAuthorizationGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		_, sessions := documentAuthRoutesSeed(t, f, repo)
		routes := []documentAuthRoutesRoute{
			{"restore-document", http.MethodPost, "/api/trash/sw284-trash-document/restore", nil},
			{"restore-secret", http.MethodPost, "/api/trash/sw284-trash-secret/restore", nil},
			{"restore-project", http.MethodPost, "/api/trash/sw284-trash-project/restore", nil},
			{"restore-pipeline", http.MethodPost, "/api/trash/sw284-trash-pipeline/restore", nil},
			{"restore-missing", http.MethodPost, "/api/trash/sw284-missing/restore", nil},
			{"restore-empty", http.MethodPost, "/api/trash//restore", nil},
			{"get-restore-shape", http.MethodGet, "/api/trash/sw284-trash-document/restore", nil},
			{"purge-document", http.MethodDelete, "/api/trash/sw284-trash-document", nil},
		}
		documentAuthRoutesCredentials(f, func(name string, user domain.User, key *domain.APIKey) {
			t.Run(name, func(t *testing.T) {
				for _, route := range routes {
					want := http.StatusNoContent
					if route.name == "restore-pipeline" && !strings.HasPrefix(name, "admin") {
						want = http.StatusForbidden
					}
					checkDocumentAuthorization(t, f, sessions[user.ID], user, key, false, route, want)
				}
			})
		})
		t.Run("development", func(t *testing.T) {
			for _, route := range routes {
				checkDocumentAuthorization(t, f, "", f.data.Viewer, nil, true, route, http.StatusNoContent)
			}
		})
	}
}

func checkDocumentAuthorization(t *testing.T, f policyDifferentialFixture, token string, user domain.User, key *domain.APIKey, development bool, route documentAuthRoutesRoute, want int) {
	t.Helper()
	got, _ := documentAuthRoutesAuthorize(t, f, f.probe, user, key, token, route.method, route.path, route.body, development)
	if got.Code != want || want == http.StatusNoContent && len(got.Body) != 0 {
		t.Fatalf("%s status=%d, want %d: %.300s", route.name, got.Code, want, got.Body)
	}
}
