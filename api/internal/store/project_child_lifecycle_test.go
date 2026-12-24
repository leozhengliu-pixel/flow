package store

import (
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectChildLifecycleTeamDeletion(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const shared = "shared-parent"
	now := time.Now().UTC()
	issue := domain.Issue{ID: shared, Identifier: "DEL-1", Title: "owned", Team: domain.Team{ID: "deleted-team"}, Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	if err := f.writeIssueRecord(ctx, tx, workspace, issue); err != nil {
		t.Fatal(err)
	}
	// A project and its issue namesake can also have identical child IDs.
	for _, kind := range []string{"comment", "project_comment", "project_revision", "project_progress", "import_input", "migration_input"} {
		if err := writeContentRecord(ctx, tx, workspace, kind, shared, map[string]string{"id": "child"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, parent := range []string{shared, "other"} {
		activity := domain.ActivityEvent{ID: "event-" + parent, CreatedAt: now, Metadata: domain.ActivityMetadata{"cycle": "cycle"}}
		if err := writeContentRecord(ctx, tx, workspace, "activity", parent, activity); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []domain.Notification{
		{ID: "issue-notice", IssueID: shared, SourceID: "child", SourceType: "comment"},
		{ID: "project-notice", ProjectID: shared, SourceID: shared, SourceType: "project"},
	} {
		if err := writeContentRecord(ctx, tx, workspace, "notification", shared, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after := scaleHead(t, f)
	tx, err = f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	ids, deltas, err := readTeamIssueDeletion(ctx, tx, &streamedWork{owner: owner}, workspace, issue.Team.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := deleteTeamOwnedIssueRecords(ctx, tx, workspace, issue.Team.ID, ids, deltas); err != nil || n != 1 {
		t.Fatalf("team removal: issues=%d err=%v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := f.ReadCommittedChanges(ctx, f.data.Workspace.ID, after, 10, 64<<10)
	if err != nil || page.ResyncRequired || len(page.Transactions) != 1 {
		t.Fatalf("team deletion journal: transactions=%d resync=%t err=%v", len(page.Transactions), page.ResyncRequired, err)
	}
	changed := map[RecordKey]RecordDelta{}
	for _, delta := range page.Transactions[0].Records {
		changed[delta.Key] = delta
	}
	for _, row := range []struct {
		kind, field, id string
		removed         bool
	}{
		{"comment", "comments", "child", true},
		{"activity", "activities", "event-" + shared, true},
		{issueFieldHistoryKind, issueFieldHistoryKind, shared, true},
		{"notification", "notifications", "issue-notice", true},
		{"notification", "notifications", "project-notice", false},
		{"project_comment", "project_comment", "child", false},
		{"project_revision", "project_revision", "child", false},
		{"project_progress", "project_progress", "child", false},
		{"import_input", "import_input", "child", false},
		{"migration_input", "migration_input", "child", false},
	} {
		var count int
		err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, row.kind, shared, row.id).Scan(&count)
		if err != nil || (count == 0) != row.removed {
			t.Errorf("%s/%s physical count=%d err=%v", row.kind, row.id, count, err)
		}
		pair, _ := json.Marshal([2]string{shared, row.id})
		key := RecordKey{row.field, string(pair)}
		version, deleted, err := f.RecordVersion(ctx, workspace, key)
		delta, found := changed[key]
		wantVersion := "1"
		if row.removed {
			wantVersion = "2"
		}
		if err != nil || deleted != row.removed || version != wantVersion || found != row.removed || found && (!delta.Deleted || delta.Version != version) {
			t.Errorf("%v deleted=%t version=%q journal=%t delta=%v err=%v", key, deleted, version, found, delta, err)
		}
	}
	for parent, want := range map[string]int{shared: 0, "other": 1} {
		var count int
		err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_activity_cycles WHERE workspace_key=? AND activity_id=? AND cycle_id=?`, workspace, "event-"+parent, "cycle").Scan(&count)
		if err != nil || count != want {
			t.Errorf("cycle references for %s: count=%d err=%v", parent, count, err)
		}
	}
}

func TestProjectChildLifecycleActivation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.beginRecordJournal(ctx); err != nil {
		t.Fatal(err)
	}
	tx.journalRepair = true
	for _, field := range []string{"project_comment", "project_revision", "project_progress", "import_input", "migration_input", issueFieldHistoryKind, "projects"} {
		key := `["missing-parent","missing-child"]`
		source := "workspace_content_records"
		if field == "projects" {
			key, source = "missing-parent", "workspace_metadata_records"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,?,?,7,0)`, workspace, field, key); err != nil {
			t.Fatal(err)
		}
		// Start directly at this field to avoid relying on the fixture's
		// metadata volume fitting in a single repair batch.
		if err := tx.repairRecordJournalActivation(ctx, workspace, field, ""); err != nil {
			t.Fatal(err)
		}
		var got string
		var deleted, version int
		err := tx.QueryRowContext(ctx, `SELECT d.source,v.deleted,v.version FROM record_journal_dirty d
			JOIN record_versions v ON v.workspace_key=d.workspace_key AND v.field=d.field AND v.record_key=d.record_key
			WHERE d.tx_id=? AND d.workspace_key=? AND d.field=? AND d.record_key=?`, tx.journalToken, workspace, field, key).Scan(&got, &deleted, &version)
		if err != nil || got != source || deleted != 1 || version != 8 {
			t.Errorf("%s source=%q deleted=%d version=%d err=%v", field, got, deleted, version, err)
		}
	}
}
