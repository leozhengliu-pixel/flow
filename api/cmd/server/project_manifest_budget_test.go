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
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
			private := idgen.New("private-")
			const hidden = "Hidden project for manifest budget test"
			const hiddenInitiative = "Hidden initiative for manifest budget test"
			member, viewer := resourceAccessScaleJoin(t, f, "Directory member", idgen.New("manifest-member-")+"@example.test", "member", public)
			seedDirectory := func(count, milestones int) {
				t.Helper()
				err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p19.seeded", "", nil, func(data *domain.Bootstrap) error {
					if len(data.Projects) == 0 {
						data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PRIVATE", Name: "Private", Private: true})
						data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
						data.Projects = []domain.Project{{ID: "manifest-hidden", Name: hidden, TeamIDs: []string{private}, Status: data.ProjectStatuses[0]}}
						data.Initiatives = []domain.Initiative{{ID: "manifest-initiative-hidden", Name: hiddenInitiative, ProjectIDs: []string{"manifest-hidden"}}}
						data.Favorites = append(data.Favorites,
							domain.Favorite{ID: "manifest-favorite", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-project-0001"},
							domain.Favorite{ID: "manifest-private-favorite", UserID: viewer.ID, ResourceType: "project", ResourceID: "manifest-hidden"},
						)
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
			manifestPath := "/api/sync/manifest?surface=projects-page"
			manifest := resourceAccessScaleRead(t, f, member, "", http.MethodGet, manifestPath, workspace)
			var ordered struct {
				Capabilities []string
				Core         struct{ Projects []domain.Project }
			}
			if manifest.Code != http.StatusOK || json.Unmarshal(manifest.Body.Bytes(), &ordered) != nil || !slices.Contains(ordered.Capabilities, scaleCapability) {
				t.Fatalf("directory with milestones lost query windows: status=%d body=%.300s", manifest.Code, manifest.Body.String())
			}
			if projects := ordered.Core.Projects; len(projects) != 1 || projects[0].SlugID != "manifest-project-0001" || len(projects[0].Milestones) != 0 || strings.Contains(manifest.Body.String(), "manifest-hidden") || strings.Contains(manifest.Body.String(), hiddenInitiative) {
				t.Fatal("startup did not retain only the authorized favorite project navigation")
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
				if w.Body.Len() > store.MetadataRecordPageMaxBytes || len(result.Core.Projects) != 0 || strings.Contains(w.Body.String(), hidden) {
					t.Fatal("startup manifest included directory rows, private data, or exceeded its byte budget")
				}
				if result.Capabilities == nil || len(result.Capabilities) != 0 || result.ViewerID != viewer.ID || result.WorkspaceID != f.data.Workspace.ID {
					t.Fatal("oversized manifest did not select compatibility reads for the authorized viewer")
				}
			}
		})
	}
}
