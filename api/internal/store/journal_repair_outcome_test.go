package store

import "testing"

// A request can repair the journal before its own write. That commit says
// nothing about whether the request wrote.
func TestJournalRepairIsNotTheRequestsWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	workspace := f.data.Workspace.URLKey
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('interrupted',?,'teams',?,'workspace_metadata_records')`,
		workspace, f.data.Teams[0].ID); err != nil {
		t.Fatal(err)
	}
	ctx := WithToolWriteOutcome(t.Context())
	if err := f.repairRecordJournalWorkspace(ctx, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=? AND tx_id='interrupted'`, workspace).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows left: %v", left, err)
	}
	if WriteMayHaveCommitted(ctx) {
		t.Error("the repair counts as the request's own write")
	}
}
