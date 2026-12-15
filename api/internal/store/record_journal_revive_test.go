package store

import (
	"strconv"
	"strings"
	"testing"
)

// The mirror of #332: a release writing outside the record journal can
// re-create a record after a journaled delete, so a dirty key's canonical row
// exists while its version is a tombstone. Journal repair used to retire the
// catalog row of that live record. The canonical table is authoritative:
// repair revives the version (version+1, deleted=0), catalogues the record and
// drains the key, through both the single-key and the batched flush.
func TestJournalRepairRevivesRecordRecreatedByOldWriter(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	type record struct{ field, id string }
	revived := map[record]map[string]any{
		{"apiKeys", "old-writer-recreated-key"}:                 {"name": "Re-created", "secretHash": "hash-a", "teamIds": []string{"team-a"}},
		{"issueSuggestions", "old-writer-recreated-suggestion"}: {"issueId": "issue-a", "type": "duplicate"},
	}
	kept := map[record]map[string]any{
		{"issueSuggestions", "old-writer-recreated-suggestion-2"}: {"issueId": "issue-b", "type": "related"},
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, records := range []map[record]map[string]any{revived, kept} {
		for r, value := range records {
			value["id"] = r.id
			journalScalePut(t, tx, workspace, r.field, r.id, value)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	raw := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.DB.ExecContext(ctx, rewriteSQL(query, f.dialect), textArgs(f.dialect, args)...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// A journaled delete left a tombstone and retired the catalog row; the
	// old release then wrote the record again without the journal.
	tombstones := map[record]int64{}
	for r := range revived {
		raw(`UPDATE record_versions SET version=version+1,deleted=1 WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id)
		for _, table := range []string{"metadata_catalog_relations", "metadata_catalog"} {
			raw(`DELETE FROM `+table+` WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id)
		}
		var version int64
		if err := f.db.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=1`, workspace, r.field, r.id).Scan(&version); err != nil {
			t.Fatal(err)
		}
		tombstones[r] = version
	}
	keptVersions := map[record]string{}
	for r := range kept {
		version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{r.field, r.id})
		if err != nil || deleted || version == "" {
			t.Fatalf("%s/%s journaled version: %q deleted=%t (%v)", r.field, r.id, version, deleted, err)
		}
		keptVersions[r] = version
	}
	raw(`DELETE FROM record_journal_dirty WHERE workspace_key=?`, workspace)
	for _, records := range []map[record]map[string]any{revived, kept} {
		for r := range records {
			raw(`INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('old-writer-333',?,?,?,'workspace_metadata_records')`, workspace, r.field, r.id)
		}
	}
	head := scaleHeadOf(t, f.SQLiteStore, f.data.Workspace.ID)

	batched := 0
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "COALESCE(c.omitted,0),LENGTH(") {
			batched++
		}
	})
	report, err := f.RepairRecordJournalPass(observed)
	if err != nil {
		t.Fatal(err)
	}
	if batched == 0 {
		t.Fatal("issue suggestions did not drain through the batched flush")
	}
	for _, gap := range report.Incomplete {
		if gap.Workspace == workspace {
			t.Fatalf("journal repair left the workspace incomplete: %s", gap.Error)
		}
	}
	if err := checkRecordJournalCoverage(ctx, f.db, workspace); err != nil {
		t.Fatalf("journal coverage after repair: %v", err)
	}
	if after := scaleHeadOf(t, f.SQLiteStore, f.data.Workspace.ID); after == head {
		t.Fatalf("repair published no journal change (head %s)", head)
	}
	for r := range revived {
		version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{r.field, r.id})
		if err != nil || deleted || version != strconv.FormatInt(tombstones[r]+1, 10) {
			t.Fatalf("version of %s/%s after repair: %s deleted=%t (%v), want %d live", r.field, r.id, version, deleted, err, tombstones[r]+1)
		}
		var catalog int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id).Scan(&catalog); err != nil || catalog != 1 {
			t.Fatalf("%s/%s catalog rows after repair: %d, %v", r.field, r.id, catalog, err)
		}
	}
	for r := range kept {
		if version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{r.field, r.id}); err != nil || version != keptVersions[r] || deleted {
			t.Fatalf("%s/%s version after repair: %q deleted=%t (%v), want unchanged %s", r.field, r.id, version, deleted, err, keptVersions[r])
		}
	}
	audit, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Rollback()
	if err := f.validateResidentBackfill(ctx, audit, workspace); err != nil {
		t.Fatalf("admission audit after repair: %v", err)
	}
}
