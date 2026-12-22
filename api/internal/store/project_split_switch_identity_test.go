package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Inject on a second connection after the last observation has closed, but
// before the switch has read or locked anything. Even a complete scan cannot
// authorize a different root, a new journal generation or incomplete coverage.
func TestProjectSplitCutoverFinalIdentity(t *testing.T) {
	for _, change := range []string{"workspace key", "generation", "coverage"} {
		t.Run(change, func(t *testing.T) {
			f := verifiedProjectFixture(t, domain.Project{ID: "p"})
			ctx, w := t.Context(), f.data.Workspace
			before, err := readProjectSplitState(ctx, f.db, w.ID)
			if err != nil || before != (projectSplitState{projectSplitBackfill, "p"}) {
				t.Fatalf("initial state %+v: %v", before, err)
			}
			first := "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=? FOR SHARE NOWAIT"
			if f.dialect == "sqlite" {
				first = "UPDATE project_split_state SET phase=phase WHERE workspace_id=? AND phase=?"
			}
			one := func(query string, args ...any) {
				t.Helper()
				result, err := f.db.ExecContext(ctx, query, args...)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("affected %d rows: %v", n, err)
				}
			}
			var restore func()
			defer func() {
				if restore != nil {
					restore()
				}
			}()
			d := &testProjectDeployment{id: w.ID}
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if !d.held {
					t.Fatal("deployment hold released before cutover finished")
				}
				if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
					t.Fatal("attempted phase advance after identity change")
				}
				if q != first || restore != nil {
					return
				}
				switch change {
				case "workspace key":
					next := w
					next.URLKey = idgen.New("split-move-")
					if _, err := f.UpdateWorkspace(ctx, w.URLKey, next); err != nil {
						t.Fatal(err)
					}
					restore = func() {
						if _, err := f.UpdateWorkspace(ctx, next.URLKey, w); err != nil {
							t.Fatal(err)
						}
					}
				case "generation":
					var old string
					if err := f.db.QueryRowContext(ctx, projectBackfillGenerationSQL).Scan(&old); err != nil {
						t.Fatal(err)
					}
					const swap = "UPDATE record_journal_mode SET generation=? WHERE id=1 AND generation=?"
					next := idgen.New("rjg-")
					one(swap, next, old)
					restore = func() { one(swap, old, next) }
				case "coverage":
					one("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", w.URLKey)
					restore = func() { one("DELETE FROM record_journal_coverage WHERE workspace_key=?", w.URLKey) }
				}
			})
			err = f.switchProjectSplitReads(probe, w.URLKey, w.ID, d)
			if restore == nil || d.held || d.released != 1 {
				t.Fatalf("injected=%t deployment=%+v err=%v", restore != nil, d, err)
			}
			if change == "workspace key" {
				// The rename also moves the journal. Require rejection at the root.
				if !errors.Is(err, ErrConcurrentWrite) || !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("stale workspace key: %v", err)
				}
			} else if !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("stale journal: %v", err)
			}
			if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != before {
				t.Fatalf("state %+v want %+v: %v", got, before, err)
			}
		})
	}
}
