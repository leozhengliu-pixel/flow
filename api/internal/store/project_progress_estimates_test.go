package store

import (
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
		f, view, issue, parent := estimateHistoryFixture(t, inherit, false)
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

		ws := f.data.Workspace.URLKey
		runProjectProgressFixture(t, view, ws)
		input := domain.TeamSettingsMutationInput{EstimateCountUnestimated: new(false)}
		if err := view.MutateWorkspace(WithColdWork(ctx, "team fixture"), ws, "team.settings_updated", parent, input, func(data *domain.Bootstrap) error {
			settings := data.TeamSettings[parent]
			settings.EstimateCountUnestimated = input.EstimateCountUnestimated
			data.TeamSettings[parent] = settings
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if inherit {
			settleWorkflowProgress(t, view, ws, issue.Project.ID)
		} else {
			requireNoEstimateJob(t, view, ws)
		}
	}
}

func requireNoEstimateJob(t *testing.T, view *SQLiteStore, ws string) {
	t.Helper()
	var n int
	if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws, PostCommitProjectProgress).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unchanged effective estimate queued %d jobs: %v", n, err)
	}
}

func TestProjectProgressEstimateTeamChanges(t *testing.T) {
	for _, change := range []string{"detach", "omitted", "archive", "retire", "purge", "shared purge"} {
		t.Run(change, func(t *testing.T) {
			f, view, issue, parent := estimateHistoryFixture(t, true, false)
			ws, ctx := f.data.Workspace.URLKey, WithColdWork(t.Context(), "team fixture")
			if change == "shared purge" {
				if err := f.MutateWorkspace(ctx, ws, "progress.seed", "", nil, func(data *domain.Bootstrap) error {
					other := issue
					other.ID, other.Identifier = "other", "MID-1"
					other.Team = data.Teams[domain.TeamIndex(data, "middle")]
					other.State.ID, other.State.TeamID = "mid-started", "middle"
					data.States = append(data.States, other.State)
					data.Issues = append(data.Issues, other)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				view = scaleIssuePersistenceView(t, f, true, true)
			}
			event, id := "team.settings_updated", "middle"
			var payload any
			switch change {
			case "detach":
				payload = domain.TeamSettingsMutationInput{ParentTeamID: new("")}
			case "archive":
				event, id = "team.archived", parent
			case "retire":
				ctx = WithMetadataFields(ctx, "teams", "teamSettings", "teamMembers", "users")
				event, id = "team.updated", parent
				payload = domain.TeamMutationInput{Retired: new(true), SubTeamAction: "detach"}
			case "purge", "shared purge":
				event = "team.deleted"
			}
			err := view.MutateWorkspace(ctx, ws, event, id, payload, func(data *domain.Bootstrap) error {
				now := time.Now().UTC()
				switch change {
				case "archive":
					data.Teams[domain.TeamIndex(data, parent)].ArchivedAt = &now
				case "retire":
					data.Teams[domain.TeamIndex(data, parent)].RetiredAt = &now
				case "purge", "shared purge":
					return ApplyTeamDeletion(data, id)
				}
				settings := data.TeamSettings["middle"]
				if change != "omitted" {
					settings.ParentTeamID = ""
				}
				settings.InheritIssueEstimation = false
				data.TeamSettings["middle"] = settings
				domain.RebuildTeamDirectory(data)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			settleWorkflowProgress(t, view, ws, issue.Project.ID)
			points := storedProgress(t, view, ws, issue.Project.ID)
			if len(points) < 2 || points[0].ScopeCount != 1 || points[0].ScopeEstimate != 0 {
				t.Fatalf("expected one remaining issue worth zero, got %+v", points)
			}
			if change == "archive" {
				if err := view.MutateWorkspace(ctx, ws, "team.unarchived", parent, nil, func(data *domain.Bootstrap) error {
					data.Teams[domain.TeamIndex(data, parent)].ArchivedAt = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				requireNoEstimateJob(t, view, ws)
			}
		})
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
