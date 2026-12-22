package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Simulate a separately verified baseline. This deliberately does not run
// as part of opening the store or writing a search document.
func seedSearchJournalCheckpoint(t *testing.T, f scaleFixture) searchJournalCheckpoint {
	t.Helper()
	c := searchJournalCheckpoint{issueSearchCursor(t, f), f.searchJournalRules(), idgen.New("search_")}
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO search_journal_checkpoints(workspace_id,bound_key,generation,applied_seq,rules,fence)
		VALUES(?,?,?,?,?,?)`, c.workspaceID, c.workspace, c.generation, c.after, c.rules, c.fence)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func storedSearchJournalCheckpoint(t *testing.T, f scaleFixture) searchJournalCheckpoint {
	t.Helper()
	var c searchJournalCheckpoint
	err := f.db.QueryRowContext(t.Context(), `SELECT workspace_id,bound_key,generation,applied_seq,rules,fence FROM search_journal_checkpoints WHERE workspace_id=?`,
		f.data.Workspace.ID).Scan(&c.workspaceID, &c.workspace, &c.generation, &c.after, &c.rules, &c.fence)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func searchIndexRevision(t *testing.T, f scaleFixture) int64 {
	t.Helper()
	revision, err := f.cacheRevision(t.Context(), f.db, f.data.Workspace.URLKey, cacheKindSearchIndex)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

func checkMetadataSearchCopy(t *testing.T, f scaleFixture, field, id string, want searchCopyFixture) {
	t.Helper()
	var got searchCopyFixture
	err := f.db.QueryRowContext(t.Context(), `SELECT content,source_version,source_generation FROM metadata_search_documents
		WHERE workspace_key=? AND field=? AND record_key=?`, f.data.Workspace.URLKey, field, id).Scan(&got.text, &got.version, &got.generation)
	if want.version == 0 && errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil || got != want {
		t.Fatalf("%s copy version %d want %d, equal text %t, err=%v", field, got.version, want.version, got.text == want.text, err)
	}
}

func TestSearchJournalConsumerMixed(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	c := seedSearchJournalCheckpoint(t, f)
	issues := issueSearchProjectionIssues(f.data, 1)
	issues[0].Title = "First kestrel"
	if err := f.ImportIssues(ctx, c.workspace, issues); err != nil {
		t.Fatal(err)
	}
	wantIssue := readSearchCopyFixture(t, f, "issues", issues[0].ID)
	if _, err := f.db.ExecContext(ctx, `DELETE FROM issue_search_documents WHERE workspace_key=? AND issue_id=?`, c.workspace, issues[0].ID); err != nil {
		t.Fatal(err)
	}
	copies := map[string]searchCopyFixture{}
	const id = "mixed-key"
	for _, kind := range searchMetadataKinds {
		field := kind.field
		body := map[string]any{"id": id, "name": "First Kestrel 中文", "title": "null", "description": "Second", "domains": []string{"example.org", "example.net"}}
		putSearchFixture(t, f, field, id, body)
		copies[field] = readSearchCopyFixture(t, f, field, id)
		if _, err := f.db.ExecContext(ctx, `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field=? AND record_key=?`, c.workspace, field, id); err != nil {
			t.Fatal(err)
		}
	}
	f.db.SetMaxOpenConns(1)
	head := issueSearchCursor(t, f)
	revision, issueRevision := searchIndexRevision(t, f), issueSearchRevision(t, f)
	advanced, err := f.consumeSearchJournal(ctx, c)
	if err != nil || !advanced {
		t.Fatalf("mixed page advanced=%t err=%v", advanced, err)
	}
	next := storedSearchJournalCheckpoint(t, f)
	if next.searchJournalCursor != head || next.fence == c.fence || next.rules != c.rules {
		t.Fatal("mixed page failed to commit its checkpoint")
	}
	checkIssueSearchCopy(t, f, issues[0].ID, wantIssue)
	for kind, want := range copies {
		checkMetadataSearchCopy(t, f, kind, id, want)
	}
	// Late replay by a second replica cannot publish the same prefix.
	if advanced, err := f.consumeSearchJournal(ctx, c); advanced || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("late replay advanced=%t err=%v", advanced, err)
	}
	if advanced, err := f.consumeSearchJournal(ctx, next); advanced || err != nil {
		t.Fatalf("idle page advanced=%t err=%v", advanced, err)
	}
	if searchIndexRevision(t, f) != revision+1 || issueSearchRevision(t, f) != issueRevision+1 || storedSearchJournalCheckpoint(t, f) != next {
		t.Fatal("replay changed the checkpoint or cache revisions")
	}
}

func TestSearchJournalConsumerFence(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	const id = "consumer-fence"
	putSearchFixture(t, f, "projects", id, domain.Project{ID: id, Name: "First"})
	old := readSearchCopyFixture(t, f, "projects", id)
	c := seedSearchJournalCheckpoint(t, f)
	putSearchFixture(t, f, "projects", id, domain.Project{ID: id, Name: "Second"})
	current := readSearchCopyFixture(t, f, "projects", id)
	if advanced, err := f.consumeSearchJournal(ctx, c); advanced || !errors.Is(err, errSearchJournalRebuild) {
		t.Fatalf("unowned synchronous copy advanced=%t err=%v", advanced, err)
	}
	old.install(t, f, "projects", id)
	revision := searchIndexRevision(t, f)
	for _, mode := range []string{"binding", "id", "generation", "rules", "fence", "cancel", "blank"} {
		t.Run(mode, func(t *testing.T) {
			stale := c
			run := ctx
			want := errSearchJournalRebuild
			switch mode {
			case "binding":
				stale.workspace += "old"
			case "id":
				stale.workspaceID += "old"
			case "generation":
				stale.generation = "stale"
			case "rules":
				stale.rules = "stale"
			case "fence":
				stale.fence = "superseded"
				want = ErrConcurrentWrite
			case "cancel":
				var cancel context.CancelFunc
				run, cancel = context.WithCancel(ctx)
				cancel()
				want = context.Canceled
			case "blank":
				stale.fence = ""
			}
			if advanced, err := f.consumeSearchJournal(run, stale); advanced || !errors.Is(err, want) {
				t.Fatalf("advanced=%t err=%v want=%v", advanced, err, want)
			}
			checkMetadataSearchCopy(t, f, "projects", id, old)
			if storedSearchJournalCheckpoint(t, f) != c || searchIndexRevision(t, f) != revision {
				t.Fatal("failed page committed a checkpoint or cache revision")
			}
		})
	}
	if advanced, err := f.consumeSearchJournal(ctx, c); err != nil || !advanced {
		t.Fatalf("recovered advanced=%t err=%v", advanced, err)
	}
	checkMetadataSearchCopy(t, f, "projects", id, current)
}

func TestSearchJournalConsumerWorker(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	const id = "consumer-worker"
	putSearchFixture(t, f, "documents", id, domain.Document{ID: id, Title: "Kestrel01"})
	original := readSearchCopyFixture(t, f, "documents", id)
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM search_journal_checkpoints WHERE workspace_id=?`, f.data.Workspace.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("synchronous writer implicitly enrolled a workspace", err)
	}
	c := seedSearchJournalCheckpoint(t, f)
	tx := issueSearchApplyTx(t, f)
	defer tx.Rollback()
	if err := deleteMetadataRecordRow(ctx, tx, c.workspace, metadataRecordKey{"documents", id}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content,source_version,source_generation)
		VALUES(?,'documents',?,?,?,?)`, c.workspace, id, original.text, original.version, original.generation); err != nil {
		t.Fatal(err)
	}
	f.db.SetMaxOpenConns(1)
	head := issueSearchCursor(t, f)
	if head.after <= c.after {
		t.Fatal("fixture did not journal the deletion")
	}
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan struct{})
	failures := make(chan error, 1)
	go func() {
		defer close(done)
		f.RunSearchJournal(run, func(err error) {
			select {
			case failures <- err:
			default:
			}
		})
	}()
	defer func() { cancel(); <-done }()
	for storedSearchJournalCheckpoint(t, f).after != head.after {
		select {
		case err := <-failures:
			t.Fatal(err)
		case <-run.Done():
			t.Fatal("worker did not publish a tombstone")
		case <-time.After(10 * time.Millisecond):
		}
	}
	checkMetadataSearchCopy(t, f, "documents", id, searchCopyFixture{})
}
