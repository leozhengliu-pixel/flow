package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type phaseDeploymentProbe struct {
	pool            *SQLiteStore
	change          ProjectSplitChange
	held            bool
	releases, calls int
	reject          error
	noRelease       bool
}

func (p *phaseDeploymentProbe) HoldProjectSplit(_ context.Context, s *SQLiteStore, c ProjectSplitChange) (func(), error) {
	p.calls++
	if p.held || p.pool != s || p.change != c {
		return nil, ErrConcurrentWrite
	}
	if p.reject != nil || p.noRelease {
		return nil, p.reject
	}
	p.held = true
	return func() { p.releases++; p.held = false }, nil
}

func TestProjectSplitPhaseSequence(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	m := &DatabaseMaintenance{store: f.SQLiteStore}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", "p", domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one", Body: "hello"}}})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	for from := projectSplitEmbedded; from < projectSplitReadRows; from++ {
		c := ProjectSplitChange{w.URLKey, w.ID, from, from + 1}
		d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
		if from == projectSplitBackfill {
			batch, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
			if err != nil || batch.completed != 1 || batch.checkpoint != "p" {
				t.Fatalf("backfill %+v: %v", batch, err)
			}
			// A stale maintenance request cannot rewind this checkpoint.
			stale := ProjectSplitChange{w.URLKey, w.ID, projectSplitDualWrite, projectSplitBackfill}
			if err := m.AdvanceProjectSplit(ctx, stale, &phaseDeploymentProbe{pool: f.SQLiteStore, change: stale}); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("stale backfill restart: %v", err)
			}
			if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "p" {
				t.Fatalf("checkpoint %+v: %v", state, err)
			}
			head = scaleHead(t, f)
		}
		writes, statements := 0, 0
		probe := WithSQLStatementObserver(ctx, func(q string) {
			statements++
			if !d.held {
				t.Fatal("SQL without a deployment hold")
			}
			if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
				writes++
			}
			if from < projectSplitBackfill && (strings.Contains(q, " FROM workspace_metadata_records ") || strings.Contains(q, " FROM workspace_content_records ")) {
				t.Fatalf("unexpected child scan: %s", q)
			}
		})
		if err := m.AdvanceProjectSplit(probe, c, d); err != nil {
			t.Fatalf("advance %+v: %v", c, err)
		}
		if d.calls != 1 || d.releases != 1 || d.held || writes != 1 || from < projectSplitBackfill && statements > 24 {
			t.Fatalf("hold=%+v writes=%d statements=%d", d, writes, statements)
		}
		state, err := readProjectSplitState(ctx, f.db, w.ID)
		if err != nil || state != (projectSplitState{phase: c.To}) || scaleHead(t, f) != head {
			t.Fatalf("unexpected state %+v: %v", state, err)
		}
		if err := m.AdvanceProjectSplit(ctx, c, d); !errors.Is(err, ErrConcurrentWrite) || d.releases != 2 {
			t.Fatalf("duplicate %+v: %v", c, err)
		}
	}
}

func TestProjectSplitPhaseDeployment(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitEmbedded, projectSplitDualWrite}
	probe := WithSQLStatementObserver(ctx, func(q string) { t.Fatalf("unexpected SQL %s", q) })
	for _, pair := range [][2]int{{0, 0}, {0, 2}, {1, 0}, {-1, 0}, {3, 4}, {4, 5}} {
		bad := ProjectSplitChange{w.URLKey, w.ID, pair[0], pair[1]}
		d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: bad}
		if err := f.AdvanceProjectSplit(probe, bad, d); !errors.Is(err, ErrMetadataRecordQuery) || d.calls != 0 {
			t.Fatalf("unexpected phase request %+v: %v", bad, err)
		}
	}
	if err := f.AdvanceProjectSplit(probe, c, nil); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("nil deployment: %v", err)
	}
	for _, d := range []*phaseDeploymentProbe{
		{pool: f.SQLiteStore, change: c, reject: ErrBoundedMetadataCoverage},
		{pool: f.SQLiteStore, change: c, noRelease: true},
	} {
		if err := f.AdvanceProjectSplit(probe, c, d); !errors.Is(err, ErrBoundedMetadataCoverage) || d.releases != 0 || d.calls != 1 {
			t.Fatalf("bad hold %+v: %v", d, err)
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	err := f.AdvanceProjectSplit(WithSQLStatementObserver(cancelCtx, func(q string) {
		if !d.held {
			t.Fatal("unprotected statement")
		}
		if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
			cancel()
		}
	}), c, d)
	cancel()
	if err == nil || d.held || d.releases != 1 {
		t.Fatalf("cancelled hold %+v: %v", d, err)
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.phase != 0 {
		t.Fatalf("cancelled state %+v: %v", state, err)
	}
}

func TestProjectSplitPhasePoolPreparation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	if err := f.PrepareProjectSplitReads(ctx, w.URLKey, w.ID); err == nil {
		t.Fatal("prepared before backfill")
	}
	tx := projectSplitTx(t, f)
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
	// Simulate a pool opened before a peer enabled backfill. No other
	// requests use this fixture's connection pool.
	f.db.projectSplitReads.Store(false)
	c := ProjectSplitChange{w.URLKey, w.ID, 2, 3}
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	if err := f.AdvanceProjectSplit(ctx, c, d); !errors.Is(err, ErrBoundedMetadataCoverage) || d.calls != 0 {
		t.Fatalf("unprepared pool: %v", err)
	}
	if err := f.PrepareProjectSplitReads(ctx, w.URLKey, w.ID+"-wrong"); err == nil || f.db.projectSplitReads.Load() {
		t.Fatalf("wrong identity: %v", err)
	}
	if err := f.PrepareProjectSplitReads(ctx, w.URLKey, w.ID); err != nil || !f.db.projectSplitReads.Load() {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.AdvanceProjectSplit(ctx, c, d); err != nil || d.releases != 1 {
		t.Fatalf("prepared hold %+v: %v", d, err)
	}
}

func TestProjectSplitPhaseRecheck(t *testing.T) {
	for _, mode := range []string{"coverage", "generation", "competing advance", "new head"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, w := t.Context(), f.data.Workspace
			c := ProjectSplitChange{w.URLKey, w.ID, 0, 1}
			d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
			trigger := "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=? FOR SHARE NOWAIT"
			if f.dialect == "sqlite" {
				trigger = "UPDATE project_split_state SET phase=phase WHERE workspace_id=? AND phase=?"
			}
			injected := false
			var restore func()
			defer func() {
				if restore != nil {
					restore()
				}
			}()
			one := func(q string, args ...any) {
				result, err := f.db.ExecContext(ctx, q, args...)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("affected %d: %v", n, err)
				}
			}
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
					t.Fatal("stale phase update attempted")
				}
				if q != trigger || injected {
					return
				}
				injected = true
				switch mode {
				case "coverage":
					one("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", w.URLKey)
					restore = func() { one("DELETE FROM record_journal_coverage WHERE workspace_key=?", w.URLKey) }
				case "generation":
					var old string
					if err := f.db.QueryRowContext(ctx, projectBackfillGenerationSQL).Scan(&old); err != nil {
						t.Fatal(err)
					}
					next := idgen.New("rjg-")
					const swap = "UPDATE record_journal_mode SET generation=? WHERE id=1 AND generation=?"
					one(swap, next, old)
					restore = func() { one(swap, old, next) }
				case "competing advance":
					tx := projectSplitTx(t, f)
					if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{}, projectSplitState{phase: 1}); err != nil {
						t.Fatal(err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				case "new head":
					tx := projectSplitTx(t, f)
					journalScalePut(t, tx, w.URLKey, "projects", "arrived", domain.Project{ID: "arrived"})
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
			})
			err := f.AdvanceProjectSplit(probe, c, d)
			want := ErrConcurrentWrite
			if mode == "coverage" || mode == "generation" {
				want = ErrRecordJournalCoverage
			}
			if !injected || !errors.Is(err, want) || d.releases != 1 || d.held {
				t.Fatalf("injected=%v hold=%+v error=%v", injected, d, err)
			}
			state, err := readProjectSplitState(ctx, f.db, w.ID)
			expected := 0
			if mode == "competing advance" {
				expected = 1
			}
			if err != nil || state.phase != expected {
				t.Fatalf("state %+v: %v", state, err)
			}
		})
	}
}

func TestProjectSplitPhaseHeldWriter(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := openJournalScaleDatabase(t, config)
	ctx, w := t.Context(), f.data.Workspace
	c := ProjectSplitChange{w.URLKey, w.ID, 1, 2}
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{}, projectSplitState{phase: 1}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writer := projectSplitTx(t, f)
	if _, err := writer.lockProjectSplitState(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	if err := f.AdvanceProjectSplit(ctx, c, d); !errors.Is(err, ErrConcurrentWrite) || d.releases != 1 {
		t.Fatalf("active writer: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := f.AdvanceProjectSplit(ctx, c, d); err != nil || d.releases != 2 {
		t.Fatalf("writer released: %v", err)
	}
}
