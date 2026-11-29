package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestConcurrentWorkspaceSearch(t *testing.T) {
	const term = "quartzsearch"
	const hits, readers = 28, 12
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_SQLITE_SNAPSHOT_POOL", "on")
	t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", "off")
			path := filepath.Join(t.TempDir(), "search.db")
			open := func() *store.SQLiteStore {
				t.Helper()
				repo, err := store.OpenSQLiteTestFixture(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = repo.Close() })
				return repo
			}
			repo := open()
			data := repo.Bootstrap()
			workspace := data.Workspace.URLKey
			at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			issues := make([]domain.Issue, hits)
			for i := range issues {
				issues[i] = domain.Issue{ID: fmt.Sprintf("search-tail-issue-%d", i), Identifier: fmt.Sprintf("QZ-%d", i+1),
					Title: term, Description: strings.Repeat("Candidate text. ", 300), CreatedAt: at, UpdatedAt: at,
					Team: data.Teams[0], State: data.States[0], Creator: data.Viewer}
			}
			if err := repo.ImportIssues(t.Context(), workspace, issues); err != nil {
				t.Fatal(err)
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "search.fixture", "", nil, func(next *domain.Bootstrap) error {
				for i, issue := range issues {
					project := domain.Project{ID: fmt.Sprintf("search-tail-project-%d", i), SlugID: fmt.Sprintf("project-%d", i), Name: "Search project", TeamIDs: []string{issue.Team.ID}}
					pipeline := domain.ReleasePipeline{ID: fmt.Sprintf("search-tail-pipeline-%d", i), SlugID: fmt.Sprintf("pipeline-%d", i), Name: "Search pipeline", TeamIDs: []string{issue.Team.ID}}
					next.Projects = append(next.Projects, project)
					next.ReleasePipelines = append(next.ReleasePipelines, pipeline)
					next.Releases = append(next.Releases, domain.Release{ID: fmt.Sprintf("search-tail-release-%d", i), Name: term, PipelineID: pipeline.ID, ProjectIDs: []string{project.ID}, IssueIDs: []string{issue.ID}, CreatedAt: at, UpdatedAt: at})
					next.SavedViews = append(next.SavedViews, domain.SavedView{ID: fmt.Sprintf("search-tail-view-%d", i), Name: term, Scope: "workspace", Resource: "issues", ProjectID: project.ID, CreatedAt: at, UpdatedAt: at})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "on" {
				if err := repo.Close(); err != nil {
					t.Fatal(err)
				}
				t.Setenv("FLOW_BOUNDED_METADATA", "on")
				repo = open()
				if !repo.BoundedMetadataEnabled() {
					t.Fatal("bounded metadata failed to activate")
				}
			}
			service := &server{store: repo}
			type observation struct {
				status, statements int
				latency            time.Duration
				response           domain.SearchResponse
				err                error
			}
			start := make(chan struct{})
			finished := make(chan observation, readers)
			before := repo.TelemetryStats(true).DB
			for range readers {
				go func() {
					var got observation
					ctx := context.WithValue(t.Context(), authUserContextKey{}, data.Viewer)
					ctx = store.WithSQLStatementObserver(ctx, func(string) { got.statements++ })
					r := httptest.NewRequest(http.MethodGet, "/api/search?workspace="+workspace+"&q="+term+"&types=issue,view,release&limit=100", nil).WithContext(ctx)
					w := httptest.NewRecorder()
					<-start
					began := time.Now()
					service.searchWorkspace(w, r)
					got.status, got.latency = w.Code, time.Since(began)
					got.err = json.Unmarshal(w.Body.Bytes(), &got.response)
					finished <- got
				}()
			}
			close(start)
			var latencies []time.Duration
			var statements, maxStatements int
			for range readers {
				got := <-finished
				if got.err != nil || got.status != http.StatusOK || len(got.response.Results) != 3*hits {
					t.Errorf("search status=%d results=%d err=%v", got.status, len(got.response.Results), got.err)
				}
				for _, result := range got.response.Results {
					if result.URL == "" || result.Type == "view" && !strings.Contains(result.URL, "/project/project-") || result.Type == "release" && !strings.Contains(result.URL, "/pipeline/pipeline-") {
						t.Errorf("wrong route for search result type %s", result.Type)
						break
					}
				}
				latencies = append(latencies, got.latency)
				statements += got.statements
				maxStatements = max(maxStatements, got.statements)
			}
			after := repo.TelemetryStats(true).DB
			slices.Sort(latencies)
			t.Logf("%d requests, %d SQL statements (max %d/request), p95 %s", readers, statements, maxStatements, latencies[(readers*95+99)/100-1])
			for i, pool := range []string{"writer", "snapshot", "standalone"} {
				t.Logf("%s pool wait: %d acquisitions, %s", pool, after[i].WaitCount-before[i].WaitCount, time.Duration(after[i].WaitNanos-before[i].WaitNanos))
			}
			if maxStatements > 18 {
				t.Errorf("search used %d SQL statements per request, want at most 18", maxStatements)
			}
			if waits := after[0].WaitCount - before[0].WaitCount; waits > readers {
				t.Errorf("writer pool waited %d times for %d searches, want at most one history write per request", waits, readers)
			}
		})
	}
}
