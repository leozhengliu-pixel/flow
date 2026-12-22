package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

type searchBackfillProbe struct {
	f            scaleFixture
	held, refuse bool
}

func (p *searchBackfillProbe) HoldSearchJournal(_ context.Context, s *SQLiteStore, workspace, id string) (func(), error) {
	if p.held || s != p.f.SQLiteStore || workspace != p.f.data.Workspace.URLKey || id != p.f.data.Workspace.ID {
		return nil, ErrConcurrentWrite
	}
	if p.refuse {
		return nil, nil
	}
	p.held = true
	return func() { p.held = false }, nil
}

func TestSearchJournalBackfill(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	m := DatabaseMaintenance{store: f.SQLiteStore}
	d := &searchBackfillProbe{f: f}
	issues := issueSearchProjectionIssues(f.data, 3)
	if err := f.ImportIssues(ctx, w.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	want := make([]searchCopyFixture, len(issues))
	for i, p := range issues {
		want[i] = readSearchCopyFixture(t, f, "issues", p.ID)
	}
	putSearchFixture(t, f, "projects", "backfill", domain.Project{ID: "backfill", Name: "Kestrel 中文"})
	project := readSearchCopyFixture(t, f, "projects", "backfill")
	f.db.SetMaxOpenConns(1)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE issue_search_documents SET content='stale' WHERE workspace_key=? AND issue_id=?", w.URLKey, issues[0].ID)
	exec("UPDATE issue_search_documents SET source_generation='old',source_version=NULL WHERE workspace_key=? AND issue_id=?", w.URLKey, issues[1].ID)
	exec("DELETE FROM issue_search_documents WHERE workspace_key=? AND issue_id=?", w.URLKey, issues[2].ID)
	exec("INSERT INTO issue_search_documents(workspace_key,issue_id,content) VALUES(?,'orphan','remove')", w.URLKey)
	exec("INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'projects','orphan','remove')", w.URLKey)
	bad := project
	bad.text = "stale with current stamp"
	bad.install(t, f, "projects", "backfill")
	before := issueSearchCursor(t, f)
	if err := m.CertifySearchJournalBaseline(ctx, w.URLKey, w.ID); !errors.Is(err, errSearchJournalRebuild) {
		t.Fatalf("old copies certified: %v", err)
	}
	var start SearchJournalBackfillCursor
	run := func(c SearchJournalBackfillCursor) SearchJournalBackfillCursor {
		t.Helper()
		next, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, c, 2, d)
		if err != nil || d.held || next == c {
			t.Fatalf("page %+v: %v", c, err)
		}
		return next
	}
	revision := issueSearchRevision(t, f)
	first := run(start)
	if first.Sweep || first.After != issues[1].ID || issueSearchRevision(t, f) != revision+1 {
		t.Fatalf("unexpected first page %+v", first)
	}
	if again := run(start); again != first || issueSearchRevision(t, f) != revision+1 {
		t.Fatal("retry advanced existing copies")
	}
	if _, err := m.SearchJournalBackfillFence(ctx, w.URLKey, w.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("partial pass enrolled: %v", err)
	}
	if err := m.CertifySearchJournalBaseline(ctx, w.URLKey, w.ID); !errors.Is(err, errSearchJournalRebuild) {
		t.Fatalf("missing plus orphan certified: %v", err)
	}
	c := first
	for i := 0; !c.Done; i++ {
		if i > 512 {
			t.Fatal("no progress")
		}
		c = run(c)
	}
	for i, p := range issues {
		checkIssueSearchCopy(t, f, p.ID, want[i])
	}
	checkIssueSearchCopy(t, f, "orphan", searchCopyFixture{})
	checkMetadataSearchCopy(t, f, "projects", "orphan", searchCopyFixture{})
	checkMetadataSearchCopy(t, f, "projects", "backfill", project)
	if issueSearchCursor(t, f) != before {
		t.Fatal("search maintenance changed business journal")
	}
	if err := m.CertifySearchJournalBaseline(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	fence, err := m.SearchJournalBackfillFence(ctx, w.URLKey, w.ID)
	if err != nil || fence == "" {
		t.Fatalf("missing certificate: %v", err)
	}
	if _, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, start, 2, d); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("active baseline overwritten: %v", err)
	}
	if err := m.RetireSearchJournal(ctx, w.URLKey, w.ID, fence, d); err != nil {
		t.Fatal(err)
	}
	if err := m.CertifySearchJournalBaseline(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	checkpoint := storedSearchJournalCheckpoint(t, f)
	if err := m.RetireSearchJournal(ctx, w.URLKey, w.ID, fence, d); !errors.Is(err, ErrConcurrentWrite) || d.held || storedSearchJournalCheckpoint(t, f) != checkpoint {
		t.Fatalf("stale fence accepted: %v", err)
	}
}

func TestSearchJournalBackfillRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	m := DatabaseMaintenance{store: f.SQLiteStore}
	d := &searchBackfillProbe{f: f}
	issues := issueSearchProjectionIssues(f.data, 2)
	if err := f.ImportIssues(ctx, w.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	var start SearchJournalBackfillCursor
	d.refuse = true
	if _, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, start, 1, d); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("missing hold: %v", err)
	}
	d.refuse = false
	for _, limit := range []int{0, 65} {
		if _, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, start, limit, d); !errors.Is(err, ErrMetadataCursor) {
			t.Fatalf("invalid limit %d accepted", limit)
		}
	}
	revision := issueSearchRevision(t, f)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	writes := 0
	run = WithSQLStatementObserver(run, func(q string) {
		if !d.held {
			t.Fatal("query outside deployment hold")
		}
		if strings.HasPrefix(q, "UPDATE issue_search_documents SET ") {
			writes++
			if writes == 2 {
				cancel()
			}
		}
	})
	next, err := m.BackfillSearchJournal(run, w.URLKey, w.ID, start, 2, d)
	if err == nil || writes != 2 || next != start || d.held || issueSearchRevision(t, f) != revision {
		t.Fatalf("cancelled page writes=%d err=%v", writes, err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_search_documents WHERE workspace_key=? AND source_version IS NOT NULL", w.URLKey).Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial writes %d err=%v", n, err)
	}
	first, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, start, 1, d)
	if err != nil {
		t.Fatal(err)
	}
	putSearchFixture(t, f, "projects", "new", domain.Project{ID: "new", Name: "new"})
	if got, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, first, 1, d); !errors.Is(err, errSearchJournalRebuild) || got != first || d.held {
		t.Fatalf("continued across head change: %v", err)
	}
}

func TestSearchJournalBackfillInline(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	m := DatabaseMaintenance{store: f.SQLiteStore}
	d := &searchBackfillProbe{f: f}
	tx := projectSplitTx(t, f)
	u := domain.User{ID: "backfill-inline", Name: "legacy"}
	before := domain.Bootstrap{Workspace: w, Users: append([]domain.User(nil), f.data.Users...)}
	after := domain.Bootstrap{Workspace: w, Users: append(append([]domain.User(nil), before.Users...), u, u)}
	if _, err := f.writeWorkspaceMetadataDelta(ctx, tx, w.URLKey, before, &after); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := m.CertifySearchJournalBaseline(ctx, w.URLKey, w.ID); !errors.Is(err, ErrMetadataFieldInline) {
		t.Fatalf("inline source during certification: %v", err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'users',?,'preserve')", w.URLKey, u.ID); err != nil {
		t.Fatal(err)
	}
	head := issueSearchCursor(t, f)
	c := SearchJournalBackfillCursor{Workspace: w.URLKey, WorkspaceID: w.ID, Generation: head.generation, Head: head.after, Rules: f.searchJournalRules(), Field: "users", Sweep: true}
	if got, err := m.BackfillSearchJournal(ctx, w.URLKey, w.ID, c, 64, d); !errors.Is(err, ErrMetadataFieldInline) || got != c || d.held {
		t.Fatalf("inline sweep: %v", err)
	}
	var text string
	if err := f.db.QueryRowContext(ctx, "SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='users' AND record_key=?", w.URLKey, u.ID).Scan(&text); err != nil || text != "preserve" {
		t.Fatalf("removed inline copy: %v", err)
	}
}
