package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitPhaseCompaction(t *testing.T) {
	f := verifiedProjectFixture(t, domain.Project{ID: "a", Comments: []domain.Comment{{ID: "one", Body: "stay"}}})
	ctx, w := t.Context(), f.data.Workspace
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	c := ProjectSplitChange{w.URLKey, w.ID, 3, 4}
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	if err := f.AdvanceProjectSplitFinal(ctx, c, d); err != nil || d.releases != 1 || d.held {
		t.Fatalf("start: %v %+v", err, d)
	}
	checkProjectCompactState(t, f, "")
	run := func() (ProjectSplitPass, error) {
		return f.RunProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Millisecond, d)
	}
	if _, err := run(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("wrong hold: %v", err)
	}
	d.change.From = 4
	d.noRelease = true
	if _, err := run(); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("nil release: %v", err)
	}
	d.noRelease = false
	checkProjectCompactState(t, f, "")
	if p, err := run(); err != nil || p != (ProjectSplitPass{Batches: 1, Completed: 1, Written: 1}) || d.held {
		t.Fatalf("pass %+v: %v", p, err)
	}
	checkProjectCompactState(t, f, "a")
	if p, err := run(); err != nil || p != (ProjectSplitPass{Batches: 1, Exhausted: true}) || d.held {
		t.Fatalf("exhaustion %+v: %v", p, err)
	}
	checkProjectCompactState(t, f, "a")
	d.change.To = 5
	if err := f.AdvanceProjectSplitFinal(ctx, d.change, d); err != nil || d.releases != 4 || d.held {
		t.Fatalf("finish: %v %+v", err, d)
	}
	if after, err := f.ProjectSplitStatus(ctx, w.URLKey, w.ID); err != nil || after != (ProjectSplitStatus{Phase: 5}) {
		t.Fatalf("status %+v: %v", after, err)
	}
	d.change.To = 4
	if _, err := run(); !errors.Is(err, ErrConcurrentWrite) || d.held {
		t.Fatalf("late pass: %v", err)
	}
}
