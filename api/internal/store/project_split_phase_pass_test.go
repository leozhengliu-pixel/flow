package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitPhaseStatus(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	if _, err := f.db.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	count := 0
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if !strings.HasPrefix(q, "SELECT ") || !strings.Contains(q, "LEFT JOIN project_split_state") {
			t.Fatalf("unexpected statement %s", q)
		}
		count++
	})
	inspection := &DatabaseInspection{store: f.SQLiteStore}
	if status, err := inspection.ProjectSplitStatus(probe, w.URLKey, w.ID); err != nil || status != (ProjectSplitStatus{}) || count != 1 {
		t.Fatalf("missing row status %+v statements %d: %v", status, count, err)
	}
	if got := countWhere(t, f.SQLiteStore, "project_split_state", "workspace_id", w.ID); got != 0 {
		t.Fatalf("created %d rows", got)
	}
	if _, err := f.ProjectSplitStatus(ctx, w.URLKey, w.ID+"-wrong"); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("identity: %v", err)
	}
	if _, err := f.ProjectSplitStatus(ctx, w.URLKey+"\x00", w.ID); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("alias: %v", err)
	}
}

func TestProjectSplitPhaseBackfill(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one", Body: "before"}}}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: ProjectSplitChange{w.URLKey, w.ID, 2, 2}}
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if !d.held {
			t.Fatalf("unprotected pass: %s", q)
		}
	})
	for _, invalid := range []struct {
		max        int
		pause      time.Duration
		deployment ProjectSplitDeployment
	}{
		{0, time.Second, d}, {1, 0, d}, {1, time.Second, nil},
	} {
		if _, err := f.RunProjectSplitPass(probe, w.URLKey, w.ID, invalid.max, invalid.pause, invalid.deployment); !errors.Is(err, ErrMetadataRecordQuery) || d.calls != 0 {
			t.Fatalf("invalid pass %+v: %v", invalid, err)
		}
	}
	raw := &SQLiteStore{db: f.db, dialect: f.dialect}
	if _, err := raw.RunProjectSplitPass(probe, w.URLKey, w.ID, 1, time.Second, d); !errors.Is(err, ErrBoundedMetadataCoverage) || d.calls != 0 {
		t.Fatalf("unbounded pool: %v", err)
	}
	d.noRelease = true
	if _, err := f.RunProjectSplitPass(probe, w.URLKey, w.ID, 1, time.Second, d); !errors.Is(err, ErrBoundedMetadataCoverage) || d.releases != 0 {
		t.Fatalf("missing hold: %v", err)
	}
	d.noRelease = false
	first, err := f.RunProjectSplitPass(probe, w.URLKey, w.ID, 1, time.Hour, d)
	if err != nil || first.Batches != 1 || first.Completed != 1 || first.Written < 1 || first.Exhausted || d.releases != 1 || d.held {
		t.Fatalf("first pass %+v deployment %+v: %v", first, d, err)
	}
	m := &DatabaseMaintenance{store: f.SQLiteStore}
	if status, err := m.ProjectSplitStatus(ctx, w.URLKey, w.ID); err != nil || status != (ProjectSplitStatus{2, "p"}) {
		t.Fatalf("first status %+v: %v", status, err)
	}
	cancelled, cancel := context.WithCancel(probe)
	cancel()
	if _, err := f.RunProjectSplitPass(cancelled, w.URLKey, w.ID, 1, time.Second, d); !errors.Is(err, context.Canceled) || d.releases != 1 {
		t.Fatalf("cancelled pass: %v", err)
	}
	next, err := f.RunProjectSplitPass(probe, w.URLKey, w.ID, 1, time.Hour, d)
	if err != nil || next != (ProjectSplitPass{Batches: 1, Exhausted: true}) || d.releases != 2 || d.held {
		t.Fatalf("resume %+v deployment %+v: %v", next, d, err)
	}
	// Exhaustion and counts cannot certify the body of a child row.
	tx := projectSplitTx(t, f)
	p.Comments[0].Body = "after"
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d.change.To = projectSplitReadRows
	if err := f.AdvanceProjectSplit(probe, d.change, d); !errors.Is(err, errProjectSplitMismatch) || d.releases != 3 || d.held {
		t.Fatalf("stale child accepted: %v", err)
	}
	if status, err := f.ProjectSplitStatus(ctx, w.URLKey, w.ID); err != nil || status != (ProjectSplitStatus{2, "p"}) {
		t.Fatalf("phase changed %+v: %v", status, err)
	}
}
