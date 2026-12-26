package store

import (
	"context"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// A writer holds the row its issue references FOR SHARE while the entity is
// deleted. The deletion must wait for it and then take the issue along.
func TestRetiredEntityWaitsForNewReference(t *testing.T) {
	const project, state, replacement, cycle = "ci-project-00", "ci-state-0", "ci-state-1", "race-cycle"
	removeProject := func(data *domain.Bootstrap) error {
		data.Projects = slices.DeleteFunc(data.Projects, func(v domain.Project) bool { return v.ID == project })
		for i := range data.Issues {
			if data.Issues[i].Project != nil && data.Issues[i].Project.ID == project {
				data.Issues[i].Project = nil
			}
		}
		return nil
	}
	for _, test := range []struct {
		name, column, id string
		key              RecordKey
		refer            func(*domain.Issue)
		remove           func(context.Context, scaleFixture, string) error
	}{
		{"project records", "project_id", project, RecordKey{"projects", project},
			func(issue *domain.Issue) { issue.Project = &domain.ProjectSummary{ID: project, Name: "Project 0"} },
			func(ctx context.Context, f scaleFixture, workspace string) error {
				ctx = WithProjectRecordSelection(ctx, func(domain.Bootstrap) (MetadataRecordScope, bool) {
					return MetadataRecordScope{Write: []RecordKey{{"projects", project}}}, true
				})
				ctx = WithProjectRecordCascades(ctx, func(_, _, _ *domain.Bootstrap) []ProjectRecordCascade {
					return []ProjectRecordCascade{{Field: "issues", ProjectID: project, Apply: func(_, page *domain.Bootstrap) error {
						return removeProject(page)
					}}}
				})
				return f.MutateWorkspace(ctx, workspace, "project.deleted", project, nil, removeProject)
			}},
		{"project scope", "project_id", project, RecordKey{"projects", project},
			func(issue *domain.Issue) { issue.Project = &domain.ProjectSummary{ID: project, Name: "Project 0"} },
			func(ctx context.Context, f scaleFixture, workspace string) error {
				ctx = WithMutationScope(ctx, MutationScope{ProjectIssues: []string{project}, Retires: []RecordKey{{"projects", project}}})
				return f.MutateWorkspace(ctx, workspace, "project.deleted", project, nil, removeProject)
			}},
		{"project full replace", "project_id", project, RecordKey{"projects", project},
			func(issue *domain.Issue) { issue.Project = &domain.ProjectSummary{ID: project, Name: "Project 0"} },
			func(ctx context.Context, f scaleFixture, workspace string) error {
				return f.MutateWorkspace(ctx, workspace, "project.deleted", project, nil, removeProject)
			}},
		{"cycles", "cycle_id", cycle, RecordKey{"cycles", cycle},
			func(issue *domain.Issue) { id := cycle; issue.CycleID = &id },
			func(ctx context.Context, f scaleFixture, workspace string) error {
				ctx = WithMutationScope(ctx, MutationScope{IssueColumns: []IssueColumnScope{{Column: "cycle_id", Values: []string{cycle}}}, Retires: []RecordKey{{"cycles", cycle}}})
				return f.MutateWorkspace(ctx, workspace, "cycle.team_cycles_deleted", f.data.Teams[0].ID, nil, func(data *domain.Bootstrap) error {
					data.Cycles = slices.DeleteFunc(data.Cycles, func(v domain.Cycle) bool { return v.ID == cycle })
					for i := range data.Issues {
						data.Issues[i].CycleID = nil
					}
					return nil
				})
			}},
		{"state", "state_id", state, RecordKey{"states", state},
			func(issue *domain.Issue) {
				issue.State = domain.WorkflowState{ID: state, Name: "State 0", Type: "unstarted"}
			},
			func(ctx context.Context, f scaleFixture, workspace string) error {
				team := f.data.Teams[0].ID
				return f.DeleteWorkflowStateRecords(ctx, workspace, team, func(data *domain.Bootstrap, _ bool) (domain.WorkflowState, *domain.WorkflowState, error) {
					var from, to domain.WorkflowState
					for _, item := range data.States {
						switch item.ID {
						case state:
							from = item
						case replacement:
							to = item
						}
					}
					return from, &to, nil
				})
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("SQLite has one writer")
			}
			ctx := WithColdWork(t.Context(), "retired reference race")
			team := f.data.Teams[0]
			if err := f.MutateWorkspace(ctx, workspace, "cycle.created", cycle, nil, func(data *domain.Bootstrap) error {
				data.Cycles = append(data.Cycles, domain.Cycle{ID: cycle, TeamID: team.ID, Name: "Race"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			issue := domain.Issue{ID: "race-issue", Identifier: "RACE-1", Title: "Race", Team: team,
				State: domain.WorkflowState{ID: replacement, Name: "State 1", Type: "started"}, Version: 1}
			if err := f.ImportIssues(ctx, workspace, []domain.Issue{issue}); err != nil {
				t.Fatal(err)
			}
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if missing, err := lockReferencedRecords(ctx, tx, workspace, []RecordKey{test.key}); err != nil || len(missing) != 0 {
				t.Fatalf("missing %v: %v", missing, err)
			}
			test.refer(&issue)
			if err := f.writeIssueRecord(ctx, tx, workspace, issue); err != nil {
				t.Fatal(err)
			}
			done, result := make(chan struct{}), make(chan error, 1)
			go func() {
				defer close(done)
				result <- test.remove(ctx, f, workspace)
			}()
			if !awaitRowLockWait(t, f.SQLiteStore, done) {
				t.Fatalf("the deletion did not wait for the reference: %v", <-result)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			var references int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND `+test.column+`=?`, workspace, test.id).Scan(&references); err != nil {
				t.Fatal(err)
			}
			if references != 0 {
				t.Fatalf("%d issues still reference the deleted %s", references, test.key.ID)
			}
			check := beginFenceTx(t, f.SQLiteStore)
			if missing, err := lockReferencedRecords(ctx, check, workspace, []RecordKey{test.key}); err != nil || len(missing) != 1 {
				t.Fatalf("the deleted row is still live: %v %v", missing, err)
			}
		})
	}
}

// A replacement may keep an unrelated issue edit. A newly assigned label
// being removed by this replacement must be included in the callback.
func TestRetiredLabelRechecksExistingIssue(t *testing.T) {
	f := newIssueRowFixture(t)
	const label = "ci-label-1"
	calls, removed := 0, 0
	ctx := WithColdWork(t.Context(), "retire label")
	err := f.MutateWorkspace(ctx, f.workspace, "test.retire_label", label, nil, func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			_, err := f.update(f.ctx, domain.IssueUpdateInput{LabelIDs: &[]string{label}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
				issue.Labels = []domain.IssueLabel{{ID: label, Name: "Label 1"}}
				return nil
			})
			if err != nil {
				return err
			}
		}
		retired := func(l domain.IssueLabel) bool { return l.ID == label }
		data.Labels = slices.DeleteFunc(data.Labels, retired)
		for i := range data.Issues {
			issue := &data.Issues[i]
			if issue.ID == f.issue.ID && slices.ContainsFunc(issue.Labels, retired) {
				removed++
				issue.Labels = slices.DeleteFunc(issue.Labels, retired)
			}
		}
		return nil
	})
	if err != nil || calls != 2 || removed != 1 {
		t.Fatalf("callbacks=%d assignments removed=%d err=%v", calls, removed, err)
	}
	var refs int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND label_id=?", f.workspace, label).Scan(&refs); err != nil || refs != 0 {
		t.Fatalf("stored references=%d err=%v", refs, err)
	}
}
