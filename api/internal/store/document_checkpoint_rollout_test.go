package store

import (
	"strings"
	"testing"
)

func TestScaleDocumentCheckpointRollout(t *testing.T) {
	config := preparationDatabase(t)
	config.SearchIndexMaxChars = 1000
	ctx := t.Context()
	open := func(config DatabaseConfig, available bool) *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		if got := repo.DocumentCheckpointsAvailable(); got != available {
			t.Fatalf("checkpoint availability on %s = %t, want %t", config.Driver, got, available)
		}
		return repo
	}
	closeStore := func(repo *SQLiteStore) {
		t.Helper()
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
	checkPacking := func(repo *SQLiteStore, want bool) {
		t.Helper()
		tx, err := repo.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		raw := []byte(`{"content":"` + strings.Repeat("a", packedDocumentMin) + `"}`)
		stored, err := offloadRecord(ctx, tx, "rollout-test", "documents", raw)
		if got := isPackedDocumentRecord("documents", stored); err != nil || got != want {
			t.Fatalf("document packing on %s = %t, want %t, error=%v", config.Driver, got, want, err)
		}
	}
	closeStore(open(config, config.Driver != "sqlite"))
	config.DocumentCheckpoints = new(false)
	off := open(config, false)
	if off.DocumentCheckpointRecoveryEnabled() {
		t.Fatal("explicit false enabled recovery with no receipts to drain")
	}
	closeStore(off)
	config.DocumentCheckpoints = new(true)
	previous := open(config, true)
	// Simulate the schema left by the checkpoint-capable release before 39.
	if _, err := previous.db.ExecContext(ctx, `DROP TABLE document_checkpoint_rollout`); err != nil {
		t.Fatal(err)
	}
	if _, err := previous.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, documentCheckpointRolloutSchemaVersion); err != nil {
		t.Fatal(err)
	}
	closeStore(previous)
	upgraded := open(config, false)
	checkPacking(upgraded, true)
	closeStore(upgraded)
	defaults := config
	defaults.DocumentCheckpoints = nil
	waitingDefault := open(defaults, false)
	checkPacking(waitingDefault, false)
	closeStore(waitingDefault)

	// Unpack clears the fleet confirmation, even when the database is
	// already free of packed rows. A subsequent upgrade must wait again.
	disabled := config
	disabled.DocumentCheckpoints = new(false)
	if _, err := UnpackDocuments(ctx, disabled, false, nil); err != nil {
		t.Fatal(err)
	}
	waiting := open(config, false)
	if !waiting.DocumentCheckpointRecoveryEnabled() {
		t.Fatal("waiting writer must already support receipts from newly confirmed peers")
	}
	if waiting.db.canPackDocumentRecord() || waiting.db.canPackFullDocument() {
		t.Fatal("unpack must disable packing until rollout confirmation")
	}
	if err := ConfirmDocumentCheckpointRollout(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := waiting.RefreshDocumentCheckpointRollout(ctx); err != nil {
		t.Fatal(err)
	}
	if !waiting.DocumentCheckpointsAvailable() {
		t.Fatal("running writer did not observe rollout confirmation")
	}
	closeStore(waiting)
	closeStore(open(config, true))
	closeStore(open(disabled, false))
}
