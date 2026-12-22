package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func enableProjectSplitWrites(t *testing.T, f scaleFixture) {
	t.Helper()
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(t.Context(), f.data.Workspace.ID, projectSplitState{}, projectSplitState{phase: projectSplitDualWrite}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func splitWriteRecord(t *testing.T, project domain.Project) metadataRecord {
	t.Helper()
	raw, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	return metadataRecord{data: raw}
}

func TestProjectSplitCanonicalWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	first := domain.Project{ID: "parent", Comments: []domain.Comment{{ID: "one"}, {ID: "two"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "old", ProjectID: "parent"}}}
	other := domain.Project{ID: "sibling", Comments: []domain.Comment{{ID: "one"}}}
	write := func(tx *sqlTx, p domain.Project, previous []byte) {
		t.Helper()
		if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), previous); err != nil {
			t.Fatal(err)
		}
	}
	tx := projectSplitTx(t, f)
	write(tx, first, nil)
	write(tx, other, nil)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, first)
	checkProjectChildRows(t, f, other)

	// A missing or stale caller preimage must not leave removed rows.
	next := domain.Project{ID: first.ID, Comments: []domain.Comment{{ID: "two", Body: "edit"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{}}
	tx = projectSplitTx(t, f)
	write(tx, next, nil)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, next)
	last := domain.Project{ID: first.ID, Comments: []domain.Comment{{ID: "one", Body: "again"}}}
	tx = projectSplitTx(t, f)
	write(tx, last, splitWriteRecord(t, first).data)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, last)
	tx = projectSplitTx(t, f)
	if err := deleteMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", first.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: first.ID})
	checkProjectChildRows(t, f, other)
	tx = projectSplitTx(t, f)
	write(tx, next, nil)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, next)
}

func TestProjectSplitCanonicalProjection(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	key := metadataRecordKey{"projects", "parent"}
	first := domain.Project{ID: key.key, Comments: []domain.Comment{{ID: "one"}}}
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, ws, key, splitWriteRecord(t, first), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	for _, raw := range []string{
		`{"id":"parent","comments":[]}`,
		`{"id":"parent","descriptionRevisions":[]}`,
		`{"id":"parent","comments":[],"descriptionRevisions":[],"descriptionOmitted":true}`,
		`{"id":"parent","comments":null,"descriptionRevisions":null}`,
		`{"id":"other","comments":[],"descriptionRevisions":[]}`,
		`{"id":"parent","comments":[{"id":"staged"}],"descriptionRevisions":[{"id":""}]}`,
	} {
		tx = projectSplitTx(t, f)
		if err := writeMetadataRecordRow(ctx, tx, ws, key, metadataRecord{data: []byte(raw)}, nil); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("invalid write: %v", err)
		}
		if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("invalid commit: %v", err)
		}
	}
	if scaleHead(t, f) != head {
		t.Fatal("rolled back journal changed")
	}
	checkProjectChildRows(t, f, first)
}

func TestProjectSplitCanonicalEmbedded(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	var phaseReads, contentWrites int
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "SELECT phase,checkpoint FROM project_split_state") {
			phaseReads++
		}
		if strings.Contains(query, "INSERT INTO workspace_content_records") {
			contentWrites++
		}
	})
	p := domain.Project{ID: "pre", Comments: []domain.Comment{{ID: "embedded"}}}
	for _, id := range []string{"a", "b"} {
		p.ID = id
		if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", id}, splitWriteRecord(t, p), nil); err != nil {
			t.Fatal(err)
		}
	}
	if phaseReads < 1 || phaseReads > 2 || contentWrites != 0 {
		t.Fatalf("phase reads %d content writes %d", phaseReads, contentWrites)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	enableProjectSplitWrites(t, f)
	p.Comments = append(p.Comments, domain.Comment{ID: "incremental"})
	tx = projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", ws, projectCommentKind, p.ID, "incremental").Scan(&count); err != nil || count != 1 {
		t.Fatalf("new comment: count %d err %v", count, err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", ws, projectCommentKind, p.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unexpected backfill: count %d err %v", count, err)
	}
}

// Exercise both kinds of root gap without committing a synthetic rename.
func TestProjectSplitCanonicalRootGap(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	ws := f.data.Workspace.URLKey + "-next"
	p := domain.Project{ID: "gap", Comments: []domain.Comment{{ID: "c"}}}
	raw, err := json.Marshal(struct {
		Projects []domain.Project `json:"projects"`
	}{[]domain.Project{p}})
	if err != nil {
		t.Fatal(err)
	}
	id := f.data.Workspace.ID
	for _, rename := range []bool{false, true} {
		if rename {
			enableProjectSplitWrites(t, f)
		}
		tx := projectSplitTx(t, f)
		stable := id + "-new"
		if rename {
			stable = id
			if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_states WHERE workspace_key=?", f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeWorkspaceMetadata(ctx, tx, ws, stable, raw); err != nil {
			t.Fatal(err)
		}
		var phase, count int
		if err := tx.QueryRowContext(ctx, "SELECT phase FROM project_split_state WHERE workspace_id=?", stable).Scan(&phase); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", ws, projectCommentKind, p.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		want := 0
		if rename {
			want = 1
		}
		if count != want || phase != want {
			t.Fatalf("rename=%v phase=%d comments=%d", rename, phase, count)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectSplitCanonicalInline(t *testing.T) {
	f := journalScaleDatabase(t)
	enableProjectSplitWrites(t, f)
	tx := projectSplitTx(t, f)
	raw := []byte(`{"projects":[{"id":"x"},{"id":"x"}]}`)
	err := writeWorkspaceMetadata(t.Context(), tx, f.data.Workspace.URLKey, f.data.Workspace.ID, raw)
	if !errors.Is(err, errProjectChildRows) {
		t.Fatalf("inline fallback accepted: %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("inline fallback committed: %v", err)
	}
}

func TestProjectSplitCanonicalInsertConflict(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	tx := projectSplitTx(t, f)
	key := metadataRecordKey{"projects", "same"}
	// Force a real primary-key violation between the absent-row probe
	// and the insert. Inject on this connection so SQLite can run it too.
	injected := false
	var injectionErr error
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if !injected && strings.HasPrefix(query, "INSERT INTO workspace_metadata_records(") {
			injected = true
			_, injectionErr = tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)", ws, key.field, key.key, 1, splitWriteRecord(t, domain.Project{ID: key.key}).data)
		}
	})
	err := writeMetadataRecordRow(observed, tx, ws, key, splitWriteRecord(t, domain.Project{ID: key.key, Comments: []domain.Comment{{ID: "mine"}}}), nil)
	if !injected || injectionErr != nil {
		t.Fatalf("injection=%v err=%v", injected, injectionErr)
	}
	if !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("insert conflict: %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("conflicting insert committed: %v", err)
	}
}
