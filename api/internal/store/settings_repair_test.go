package store

import (
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestSettingsRepairProjectActivityRead(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(id string, day int, metadata string) {
		t.Helper()
		at := issue.CreatedAt.AddDate(0, 0, day)
		raw := fmt.Sprintf(`{"id":%q,"type":"issue.updated","createdAt":%q,"metadata":%s}`, id, at.Format(time.RFC3339), metadata)
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'activity',?,?,?,?)`, workspace, issue.ID, id, at.Format(issueRecordTimestamp), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	// Creation-day events precede the read window. At a tied timestamp the
	// first ID wins, and an unrelated label change leaves the estimate alone.
	insert("creation", 0, `{"unrelated":[]}`)
	insert("b", 7, `{"estimateBefore":"4","stateBeforeId":"missing","stateBeforeType":"completed"}`)
	insert("a", 7, `{"estimateBefore":"0","addedLabelIds":["x"]}`)
	insert("c", 14, `{"removedLabelIds":["x"]}`)
	now := issue.CreatedAt.AddDate(0, 0, 14)
	for _, compact := range []bool{false, true} {
		project := domain.Project{ID: issue.Project.ID, ProgressHistoryCompact: compact}
		if _, err := rebuildProjectProgress(ctx, tx, workspace, &domain.Bootstrap{}, &project, nil, now); err != nil {
			t.Fatal(err)
		}
		if len(project.ProgressHistory) == 0 {
			t.Fatal("empty history")
		}
		first := progressSampleAt(project.ProgressHistory, issue.CreatedAt)
		week := progressSampleAt(project.ProgressHistory, issue.CreatedAt.AddDate(0, 0, 7))
		if first.ScopeEstimate != 0 || first.CompletedIssueCount != 1 || week.ScopeEstimate != 1 || week.StartedIssueCount != 1 {
			t.Errorf("compact=%t first=%+v week=%+v", compact, first, week)
		}
	}
	insert("invalid", 14, `{"unrelated":[]}`)
	if _, err := progressActivities(ctx, tx, workspace, []string{issue.ID}); err == nil {
		t.Fatal("expected invalid activity metadata to fail the read")
	}
}
