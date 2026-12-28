package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleAuthorizationRouteBudget(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		database := &scaleDatabase{config: config, key: workspace}
		t.Cleanup(func() { _ = database.sqlDB(t).Close() })
		private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
			map[string]any{"name": "Private projects", "key": "PRIV", "private": true}, "", http.StatusCreated)
		prefix := idgen.New("authz-budget-")
		member, viewer := resourceAccessScaleJoin(t, f, "Private member", prefix+"member@example.test", "member", private.ID)
		outsider, _ := resourceAccessScaleJoin(t, f, "Workspace member", prefix+"outsider@example.test", "member", f.data.Teams[0].ID)
		foreign, _ := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Outside workspace", prefix+"foreign@example.test")
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		origin, err := url.Parse(f.host.URL)
		if err != nil {
			t.Fatal(err)
		}
		project := prefix + "project-00"
		runbook, brief := prefix+"runbook", prefix+"brief"
		if _, err := repo.ReplaceTeamDefaultFavorites(t.Context(), workspace, private.ID, []domain.TeamDefaultFavorite{
			{ResourceType: "document", ResourceID: runbook}, {ResourceType: "document", ResourceID: brief},
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SetTeamDefaultFavoriteOverride(t.Context(), workspace, viewer.ID, "document", brief, true); err != nil {
			t.Fatal(err)
		}
		documents := "/api/documents"
		projects := "/api/projects?limit=1&includeTotal=true"
		updates := "/api/projects/" + project + "/updates"
		history := "/api/projects/" + project + "/history"
		request := func(client *http.Client, path string, stale bool) (*httptest.ResponseRecorder, int, time.Duration) {
			if stale {
				metadataReloadSourceExec(t, database, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`, workspace)
			}
			var statements atomic.Int64
			var workspaceAudit atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				statements.Add(1)
				if strings.Contains(query, "LEFT JOIN record_versions v ON v.workspace_key=r.workspace_key") {
					workspaceAudit.Store(true)
				}
				// Recovering every project can cost the same number of SQL
				// statements as reading just the requested project.
				if (path == updates || path == history) && calledFrom(".beginPointAuthorization") && calledFrom(".recoverSnapshotSource") {
					workspaceAudit.Store(true)
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			r.Header.Set("X-Workspace-Key", workspace)
			for _, cookie := range client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			start := time.Now()
			f.host.Config.Handler.ServeHTTP(w, r)
			elapsed := time.Since(start)
			if workspaceAudit.Load() {
				t.Fatalf("%s audited the workspace catalog or recovered the project collection", path)
			}
			return w, int(statements.Load()), elapsed
		}
		baseline := map[string]int{}
		for _, size := range []int{2, 60} {
			err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.authz_budget", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = nil
				for i := range size {
					id := fmt.Sprintf("%sproject-%02d", prefix, i)
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{private.ID}, Status: data.ProjectStatuses[0]})
					data.ProjectUpdates[id] = []domain.ProjectUpdate{{ID: id + "-update", ProjectID: id, Body: "Private update"}}
				}
				data.Documents = []domain.Document{
					{ID: runbook, Title: "Runbook", TeamIDs: []string{private.ID}},
					{ID: brief, Title: "Brief", TeamIDs: []string{private.ID}},
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{documents, projects, updates, history} {
				w, statements, elapsed := request(member, path, true)
				if w.Code != http.StatusOK || statements == 0 || (measureServerLatency(t) && elapsed >= 750*time.Millisecond) {
					t.Fatalf("%s projects=%d status=%d elapsed=%s SQL=%d", path, size, w.Code, elapsed, statements)
				}
				if first, found := baseline[path]; found && statements != first {
					t.Fatalf("%s statements changed from %d to %d", path, first, statements)
				}
				baseline[path] = statements
				switch path {
				case documents:
					var result []domain.Document
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result) != 2 {
						t.Fatalf("documents returned %d items: %v", len(result), err)
					}
					for _, document := range result {
						if document.Favorite != (document.ID == runbook) {
							t.Fatalf("favorite differs for %s: %t", document.ID, document.Favorite)
						}
					}
				case projects:
					var result store.ProjectRecordPage
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Items) != 1 || result.Total != int64(size) {
						t.Fatalf("projects returned %d of %d: %v", len(result.Items), result.Total, err)
					}
				case updates:
					var result []domain.ProjectUpdate
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result) != 1 || result[0].ID != project+"-update" {
						t.Fatalf("project updates returned %d items: %v", len(result), err)
					}
				}
				t.Logf("%s projects=%d elapsed=%s SQL=%d", path, size, elapsed, statements)
			}
		}
		for _, path := range []string{documents, projects, updates, history} {
			w, _, _ := request(foreign, path, false)
			if w.Code != http.StatusForbidden {
				t.Fatalf("non-member %s returned %d", path, w.Code)
			}
			w, _, _ = request(outsider, path, true)
			switch path {
			case documents:
				var result []domain.Document
				if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil || len(result) != 0 {
					t.Fatalf("outsider document list status=%d items=%d err=%v", w.Code, len(result), err)
				}
			case projects:
				var result store.ProjectRecordPage
				if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil || len(result.Items) != 0 || result.Total != 0 {
					t.Fatalf("outsider project list status=%d items=%d total=%d err=%v", w.Code, len(result.Items), result.Total, err)
				}
			default:
				if w.Code != http.StatusForbidden {
					t.Fatalf("private team outsider %s returned %d", path, w.Code)
				}
			}
		}
	})
}
