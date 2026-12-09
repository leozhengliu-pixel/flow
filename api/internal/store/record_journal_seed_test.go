package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestRecordJournalSeedResumesPrimaryKeyPage(t *testing.T) {
	config := preparationDatabase(t)
	if normalizeDatabaseDriver(config.Driver) == "sqlite" {
		t.Skip("external databases use a primary key cursor")
	}
	rolloutEnv(t)
	repo := openPreparationDatabase(t, config)
	defer func() { _ = repo.Close() }()
	workspace := rolloutWorkspaces(t, repo, 1)[0]
	ctx := t.Context()
	var workspaceID string
	if err := repo.db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	contentKey := func(i int) (string, string) {
		return fmt.Sprintf("parent-%04d&\u2028", i/3), []string{"A<", "b\"", "c\\"}[i%3]
	}
	const contentCount = journalSeedPage + 3
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range contentCount {
		parent, id := contentKey(i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,record_version) VALUES(?,'comment',?,?,'',?,1)`, workspace, parent, id, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	seedJournalVersionWalk(t, repo, workspace)
	// Simulate a stop after adding the column but before recording the migration.
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, recordJournalSeedCursorVersion); err != nil {
		t.Fatal(err)
	}
	if err := repo.ensureRecordJournal(ctx); err != nil {
		t.Fatal(err)
	}
	if applied, err := repo.migrationApplied(ctx, recordJournalSeedCursorVersion); err != nil || !applied {
		t.Fatalf("journal seed cursor migration after retry: applied=%t, err=%v", applied, err)
	}
	checkpoint := func() string {
		t.Helper()
		var cursor string
		if err := repo.db.QueryRowContext(ctx, `SELECT seed_cursor FROM record_journal_coverage WHERE workspace_key=?`, workspace).Scan(&cursor); err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	repairPage := func() {
		t.Helper()
		if more, err := repo.RepairRecordJournal(ctx, workspaceID); err != nil || !more {
			t.Fatalf("repair page returned remaining=%t, err=%v", more, err)
		}
	}
	for range 3 { // Root, metadata and issues precede content.
		repairPage()
	}
	before := checkpoint()
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	repo.db.commitHooks.Store(&commitHooks{beforeCommit: func(*sqlTx) { cancel() }})
	if _, err := repo.RepairRecordJournal(interrupted, workspaceID); err == nil || !errors.Is(interrupted.Err(), context.Canceled) {
		t.Fatalf("canceled page returned %v", err)
	}
	repo.db.commitHooks.Store(nil)
	countVersions := func() int {
		t.Helper()
		var count int
		if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_versions WHERE workspace_key=? AND field='comments'`, workspace).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := checkpoint(); got != before || countVersions() != 0 {
		t.Fatalf("uncommitted page changed the checkpoint or versions: %s -> %s", before, got)
	}
	repairPage()
	committed := checkpoint()
	if committed == before || countVersions() != journalSeedPage {
		t.Fatalf("content page did not commit its versions and checkpoint: %s", committed)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = openDatabase(t.Context(), config, openDatabaseMaintenance)
	if err != nil {
		t.Fatal(err)
	}
	if got := checkpoint(); got != committed {
		t.Fatalf("reopening changed the committed checkpoint: %s -> %s", committed, got)
	}
	// Writes from a legacy connection ahead of the cursor already have
	// versions. The seed must keep both the edits and the deletion.
	parent, id := contentKey(contentCount - 2)
	for _, body := range []string{`{"body":"first"}`, `{"body":"second"}`} {
		if _, err := repo.db.DB.ExecContext(ctx, rewriteSQL(`UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, repo.dialect), []byte(body), workspace, parent, id); err != nil {
			t.Fatal(err)
		}
	}
	parent, id = contentKey(contentCount - 1)
	if _, err := repo.db.DB.ExecContext(ctx, rewriteSQL(`DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, repo.dialect), workspace, parent, id); err != nil {
		t.Fatal(err)
	}
	if err := repo.repairRecordJournalWorkspace(ctx, workspaceID); err != nil {
		t.Fatal(err)
	}
	type versionState struct {
		version int
		deleted bool
	}
	expected := make(map[string]versionState, contentCount)
	for i := range contentCount {
		parent, id := contentKey(i)
		key, err := json.Marshal([2]string{parent, id})
		if err != nil {
			t.Fatal(err)
		}
		state := versionState{version: 1, deleted: i == contentCount-1}
		if i == contentCount-2 {
			state.version = 2
		}
		expected[string(key)] = state
	}
	rows, err := repo.db.QueryContext(ctx, `SELECT record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field='comments'`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var version, deleted int
		if err := rows.Scan(&key, &version, &deleted); err != nil {
			t.Fatal(err)
		}
		if want, ok := expected[key]; !ok || version != want.version || (deleted != 0) != want.deleted {
			t.Fatalf("content key %s: version=%d deleted=%d", key, version, deleted)
		}
		delete(expected, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(expected) != 0 {
		t.Fatalf("repair omitted %d content keys", len(expected))
	}
	if pending, err := repo.recordJournalStartupPending(ctx); err != nil || pending {
		t.Fatalf("completed walk left repair markers: pending=%t, err=%v", pending, err)
	}
}

// A pre-journal workspace has canonical records without versions. Stage the
// first page of its one-time version walk without changing capture globally.
func seedJournalVersionWalk(t *testing.T, repo *SQLiteStore, workspace string) {
	t.Helper()
	for _, query := range []string{
		`DELETE FROM record_versions WHERE workspace_key=?`,
		`INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,` + fmt.Sprint(journalActivationSeed) + `,'','')`,
	} {
		if _, err := repo.db.ExecContext(t.Context(), query, workspace); err != nil {
			t.Fatal(err)
		}
	}
}
