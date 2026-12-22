package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// The deployment can prepare a pool that was already serving before the
// backfill. Only the other pool advances state or writes independent rows.
func TestProjectSplitPoolReadyRefresh(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	reader := openJournalScaleDatabase(t, config)
	ctx, w := t.Context(), reader.data.Workspace
	other, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writer := scaleFixture{other, reader.data}
	p := domain.Project{ID: "pool-project", Name: "pool detail", TeamIDs: []string{reader.data.Teams[0].ID},
		Comments: []domain.Comment{{ID: "one", Body: "first"}, {ID: "two", Body: "second"}}}
	tx := projectSplitTx(t, writer)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	dual := projectSplitState{phase: projectSplitDualWrite}
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{}, dual); err != nil {
		t.Fatal(err)
	}
	if err := tx.advanceProjectSplitState(ctx, w.ID, dual, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batch, err := writer.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	if err != nil || batch.completed != 1 || batch.checkpoint != p.ID || batch.written < len(p.Comments) {
		t.Fatalf("backfill %+v: %v", batch, err)
	}
	view := splitDetailHotView(t, reader)
	// Another workspace may have enabled checks on a shared test database.
	// Observe the refresh itself without resetting the pool's monotone hint.
	var checked bool
	err = reader.detectProjectSplitReads(WithSQLStatementObserver(ctx, func(query string) {
		checked = checked || strings.Contains(query, "FROM project_split_state")
	}))
	if err != nil || !checked {
		t.Fatalf("reader phase detection checked=%v: %v", checked, err)
	}
	checkProjectSplitPoolReady(t, writer, view, p)
}

// A pool opened while phase 2 is durable must already be ready to observe
// the switch. No refresh or phase mutation is performed on this reader.
func TestProjectSplitPoolReadyStartup(t *testing.T) {
	writer, config, p := splitDetailFixture(t)
	reader, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	view := scaleResidentProbe(reader)
	defer view.releaseMetadataLogicalSources()
	if err := view.reloadResidentWorkspaceLogical(t.Context(), writer.data.Workspace.URLKey, true); err != nil {
		t.Fatal(err)
	}
	checkProjectSplitPoolReady(t, writer, view, p)
}

func checkProjectSplitPoolReady(t *testing.T, writer scaleFixture, view *SQLiteStore, p domain.Project) {
	t.Helper()
	ctx, w := t.Context(), writer.data.Workspace
	if view.db == writer.db || !view.db.projectSplitReads.Load() {
		t.Fatal("independent reader did not enable phase checks during backfill")
	}
	if state, err := readProjectSplitState(ctx, view.db, w.ID); err != nil || state.phase != projectSplitBackfill {
		t.Fatalf("expected backfill before cutover: %+v, %v", state, err)
	}
	// Keep the same resident generation throughout. Detection enables a
	// phase check, never early use of the independently stored comments.
	check := func(split bool) {
		t.Helper()
		var seen splitDetailLookups
		read, found, err := view.BeginInstalledResourcePointRead(seen.observe(ctx), w.URLKey, "projects", p.ID)
		defer read.Close()
		if err != nil || !found || read == nil || !read.Allowed || len(read.Data.Projects) != 1 || seen.comments != split {
			t.Fatalf("split=%v found=%v lookups=%+v: %v", split, found, seen, err)
		}
		got := read.Data.Projects[0]
		if got.ID != p.ID || len(got.Comments) != 2 || got.Comments[1].ID != p.Comments[1].ID || got.Comments[1].Body != p.Comments[1].Body {
			t.Fatal("installed detail lost the second comment")
		}
	}
	check(false)
	if err := writer.switchProjectSplitReads(ctx, w.URLKey, w.ID, &testProjectDeployment{id: w.ID}); err != nil {
		t.Fatal(err)
	}
	check(true)

	tx := projectSplitTx(t, writer)
	result, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, p.ID, p.Comments[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("removed %d independent comments: %v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var seen splitDetailLookups
	read, _, err := view.BeginInstalledResourcePointRead(seen.observe(ctx), w.URLKey, "projects", p.ID)
	defer read.Close()
	if read != nil || !errors.Is(err, errProjectChildRows) || !seen.comments {
		t.Fatalf("missing comment, returned=%v lookups=%+v: %v", read != nil, seen, err)
	}
}
