package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// MySQL VARCHAR names can be equal under SQL comparison but distinct in
// the installed image. Compare with actual recovery's byte predicate. All
// malformed imports below are transaction-local and discarded.
func TestWorkflowScheduledNotifyMySQLAliases(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("requires MySQL")
	}
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	const id = "workflow_alias_reminder"
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	user := f.data.Viewer
	def := domain.WorkflowDefinition{ID: id, Name: "reminder", Enabled: true, CreatorID: user.ID, Trigger: "schedule",
		Schedule: "* * * * *", NextRunAt: &now, MaxAttempts: 3, Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}}}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_alias", "", nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, def)
		data.WorkflowRuns = []domain.WorkflowRun{{ID: "workflow_run_seed", WorkflowID: id, Attempt: 1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	var columns, primary string
	err := view.db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(CONCAT(column_name,' ',column_type,' ',COALESCE(collation_name,'binary')) ORDER BY ordinal_position),
		(SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='workspace_metadata_records' AND index_name='PRIMARY')
		FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='workspace_metadata_records' AND column_name IN ('workspace_key','field','record_key')`).Scan(&columns, &primary)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("workspace_metadata_records columns=%s primary=%s", columns, primary)
	if primary != "workspace_key,field,record_key" {
		t.Fatal("unexpected canonical key")
	}
	var aliases int
	if err := view.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='Users' AND record_key=?", ws, user.ID).Scan(&aliases); err != nil {
		t.Fatal(err)
	}
	if aliases == 0 {
		t.Skip("canonical field collation distinguishes Users and users")
	}
	item := WorkflowScheduleItem{WorkflowID: id, Trigger: "schedule"}
	begin := func(t *testing.T) *smallRecordAttempt {
		t.Helper()
		tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		work := &ResourceRead{store: view}
		t.Cleanup(work.Close)
		return newSmallRecordAttempt(view, tx, work, ws, copyStamp{workspaceID: f.data.Workspace.ID}, nil)
	}
	recovery := metadataLogicalRecovery{store: view, workspace: ws}
	where, _, _, _, _ := recovery.canonicalColumns()
	visible := func(t *testing.T, a *smallRecordAttempt, field, key string) bool {
		t.Helper()
		var n int
		if err := a.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE "+where+" AND record_key=?", append(recovery.canonicalArgs(field), key)...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n != 0
	}
	t.Run("recipient", func(t *testing.T) {
		a := begin(t)
		in, err := a.readScheduledNotifyInputs(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.readRecipient(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET field=? WHERE workspace_key=? AND field=? AND record_key=?", "Users", ws, "users", user.ID); err != nil {
			t.Fatal(err)
		}
		if visible(t, a, "users", user.ID) || !visible(t, a, "Users", user.ID) {
			t.Fatal("expected the recipient only in Users")
		}
		r, err := in.readRecipient(ctx, a)
		if r != nil || !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("accepted recipient missing from recovery=%t err=%v", r != nil, err)
		}
	})
	for _, field := range []string{"workflowDefinitions", "workflowRuns"} {
		t.Run(field, func(t *testing.T) {
			a := begin(t)
			if _, err := a.readScheduledNotifyInputs(ctx, item); err != nil {
				t.Fatal(err)
			}
			alias := "W" + field[1:]
			key, order := "workflow_run_alias", 100
			var body any = domain.WorkflowRun{ID: key, WorkflowID: id, Attempt: 71}
			if field == "workflowDefinitions" {
				other := def
				key, order = "workflow_alias_other", -1
				other.ID = key
				body = other
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`, ws, alias, key, order, raw); err != nil {
				t.Fatal(err)
			}
			if visible(t, a, field, key) || !visible(t, a, alias, key) {
				t.Fatal("expected only an alias in the physical table")
			}
			got, err := a.readScheduledNotifyInputs(ctx, item)
			if got != nil {
				t.Fatalf("alias entered callback input definitions=%d history=%d attempt=%d", len(got.definitions), len(got.history.rows), got.lastAttempt)
			}
			if !errors.Is(err, ErrRecordJournalCoverage) && !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Fatalf("unexpected alias error %v", err)
			}
		})
	}
	t.Run("account", func(t *testing.T) {
		a := begin(t)
		r := workflowNotifyRecipient{workspaceID: f.data.Workspace.ID, id: user.ID}
		if err := r.active(ctx, a, ""); err != nil {
			t.Fatal(err)
		}
		alias := strings.ToUpper(user.ID)
		if alias == user.ID {
			t.Fatal("fixture needs different account spellings")
		}
		if _, err := a.tx.ExecContext(ctx, "UPDATE workspace_memberships SET user_id=? WHERE workspace_id=? AND user_id=?", alias, r.workspaceID, user.ID); err != nil {
			t.Fatal(err)
		}
		r.id = alias
		if err := r.active(ctx, a, a.shareLock); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("accepted account under a different spelling err=%v", err)
		}
	})
}
