package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Match the progress portion of the load fixture even in untagged DB tests.
func coldProgressHistoryFixture() domain.Project {
	stamp := time.Date(2026, 12, 20, 0, 0, 0, 123456789, time.UTC)
	var history []domain.ProjectProgressHistoryPoint
	for d := 0; d < 30; d++ {
		history = append(history, domain.ProjectProgressHistoryPoint{Date: stamp.AddDate(0, 0, -d), Value: float64(d)})
	}
	return domain.Project{ID: "project_load_00000", IssueCountHistory: history, ScopeHistory: history, ProgressHistory: history}
}

func TestProjectSplitColdProgressWidth(t *testing.T) {
	const count = 13
	if coldProgressPageWork > 340<<10 || coldProgressPageKeys < count || coldProgressBodyBytes < 5120 {
		t.Fatalf("work=%d keys=%d body=%d", coldProgressPageWork, coldProgressPageKeys, coldProgressBodyBytes)
	}
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	defer func() {
		if n := view.MetadataWorkUsedForTesting(); n != 0 {
			t.Fatalf("work retained=%d", n)
		}
	}()
	keys := make([]string, count)
	bodies := make([][]byte, count)
	writer := projectSplitTx(t, f)
	for i := range count {
		p := coldProgressHistoryFixture()
		p.ID = fmt.Sprintf("project_load_%05d", i)
		// Vary only the key to make exact byte boundaries without changing
		// the precision, order or values of any history.
		size := 4993
		switch i {
		case count - 2:
			size = 5120
		case count - 1:
			size = 5121
		}
		p.ID += strings.Repeat("x", size-4993)
		keys[i] = p.ID
		body, err := json.Marshal(projectSplitProgressImage(&p))
		if err != nil || len(body) != size {
			t.Fatalf("body=%d want=%d err=%v", len(body), size, err)
		}
		bodies[i] = body
		if err := f.writeProjectSplitProgress(ctx, writer, ws, nil, &p); err != nil {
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
	calls := 0
	read := WithSQLStatementObserver(ctx, func(string) { calls++ })
	r := metadataLogicalRecovery{store: view, ctx: read, workspace: ws, tx: tx}
	page, err := r.coldProgressRows(projectSplitComplete, keys)
	if err != nil {
		t.Fatal(err)
	}
	defer page.close()
	if tx.repeatableRead {
		if page == nil || calls != 1 {
			t.Fatalf("missing full page, queries=%d", calls)
		}
	} else if page != nil || calls != 0 {
		t.Fatal("prefetched without fixed snapshot")
	}
	for i, key := range keys {
		before := calls
		owner := &ResourceRead{store: view}
		got, err := page.progress(read, tx, owner, ws, key, tx.repeatableRead)
		if err != nil || got == nil {
			owner.Close()
			t.Fatalf("read %d err=%v", i, err)
		}
		body, err := json.Marshal(projectSplitProgressImage(got))
		owner.Close()
		if err != nil || !bytes.Equal(body, bodies[i]) {
			t.Fatalf("changed history at %d err=%v", i, err)
		}
		want := 0
		if !tx.repeatableRead || len(body) > 5120 {
			want = 2
		}
		if calls-before != want {
			t.Fatalf("body=%d queries=%d want=%d", len(body), calls-before, want)
		}
	}
	t.Logf("keys=%d queries=%d work=%d", count, calls, coldProgressPageWork)
}
