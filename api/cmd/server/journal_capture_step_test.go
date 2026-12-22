package main

import (
	"testing"

	"flow/api/internal/store"
)

// Measure only the record under test. A migration from triggers to application
// capture can advance a record twice for one committed mutation.
func checkMySQLCaptureStep(t *testing.T, repo *store.SQLiteStore, workspace, field, id string) func() {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		return func() {}
	}
	status, err := repo.RecordJournalCaptureStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	db := (&scaleDatabase{config: config}).sqlDB(t)
	t.Cleanup(func() { _ = db.Close() })
	read := func() int64 {
		t.Helper()
		var version int64
		if err := db.QueryRowContext(t.Context(), "SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0", workspace, field, id).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	before := read()
	return func() {
		t.Helper()
		step := read() - before
		t.Logf("record step field=%s capture=%s triggers=%t delta=%d", field, status.Capture, status.TriggersRecorded, step)
		if step != 1 && !(step == 2 && status.Capture == store.RecordJournalCaptureApplication && status.TriggersRecorded) {
			t.Errorf("unexpected %s version increment %d", field, step)
		}
	}
}
