package store

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// A release writing outside the record journal can delete canonical metadata
// rows and leave the last journaled version live with a durable dirty key
// (#332). Journal repair used to fail the whole workspace with
// "journal summary ...: sql: no rows in result set", so metadata preparation
// never became ready. The canonical table is authoritative: repair records
// the deletion, retires the catalog entry and drains the key, and the other
// keys of the same batch still repair normally.
func TestJournalRepairRetiresRecordDeletedByOldWriter(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	type record struct{ field, id string }
	// The deleted key's oversized name makes its catalog row an omission,
	// so retiring it must lower the collection's count. Issue suggestions
	// drain consecutive keys through the batched flush.
	retired := map[record]map[string]any{
		{"apiKeys", "old-writer-deleted-key"}:                       {"name": strings.Repeat("n", metadataSummaryMaxBytes+1), "secretHash": "hash-a", "teamIds": []string{"team-a"}},
		{"oauthAuthorizations", "old-writer-deleted-authorization"}: {"userId": "user-a", "teamIds": []string{"team-a"}},
		{"issueSuggestions", "old-writer-deleted-suggestion"}:       {"issueId": "issue-a", "type": "duplicate"},
	}
	kept := map[record]map[string]any{
		{"apiKeys", "old-writer-kept-key"}:                 {"name": "Kept", "secretHash": "hash-b"},
		{"issueSuggestions", "old-writer-kept-suggestion"}: {"issueId": "issue-b", "type": "related"},
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, records := range []map[record]map[string]any{retired, kept} {
		for r, value := range records {
			value["id"] = r.id
			journalScalePut(t, tx, workspace, r.field, r.id, value)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	fields := []string{"apiKeys", "oauthAuthorizations", "issueSuggestions"}
	omissions := func(field string) (stored, counted int64) {
		t.Helper()
		if err := f.db.QueryRowContext(ctx, `SELECT omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field=?`, workspace, field).Scan(&stored); err != nil {
			t.Fatalf("collection %s: %v", field, err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field=? AND omitted<>0`, workspace, field).Scan(&counted); err != nil {
			t.Fatal(err)
		}
		return stored, counted
	}
	audit := func(stage string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := f.validateResidentBackfill(ctx, tx, workspace); err != nil {
			t.Fatalf("%s: admission audit: %v", stage, err)
		}
		if err := validateResidentCollections(ctx, tx, workspace); err != nil {
			t.Fatalf("%s: collection audit: %v", stage, err)
		}
	}
	audit("journaled writes")
	if stored, counted := omissions("apiKeys"); stored != 1 || counted != 1 {
		t.Fatalf("apiKeys omissions before the old writer: stored %d, catalog %d, want 1", stored, counted)
	}
	versions := map[record]int64{}
	for r := range retired {
		var version int64
		var relations int
		if err := f.db.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0`, workspace, r.field, r.id).Scan(&version); err != nil {
			t.Fatalf("journaled version %s/%s: %v", r.field, r.id, err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_catalog_relations WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id).Scan(&relations); err != nil || relations == 0 {
			t.Fatalf("catalog relations %s/%s before the old writer: %d, %v", r.field, r.id, relations, err)
		}
		versions[r] = version
	}

	// The old release bypasses the journal: canonical rows change, the last
	// journaled versions of the deleted records stay live, and only durable
	// dirty keys under its own token remain.
	raw := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.DB.ExecContext(ctx, rewriteSQL(query, f.dialect), textArgs(f.dialect, args)...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	for r := range retired {
		raw(`DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id)
	}
	keptRaw := map[record][]byte{}
	for r, value := range kept {
		value["name"] = "Renamed by the old writer"
		if keptRaw[r], err = json.Marshal(value); err != nil {
			t.Fatal(err)
		}
		raw(`UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, keptRaw[r], workspace, r.field, r.id)
	}
	for r := range retired {
		raw(`UPDATE record_versions SET version=?,deleted=0 WHERE workspace_key=? AND field=? AND record_key=?`, versions[r], workspace, r.field, r.id)
	}
	raw(`DELETE FROM record_journal_dirty WHERE workspace_key=?`, workspace)
	for _, records := range []map[record]map[string]any{retired, kept} {
		for r := range records {
			raw(`INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('old-writer-332',?,?,?,'workspace_metadata_records')`, workspace, r.field, r.id)
		}
	}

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
	var dirty int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?`, workspace).Scan(&dirty); err != nil || dirty != 0 {
		t.Fatalf("dirty keys after repair: %d, %v", dirty, err)
	}
	for r := range retired {
		version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{r.field, r.id})
		if err != nil || !deleted || version != strconv.FormatInt(versions[r]+1, 10) {
			t.Fatalf("version of %s/%s after repair: %s deleted=%t (%v), want %d deleted", r.field, r.id, version, deleted, err, versions[r]+1)
		}
		var catalog, relations int
		if err := f.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?),
			(SELECT COUNT(*) FROM metadata_catalog_relations WHERE workspace_key=? AND field=? AND record_key=?)`,
			workspace, r.field, r.id, workspace, r.field, r.id).Scan(&catalog, &relations); err != nil {
			t.Fatal(err)
		}
		if catalog != 0 || relations != 0 {
			t.Fatalf("%s/%s still catalogued after repair: %d rows, %d relations", r.field, r.id, catalog, relations)
		}
	}
	for r := range kept {
		var catalogVersion string
		if err := f.db.QueryRowContext(ctx, `SELECT version FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`, workspace, r.field, r.id).Scan(&catalogVersion); err != nil {
			t.Fatalf("%s/%s catalog row: %v", r.field, r.id, err)
		}
		if catalogVersion != metadataFingerprint(keptRaw[r]) {
			t.Fatalf("%s/%s catalog version %s, want the old writer's update %s", r.field, r.id, catalogVersion, metadataFingerprint(keptRaw[r]))
		}
		if version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{r.field, r.id}); err != nil || version == "" || deleted {
			t.Fatalf("%s/%s version after repair: %q deleted=%t (%v)", r.field, r.id, version, deleted, err)
		}
	}
	for _, field := range fields {
		if stored, counted := omissions(field); stored != counted {
			t.Fatalf("%s omissions after repair: stored %d, catalog %d", field, stored, counted)
		}
	}
	audit("repair")
}
