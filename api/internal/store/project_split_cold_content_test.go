package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Same child IDs in both kinds and across two byte-distinct parents.
// Compare complete decoded projects, including order and nil slices.
func TestProjectSplitColdContentPage(t *testing.T) {
	project := func(id string) domain.Project {
		return domain.Project{
			ID:                   id,
			Comments:             []domain.Comment{{ID: "z", Body: id}, {ID: "a", Body: id}},
			DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "z", ProjectID: id, Description: id}},
		}
	}
	// A and B share child IDs. The third, unrequested, parent folds
	// to A on some MySQL tables. Its distinct child IDs can coexist
	// there, and an inexact range would incorrectly include its rows.
	a, b, other := project("A"), project("B"), project("a")
	b.Description = strings.Repeat("界", 2*metadataRecordChunkBytes)
	other.Comments[0].ID = "x"
	other.Comments[1].ID = "y"
	other.DescriptionRevisions[0].ID = "x"
	f := projectCompactFixture(t, a, b, other)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 4, time.Millisecond)
	if err != nil || pass.written != 3 {
		t.Fatalf("pass %+v err=%v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	view := scaleResidentProbe(f.SQLiteStore)
	run := func(batch bool, want int, failure error) []domain.Project {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Exercise the fixed-snapshot reader on the isolated SQLite fixture.
		// Production only enables this for read-only network snapshots.
		tx.repeatableRead = true
		calls, parents := 0, 0
		read := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, projectParentIdentity) {
				parents++
			}
			if !strings.Contains(q, " FROM workspace_content_records WHERE ") {
				return
			}
			for _, v := range args {
				if v == projectCommentKind || v == projectRevisionKind {
					calls++
					break
				}
			}
		})
		r := metadataLogicalRecovery{store: view, ctx: read, workspace: w.URLKey, tx: tx}
		var out []domain.Project
		appendProject := func(v reflect.Value) error {
			out = append(out, v.Interface().(domain.Project))
			return nil
		}
		keys := []string{b.ID, a.ID}
		if batch {
			err = r.coldProjectPage(projectSplitComplete, keys, appendProject)
		} else {
			for _, k := range keys {
				if err = r.coldProject(projectSplitComplete, k, nil, appendProject); err != nil {
					break
				}
			}
		}
		if !errors.Is(err, failure) || want >= 0 && calls != want || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("batch=%t calls=%d want=%d retained=%d err=%v", batch, calls, want, view.MetadataWorkUsedForTesting(), err)
		}
		if failure == nil && (batch && parents != 1 || !batch && parents != 2) {
			t.Fatalf("batch=%t parent queries=%d", batch, parents)
		}
		return out
	}
	before, after := run(false, 6, nil), run(true, 1, nil)
	if len(before) != 2 || !reflect.DeepEqual(before, after) || after[0].Comments[0].Body != b.ID || after[1].Comments[0].ID != "z" {
		t.Fatal("batch changed project ownership or order")
	}
	where, args := projectChildRowFilter(f.dialect, w.URLKey, projectCommentKind, b.ID, []string{"z"})
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id='other' WHERE "+where, args...); err != nil {
		t.Fatal(err)
	}
	if len(run(true, -1, errProjectChildRows)) != 0 {
		t.Fatal("published a malformed child")
	}
}

// Detect the table's actual key equality. A folding primary key cannot
// represent both rows, so a collision must roll back the entire write.
func TestProjectSplitColdContentIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	write := func(id string) error {
		t.Helper()
		p := domain.Project{ID: id, Comments: []domain.Comment{{ID: "z", Body: id}}}
		tx := projectSplitTx(t, f)
		if err := f.writeProjectChildRows(ctx, tx, ws, nil, &p); err != nil {
			if !errors.Is(tx.Commit(), errProjectChildRows) {
				t.Fatal("collision did not poison the transaction")
			}
			return err
		}
		return tx.Commit()
	}
	read := func(id string) []byte {
		t.Helper()
		where, args := projectChildRowFilter(f.dialect, ws, projectCommentKind, id, []string{"z"})
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_content_records WHERE "+where, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var row projectCommentRow
		if err := json.Unmarshal(raw, &row); err != nil || row.Body != id {
			t.Fatalf("wrong physical owner for %q, err=%v", id, err)
		}
		return raw
	}
	if err := write("A"); err != nil {
		t.Fatal(err)
	}
	before, head := read("A"), scaleHead(t, f)
	var folded int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", ws, projectCommentKind, "a", "z").Scan(&folded); err != nil {
		t.Fatal(err)
	}
	err := write("a")
	switch folded {
	case 0:
		if err != nil {
			t.Fatal(err)
		}
		read("a")
	case 1:
		if !errors.Is(err, errProjectChildRows) || scaleHead(t, f) != head {
			t.Fatalf("folded key changed the journal or was accepted, err=%v", err)
		}
	default:
		t.Fatalf("unexpected number of matching children: %d", folded)
	}
	if !bytes.Equal(before, read("A")) {
		t.Fatal("second write changed the first parent")
	}
	t.Logf("folded=%d", folded)
}

func TestProjectSplitColdContentLimits(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	writer := projectSplitTx(t, f)
	for _, id := range []string{"full", "extra", "empty", "large"} {
		p := domain.Project{ID: id}
		n := map[string]int{"full": MetadataRecordBatchMaxKeys, "extra": 1, "large": 1}[id]
		for i := range n {
			p.Comments = append(p.Comments, domain.Comment{ID: strings.Repeat("a", i+1)})
		}
		if id == "large" {
			p.Comments[0].Body = strings.Repeat("x", coldContentBytes+1)
		}
		if err := f.writeProjectChildRows(ctx, writer, w, nil, &p); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.repeatableRead = true
	calls := 0
	r := metadataLogicalRecovery{store: view, workspace: w, tx: tx, ctx: WithSQLStatementObserver(ctx, func(string) { calls++ })}
	check := func(keys []string, hit bool, want int) {
		t.Helper()
		page := coldProgressPage{tx: tx, workspace: w, rows: make(map[string][]byte), release: func() {}}
		defer page.close()
		for _, key := range keys {
			page.rows[key] = nil
		}
		calls = 0
		err := page.loadContent(&r, keys, 0)
		if err != nil || calls != want || (page.content.pairs != nil) != hit {
			t.Fatalf("keys=%v calls=%d hit=%t err=%v", keys, calls, page.content.pairs != nil, err)
		}
		if hit {
			shape := projectSplitContentShape{comments: MetadataRecordBatchMaxKeys}
			other := &sqlTx{repeatableRead: true}
			if page.contentHeaders(tx, w, "full", shape) == nil || page.contentHeaders(tx, w, "full", projectSplitContentShape{}) != nil ||
				page.contentHeaders(other, w, "full", shape) != nil || page.contentHeaders(tx, w+"x", "full", shape) != nil {
				t.Fatal("content page lost scope or accepted the wrong count")
			}
		}
		page.close()
		if view.MetadataWorkUsedForTesting() != 0 || page.content.pairs != nil {
			t.Fatal("retained content page")
		}
	}
	keys := []string{"full", "empty"}
	check(keys, true, 1)
	check([]string{"full", "extra"}, false, 1)
	check([]string{"large", "empty"}, false, 1)
	check([]string{"empty", "empty"}, false, 0)
	tx.repeatableRead = false
	check(keys, false, 0)
	tx.repeatableRead = true
	old := view.metadataResidency.work.limit
	view.metadataResidency.work.limit = coldContentWork - 1
	defer func() { view.metadataResidency.work.limit = old }()
	check(keys, false, 0)
}
