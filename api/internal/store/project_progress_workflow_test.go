package store

import (
	"testing"

	"flow/api/internal/domain"
)

func completedProjectFixture(t *testing.T) (*SQLiteStore, *SQLiteStore, string, domain.Issue) {
	t.Helper()
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{
		ID: "p21-project", Name: "Selected", TeamIDs: []string{"p21-team"},
		Milestones: []domain.ProjectMilestone{{ID: "milestone"}},
	}}, nil)
	workspace := f.data.Workspace.URLKey
	// Leave a completed status available when the other changes type.
	extra := domain.WorkflowState{ID: "other-done", Name: "Done", TeamID: issue.Team.ID, Type: "completed"}
	ctx := WithMutationScope(WithColdWork(t.Context(), "workflow fixture"), MutationScope{})
	if err := f.MutateWorkspace(ctx, workspace, "workflow_state.created", extra.ID, nil, func(data *domain.Bootstrap) error {
		data.States = append(data.States, extra)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issue = scaleIssuePersistenceUpdate(t, f.SQLiteStore, workspace, issue, false)
	settleProjectProgress(t, f.SQLiteStore, workspace)
	points := storedProgress(t, f.SQLiteStore, workspace, issue.Project.ID)
	if len(points) < 2 || points[0].CompletedIssueCount != 1 || points[len(points)-1].CompletedIssueCount != 1 {
		t.Fatalf("expected a completed issue across multiple samples, got %+v", points)
	}
	writer := scaleIssuePersistenceView(t, f, true, true)
	peer := scaleIssuePersistenceView(t, f, true, false)
	return writer, peer, workspace, issue
}

func settleWorkflowProgress(t *testing.T, peer *SQLiteStore, workspace, project string) {
	t.Helper()
	var count int
	if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", workspace, PostCommitProjectProgress).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("expected one progress rebuild for %s, got %d", project, count)
	}
	settleProjectProgress(t, peer, workspace)
}

func TestWorkflowStateTypeRefreshesProjectProgress(t *testing.T) {
	for _, name := range []string{"scoped", "full"} {
		t.Run(name, func(t *testing.T) {
			writer, peer, workspace, issue := completedProjectFixture(t)
			scope := MutationScope{
				AllIssues:    name == "full",
				IssueColumns: []IssueColumnScope{{Column: "state_id", Values: []string{issue.State.ID}}},
			}
			ctx := WithMutationScope(WithColdWork(t.Context(), "workflow edit"), scope)
			state := issue.State
			state.Type = "started"
			err := writer.MutateWorkspace(ctx, workspace, "workflow_state.updated", state.ID, map[string]any{"state": state}, func(data *domain.Bootstrap) error {
				for i := range data.States {
					if data.States[i].ID == state.ID {
						data.States[i] = state
					}
				}
				for i := range data.Issues {
					if data.Issues[i].State.ID == state.ID {
						data.Issues[i].State = state
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			query := IssueRecordQuery{Workspace: workspace, ProjectIDs: []string{issue.Project.ID}}
			summary, err := peer.QueryIssueRecordSummary(t.Context(), query)
			want := IssueRecordTotals{Total: 1, Started: 1}
			if err != nil || summary.IssueRecordTotals != want || summary.Milestones["milestone"] != want {
				t.Fatalf("committed project and milestone totals %+v, err %v", summary, err)
			}
			settleWorkflowProgress(t, peer, workspace, issue.Project.ID)
			points := storedProgress(t, writer, workspace, issue.Project.ID)
			if len(points) < 2 {
				t.Fatalf("missing history after type edit: %+v", points)
			}
			for _, point := range points {
				if point.StartedIssueCount != 1 || point.CompletedIssueCount != 0 {
					t.Fatalf("expected the new type throughout the history, got %+v", point)
				}
			}
		})
	}
}

func TestTeamPurgeRefreshesProjectProgress(t *testing.T) {
	writer, peer, workspace, issue := completedProjectFixture(t)
	err := writer.MutateWorkspace(WithColdWork(t.Context(), "team purge"), workspace, "team.deleted", issue.Team.ID, nil, func(data *domain.Bootstrap) error {
		return ApplyTeamDeletion(data, issue.Team.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	query := IssueRecordQuery{Workspace: workspace, ProjectIDs: []string{issue.Project.ID}}
	summary, err := peer.QueryIssueRecordSummary(t.Context(), query)
	if err != nil || summary.Total != 0 || len(summary.Milestones) != 0 {
		t.Fatalf("committed project and milestone totals %+v, err %v", summary, err)
	}
	settleWorkflowProgress(t, peer, workspace, issue.Project.ID)
	if points := storedProgress(t, writer, workspace, issue.Project.ID); len(points) != 0 {
		t.Fatalf("expected empty history after the last issue was purged, got %+v", points)
	}
}
