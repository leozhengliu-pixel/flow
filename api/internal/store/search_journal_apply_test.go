package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func issueSearchCursor(t *testing.T, f scaleFixture) searchJournalCursor {
	t.Helper()
	after, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	var gen string
	if err := f.db.QueryRowContext(t.Context(), "SELECT generation FROM record_journal_mode WHERE id=1").Scan(&gen); err != nil {
		t.Fatal(err)
	}
	return searchJournalCursor{f.data.Workspace.URLKey, f.data.Workspace.ID, gen, after}
}

func issueSearchApplyTx(t *testing.T, f scaleFixture) *sqlTx {
	t.Helper()
	opts := metadataReadOptions(f.dialect)
	opts.ReadOnly = false
	tx, err := f.db.BeginTx(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func issueSearchRevision(t *testing.T, f scaleFixture) int64 {
	t.Helper()
	revision, err := f.issueCountRevision(t.Context(), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

func checkIssueSearchCopy(t *testing.T, f scaleFixture, id string, want searchCopyFixture) {
	t.Helper()
	var got searchCopyFixture
	err := f.db.QueryRowContext(t.Context(), `SELECT content,source_version,source_generation FROM issue_search_documents WHERE workspace_key=? AND issue_id=?`, f.data.Workspace.URLKey, id).Scan(&got.text, &got.version, &got.generation)
	if want.version == 0 && errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil || got != want {
		t.Fatalf("%s copy version %d want %d, equal text %t, err=%v", id, got.version, want.version, got.text == want.text, err)
	}
}

func applyIssueSearchFixture(t *testing.T, f scaleFixture, cursor searchJournalCursor, changes int64) {
	t.Helper()
	head := issueSearchCursor(t, f)
	revision := issueSearchRevision(t, f)
	tx := issueSearchApplyTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	page, err := applySearchJournal(t.Context(), tx, owner, cursor)
	if err != nil || page.pending || page.next != head.after || head.after <= cursor.after {
		t.Fatalf("page %+v from %d to %d err=%v", page, cursor.after, head.after, err)
	}
	if changes == 0 && tx.writtenBytes != 0 {
		t.Errorf("no-op wrote %d bytes", tx.writtenBytes)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := issueSearchRevision(t, f); got != revision+changes {
		t.Fatalf("issue revision moved %d, want %d", got-revision, changes)
	}
	if issueSearchCursor(t, f) != head {
		t.Fatal("search-only apply created a new journal transaction")
	}
}

func TestSearchJournalApplyIssues(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 3)
	for i := range issues {
		// The writer normalizes zero to one on its own copy. Start at
		// one so the version-only edit below actually changes the record.
		issues[i].Version = 1
		issues[i].Title = "Kestrel01"
		issues[i].Description = "null"
	}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	old := make([]searchCopyFixture, len(issues))
	for i := range issues {
		old[i] = readSearchCopyFixture(t, f, "issues", issues[i].ID)
		issues[i].Version++
		if i != 1 {
			issues[i].Title = "Zephyr98 界"
		}
	}
	cursor := issueSearchCursor(t, f)
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	want := make([]searchCopyFixture, len(issues))
	for i, issue := range issues {
		want[i] = readSearchCopyFixture(t, f, "issues", issue.ID)
		if want[i].version <= old[i].version {
			t.Fatalf("%s canonical version %d did not advance from %d", issue.ID, want[i].version, old[i].version)
		}
		if (want[i].text == old[i].text) != (i == 1) {
			t.Fatalf("%s unexpected text change for version-only or title edit", issue.ID)
		}
		if i == 2 {
			if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_search_documents WHERE workspace_key=? AND issue_id=?", workspace, issue.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			old[i].install(t, f, "issues", issue.ID)
		}
	}
	f.db.SetMaxOpenConns(1)
	applyIssueSearchFixture(t, f, cursor, 1)
	for i, issue := range issues {
		checkIssueSearchCopy(t, f, issue.ID, want[i])
	}
	applyIssueSearchFixture(t, f, cursor, 0)
	// Updating an existing FULLTEXT row and inserting a missing one must
	// both be observable through the actual candidate query after commit.
	for term, ids := range map[string][]string{
		"Zephyr98":  {issues[0].ID, issues[2].ID},
		"Kestrel01": {issues[1].ID},
	} {
		got, more, err := f.SearchIssueIDs(ctx, IssueRecordQuery{Workspace: workspace, Archived: "all"}, term, 10)
		slices.Sort(got)
		if err != nil || more || !slices.Equal(got, ids) {
			t.Fatalf("matches for %q: %v more=%t err=%v", term, got, more, err)
		}
	}
	// A correct version alone does not certify the stored text.
	bad := want[0]
	bad.text = "damaged"
	bad.install(t, f, "issues", issues[0].ID)
	applyIssueSearchFixture(t, f, cursor, 1)
	checkIssueSearchCopy(t, f, issues[0].ID, want[0])
	cursor = issueSearchCursor(t, f)
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?`, cursor.workspaceID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	applyIssueSearchFixture(t, f, cursor, 0)
}

func TestSearchJournalApplyRecreation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 1)
	id := issues[0].ID
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	old := readSearchCopyFixture(t, f, "issues", id)
	old.install(t, f, "issues", id)
	cursor := issueSearchCursor(t, f)
	if _, err := f.db.ExecContext(ctx, `DELETE FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id); err != nil {
		t.Fatal(err)
	}
	applyIssueSearchFixture(t, f, cursor, 1)
	checkIssueSearchCopy(t, f, id, searchCopyFixture{})
	applyIssueSearchFixture(t, f, cursor, 0)
	deletion, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{"issues", id})
	if err != nil || !deleted {
		t.Fatal("missing tombstone", err)
	}
	issues[0].Title = "Recreated"
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	want := readSearchCopyFixture(t, f, "issues", id)
	old.install(t, f, "issues", id)
	// Deliver the old deletion alone, after the live row was recreated.
	tx := issueSearchApplyTx(t, f)
	defer tx.Rollback()
	if err := f.projectIssueSearchDelta(ctx, tx, searchJournalProjection{searchJournalCursor: cursor}, RecordDelta{Key: RecordKey{"issues", id}, Version: deletion, Deleted: true}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkIssueSearchCopy(t, f, id, want)
	applyIssueSearchFixture(t, f, cursor, 0)
}

func TestSearchJournalApplyRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 2)
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	first, last := issues[0].ID, issues[1].ID
	old := readSearchCopyFixture(t, f, "issues", first)
	lastOld := readSearchCopyFixture(t, f, "issues", last)
	cursor := issueSearchCursor(t, f)
	for i := range issues {
		issues[i].Title = "Replacement"
		issues[i].Description = strings.Repeat("界", 6000)
	}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	expected := readSearchCopyFixture(t, f, "issues", last)
	old.install(t, f, "issues", first)
	lastOld.install(t, f, "issues", last)
	for _, mode := range []string{"rollback", "generation", "copy-generation", "copy-newer", "synchronous", "incomplete", "missing-version", "future-delta", "conflicting-tombstone", "write-limit", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			revision := issueSearchRevision(t, f)
			tx := issueSearchApplyTx(t, f)
			defer tx.Rollback()
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			run := ctx
			point := cursor
			wantErr := errSearchJournalRebuild
			switch mode {
			case "rollback":
				wantErr = nil
			case "generation":
				point.generation = "old"
			case "copy-generation":
				exec(`UPDATE issue_search_documents SET source_generation='old' WHERE workspace_key=? AND issue_id=?`, workspace, last)
			case "copy-newer":
				exec(`UPDATE issue_search_documents SET source_version=? WHERE workspace_key=? AND issue_id=?`, expected.version+1, workspace, last)
			case "synchronous":
				exec(`UPDATE issue_search_documents SET source_version=NULL,source_generation=NULL WHERE workspace_key=? AND issue_id=?`, workspace, last)
			case "incomplete":
				exec(`UPDATE issue_search_documents SET source_generation=NULL WHERE workspace_key=? AND issue_id=?`, workspace, last)
			case "missing-version":
				exec(`DELETE FROM record_versions WHERE workspace_key=? AND field='issues' AND record_key=?`, workspace, last)
				wantErr = ErrRecordJournalCoverage
			case "future-delta":
				exec(`UPDATE record_versions SET version=? WHERE workspace_key=? AND field='issues' AND record_key=?`, expected.version-1, workspace, last)
				wantErr = ErrRecordJournalCoverage
			case "conflicting-tombstone":
				exec(`UPDATE record_versions SET deleted=1 WHERE workspace_key=? AND field='issues' AND record_key=?`, workspace, last)
				wantErr = ErrRecordJournalCoverage
			case "write-limit":
				tx.maxTransactionBytes = len(expected.text) - 1
				wantErr = ErrTransactionWriteBudget
			case "cancelled":
				var cancel context.CancelFunc
				run, cancel = context.WithCancel(ctx)
				cancel()
				wantErr = context.Canceled
			}
			page, err := applySearchJournal(run, tx, owner, point)
			if !errors.Is(err, wantErr) {
				t.Fatalf("apply got %v want %v", err, wantErr)
			}
			if wantErr == nil {
				if page.next <= cursor.after || tx.writtenBytes < len(expected.text) {
					t.Fatal("no billable work before rollback")
				}
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
			} else {
				if page.next != 0 || len(page.records) != 0 {
					t.Fatal("failed page returned an advanceable prefix")
				}
				if err := tx.Commit(); !errors.Is(err, wantErr) {
					t.Fatalf("failed page commit: %v", err)
				}
			}
			checkIssueSearchCopy(t, f, first, old)
			checkIssueSearchCopy(t, f, last, lastOld)
			if issueSearchRevision(t, f) != revision {
				t.Fatal("rolled-back page advanced cache revision")
			}
		})
	}
}
