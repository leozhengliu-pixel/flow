package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func compactProgressFixture(t *testing.T, p domain.Project) scaleFixture {
	t.Helper()
	f := projectCompactFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Hour)
	if err != nil || pass.written != 1 {
		t.Fatalf("compact %+v: %v", pass, err)
	}
	return f
}

func expandedProgressFixture(t *testing.T, f scaleFixture, id string) domain.Project {
	t.Helper()
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	var buf bytes.Buffer
	state, err := readProjectSplitState(t.Context(), tx, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.writeExpandedProject(t.Context(), tx, f.data.Workspace.URLKey, id, state.phase, &buf); err != nil {
		t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(buf.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProjectSplitProgressCompactStream(t *testing.T) {
	ctx := t.Context()
	point := domain.ProjectProgressHistoryPoint{Date: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ScopeCount: 1}
	p := domain.Project{ID: "project", Name: "project", Comments: []domain.Comment{{ID: "c1", Body: "intact"}}, ProgressHistory: []domain.ProjectProgressHistoryPoint{point}}
	f := compactProgressFixture(t, p)
	w := f.data.Workspace
	prior := projectCompactData(t, f, p.ID)
	before, err := readMetadataStamp(ctx, f.db, w.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	point.ScopeCount = 2
	next := p
	next.ProgressHistory = []domain.ProjectProgressHistoryPoint{point}
	tx := projectSplitTx(t, f)
	if err := runSplitProgressStream(t, ctx, f, tx, p, next, true); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after, err := readMetadataStamp(ctx, f.db, w.URLKey)
	if err != nil || after.revision <= before.revision {
		t.Fatalf("metadata stamp %v -> %v: %v", before, after, err)
	}
	raw := projectCompactData(t, f, p.ID)
	if len(raw) != len(prior) || bytes.Equal(raw, prior) || bytes.Contains(raw, []byte(`"progressHistory"`)) {
		t.Fatal("wrong physical parent")
	}
	got := expandedProgressFixture(t, f, p.ID)
	if !sameSplitProgress(&got, &next) || len(got.Comments) != 1 || got.Comments[0].Body != "intact" {
		t.Fatal("wrong logical project")
	}
}

func TestProjectSplitProgressCompactMaintenance(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := domain.Project{ID: "p", Description: "preserved"}
	for n := range 4 {
		p.ProgressHistory = append(p.ProgressHistory, domain.ProjectProgressHistoryPoint{Date: start.AddDate(0, 0, n*7), ScopeCount: 1})
	}
	f := compactProgressFixture(t, p)
	w := f.data.Workspace
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	for _, unpack := range []bool{false, true} {
		rec, err := f.nextProjectProgressRecord(ctx, projectProgressRecord{}, unpack)
		if err != nil || rec != (projectProgressRecord{w.URLKey, p.ID}) {
			t.Fatalf("next=%+v err=%v", rec, err)
		}
		if changed, err := f.rewriteProjectProgress(ctx, rec, unpack); err != nil || !changed {
			t.Fatalf("unpack=%v changed=%v err=%v", unpack, changed, err)
		}
		if changed, err := f.rewriteProjectProgress(ctx, rec, unpack); err != nil || changed {
			t.Fatalf("repeat changed=%v err=%v", changed, err)
		}
		got := expandedProgressFixture(t, f, p.ID)
		if got.Description != p.Description || got.ProgressHistoryCompact == unpack || len(got.ProgressHistory) == 0 || unpack && len(got.ProgressHistory) != 4 {
			t.Fatalf("wrong history size=%d compact=%v", len(got.ProgressHistory), got.ProgressHistoryCompact)
		}
		if ids, err := f.pendingProjectProgressIDs(ctx, w.URLKey); err != nil || slices.Contains(ids, p.ID) {
			t.Fatalf("false backfill %v err=%v", ids, err)
		}
	}
}

func TestProjectSplitProgressCompactJob(t *testing.T) {
	for _, mode := range []string{"mixed", "complete", "missing"} {
		t.Run(mode, func(t *testing.T) {
			const id = "p21-project"
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: id, Name: "Selected"}}, nil)
			ctx, w := t.Context(), f.data.Workspace
			view := scaleIssuePersistenceView(t, f, true, false)
			scaleIssuePersistenceUpdate(t, view, w.URLKey, issue, true)
			job := claimProjectProgressFixture(t, view, w.URLKey)
			enableProjectSplitWrites(t, f)
			tx := projectSplitTx(t, f)
			if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitDualWrite}, projectSplitState{phase: projectSplitBackfill}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || page.completed != 1 {
				t.Fatalf("backfill %+v err=%v", page, err)
			}
			setPhase := func(phase int) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", phase, w.ID); err != nil {
					t.Fatal(err)
				}
			}
			setPhase(projectSplitCompact)
			if mode != "mixed" {
				pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Hour)
				if err != nil || pass.written != 1 {
					t.Fatalf("compact %+v: %v", pass, err)
				}
				if mode == "complete" {
					owner, stale := prepareProgressFixturePage(t, view, job)
					head := scaleHead(t, f)
					setPhase(projectSplitComplete)
					if err := view.publishProjectProgress(ctx, job, owner, stale); !errors.Is(err, ErrConcurrentWrite) || scaleHead(t, f) != head {
						t.Fatalf("published across phase change: %v", err)
					}
				} else {
					setPhase(projectSplitComplete)
				}
			}
			if mode == "missing" {
				if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", w.URLKey, projectProgressKind, id); err != nil {
					t.Fatal(err)
				}
			}
			before := projectCompactData(t, f, id)
			err := view.reconcileProjectProgress(ctx, job)
			if mode == "missing" {
				var jobs int
				if err == nil || !bytes.Equal(before, projectCompactData(t, f, id)) {
					t.Fatal("missing singleton was repaired by a progress job")
				}
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&jobs); err != nil || jobs != 1 {
					t.Fatalf("jobs=%d err=%v", jobs, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after := projectCompactData(t, f, id)
			if mode == "complete" && (len(before) != len(after) || bytes.Equal(before, after) || bytes.Contains(after, []byte(`"progressHistory"`))) {
				t.Fatal("marker write did not preserve compact shape")
			}
			got := expandedProgressFixture(t, f, id)
			if got.Name != "Selected" || len(got.ProgressHistory) == 0 {
				t.Fatal("missing derived history")
			}
			checkProjectSplitProgress(t, f, got)
		})
	}
}

func TestProjectSplitProgressCompactSerialOverflow(t *testing.T) {
	target := compactProgressTarget{marker: projectSplitCompactMarker{serial: ^uint64(0)}, span: metadataCollectionRange{size: 47}}
	if err := target.patch(t.Context(), nil, "p", splitProgressRanges{}, 0); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatal(err)
	}
}
