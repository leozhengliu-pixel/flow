package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

func TestSearchJournalBaseline(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	m := DatabaseMaintenance{store: f.SQLiteStore}
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	issues := issueSearchProjectionIssues(f.data, 1)
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	// Ensure both pages of the canonical key walk are checked.
	for i := 0; i < 65; i++ {
		key := fmt.Sprintf("project-%03d", i)
		putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "Kestrel 中文"})
	}
	f.db.SetMaxOpenConns(1)
	cursor := issueSearchCursor(t, f)
	revision, issueRevision := searchIndexRevision(t, f), issueSearchRevision(t, f)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func(run context.Context, reason string, want error) {
		t.Helper()
		if err := m.CertifySearchJournalBaseline(run, workspace, id); !errors.Is(err, want) {
			t.Fatalf("%s got %v want %v", reason, err, want)
		}
		var n int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM search_journal_checkpoints WHERE workspace_id=?`, id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("published failed %s baseline count=%d err=%v", reason, n, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	refuse(cancelled, "cancelled", context.Canceled)
	refuse(ctx, "synchronous", errSearchJournalRebuild)
	issue := readSearchCopyFixture(t, f, "issues", issues[0].ID)
	issue.install(t, f, "issues", issues[0].ID)
	rows, err := f.db.QueryContext(ctx, `SELECT field,record_key FROM metadata_search_documents WHERE workspace_key=?`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var keys []RecordKey
	for rows.Next() {
		var key RecordKey
		if err := rows.Scan(&key.Kind, &key.ID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		readSearchCopyFixture(t, f, key.Kind, key.ID).install(t, f, key.Kind, key.ID)
	}
	const last = "project-064"
	good := readSearchCopyFixture(t, f, "projects", last)
	bad := good
	bad.text = "bad text with correct version"
	bad.install(t, f, "projects", last)
	refuse(ctx, "corrupt second page", errSearchJournalRebuild)
	checkMetadataSearchCopy(t, f, "projects", last, bad)
	good.install(t, f, "projects", last)
	exec(`INSERT INTO metadata_search_documents(workspace_key,field,record_key,content,source_version,source_generation)
		VALUES(?,'projects','orphan',?,?,?)`, workspace, good.text, good.version, good.generation)
	refuse(ctx, "orphan", errSearchJournalRebuild)
	exec(`DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, last)
	refuse(ctx, "missing plus orphan", errSearchJournalRebuild)
	exec(`UPDATE metadata_search_documents SET record_key=? WHERE workspace_key=? AND field='projects' AND record_key='orphan'`, last, workspace)
	if err := m.CertifySearchJournalBaseline(ctx, workspace, id); err != nil {
		t.Fatal(err)
	}
	first := storedSearchJournalCheckpoint(t, f)
	if first.searchJournalCursor != cursor || first.fence == "" || first.rules != f.searchJournalRules() {
		t.Fatal("invalid certificate")
	}
	if err := m.CertifySearchJournalBaseline(ctx, workspace, id); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatal("existing checkpoint replaced", err)
	}
	if storedSearchJournalCheckpoint(t, f) != first || searchIndexRevision(t, f) != revision || issueSearchRevision(t, f) != issueRevision {
		t.Fatal("certification changed a copy revision or replaced an active checkpoint")
	}
	// A legacy writer creates a new unowned copy after verification. A
	// maintenance certificate does not authorize the consumer to adopt it.
	putSearchFixture(t, f, "projects", "late", domain.Project{ID: "late", Name: "Late"})
	if ok, err := f.consumeSearchJournal(ctx, first); ok || !errors.Is(err, errSearchJournalRebuild) {
		t.Fatalf("late synchronous insert advanced=%t err=%v", ok, err)
	}
	if storedSearchJournalCheckpoint(t, f) != first {
		t.Fatal("failed handoff moved the checkpoint")
	}
}
