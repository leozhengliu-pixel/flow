package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleProjectsManifestBudget(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
			private := idgen.New("private-")
			const hidden = "Hidden project for manifest budget test"
			const hiddenInitiative = "Hidden initiative for manifest budget test"
			const visibleInitiative = "Visible initiative for manifest budget test"
			member, viewer := resourceAccessScaleJoin(t, f, "Directory member", idgen.New("manifest-member-")+"@example.test", "member", public)
			seedDirectory := func(count, milestones int) {
				t.Helper()
				err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p19.seeded", "", nil, func(data *domain.Bootstrap) error {
					if len(data.Projects) == 0 {
						data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PRIVATE", Name: "Private", Private: true})
						data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
						data.Projects = []domain.Project{{ID: "manifest-hidden", Name: hidden, TeamIDs: []string{private}, Status: data.ProjectStatuses[0]}}
						data.Initiatives = []domain.Initiative{
							{ID: "manifest-initiative-hidden", Name: hiddenInitiative, ProjectIDs: []string{"manifest-hidden"}},
							// Visible only through a project the viewer neither favorites nor follows.
							{ID: "manifest-initiative-visible", Name: visibleInitiative, ProjectIDs: []string{"manifest-hidden", "manifest-project-0050"}},
						}
						data.Favorites = append(data.Favorites,
							domain.Favorite{ID: "manifest-favorite", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-project-0001"},
							domain.Favorite{ID: "manifest-private-favorite", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-hidden"},
							domain.Favorite{ID: "manifest-document-favorite", UserID: viewer.ID, ResourceType: "document", ResourceID: "manifest-document"},
						)
						data.Subscriptions = append(data.Subscriptions,
							domain.Subscription{ID: "manifest-subscription", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-project-0060"},
							domain.Subscription{ID: "manifest-private-subscription", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-hidden"},
						)
						data.SavedViews = append(data.SavedViews,
							domain.SavedView{ID: "manifest-view", Name: "Project view", Resource: "issues", View: "list", Scope: "personal", OwnerID: viewer.ID, ProjectID: "manifest-project-0070"},
							domain.SavedView{ID: "manifest-private-view", Name: "Hidden project view", Resource: "issues", View: "list", Scope: "personal", OwnerID: viewer.ID, ProjectID: "manifest-hidden"},
						)
						data.Documents = append(data.Documents, domain.Document{ID: "manifest-document", SlugID: "manifest-document", Title: "Project document", ProjectIDs: []string{"manifest-project-0002", "manifest-hidden"}})
					}
					for i := len(data.Projects) - 1; i < count; i++ {
						id := fmt.Sprintf("manifest-project-%04d", i)
						project := domain.Project{ID: id, SlugID: id, Name: fmt.Sprintf("Directory project %04d", i), Summary: strings.Repeat("s", 1024), TeamIDs: []string{public}, Status: data.ProjectStatuses[0], Position: float64(i + 1)}
						for j := range milestones {
							project.Milestones = append(project.Milestones, domain.ProjectMilestone{ID: fmt.Sprintf("%s-m%d", id, j), Name: fmt.Sprintf("Milestone %d", j)})
						}
						data.Projects = append(data.Projects, project)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				// A bulk seed can defer journal and catalog updates to the repair pass.
				if report, err := repo.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
					t.Fatalf("fixture metadata did not become ready: %v, incomplete collections=%d, uncovered workspaces=%d", err, report.IncompleteCollections, report.UncoveredWorkspaces)
				}
				if err := repo.RefreshInstalledMetadataSource(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			seedDirectory(110, 12)
			if !repo.BoundedMetadataEnabled() {
				t.Fatal("fixture did not enable bounded metadata")
			}
			// A team default favorite reaches the viewer's favorites through their team.
			if _, err := repo.ReplaceTeamDefaultFavorites(t.Context(), workspace, public, []domain.TeamDefaultFavorite{{ResourceType: "project", ResourceID: "manifest-project-0080"}}); err != nil {
				t.Fatal(err)
			}
			manifestPath := "/api/sync/manifest?surface=projects-page"
			manifest := resourceAccessScaleRead(t, f, member, "", http.MethodGet, manifestPath, workspace)
			var ordered struct {
				Capabilities []string
				Core         struct{ Projects []domain.Project }
			}
			if manifest.Code != http.StatusOK || json.Unmarshal(manifest.Body.Bytes(), &ordered) != nil || !slices.Contains(ordered.Capabilities, scaleCapability) {
				t.Fatalf("directory with milestones lost query windows: status=%d body=%.300s", manifest.Code, manifest.Body.String())
			}
			if projects := ordered.Core.Projects; len(projects) != 2 || projects[0].SlugID != "manifest-project-0001" || projects[1].SlugID != "manifest-project-0080" || len(projects[0].Milestones) != 0 || strings.Contains(manifest.Body.String(), "manifest-hidden") || strings.Contains(manifest.Body.String(), hiddenInitiative) {
				t.Fatalf("startup did not retain only the authorized favorite project navigation: %+v", projects)
			}
			// The collections whose visibility depends on project headers. A
			// directory past the header budget must project them identically.
			referenceCore := func(body []byte) string {
				t.Helper()
				var result struct{ Core map[string]json.RawMessage }
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatal(err)
				}
				var selected strings.Builder
				for _, field := range []string{"projects", "initiatives", "favorites", "subscriptions", "savedViews", "documents"} {
					fmt.Fprintf(&selected, "%s=%s\n", field, result.Core[field])
				}
				return selected.String()
			}
			small := referenceCore(manifest.Body.Bytes())
			for _, want := range []string{`"manifest-subscription"`, visibleInitiative, `["manifest-project-0002"]`} {
				if !strings.Contains(small, want) {
					t.Fatalf("startup manifest lost %s:\n%s", want, small)
				}
			}
			for _, redacted := range []string{"manifest-private-subscription", "manifest-private-view"} {
				if strings.Contains(small, redacted) {
					t.Fatalf("startup manifest exposed %s", redacted)
				}
			}

			seedDirectory(3600, 3)

			readPage := func(path string) store.ProjectRecordPage {
				t.Helper()
				started := time.Now()
				w := resourceAccessScaleRead(t, f, member, "", http.MethodGet, path, workspace)
				t.Logf("directory status=%d bytes=%d elapsed=%s", w.Code, w.Body.Len(), time.Since(started))
				var page store.ProjectRecordPage
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 5 || !page.HasMore || page.NextCursor == "" || strings.Contains(w.Body.String(), hidden) {
					t.Fatalf("invalid member directory page: status=%d body=%.300s", w.Code, w.Body.String())
				}
				return page
			}
			first := readPage("/api/projects?limit=5")
			second := readPage("/api/projects?limit=5&cursor=" + url.QueryEscape(first.NextCursor))
			if first.Items[0].ID != "manifest-project-0000" || second.Items[0].ID != "manifest-project-0005" {
				t.Fatal("directory paging skipped or exposed a project")
			}
			started := time.Now()
			compat := resourceAccessScaleRead(t, f, member, "", http.MethodGet, "/api/issue-records/bootstrap?projection=project-list", workspace)
			t.Logf("compatibility bootstrap status=%d bytes=%d elapsed=%s", compat.Code, compat.Body.Len(), time.Since(started))
			if compat.Code != http.StatusOK || strings.Contains(compat.Body.String(), hidden) || strings.Contains(compat.Body.String(), "Directory project 0000") {
				t.Fatalf("invalid compatibility bootstrap: %d %.300s", compat.Code, compat.Body.String())
			}

			for range 3 {
				started := time.Now()
				w := resourceAccessScaleRead(t, f, member, "", http.MethodGet, manifestPath, workspace)
				t.Logf("manifest status=%d bytes=%d elapsed=%s", w.Code, w.Body.Len(), time.Since(started))
				var result struct {
					Schema       int
					ViewerID     string
					WorkspaceID  string
					Capabilities []string
					Core         struct{ Projects []domain.Project }
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Schema != 2 {
					t.Errorf("invalid projects startup manifest: status=%d body=%.300s", w.Code, w.Body.String())
					continue
				}
				if w.Body.Len() > store.MetadataRecordPageMaxBytes || len(result.Core.Projects) != 2 || strings.Contains(w.Body.String(), hidden) || strings.Contains(w.Body.String(), "Directory project 0000") {
					t.Fatal("startup manifest included directory rows, private data, or exceeded its byte budget")
				}
				// Past the header budget the directory pages through query
				// windows, never the compatibility bootstrap.
				if !slices.Contains(result.Capabilities, "sync-v2") || !slices.Contains(result.Capabilities, scaleCapability) || result.ViewerID != viewer.ID || result.WorkspaceID != f.data.Workspace.ID {
					t.Fatalf("oversized manifest fell back to compatibility reads: %v", result.Capabilities)
				}
				if large := referenceCore(w.Body.Bytes()); large != small {
					t.Fatalf("oversized manifest projected referenced collections differently:\n%s\n%s", large, small)
				}
			}
		})
	}
}

func TestInitiativesManifestBudgetFallback(t *testing.T) {
	scaleOptions(t)
	t.Setenv("FLOW_METADATA_WORK_BYTES", fmt.Sprint(2<<30))
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			key, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
			member, viewer := resourceAccessScaleJoin(t, f, "Initiative reader", idgen.New("reader-")+"@example.test", "member", public)
			private := idgen.New("private-")
			seed := func(count int) {
				t.Helper()
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.initiatives", "", nil, func(data *domain.Bootstrap) error {
					if len(data.Projects) == 0 {
						data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PRI", Name: "Private", Private: true})
						data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
					}
					for i := len(data.Projects); i < count; i++ {
						team, label := public, "visible"
						if i >= 10 {
							team, label = private, "private-row"
						}
						id := fmt.Sprintf("%s-%04d", label, count-i)
						data.Projects = append(data.Projects, domain.Project{ID: "prj_" + id, Name: id, SlugID: id, TeamIDs: []string{team}, Status: data.ProjectStatuses[0]})
						data.Documents = append(data.Documents, domain.Document{ID: "doc_" + id, Title: id, SlugID: id, TeamIDs: []string{team}})
						data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "ini_" + id, Name: id, SlugID: id, LeadTeamID: team, ProjectIDs: []string{"prj_" + id}})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if report, err := repo.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
					t.Fatalf("metadata ready=%t err=%v", report.Ready, err)
				}
				if err := repo.RefreshInstalledMetadataSource(t.Context(), key); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path string, target any) {
				t.Helper()
				start := time.Now()
				w := resourceAccessScaleRead(t, f, member, "", http.MethodGet, path, key)
				t.Logf("%s status=%d bytes=%d elapsed=%s", path, w.Code, w.Body.Len(), time.Since(start))
				if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "private-row") || json.Unmarshal(w.Body.Bytes(), target) != nil {
					t.Fatalf("%s: %d %.240s", path, w.Code, w.Body.String())
				}
			}
			const manifest = "/api/sync/manifest?surface=initiatives-page"
			bootstrap := func() []string {
				var data domain.Bootstrap
				read("/api/issue-records/bootstrap", &data)
				if len(data.Initiatives) != 10 || len(data.Projects) != 10 || len(data.Documents) != 10 {
					t.Fatalf("initiatives=%d projects=%d documents=%d", len(data.Initiatives), len(data.Projects), len(data.Documents))
				}
				var ids []string
				for i, item := range data.Initiatives {
					ids = append(ids, item.ID, data.Projects[i].ID, data.Documents[i].ID)
					ids = append(ids, item.ProjectIDs...)
				}
				return ids
			}
			seed(10)
			var small, large struct {
				Schema       int
				ViewerID     string
				Capabilities []string
			}
			read(manifest, &small)
			if !slices.Contains(small.Capabilities, scaleCapability) {
				t.Fatal("missing query windows on small page")
			}
			want := bootstrap()
			seed(1000)
			read(manifest, &large)
			if large.Schema != 2 || large.ViewerID != viewer.ID || len(large.Capabilities) != 0 {
				t.Fatalf("expected compatibility manifest, got %+v", large)
			}
			if got := bootstrap(); !slices.Equal(got, want) {
				t.Fatalf("visible order and project links changed: got %v want %v", got, want)
			}
		})
	}
}
