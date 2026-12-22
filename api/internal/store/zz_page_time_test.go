package store

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestZZPageTime(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	at := time.Date(2026, 1, 1, 1, 2, 3, 0, time.UTC)
	user := domain.User{ID: "lead", Name: "Lead", Email: "lead@example.test"}
	bytes := 0
	var tx *sqlTx
	for i := range 2500 {
		if i%50 == 0 {
			if tx != nil {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if tx, err = f.db.BeginTx(ctx, nil); err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
		}
		points := 12
		if i%10 == 0 {
			points = 300
		}
		history := make([]domain.ProjectProgressHistoryPoint, points)
		for n := range history {
			history[n] = domain.ProjectProgressHistoryPoint{Date: at.AddDate(0, 0, n), Value: float64(n) * 1.25, BacklogEstimate: float64(n), UnstartedEstimate: float64(n % 7), StartedEstimate: float64(n % 5), CompletedEstimate: float64(n), ScopeEstimate: float64(n * 2), ScopeCount: n}
		}
		id := fmt.Sprintf("project_cost_%05d", i)
		project := domain.Project{ID: id, Name: "Project " + id, SlugID: fmt.Sprintf("project-%012d", i), Summary: "Summary", Description: strings.Repeat("Body text of the project. ", 80), TeamIDs: []string{f.data.Teams[0].ID},
			MemberIDs: []string{"a", "b"}, LabelIDs: []string{"l"}, DependencyIDs: []string{}, Lead: &user, Creator: &user, Status: domain.ProjectStatus{ID: "started", Name: "In progress", Type: "started"},
			DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", ProjectID: id, Description: strings.Repeat("Earlier body. ", 60), Author: user, CreatedAt: at}},
			Milestones:           []domain.ProjectMilestone{{ID: "m" + id, ProjectID: id, Name: "Milestone", Description: "Text", CreatedAt: at, UpdatedAt: at}},
			IssueCount:           3, CreatedAt: at, UpdatedAt: at,
			IssueCountHistory: history, ScopeHistory: history, CompletedScopeHistory: history, InProgressScopeHistory: history, ProgressHistory: history}
		raw, _ := json.Marshal(project)
		bytes += len(raw)
		journalScalePut(t, tx, workspace, "projects", id, project)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	access, err := view.ResolveAccess(ctx, workspace, viewer, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope, _, err := view.ProjectDirectoryScope(access)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cpus=%d projects=2500 json=%d MiB dialect=%v", runtime.GOMAXPROCS(0), bytes>>20, f.dialect)
	query := ProjectRecordQuery{Workspace: workspace, AllowedTeamIDs: scope.VisibleTeamIDs, IncludeTotal: true, Limit: 100}
	// A request context is wrapped by the middleware and the pinned snapshot.
	for i := range 20 {
		ctx = context.WithValue(ctx, i, i)
	}
	defer func() { zzNested = nil }()
	pages := map[string]ProjectRecordPage{}
	for round := range 4 {
		for _, code := range []string{"old", "new"} {
			zzNested = nil
			if code == "old" {
				zzNested = nestedRecordCheck
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
			if err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			t.Logf("page time round %d %s: page of %d of %d in %s, %d MiB in %d allocations", round, code, len(read.Page.Items), read.Page.Total, elapsed, (after.TotalAlloc-before.TotalAlloc)>>20, after.Mallocs-before.Mallocs)
			pages[code] = read.Page
			if code == "new" {
				scaleEqual(t, pages["old"], pages["new"])
			}
			read.Close()
		}
	}
	t.Fatal("print the log")
}
