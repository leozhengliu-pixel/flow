package store

import (
	"context"
	"testing"
	"time"
)

func selectedFixtureStore(t *testing.T) *SQLiteStore {
	t.Helper()
	config := preparationDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	repo := openPreparationDatabase(t, config)
	t.Cleanup(func() { repo.Close() })
	return repo
}

// A version-0 row whose JSON has no id, or another id, is rewritten in place:
// keyed on the JSON id, the rewrite added a second row and left the original at
// version 0, so the migration selected it forever and the store never opened.
func TestContentIndexMigrationRewritesRowsUnderTheirStoredKey(t *testing.T) {
	repo := selectedFixtureStore(t)
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339Nano)
	rows := map[string]string{
		"no-json-id":    `{"body":"legacy"}`,
		"other-json-id": `{"id":"somewhere-else","body":"hand written"}`,
		"same-json-id":  `{"id":"same-json-id","body":"ordinary"}`,
	}
	for id, data := range rows {
		if _, err := repo.db.ExecContext(t.Context(), `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,?,?,?,?,?)`, accessWorkspace, "comment", "migration-issue", id, stamp, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	// Legacy delivery keys survive the index rebuild. History keeps the
	// same resource order as the full workspace reader.
	for _, row := range []struct{ resource, id, recipient string }{
		{"", "z", "reader"}, {"legacy", "a", "reader"}, {"", "b", "other"},
	} {
		raw := []byte(`{"id":"` + row.id + `","recipientId":"` + row.recipient + `"}`)
		if _, err := repo.db.ExecContext(t.Context(), `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,?,?,?,?,?)`, accessWorkspace, "delivery", row.resource, row.id, stamp, raw); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := repo.migrateContentIndexes(ctx); err != nil {
		t.Fatalf("migration did not finish: %v", err)
	}
	history, err := repo.DeliveryHistory(ctx, accessWorkspace, "reader")
	if err != nil || len(history) != 2 || history[0].ID != "z" || history[1].ID != "a" {
		t.Fatalf("migrated recipient history = %v, %v", history, err)
	}
	result, err := repo.db.QueryContext(t.Context(), `SELECT id,record_version FROM workspace_content_records WHERE workspace_key=? AND resource_id=? ORDER BY id`, accessWorkspace, "migration-issue")
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	seen := map[string]int{}
	for result.Next() {
		var id string
		var version int
		if err := result.Scan(&id, &version); err != nil {
			t.Fatal(err)
		}
		seen[id] = version
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(rows) {
		t.Fatalf("rows after migration = %v, want exactly %d rewritten in place", seen, len(rows))
	}
	for id := range rows {
		if seen[id] != 1 {
			t.Fatalf("row %s has record_version %d after migration, want 1 (%v)", id, seen[id], seen)
		}
	}
}
