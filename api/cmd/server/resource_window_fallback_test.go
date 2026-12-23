package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A workspace that no window read can hold opens through the compatibility
// manifest, which tells a viewer nothing their window manifest did not. A
// server that is only busy asks the client to come back.
func TestResourceWindowTooLargeUsesCompatibilityReads(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32))))
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			const open, private = "window-fallback-open", "window-fallback-private"
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "window_fallback.fixture", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: open, Key: "WFO"}, domain.Team{ID: private, Key: "WFP", Private: true})
				data.TeamSettings[open] = domain.TeamSettings{TeamID: open, Access: "public"}
				data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The key belongs to someone in the private team but may not name it.
			if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, f.data.Viewer.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			member, _ := resourceAccessScaleJoin(t, f, "Window member", idgen.New("window-fallback-")+"@example.test", "member", open)
			key := scaleKey(t, f, []string{"read"}, []string{open})
			scaleWarmCredential(t, repo, workspace, key)

			type manifest struct {
				Capabilities []string
				Core         map[string]any
				Collections  map[string]any
			}
			viewers := []struct {
				name, token string
				client      *http.Client
				window      manifest
			}{{name: "admin", client: f.admin}, {name: "member", client: member}, {name: "key limited to one team", token: key}}
			read := func(token string, client *http.Client, path string) *httptest.ResponseRecorder {
				t.Helper()
				return resourceAccessScaleRead(t, f, client, token, http.MethodGet, path, workspace)
			}
			const path = "/api/sync/manifest?surface=resource-window"
			decode := func(response *httptest.ResponseRecorder) (result manifest) {
				t.Helper()
				if err := json.Unmarshal(response.Body.Bytes(), &result); response.Code != http.StatusOK || err != nil {
					t.Fatalf("manifest answered %d, Retry-After %q: %.300s", response.Code, response.Header().Get("Retry-After"), response.Body)
				}
				return result
			}
			for index := range viewers {
				viewer := &viewers[index]
				if viewer.window = decode(read(viewer.token, viewer.client, path)); !slices.Contains(viewer.window.Capabilities, "resource-windows") {
					t.Fatalf("%s: a small workspace has no windows: %v", viewer.name, viewer.window.Capabilities)
				}
			}

			// Leave room for the access checks, but not for the window.
			release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting() - 3<<20)
			if err != nil {
				t.Fatal(err)
			}
			busy := read("", f.admin, path)
			release()
			if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" {
				t.Fatalf("a busy server answered %d, Retry-After %q: %.300s", busy.Code, busy.Header().Get("Retry-After"), busy.Body)
			}

			if err := repo.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"labels", "projects"}, func(data *domain.Bootstrap) {
				data.Labels = append(data.Labels, domain.IssueLabel{ID: "window-fallback-label", Name: strings.Repeat("A workspace label.", 1<<19)})
				data.Projects = append(data.Projects, domain.Project{ID: "window-fallback-project", TeamIDs: []string{open}, Name: strings.Repeat("Workspace projects", 2<<20)})
			}); err != nil {
				t.Fatal(err)
			}
			for _, viewer := range viewers {
				response := read(viewer.token, viewer.client, path)
				got := decode(response)
				if len(got.Capabilities) != 0 || len(got.Collections) != 0 {
					t.Errorf("%s: a workspace that does not fit announces %v, %v", viewer.name, got.Capabilities, got.Collections)
				}
				delete(got.Core, "omitted")
				if len(got.Core) == 0 || !withinJSON(got.Core, viewer.window.Core) {
					t.Errorf("%s: the compatibility manifest says more than the window did:\n got %v\nwindow %v", viewer.name, got.Core, viewer.window.Core)
				}
				if viewer.name != "admin" && strings.Contains(response.Body.String(), private) {
					t.Errorf("%s: the compatibility manifest names the private team: %.600s", viewer.name, response.Body)
				}
			}
			if projects := read("", f.admin, "/api/sync/records?surface=resource-window&kind=projects&limit=100"); projects.Code != http.StatusNotFound {
				t.Errorf("a directory that does not fit answered %d: %.300s", projects.Code, projects.Body)
			}
		})
	}
}

// withinJSON reports whether every value of part is in whole at its place.
func withinJSON(part, whole any) bool {
	fields, ok := part.(map[string]any)
	if !ok {
		return reflect.DeepEqual(part, whole)
	}
	all, ok := whole.(map[string]any)
	for name, value := range fields {
		found, exists := all[name]
		ok = ok && exists && withinJSON(value, found)
	}
	return ok
}
