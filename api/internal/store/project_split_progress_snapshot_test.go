package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitProgressSnapshot(t *testing.T) {
	p := domain.Project{ID: "MixedCase", ScopeHistory: []domain.ProjectProgressHistoryPoint{}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}}
	f := compactProgressFixture(t, p)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	raw := projectCompactData(t, f, p.ID)
	index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{input: bytes.NewReader(raw), size: int64(len(raw))}, p.ID, projectSplitCompact)
	if err != nil || !index.compact {
		t.Fatal("expected compact parent", err)
	}
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	expand := func(snapshot bool, want int) []byte {
		t.Helper()
		owner := &ResourceRead{store: view}
		defer owner.Close()
		calls := 0
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(_ string, args []any) {
			for _, arg := range args {
				if key, ok := arg.(string); ok && key == projectProgressKind {
					calls++
					break
				}
			}
		})
		var out bytes.Buffer
		w := projectSplitCompactWriter{ctx: observed, out: &out}
		read := w.expand
		if snapshot {
			read = w.expandSnapshot
		}
		if err := read(index, owner, tx, ws, p.ID); err != nil || calls != want {
			t.Fatalf("snapshot=%t progress SQL=%d want=%d err=%v", snapshot, calls, want, err)
		}
		return out.Bytes()
	}
	if !bytes.Equal(expand(false, 4), expand(true, 2)) {
		t.Fatal("snapshot changed logical project bytes")
	}
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("retained snapshot scratch")
	}
}

func TestProjectSplitProgressSnapshotChecks(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	p := domain.Project{ID: "MixedCase", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 5}}}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, ws, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	cases := []string{"extra", "columns", "missing", "unknown", "duplicate", "cancel", "budget"}
	if f.dialect == "sqlite" {
		cases = append(cases, "text")
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			// Stage each malformed preimage privately and keep it fixed through
			// both probes. Never commit the damaged row to the shared fixture.
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			where, args := projectSplitProgressFilter(tx, ws, p.ID)
			change := func(sql string, vars ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, sql+" WHERE "+where, append(vars, args...)...); err != nil {
					t.Fatal(err)
				}
			}
			row := projectSplitProgressImage(&p)
			want := errProjectSplitProgress
			scope := ctx
			switch name {
			case "extra":
				row.ID = "other"
				if err := writeContentRecord(ctx, tx, ws, projectProgressKind, p.ID, row); err != nil {
					t.Fatal(err)
				}
			case "columns":
				change("UPDATE workspace_content_records SET owner_id='stale'")
			case "text":
				change("UPDATE workspace_content_records SET data=CAST(data AS TEXT)")
			case "missing":
				change("DELETE FROM workspace_content_records")
				want = sql.ErrNoRows
			case "duplicate", "unknown":
				raw, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				prefix := []byte(`{"future":true,`)
				if name == "duplicate" {
					prefix = []byte(`{"projectId":"MixedCase",`)
				}
				change("UPDATE workspace_content_records SET data=?", append(prefix, raw[1:]...))
			case "cancel":
				stopped, cancel := context.WithCancel(ctx)
				defer cancel()
				scope = WithSQLStatementObserver(stopped, func(q string) {
					if strings.HasPrefix(q, "SELECT data FROM workspace_content_records") {
						cancel()
					}
				})
				want = context.Canceled
			case "budget":
				defer view.SetMetadataWorkLimitForTesting(1)()
				want = ErrMetadataWorkBudget
			}
			owner := &ResourceRead{store: view}
			got, err := view.readProjectProgressRow(scope, tx, owner, ws, p.ID, true)
			owner.Close()
			if got != nil || !errors.Is(err, want) || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatalf("read returned project=%t err=%v want=%v", got != nil, err, want)
			}
		})
	}
}

func TestProjectSplitProgressSnapshotPeer(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	old := domain.Project{ID: "probe", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 3}}}
	next := domain.Project{ID: old.ID, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 4}}}
	put := func(prior, project *domain.Project) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, ws, prior, project); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put(nil, &old)
	changed := false
	during := WithSQLStatementObserver(ctx, func(q string) {
		if !changed && strings.HasPrefix(q, "SELECT data FROM workspace_content_records") {
			changed = true
			put(&old, &next)
		}
	})
	check := func(scope context.Context, want domain.Project) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		got, err := f.readProjectProgressRow(scope, tx, owner, ws, old.ID, true)
		if err != nil || got == nil || !reflect.DeepEqual(got.ProgressHistory, want.ProgressHistory) {
			t.Fatal("crossed a progress generation", err)
		}
	}
	check(during, old)
	if !changed {
		t.Fatal("peer did not commit")
	}
	check(ctx, next)
}
