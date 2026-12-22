package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

type testProjectDeployment struct {
	id       string
	held     bool
	released int
	reject   error
}

func (d *testProjectDeployment) holdProjectSplitReaders(ctx context.Context, id string) (func(), error) {
	if d.reject != nil {
		return nil, d.reject
	}
	if id != d.id || d.held {
		return nil, ErrConcurrentWrite
	}
	d.held = true
	return func() { d.held = false; d.released++ }, nil
}

func TestProjectSplitCutover(t *testing.T) {
	for _, tc := range []string{"empty", "ready", "unavailable", "duplicate", "missing team field", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one"}}}
			var projects []domain.Project
			if tc != "empty" {
				projects = []domain.Project{p}
			}
			f := verifiedProjectFixture(t, projects...)
			ctx, w := t.Context(), f.data.Workspace
			if tc == "missing team field" {
				tx := projectSplitTx(t, f)
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				raw = []byte(strings.Replace(string(raw), `"teamIds":null,`, "", 1))
				if strings.Contains(string(raw), `"teamIds"`) {
					t.Fatal("fixture retained team field")
				}
				journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(raw))
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			before, err := readProjectSplitState(ctx, f.db, w.ID)
			if err != nil {
				t.Fatal(err)
			}
			head := scaleHead(t, f)
			if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, nil); err == nil {
				t.Fatal("missing deployment hold")
			}
			d := &testProjectDeployment{id: w.ID}
			if tc == "unavailable" {
				d.reject = ErrBoundedMetadataCoverage
			}
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			updates := 0
			probe := WithSQLStatementObserver(run, func(q string) {
				if !d.held {
					t.Fatal("released deployment hold before finishing")
				}
				if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
					updates++
					if tc == "cancel" {
						cancel()
					}
				}
			})
			err = f.switchProjectSplitReads(probe, w.URLKey, w.ID, d)
			success := tc == "ready" || tc == "empty" || tc == "duplicate"
			if success != (err == nil) || d.held || d.reject == nil && d.released != 1 || d.reject != nil && d.released != 0 {
				t.Fatalf("hold=%+v error=%v", d, err)
			}
			if tc == "missing team field" && !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("wrong projection error: %v", err)
			}
			if success && updates != 1 {
				t.Fatalf("phase updates=%d", updates)
			}
			if tc == "duplicate" {
				if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, d); !errors.Is(err, ErrConcurrentWrite) || d.released != 2 {
					t.Fatalf("repeated cutover: %v", err)
				}
			}
			want := before
			if success {
				want = projectSplitState{phase: projectSplitReadRows}
			}
			if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != want || scaleHead(t, f) != head {
				t.Fatalf("phase or journal changed unexpectedly: %+v want %+v err=%v", state, want, err)
			}
		})
	}
}

// Mutate after the final read-only observation. A separate connection can
// finish before the switch acquires the exclusive phase row, even after
// the first root read has fixed a snapshot under repeatable read.
func TestProjectSplitCutoverLateWrite(t *testing.T) {
	for _, action := range []string{"commit", "rollback", "checkpoint", "held"} {
		t.Run(action, func(t *testing.T) {
			p := domain.Project{ID: "p"}
			f := verifiedProjectFixture(t, p)
			if action == "held" && f.dialect == "sqlite" {
				t.Skip("requires independent row locks")
			}
			ctx, w := t.Context(), f.data.Workspace
			d := &testProjectDeployment{id: w.ID}
			injected := false
			trigger := "SELECT phase,checkpoint FROM project_split_state WHERE workspace_id=? FOR UPDATE NOWAIT"
			if f.dialect == "sqlite" {
				trigger = "UPDATE project_split_state SET phase=phase"
			}
			var held *sqlTx
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if injected || !strings.HasPrefix(q, trigger) {
					return
				}
				injected = true
				tx := projectSplitTx(t, f)
				if action == "checkpoint" {
					if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{projectSplitBackfill, p.ID}, projectSplitState{projectSplitBackfill, "q"}); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := tx.lockProjectSplitState(ctx, w.ID); err != nil {
						t.Fatal(err)
					}
					if action == "held" {
						held = tx
						return
					}
					after := p
					after.ScopeHistory = []domain.ProjectProgressHistoryPoint{{Value: 42}}
					if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, &p, &after); err != nil {
						t.Fatal(err)
					}
				}
				if action == "rollback" {
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
				} else if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			})
			err := f.switchProjectSplitReads(probe, w.URLKey, w.ID, d)
			if held != nil {
				if err := held.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if !injected || d.held || d.released != 1 {
				t.Fatalf("injected=%t hold=%+v err=%v", injected, d, err)
			}
			want := projectSplitState{projectSplitBackfill, p.ID}
			if action == "rollback" {
				want = projectSplitState{phase: projectSplitReadRows}
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if action == "checkpoint" {
					want.checkpoint = "q"
				}
				if !errors.Is(err, ErrConcurrentWrite) && !errors.Is(err, ErrRecordJournalCoverage) {
					t.Fatalf("stale switch: %v", err)
				}
			}
			if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != want {
				t.Fatalf("got %+v want %+v err=%v", got, want, err)
			}
		})
	}
}

func TestProjectSplitCutoverRequiresHoldAtScan(t *testing.T) {
	f := verifiedProjectFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	d := &testProjectDeployment{id: w.ID, reject: ErrBoundedMetadataCoverage}
	statements := 0
	probe := WithSQLStatementObserver(ctx, func(string) { statements++ })
	if err := f.scanProjectSplit(probe, w.URLKey, w.ID, d); !errors.Is(err, ErrBoundedMetadataCoverage) || statements != 0 {
		t.Fatalf("unavailable deployment hold: statements=%d error=%v", statements, err)
	}
}
