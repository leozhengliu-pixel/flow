package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A bounded start rebuilds the logical source of every resident workspace.
// Each frame header patch used to walk every memo entry of the storage
// (logical_frame_memo.go), so a workspace of history-heavy projects took
// quadratic time to open: 2,300 projects with 68 points in each of the five
// progress history series did not open within 145 s, against 6.7 s with
// bounded metadata off. These tests open such a workspace (scaled down to
// CI time) and verify the admitted records within a fixed startup budget.
//
// FLOW_TEST_STARTUP_HISTORY_PROJECTS and FLOW_TEST_STARTUP_HISTORY_POINTS
// scale the fixture; FLOW_TEST_STARTUP_HISTORY_CPUPROFILE names a file for a
// CPU profile of the bounded open.
const (
	startupHistoryProjects = 400
	startupHistoryPoints   = 40
)

func startupHistoryScale(t *testing.T) (projects, points int) {
	t.Helper()
	projects, points = startupHistoryProjects, startupHistoryPoints
	for name, value := range map[string]*int{"FLOW_TEST_STARTUP_HISTORY_PROJECTS": &projects, "FLOW_TEST_STARTUP_HISTORY_POINTS": &points} {
		if raw := os.Getenv(name); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 {
				t.Fatalf("%s=%q", name, raw)
			}
			*value = parsed
		}
	}
	return projects, points
}

func checkStartupHistory(t *testing.T, projects, points int, workspaceID, head string, open func() *SQLiteStore) {
	t.Helper()
	if path := os.Getenv("FLOW_TEST_STARTUP_HISTORY_CPUPROFILE"); path != "" {
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := pprof.StartCPUProfile(file); err != nil {
			t.Fatal(err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = file.Close()
		}()
	}
	started := time.Now()
	repo := open()
	defer repo.Close()
	elapsed := time.Since(started)
	t.Logf("history-heavy startup projects=%d points=%d duration=%s capture=%q", projects, points, elapsed.Round(time.Millisecond), repo.RecordJournalCapture())
	limit := 12 * time.Second
	if raceDetector {
		// The race detector instruments every spool write.
		limit = 3 * time.Minute
	}
	limit *= time.Duration(max(1, (projects*points+startupHistoryProjects*startupHistoryPoints-1)/(startupHistoryProjects*startupHistoryPoints)))
	if elapsed > limit {
		t.Errorf("startup took %s, limit %s", elapsed, limit)
	}
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() || repo.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("startup did not admit the workspace from bounded records")
	}
	if got := scaleHeadOf(t, repo, workspaceID); got != head {
		t.Errorf("restart changed journal head from %q to %q", head, got)
	}
	workspace := "test-workspace"
	rows, err := repo.db.QueryContext(t.Context(), `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' ORDER BY collection_order, record_key`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil || id != fmt.Sprintf("startup-project-%05d", count) {
			t.Fatalf("project at position %d = %q, %v", count, id, err)
		}
		count++
	}
	if err := rows.Err(); err != nil || count != projects {
		t.Fatalf("persisted projects = %d, %v", count, err)
	}
	last := RecordKey{"projects", fmt.Sprintf("startup-project-%05d", projects-1)}
	data, ok, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, MetadataRecordScope{Read: []RecordKey{last}})
	if err != nil || !ok || len(data.Projects) != 1 || len(data.Projects[0].ProgressHistory) != points || data.Projects[0].ProgressHistory[points-1].Value != float64(points+3) {
		t.Fatalf("final project's history was not recovered: %v", err)
	}
}

func TestBoundedMetadataStartupHistoryHeavy(t *testing.T) {
	projects, points := startupHistoryScale(t)
	dir := t.TempDir()
	seedPath := filepath.Join(dir, "seed.db")
	repo, err := OpenSQLiteTestFixture(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	id := seedStartupHistory(t, repo, projects, points)
	prepared, err := repo.PrepareBoundedMetadata(t.Context())
	if err != nil || !prepared.Ready {
		repo.Close()
		t.Fatalf("prepare bounded metadata: %+v %v", prepared, err)
	}
	head := scaleHeadOf(t, repo, id)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	checkStartupHistory(t, projects, points, id, head, func() *SQLiteStore {
		repo, err := OpenSQLiteTestFixture(seedPath)
		if err != nil {
			t.Fatal(err)
		}
		return repo
	})
}

// The MySQL start uses application journal capture, as a database account
// without the TRIGGER privilege does.
func TestBoundedMetadataStartupHistoryHeavyMySQL(t *testing.T) {
	if strings.ToLower(os.Getenv("FLOW_TEST_DATABASE_DRIVER")) != "mysql" {
		t.Skip("requires FLOW_TEST_DATABASE_DRIVER=mysql and a throwaway MySQL database")
	}
	projects, points := startupHistoryScale(t)
	openBase := func() *SQLiteStore {
		repo, err := OpenDatabase(DatabaseConfig{Driver: "mysql", URL: os.Getenv("FLOW_TEST_DATABASE_URL"), MaxOpenConns: 4, MaxIdleConns: 2})
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	open := scratchMySQLDatabaseWith(t, openBase, func(config *DatabaseConfig) {
		config.RecordJournalCapture = RecordJournalCaptureApplication
	})
	repo := open()
	id := seedStartupHistory(t, repo, projects, points)
	prepared, err := repo.PrepareBoundedMetadata(t.Context())
	if err != nil || !prepared.Ready {
		repo.Close()
		t.Fatalf("prepare bounded metadata: %+v %v", prepared, err)
	}
	head := scaleHeadOf(t, repo, id)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	checkStartupHistory(t, projects, points, id, head, open)
}

// seedStartupHistory gives the test workspace projects whose five progress
// history series hold points dated points each.
func seedStartupHistory(t *testing.T, repo *SQLiteStore, projects, points int) string {
	t.Helper()
	workspace := "test-workspace"
	data, ok := repo.storedWorkspace(workspace)
	if !ok || len(data.Teams) == 0 {
		t.Fatal("test fixture workspace is missing its team")
	}
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	series := func(offset int) []domain.ProjectProgressHistoryPoint {
		history := make([]domain.ProjectProgressHistoryPoint, points)
		for point := range history {
			history[point] = domain.ProjectProgressHistoryPoint{
				Date:       now.AddDate(0, 0, point-points),
				Value:      float64(point + offset),
				ScopeCount: point + offset,
			}
		}
		return history
	}
	ctx := WithMetadataFields(WithColdWork(t.Context(), "startup history fixture"), "projects")
	if err := repo.MutateWorkspace(ctx, workspace, "startup.history_heavy", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = make([]domain.Project, projects)
		for i := range data.Projects {
			data.Projects[i] = domain.Project{
				ID:                     fmt.Sprintf("startup-project-%05d", i),
				Name:                   fmt.Sprintf("Startup project %05d", i),
				TeamIDs:                []string{data.Teams[0].ID},
				CreatedAt:              now,
				UpdatedAt:              now,
				IssueCountHistory:      series(0),
				ScopeHistory:           series(1),
				CompletedScopeHistory:  series(2),
				InProgressScopeHistory: series(3),
				ProgressHistory:        series(4),
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return data.Workspace.ID
}
