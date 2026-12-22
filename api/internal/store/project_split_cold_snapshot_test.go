package store

import (
	"bytes"
	"database/sql"
	"flow/api/internal/domain"
	"testing"
)

func TestProjectSplitColdSnapshotProgress(t *testing.T) {
	p := domain.Project{ID: "ColdSnapshot", ScopeHistory: []domain.ProjectProgressHistoryPoint{}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}}
	f := compactProgressFixture(t, p)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	expand := func(options *sql.TxOptions, want int) []byte {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		state, err := readProjectSplitState(ctx, tx, f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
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
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		if err := owner.writeExpandedProject(observed, tx, ws, p.ID, state.phase, &out); err != nil || calls != want {
			t.Fatalf("options=%v progress SQL=%d want=%d error=%v", options, calls, want, err)
		}
		return out.Bytes()
	}
	ordinary := 4
	if f.dialect == "sqlite" {
		// The required TEXT/BLOB alias probe also checks the progress kind.
		ordinary++
	}
	reference := expand(nil, ordinary)
	want := ordinary
	if f.dialect != "sqlite" {
		want = 2
		for _, opts := range []*sql.TxOptions{{ReadOnly: true, Isolation: sql.LevelReadCommitted}, {Isolation: sql.LevelRepeatableRead}} {
			if !bytes.Equal(reference, expand(opts, 4)) {
				t.Fatal("moving transaction changed project bytes")
			}
		}
	}
	if !bytes.Equal(reference, expand(metadataReadOptions(f.dialect), want)) {
		t.Fatal("snapshot changed project bytes")
	}
}
