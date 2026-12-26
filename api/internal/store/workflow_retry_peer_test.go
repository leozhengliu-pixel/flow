package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Another server changed the run history after this server installed its copy.
// The writer refuses that copy internally. The retry itself must succeed and
// keep both the peer's change and its own.
func TestWorkflowRetryKeepsPeerHistoryChange(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	base := domain.WorkflowRun{ID: "retry-peer-run", WorkflowID: "ci-flow-0", Status: "failed", Attempt: 1, Error: "before",
		Output: map[string]string{"body": "before"}, ScheduledAt: at, StartedAt: at, NextRetryAt: &at}
	appended := domain.WorkflowRun{ID: "retry-peer-appended", WorkflowID: base.WorkflowID, Status: "succeeded", Attempt: 2,
		Output: map[string]string{}, ScheduledAt: at, StartedAt: at}
	for _, tc := range []struct {
		name    string
		peer    func(*domain.WorkflowRun)
		deleted bool
	}{
		{"unchanged", nil, false},
		{"error", func(run *domain.WorkflowRun) { run.Error = "peer error" }, false},
		{"output", func(run *domain.WorkflowRun) { run.Output = map[string]string{"body": "peer", "other": "keep"} }, false},
		{"already-cleared", func(run *domain.WorkflowRun) { run.NextRetryAt = nil }, false},
		{"deleted", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.workflow_retry", "", nil, func(data *domain.Bootstrap) error {
				data.WorkflowRuns = []domain.WorkflowRun{base}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			scaleCompleteWorkspaceCatalog(t, f, workspace)
			view := coldIncrementalReloadedView(t, f, workspace)
			final := base
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if tc.deleted {
				if err := deleteMetadataRecordRow(t.Context(), tx, workspace, metadataRecordKey{"workflowRuns", base.ID}); err != nil {
					t.Fatal(err)
				}
			} else if tc.peer != nil {
				tc.peer(&final)
				journalScalePut(t, tx, workspace, "workflowRuns", final.ID, final)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := view.checkResidentMutationCopy(t.Context(), workspace); errors.Is(err, errMutationCopyStale) != (tc.name != "unchanged") {
				t.Fatal("the writer must start behind exactly when a peer wrote", err)
			}
			if err := view.MutateWorkflowRun(scaleResourceOutputContext(t), workspace, base.WorkflowID, "", "", map[string]string{"trigger": "retry"}, func(data *domain.Bootstrap) error {
				// The callback gets the history without IDs and bodies.
				for i := range data.WorkflowRuns {
					if data.WorkflowRuns[i].WorkflowID == base.WorkflowID {
						data.WorkflowRuns[i].NextRetryAt = nil
					}
				}
				data.WorkflowRuns = append(data.WorkflowRuns, appended)
				return nil
			}); err != nil {
				t.Fatal("the retry failed after a peer change", err)
			}
			final.NextRetryAt = nil
			want := []domain.WorkflowRun{final, appended}
			if tc.deleted {
				want = want[1:]
			}
			if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			got, found := f.WorkspaceMetadataFields(workspace, "workflowRuns")
			if !found || !reflect.DeepEqual(got.WorkflowRuns, want) {
				t.Fatalf("run history %+v, want %+v", got.WorkflowRuns, want)
			}
		})
	}
}
