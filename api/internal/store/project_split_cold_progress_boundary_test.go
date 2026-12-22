package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Exercise the real recovery loop, including a partial second page in a
// collection whose order differs from SQL primary key order.
func TestProjectSplitColdProgressBoundary(t *testing.T) {
	const count = coldProgressPageKeys + 2
	initial := domain.Project{ID: "q00", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 1}}}
	f := compactProgressFixture(t, initial)
	ctx, w := t.Context(), f.data.Workspace
	template := projectCompactData(t, f, initial.ID)
	tx := projectSplitTx(t, f)
	want := []domain.Project{initial}
	for n := count - 1; n >= 1; n-- {
		p := domain.Project{ID: fmt.Sprintf("q%02d", n), ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: float64(n + 1)}}}
		want = append(want, p)
		raw := bytes.Replace(template, []byte(`"q00"`), []byte(`"`+p.ID+`"`), 1)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(raw))
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field='projects' AND record_key=?", count-n, w.URLKey, p.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	defer func() {
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("retained %d bytes", used)
		}
	}()
	ctx, release, err := view.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	pages, points := 0, 0
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		for _, arg := range args {
			if key, ok := arg.(string); ok && key == projectProgressKind {
				switch {
				case strings.HasPrefix(q, "SELECT resource_id,id,LENGTH(data),CASE WHEN "):
					pages++
				case strings.HasPrefix(q, "SELECT data FROM workspace_content_records WHERE "):
					points++
				}
				break
			}
		}
	})
	source, err := view.readRawMetadataLogicalSourceValidated(ctx, read, w.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := json.Marshal(data.Projects)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(want)
	if err != nil || !bytes.Equal(actual, expected) {
		t.Fatalf("collection order or progress changed, got %d projects err=%v", len(data.Projects), err)
	}
	if read.repeatableRead {
		if pages != 2 || points != 0 {
			t.Fatalf("pages=%d points=%d", pages, points)
		}
	} else if pages != 0 || points != count {
		t.Fatalf("fallback pages=%d points=%d", pages, points)
	}
}
