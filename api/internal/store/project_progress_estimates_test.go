package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func estimateHistoryFixture(t *testing.T, inherit, compact bool) (scaleFixture, *SQLiteStore, domain.Issue, string) {
	t.Helper()
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	f.db.projectProgressCompaction = compact
	workspace, parent := f.data.Workspace.URLKey, f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "progress.seed", "", nil, func(data *domain.Bootstrap) error {
		middle := domain.Team{ID: "middle", Key: "MID", Name: "Middle"}
		data.Teams = append(data.Teams, middle)
		data.TeamSettings[middle.ID] = domain.TeamSettings{TeamID: middle.ID, ParentTeamID: parent, InheritIssueEstimation: true, EstimateCountUnestimated: new(false)}
		child := data.TeamSettings[issue.Team.ID]
		child.ParentTeamID, child.InheritIssueEstimation, child.EstimateCountUnestimated = middle.ID, inherit, new(!inherit)
		data.TeamSettings[issue.Team.ID] = child
		root := data.TeamSettings[parent]
		root.EstimateCountUnestimated = new(true)
		data.TeamSettings[parent] = root
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, scaleIssuePersistenceView(t, f, true, true), issue, parent
}

func TestProjectProgressEstimateStatements(t *testing.T) {
	var before int64
	for _, inherit := range []bool{false, true} {
		f, view, issue, _ := estimateHistoryFixture(t, inherit, false)
		var statements, historyReads atomic.Int64
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			statements.Add(1)
			if strings.Contains(q, "FROM issue_records i LEFT JOIN issue_attribute_records") && strings.Contains(q, "i.project_id=?") || strings.Contains(q, "FROM workspace_content_records a") && strings.Contains(q, "JOIN issue_records i") {
				historyReads.Add(1)
			}
		})
		scaleIssuePersistenceUpdate(t, view, f.data.Workspace.URLKey, issue, false, ctx)
		got := statements.Load()
		t.Logf("inherited=%t issue edit statements=%d history reads=%d", inherit, got, historyReads.Load())
		if got == 0 || historyReads.Load() != 0 || inherit && got != before {
			t.Fatalf("statements before=%d after=%d history reads=%d", before, got, historyReads.Load())
		}
		before = got
	}
}

func TestProjectProgressEstimateRecords(t *testing.T) {
	f, view, issue, _ := estimateHistoryFixture(t, true, false)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	zero := new(0.0)
	_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: zero}}, func(data *domain.Bootstrap, current *domain.Issue) error {
		current.Estimate = zero
		data.Activities[issue.ID] = []domain.ActivityEvent{
			{ID: "title", Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 1), Metadata: domain.ActivityMetadata{"title": "Changed"}},
			{ID: "zero", Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 7), Metadata: domain.ActivityMetadata{"estimateBefore": "", "estimate": "0"}},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := progressActivities(ctx, view.db, ws, []string{issue.ID})
	if err != nil || len(rows[issue.ID]) != 1 {
		t.Fatalf("estimate transitions %v: %v", rows, err)
	}
	if text, ok := rows[issue.ID][0].Metadata["estimateBefore"]; !ok || text != "" {
		t.Fatal("expected an unset previous estimate")
	}
	project := domain.Project{ID: issue.Project.ID}
	if _, err := rebuildProjectProgress(ctx, view.db, ws, &domain.Bootstrap{}, &project, nil, time.Now().UTC()); err != nil || len(project.ScopeHistory) < 2 || project.ScopeHistory[0].Value != 1 || project.ScopeHistory[1].Value != 0 {
		t.Fatalf("expected unset then zero: %+v, %v", project.ScopeHistory, err)
	}
}

func TestProjectProgressEstimateRebuilds(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprint("compact=", compact), func(t *testing.T) {
			f, view, issue, parent := estimateHistoryFixture(t, true, compact)
			ws, ctx := f.data.Workspace.URLKey, t.Context()
			at := issue.CreatedAt
			events := []domain.ActivityEvent{
				{ID: "title", Type: "issue.updated", CreatedAt: at.AddDate(0, 0, 1), Metadata: domain.ActivityMetadata{"title": "Changed"}},
				{ID: "invalid", Type: "issue.updated", CreatedAt: at.AddDate(0, 0, 2), Metadata: domain.ActivityMetadata{"estimateBefore": "bad"}},
				{ID: "zero", Type: "issue.updated", CreatedAt: at.AddDate(0, 0, 7), Metadata: domain.ActivityMetadata{"estimateBefore": "", "estimate": "0"}},
				{ID: "five", Type: "issue.updated", CreatedAt: at.AddDate(0, 0, 14), Metadata: domain.ActivityMetadata{"estimateBefore": "0", "estimate": "5"}},
			}
			estimate := new(5.0)
			updated, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: estimate}}, func(data *domain.Bootstrap, current *domain.Issue) error {
				current.Estimate = estimate
				data.Activities[issue.ID] = events
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			runProjectProgressFixture(t, view, ws)
			for _, count := range []bool{true, false} {
				if !count {
					err := view.MutateWorkspace(WithColdWork(ctx, "team fixture"), ws, "team.settings_updated", parent, domain.TeamSettingsMutationInput{EstimateCountUnestimated: new(false)}, func(data *domain.Bootstrap) error {
						root := data.TeamSettings[parent]
						root.EstimateCountUnestimated = new(false)
						data.TeamSettings[parent] = root
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
					settleWorkflowProgress(t, view, ws, issue.Project.ID)
				}
				got := documentPointStoredProject(t, f, issue.Project.ID)
				if got.ProgressHistoryCompact != compact || len(got.ProgressHistory) < 2 {
					t.Fatalf("worker history %+v", got.ProgressHistory)
				}
				now := got.ProgressHistory[len(got.ProgressHistory)-1].Date
				first := 0.0
				if count {
					first = 1
				}
				for i, want := range []float64{first, 0, 5} {
					if point := progressSampleAt(got.ProgressHistory, at.AddDate(0, 0, 7*i)); point.ScopeEstimate != want || point.StartedEstimate != want || point.ScopeCount != 1 {
						t.Fatalf("count=%t week=%d got %+v want %v", count, i, point, want)
					}
				}
				data := domain.Bootstrap{Workspace: f.data.Workspace, Projects: []domain.Project{got}, Issues: []domain.Issue{updated}, States: []domain.WorkflowState{issue.State}, Activities: map[string][]domain.ActivityEvent{issue.ID: events}, TeamSettings: map[string]domain.TeamSettings{
					issue.Team.ID: {ParentTeamID: "middle", InheritIssueEstimation: true, EstimateCountUnestimated: new(false)},
					"middle":      {ParentTeamID: parent, InheritIssueEstimation: true, EstimateCountUnestimated: new(false)},
					parent:        {EstimateCountUnestimated: new(count)},
				}}
				project := domain.Project{ID: got.ID}
				if _, err := rebuildProjectProgress(ctx, view.db, ws, &data, &project, progressStates(data), now); err != nil || !sameProjectProgressHistories(project, got) {
					t.Fatalf("synchronous and worker histories differ: %v, %+v", err, project.ProgressHistory)
				}
				source, _ := legacyProgressImageSource(t, data, true)
				plan, err := view.prepareLegacyProgressImage(ctx, source, now)
				if err != nil {
					t.Fatal(err)
				}
				defer plan.Close()
				if changed, err := plan.HasProject(ctx, got.ID); err != nil || changed {
					t.Fatalf("legacy image differs: %v, changed=%t", err, changed)
				}
				group, err := newLegacyProgressGroup(ctx, view, source, plan.index)
				if err != nil {
					t.Fatal(err)
				}
				defer group.close()
				tx := legacyActorWriteBegin(t, f)
				project = domain.Project{ID: got.ID}
				if _, err := group.rebuildSQL(ctx, tx, ws, &project, now); err != nil || !sameProjectProgressHistories(project, got) {
					t.Fatalf("legacy SQL differs: %v, %+v", err, project.ProgressHistory)
				}
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestProjectProgressEstimateWarmCheck(t *testing.T) {
	f, view, issue, parent := estimateHistoryFixture(t, true, false)
	ws, ctx := f.data.Workspace.URLKey, t.Context()
	updated := scaleIssuePersistenceUpdate(t, view, ws, issue, false)
	runProjectProgressFixture(t, view, ws)
	project := documentPointStoredProject(t, f, issue.Project.ID)
	meta := domain.ActivityMetadata{"stateBeforeId": updated.State.ID}
	data := domain.Bootstrap{Projects: []domain.Project{project}, Issues: []domain.Issue{updated}, States: []domain.WorkflowState{updated.State},
		TeamSettings: map[string]domain.TeamSettings{issue.Team.ID: {ParentTeamID: parent, InheritIssueEstimation: true}, parent: {EstimateCountUnestimated: new(true)}},
		Activities:   map[string][]domain.ActivityEvent{issue.ID: {{Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 7), Metadata: meta}}},
	}
	stale, warm, err := view.checkProjectProgress(ctx, ws, data, nil, nil)
	if err != nil || len(stale) != 0 || warm == nil || len(warm.clean) != 1 {
		t.Fatalf("cold check %v %v", stale, err)
	}
	meta["estimateBefore"] = ""
	stale, _, err = view.checkProjectProgress(ctx, ws, data, nil, warm)
	if err != nil || !slices.Equal(stale, []string{project.ID}) {
		t.Fatalf("empty previous estimate %v %v", stale, err)
	}
	image := newProjectProgressCheckImage(data, time.Now().UTC())
	before := image.digest(project)
	data.TeamSettings[parent] = domain.TeamSettings{EstimateCountUnestimated: new(false)}
	if before == image.digest(project) {
		t.Error("parent change reused the history check")
	}
	delete(meta, "stateBeforeId")
	delete(meta, "estimateBefore")
	before = image.digest(project)
	meta["estimateBefore"] = ""
	if before == image.digest(project) {
		t.Error("estimate-only edit reused the history check")
	}
}

func TestProjectProgressEstimateBackfill(t *testing.T) {
	f, view, issue, _ := estimateHistoryFixture(t, true, false)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	scaleIssuePersistenceUpdate(t, view, ws, issue, false)
	runProjectProgressFixture(t, view, ws)
	// Add a historical transition without refreshing the existing weekly series.
	tx := legacyActorWriteBegin(t, f)
	event := domain.ActivityEvent{ID: "first-estimate", Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 7), Metadata: domain.ActivityMetadata{"estimateBefore": ""}}
	if err := writeContentRecord(ctx, tx, ws, "activity", issue.ID, event); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func(want float64) {
		t.Helper()
		points := documentPointStoredProject(t, f, issue.Project.ID).ProgressHistory
		if len(points) < 2 || points[0].ScopeEstimate != want || points[1].ScopeEstimate != 7 {
			t.Fatalf("stored history %+v, want %v then 7", points, want)
		}
	}
	check(7)
	cursor := projectProgressFixtureCursor(t, f, issue.Project.ID)
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted = WithSQLStatementObserver(interrupted, func(q string) {
		if strings.HasPrefix(q, "INSERT INTO post_commit_jobs") {
			cancel()
		}
	})
	if err := view.QueueProjectEstimateBackfill(interrupted, ws); err == nil || interrupted.Err() == nil {
		t.Fatalf("expected interrupted job insert, got %v", err)
	}
	for pass := range 3 {
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if pass > 0 && strings.Contains(q, "FROM issue_records") {
				t.Error("completed pass read issues again")
			}
		})
		if err := view.QueueProjectEstimateBackfill(observed, ws); err != nil {
			t.Fatal(err)
		}
		if pass == 1 {
			settleWorkflowProgress(t, view, ws, issue.Project.ID)
		}
	}
	check(1)
	if after := projectProgressFixtureCursor(t, f, issue.Project.ID); after != cursor {
		t.Fatalf("maintenance moved issue cursor from %s to %s", cursor, after)
	}
	var jobs int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("repeat pass queued %d jobs, err=%v", jobs, err)
	}
}
