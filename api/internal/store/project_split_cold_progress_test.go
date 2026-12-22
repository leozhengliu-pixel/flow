package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitColdProgressPage(t *testing.T) {
	a := domain.Project{ID: "A", ScopeHistory: []domain.ProjectProgressHistoryPoint{}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}}
	b := domain.Project{ID: "a", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 4}}}
	f := projectCompactFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 3, time.Millisecond)
	if err != nil || pass.written != 2 {
		t.Fatalf("pass %+v err=%v", pass, err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	defer func() {
		if n := view.MetadataWorkUsedForTesting(); n != 0 {
			t.Fatalf("leaked work %d", n)
		}
	}()
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	keys := []string{b.ID, a.ID}
	recovery := metadataLogicalRecovery{store: view, ctx: ctx, workspace: w.URLKey, tx: tx}
	observed := func(calls *int) context.Context {
		return WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			for _, arg := range args {
				if key, ok := arg.(string); ok && key == projectProgressKind {
					*calls++
					break
				}
			}
		})
	}
	expand := func(page *coldProgressPage, calls *int) []byte {
		t.Helper()
		owner := &ResourceRead{store: view}
		defer owner.Close()
		var out bytes.Buffer
		for _, key := range keys {
			if err := owner.transcodeProjectSplitRows(observed(calls), tx, w.URLKey, key, projectSplitComplete, false, &out, nil, nil, page); err != nil {
				t.Fatal(err)
			}
		}
		return out.Bytes()
	}
	var before, after int
	reference := expand(nil, &before)
	recovery.ctx = observed(&after)
	page, err := recovery.coldProgressRows(projectSplitComplete, keys)
	if err != nil {
		t.Fatal(err)
	}
	defer page.close()
	if !bytes.Equal(reference, expand(page, &after)) {
		t.Fatal("expanded bytes differ")
	}
	if f.dialect == "sqlite" {
		if page != nil || before != 10 || after != 10 {
			t.Fatalf("SQLite probes %d -> %d", before, after)
		}
	} else if page == nil || before != 4 || after != 1 {
		t.Fatalf("snapshot probes %d -> %d", before, after)
	}
	page.close()
	recovery.ctx = ctx
	// Use the actual recovery callback, including the private spool and
	// its work release. A builder error must never redo the append.
	appends := 0
	err = recovery.coldProjectPage(projectSplitComplete, keys, func(v reflect.Value) error {
		appends++
		return ErrMetadataWorkBudget
	})
	if !errors.Is(err, ErrMetadataWorkBudget) || appends != 1 {
		t.Fatalf("append calls %d err=%v", appends, err)
	}
	if f.dialect != "sqlite" {
		next := b
		next.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Value: 11}}
		writer := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, writer, w.URLKey, &b, &next); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		checkColdProjects(t, f, tx, a, b)
		b = next
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkColdProjects(t, f, nil, a, b)
}

func TestProjectSplitColdProgressFallback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	want := []domain.Project{
		{ID: "z"}, {ID: "a"}, {ID: "A"}, {ID: "á"}, {ID: "a "},
		{ID: "long", ProgressHistory: make([]domain.ProjectProgressHistoryPoint, 128)},
	}
	keys := make([]string, len(want))
	writer := projectSplitTx(t, f)
	for i := range want {
		keys[i] = want[i].ID
		want[i].IssueCountHistory = []domain.ProjectProgressHistoryPoint{{Value: float64(i)}}
		if err := f.writeProjectSplitProgress(ctx, writer, ws, nil, &want[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fixed", "moving", "mixed", "budget", "cancel", "repeated"} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if used := view.MetadataWorkUsedForTesting(); used != 0 {
					t.Fatalf("used=%d", used)
				}
			}()
			phase := projectSplitComplete
			opts := metadataReadOptions(f.dialect)
			scope := ctx
			ids := keys
			switch name {
			case "moving":
				opts = nil
			case "mixed":
				phase = projectSplitCompact
			case "budget":
				defer view.SetMetadataWorkLimitForTesting(1)()
			case "cancel":
				var cancel context.CancelFunc
				scope, cancel = context.WithCancel(ctx)
				cancel()
			case "repeated":
				ids = []string{"a", "a"}
			}
			tx, err := f.db.BeginTx(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			r := metadataLogicalRecovery{store: view, ctx: scope, workspace: ws, tx: tx}
			p, err := r.coldProgressRows(phase, ids)
			defer p.close()
			if name == "cancel" && tx.repeatableRead {
				if !errors.Is(err, context.Canceled) || p != nil {
					t.Fatal("did not cancel", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if name != "fixed" || !tx.repeatableRead {
				if p != nil {
					t.Fatal("read an ineligible page")
				}
				return
			}
			if p == nil || len(p.rows["long"]) != 0 {
				t.Fatal("expected a short-body page with a point-read exception")
			}
			pointQueries := 0
			read := WithSQLStatementObserver(ctx, func(string) { pointQueries++ })
			owner := &ResourceRead{store: view}
			defer owner.Close()
			for i, id := range keys {
				got, err := p.progress(read, tx, owner, ws, id, true)
				if err != nil || got == nil || !sameSplitProgress(got, &want[i]) {
					t.Fatalf("row %d err=%v", i, err)
				}
			}
			if pointQueries != 2 {
				t.Fatalf("large body point queries=%d", pointQueries)
			}
		})
	}
}

func TestProjectSplitColdProgressCorruption(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	writer := projectSplitTx(t, f)
	keys := []string{"a", "b", "extra", "columns", "unknown", "duplicate"}
	for _, id := range keys {
		project := domain.Project{ID: id}
		if err := f.writeProjectSplitProgress(ctx, writer, ws, nil, &project); err != nil {
			t.Fatal(err)
		}
		where, args := projectSplitProgressFilter(writer, ws, id)
		row := projectSplitProgressImage(&project)
		switch id {
		case "columns":
			if _, err := writer.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id='stale' WHERE "+where, args...); err != nil {
				t.Fatal(err)
			}
		case "extra":
			row.ID = "other"
			if err := writeContentRecord(ctx, writer, ws, projectProgressKind, id, row); err != nil {
				t.Fatal(err)
			}
		case "unknown", "duplicate":
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			prefix := []byte(`{"future":true,`)
			if id == "duplicate" {
				prefix = []byte(`{"projectId":"duplicate",`)
			}
			if _, err := writer.ExecContext(ctx, "UPDATE workspace_content_records SET data=? WHERE "+where, append([]any{append(prefix, raw[1:]...)}, args...)...); err != nil {
				t.Fatal(err)
			}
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
	for _, id := range []string{"extra", "columns", "unknown", "duplicate", "missing"} {
		t.Run(id, func(t *testing.T) {
			defer func() {
				if view.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("leaked work")
				}
			}()
			r := metadataLogicalRecovery{store: view, ctx: ctx, tx: tx, workspace: ws}
			page, err := r.coldProgressRows(projectSplitComplete, []string{"a", id, "b"})
			if err != nil {
				t.Fatal(err)
			}
			defer page.close()
			owner := &ResourceRead{store: view}
			defer owner.Close()
			got, err := page.progress(ctx, tx, owner, ws, id, true)
			want := errProjectSplitProgress
			if id == "missing" {
				want = sql.ErrNoRows
			}
			if got != nil || !errors.Is(err, want) {
				t.Fatalf("corrupt row accepted or wrong error %v", err)
			}
		})
	}
}
