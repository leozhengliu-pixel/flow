package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWorkflowScheduledNotifyInputs(t *testing.T) {
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	const id = "ci-flow-1"
	at := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	reminder := domain.WorkflowDefinition{
		ID: id, Name: "Reminder", Enabled: true, CreatorID: f.data.Viewer.ID, Trigger: "schedule",
		Schedule: "*/5 * * * *", NextRunAt: &at, MaxAttempts: 3, ConsecutiveErr: 1,
		Conditions: map[string]string{"custom": "original"}, Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
		CreatedAt: at, UpdatedAt: at, TrustedSourceKeys: []string{"first", "second"},
	}
	run := func(i int) domain.WorkflowRun {
		return domain.WorkflowRun{ID: fmt.Sprintf("workflow_run_notify_%03d", i), WorkflowID: "ci-flow-0", Trigger: "manual", Attempt: i + 1, Status: "succeeded"}
	}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_notify", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.WorkflowDefinitions {
			if data.WorkflowDefinitions[i].ID == id {
				data.WorkflowDefinitions[i] = reminder
			}
		}
		data.WorkflowRuns = make([]domain.WorkflowRun, 500)
		for i := range data.WorkflowRuns {
			data.WorkflowRuns[i] = run(i)
		}
		// The only predecessor lies outside the 499 rows that survive an append.
		data.WorkflowRuns[0].WorkflowID, data.WorkflowRuns[0].Attempt = id, 72
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	base := copyStamp{workspaceID: f.data.Workspace.ID}
	item := WorkflowScheduleItem{WorkflowID: id, Trigger: "schedule"}
	work := view.MetadataWorkUsedForTesting()
	begin := func(options *sql.TxOptions) *sqlTx {
		t.Helper()
		tx, err := view.db.BeginTx(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	read := func(ctx context.Context, tx *sqlTx, request WorkflowScheduleItem, want error, verify func(*workflowNotifyInputs)) {
		t.Helper()
		before := view.MetadataWorkUsedForTesting()
		owner := &ResourceRead{store: view}
		defer owner.Close()
		a := newSmallRecordAttempt(view, tx, owner, ws, base, nil)
		got, err := a.readScheduledNotifyInputs(ctx, request)
		if !errors.Is(err, want) || (err == nil) != (got != nil) {
			t.Fatalf("inputs=%t err=%v want=%v", got != nil, err, want)
		}
		if verify != nil {
			verify(got)
		}
		owner.Close()
		if after := view.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("input work leaked before=%d after=%d", before, after)
		}
	}
	put := func(tx *sqlTx, field, key string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?", raw, ws, field, key); err != nil {
			t.Fatal(err)
		}
	}

	// Pin the preparation snapshot before a different replica replaces both
	// the configuration and a later run. The installed source stays stale.
	old := begin(metadataReadOptions(view.dialect))
	defer old.Rollback()
	if _, err := readMetadataStamp(ctx, old, ws); err != nil {
		t.Fatal(err)
	}
	current := reminder
	current.Actions = []domain.WorkflowAction{{Type: "notify", Config: map[string]string{"recipientId": "other", "extra": "🕘"}}}
	current.Conditions = map[string]string{"custom": "updated"}
	later := run(400)
	later.WorkflowID, later.Attempt, later.Status = id, 2, "failed"
	peer := begin(view.recordTxOptions())
	defer peer.Rollback()
	put(peer, "workflowDefinitions", id, current)
	put(peer, "workflowRuns", later.ID, later)
	if err := peer.Commit(); err != nil {
		t.Fatal(err)
	}
	read(ctx, old, item, nil, func(got *workflowNotifyInputs) {
		if !got.hasPrior || got.lastAttempt != 72 || !reflect.DeepEqual(got.definition, reminder) || len(got.history.rows) != 500 {
			t.Fatalf("mixed input generations or lost the oldest matching row: prior=%t attempt=%d", got.hasPrior, got.lastAttempt)
		}
	})
	if err := old.Rollback(); err != nil {
		t.Fatal(err)
	}
	fresh := begin(metadataReadOptions(view.dialect))
	defer fresh.Rollback()
	var definitions, histories int
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_metadata_records") {
			switch {
			case strings.Contains(q, "'workflowDefinitions'"):
				definitions++
			case strings.Contains(q, "'workflowRuns'"):
				histories++
			default:
				t.Errorf("unrelated metadata read: %s", q)
			}
		}
	})
	read(observed, fresh, item, nil, func(got *workflowNotifyInputs) {
		if !got.hasPrior || got.lastAttempt != 2 || !reflect.DeepEqual(got.definition, current) || len(got.definitions) == 0 {
			t.Fatalf("expected current definition and last attempt in collection order, got %d", got.lastAttempt)
		}
	})
	if definitions != 1 || histories != 2 {
		t.Fatalf("definition reads=%d history reads=%d", definitions, histories)
	}
	for _, request := range []WorkflowScheduleItem{
		{WorkflowID: id, Trigger: "retry"}, {WorkflowID: id, Trigger: "manual"},
		{WorkflowID: id, Trigger: "schedule", ResourceType: "issue", ResourceID: "issue"},
		{WorkflowID: "absent", Trigger: "schedule"},
	} {
		read(ctx, fresh, request, ErrBoundedMetadataCoverage, nil)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	read(cancelled, fresh, item, context.Canceled, nil)
	func() {
		_, release, err := view.tryAdmitAdditionalMetadataWork(ctx, metadataWorkBytes())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		read(ctx, fresh, item, ErrMetadataWorkBudget, nil)
	}()
	if err := fresh.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Mutate the canonical input in an isolated transaction, then discard it.
	for _, tc := range []struct {
		name   string
		want   error
		change func(*sqlTx)
	}{
		{"incomplete-definition-checkpoint", ErrRecordJournalCoverage, func(tx *sqlTx) {
			if _, err := tx.ExecContext(ctx, "UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=? AND field='workflowDefinitions'", ws); err != nil {
				t.Fatal(err)
			}
		}},
		{"no-predecessor", nil, func(tx *sqlTx) {
			put(tx, "workflowRuns", later.ID, run(400))
			put(tx, "workflowRuns", run(0).ID, run(0))
		}},
		{"multiple-actions", ErrBoundedMetadataCoverage, func(tx *sqlTx) {
			mixed := current
			mixed.Actions = append(mixed.Actions, domain.WorkflowAction{Type: "createIssue"})
			put(tx, "workflowDefinitions", id, mixed)
		}},
		{"earlier-logical-duplicate", ErrBoundedMetadataCoverage, func(tx *sqlTx) {
			put(tx, "workflowDefinitions", "ci-flow-0", current)
		}},
		{"aliased-id", ErrBoundedMetadataCoverage, func(tx *sqlTx) {
			put(tx, "workflowDefinitions", "ci-flow-0", json.RawMessage(`{"id":"ci-flow-1","ID":"ci-flow-0"}`))
		}},
		{"mismatched-run-id", ErrBoundedMetadataCoverage, func(tx *sqlTx) {
			put(tx, "workflowRuns", later.ID, run(42))
		}},
		{"ambiguous-definition-order", ErrBoundedMetadataCoverage, func(tx *sqlTx) {
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=0 WHERE workspace_key=? AND field='workflowDefinitions'", ws); err != nil {
				t.Fatal(err)
			}
		}},
		{"oversized-output", ErrMetadataPageBudget, func(tx *sqlTx) {
			large := later
			large.Output = map[string]string{"result": strings.Repeat("x", metadataRecordChunkBytes)}
			put(tx, "workflowRuns", later.ID, large)
		}},
	} {
		t.Log(tc.name)
		func() {
			tx := begin(view.recordTxOptions())
			defer tx.Rollback()
			tc.change(tx)
			var verify func(*workflowNotifyInputs)
			if tc.want == nil {
				verify = func(got *workflowNotifyInputs) {
					if got.hasPrior {
						t.Fatal("unexpected predecessor")
					}
				}
			}
			read(ctx, tx, item, tc.want, verify)
		}()
	}
	if view.MetadataWorkUsedForTesting() != work {
		t.Fatal("unreleased input work")
	}
}
