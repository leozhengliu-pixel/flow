package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

func TestStartupMigratesHistoricalCycleAndPreferencesOnce(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	const cycleID = "sw17-startup-source-cycle"
	ctx := t.Context()
	seed := WithColdWork(ctx, "startup source fixture")
	if err := f.MutateWorkspace(seed, workspace, "test.sw17.startup_source", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = []domain.Cycle{{ID: cycleID, TeamID: data.Teams[0].ID, Capacity: 9}}
		data.CycleSettings[data.Teams[0].ID] = domain.CycleSettings{Capacity: 4}
		delete(data.UserSettings, data.Viewer.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readCycle := func() ([]byte, domain.Cycle) {
		t.Helper()
		var raw []byte
		var cycle domain.Cycle
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='cycles' AND record_key=?`, workspace, cycleID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &cycle); err != nil {
			t.Fatal(err)
		}
		return raw, cycle
	}
	counts := func() (events, preferences int) {
		t.Helper()
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='user_settings.comment_actions_migrated'`, workspaceID).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, workspace, f.data.Viewer.ID).Scan(&preferences); err != nil {
			t.Fatal(err)
		}
		return events, preferences
	}
	if _, cycle := readCycle(); cycle.Resources != nil || cycle.Insight != nil || cycle.CapacityOverride != nil {
		t.Fatal("stored cycle did not retain the historical layout")
	}
	events, preferences := counts()
	if preferences != 0 {
		t.Fatal("historical fixture contains a comment action preference")
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (?,?)`, cycleCapacityOverrideMigrationVersion, commentActionsMigrationVersion); err != nil {
		t.Fatal(err)
	}
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabaseContext(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		if !repo.RecordJournalReady() {
			t.Fatal("startup returned before the journal was ready")
		}
		return repo
	}
	upgraded := open()
	committed, cycle := readCycle()
	if cycle.CapacityOverride == nil || *cycle.CapacityOverride != 9 || cycle.Capacity != 9 || cycle.Resources == nil || cycle.Insight == nil {
		t.Fatalf("upgraded cycle lost its typed capacity or normalized collections: %+v", cycle)
	}
	if got, rows := counts(); got != events+1 || rows != 0 {
		t.Fatalf("migration events = %d, stored preferences = %d", got-events, rows)
	}
	head := scaleHeadOf(t, upgraded, workspaceID)
	reopened := open()
	if raw, _ := readCycle(); !bytes.Equal(raw, committed) || scaleHeadOf(t, reopened, workspaceID) != head || reopened.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("reopening repeated migration work or changed stored data")
	}
	if got, rows := counts(); got != events+1 || rows != 0 {
		t.Fatalf("reopen changed migration events or preferences: events=%d rows=%d", got-events, rows)
	}
}
