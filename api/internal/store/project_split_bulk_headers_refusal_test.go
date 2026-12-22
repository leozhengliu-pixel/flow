package store

import (
	"context"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitBulkHeadersRefusal(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	writer := projectSplitTx(t, f)
	for _, id := range []string{"held", "badHeader", "badBody", "wrongOwner"} {
		p := domain.Project{ID: id, Comments: []domain.Comment{{ID: "z"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "a"}}}
		if err := f.writeProjectChildRows(ctx, writer, ws, nil, &p); err != nil {
			t.Fatal(err)
		}
		where, args := projectChildRowFilter(writer.dialect, ws, projectRevisionKind, id, []string{"a"})
		var err error
		switch id {
		case "badHeader":
			_, err = writer.ExecContext(ctx, "UPDATE workspace_content_records SET status='unexpected' WHERE "+where, args...)
		case "badBody":
			_, err = writer.ExecContext(ctx, "UPDATE workspace_content_records SET data=? WHERE "+where, append([]any{[]byte(`{"id":"a","id":"a"}`)}, args...)...)
		case "wrongOwner":
			_, err = writer.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id='other' WHERE "+where, args...)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	reject := func(scoped context.Context, id string, want error) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		r := &ResourceRead{store: view}
		defer r.Close()
		c, revs, err := r.readProjectSplitContentMode(scoped, tx, ws, id, projectSplitContentShape{comments: 1, revisions: 1}, true)
		if c != nil || revs != nil || err == nil || want != nil && !errors.Is(err, want) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("project=%s err=%v retained=%d", id, err, view.MetadataWorkUsedForTesting())
		}
	}
	for _, id := range []string{"badHeader", "badBody", "wrongOwner"} {
		reject(ctx, id, errProjectChildRows)
	}
	calls := 0
	observed := WithSQLStatementObserver(ctx, func(string) { calls++ })
	old := view.metadataResidency.work.limit
	view.metadataResidency.work.limit = 1
	reject(observed, "held", ErrMetadataWorkBudget)
	view.metadataResidency.work.limit = old
	if calls != 0 {
		t.Fatal("query before admission")
	}
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	reject(WithSQLStatementObserver(stopped, func(string) {
		calls++
		if calls == 2 {
			cancel()
		}
	}), "held", nil)
	if stopped.Err() == nil {
		t.Fatal("body read not reached")
	}
}
