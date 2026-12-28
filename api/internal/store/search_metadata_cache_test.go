package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

func TestMetadataSearchCacheRetiresOnIndexOnlyRepair(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	installSearchTestCache(t, repo)
	data := repo.Account()
	workspace := repo.lastWorkspaceKey
	policy, access, err := repo.IssueQueryAccess(t.Context(), workspace, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	project := domain.Project{ID: "search-index-repair", Name: "repairneedle"}
	insertSearchMetadata(t, repo, workspace, "projects", project.ID, project)
	if _, err := repo.db.ExecContext(t.Context(), `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, project.ID); err != nil {
		t.Fatal(err)
	}
	query := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{project.Name}, Limit: 10}
	stampReads := 0
	ctx := WithSQLStatementObserver(t.Context(), func(statement string) {
		if strings.Contains(statement, "m.generation") && strings.Contains(statement, "record_versions") {
			stampReads++
		}
	})
	search := func(want int) {
		t.Helper()
		got, err := repo.SearchMetadata(ctx, policy, query)
		if err != nil || len(got.Projects) != want {
			t.Fatalf("search returned %d projects, want %d: %v", len(got.Projects), want, err)
		}
	}
	misses := coordination.SharedCacheCounters()["redisCacheSearchMisses"]
	search(0)
	search(0)
	if stampReads != 0 || coordination.SharedCacheCounters()["redisCacheSearchMisses"] != misses {
		t.Fatal("first two searches should bypass stamp SQL and Redis lookups")
	}
	search(0)
	hits := coordination.SharedCacheCounters()["redisCacheSearchHits"]
	search(0)
	if coordination.SharedCacheCounters()["redisCacheSearchHits"] != hits+1 {
		t.Fatal("the empty index result did not hit the cache")
	}
	if err := repo.writeMetadataSearchPage(t.Context(), workspace, "projects", []string{project.ID}); err != nil {
		t.Fatal(err)
	}
	search(1)
}

func installSearchTestCache(t *testing.T, repo *SQLiteStore) {
	t.Helper()
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{OpTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	repo.SetWorkspaceCoordinator(coordinator)
	t.Cleanup(func() { repo.SetWorkspaceCoordinator(nil) })
}

func TestFullWriteSearchRepair(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	now := utcDay(time.Now())
	teams := []string{f.data.Teams[0].ID}
	projects := []domain.Project{
		{ID: "short", Name: "batchneedle", TeamIDs: teams},
		{ID: "other", Name: "other", TeamIDs: teams},
		{ID: "long", Name: "longneedle", Description: strings.Repeat("界", 900), TeamIDs: teams},
	}
	seedFullWriteProjects(t, f, projects, 1, now)
	installSearchTestCache(t, f.SQLiteStore)
	revision := func(kind string) int64 {
		t.Helper()
		n, err := f.cacheRevision(ctx, f.db, key, kind)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	write := func(event, id string, mutate func(*domain.Bootstrap) error) {
		t.Helper()
		var batch, single, rows, probes, inserted int
		work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT CONCAT(LOWER(SHA2(CONVERT(content USING utf8mb4),256))") {
				batch++
				if len(args) != 4 || args[2] != "short" || args[3] != "other" {
					t.Error("expected both short keys on the page")
				}
			}
			if strings.HasPrefix(q, "SELECT content<>? FROM metadata_search_documents") {
				probes++
			}
			if len(args) < 2 || args[1] != "projects" {
				return
			}
			if strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(") {
				rows++
			}
			if strings.HasPrefix(q, "INSERT INTO metadata_search_documents(") {
				if f.dialect == "mysql" {
					inserted++
					if len(args) != 4 || args[2] != id || strings.Contains(q, "ON DUPLICATE") {
						t.Error("unexpected project insert")
					}
				} else if len(args) == 8 {
					batch++
				} else if len(args) == 4 && args[2] == "long" {
					single++
				} else {
					t.Errorf("unexpected project search statement with %d arguments", len(args))
				}
			}
		})
		if err := f.MutateWorkspace(work, key, event, id, nil, mutate); err != nil {
			t.Fatal(err)
		}
		if f.dialect == "mysql" {
			want := 1
			if id == "cost-result" {
				want = 0
			}
			// One short page and a separate long read. A missing first key
			// makes both short keys use the single-row comparison too.
			wantProbes := 1
			if id == "short" {
				wantProbes += 2
			}
			if rows != 0 || batch != 1 || probes != wantProbes || inserted != want {
				t.Fatalf("project rows=%d pages=%d probes=%d inserted=%d", rows, batch, probes, inserted)
			}
		} else if rows != 0 || batch != 1 || single != 1 {
			t.Fatalf("project rows=%d batch=%d single=%d", rows, batch, single)
		}
		if err := f.ReloadWorkspace(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []domain.Project{projects[0], projects[2]} {
		t.Logf("repairing project %s", p.ID)
		if _, err := f.db.ExecContext(ctx, `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, key, p.ID); err != nil {
			t.Fatal(err)
		}
		search := func(want int) {
			t.Helper()
			snap, err := f.BeginIssueReadSnapshot(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			policy, access, err := f.IssueQueryAccess(snap.Context(), key, f.data.Viewer.ID)
			if err != nil {
				t.Fatal(err)
			}
			query := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: key, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{p.Name}, Limit: 10}
			got, err := f.SearchMetadata(snap.Context(), policy, query)
			if err != nil || len(got.Projects) != want || want == 1 && got.Projects[0].ID != p.ID {
				t.Fatalf("search got %d projects, want %d: %v", len(got.Projects), want, err)
			}
		}
		for range 3 {
			search(0)
		}
		hits := coordination.SharedCacheCounters()["redisCacheSearchHits"]
		search(0)
		if coordination.SharedCacheCounters()["redisCacheSearchHits"] != hits+1 {
			t.Fatal("pinned search miss was not cached")
		}
		before, meta := revision(cacheKindSearchIndex), revision(cacheKindMetadata)
		write("import.committed", p.ID, func(data *domain.Bootstrap) error {
			data.Notifications = append(data.Notifications, domain.Notification{ID: "notice-" + p.ID, RecipientID: f.data.Viewer.ID, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now})
			return nil
		})
		search(1)
		if revision(cacheKindMetadata) != meta || revision(cacheKindSearchIndex) != before+1 {
			t.Error("expected only the search revision to advance")
		}
	}
	before := revision(cacheKindSearchIndex)
	write("import.committed", "cost-result", func(data *domain.Bootstrap) error {
		j := &data.ImportJobs[0]
		j.Status, j.Rows, j.Imported, j.Progress, j.Checkpoint = "completed", nil, 1, 100, 1
		issue := domain.Issue{ID: "imported", Number: 31, Identifier: "C-31", Title: "Imported", Version: 1, Team: data.Teams[0], State: data.States[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
		data.Issues = append([]domain.Issue{issue}, data.Issues...)
		return nil
	})
	if revision(cacheKindSearchIndex) != before {
		t.Fatal("unchanged project search retired cached results")
	}
}
