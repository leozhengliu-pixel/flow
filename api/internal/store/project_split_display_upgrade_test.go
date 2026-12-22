package store

import (
	"bytes"
	"errors"
	"flow/api/internal/domain"
	"testing"
)

func TestProjectSplitDisplayUpgrade(t *testing.T) {
	ctx := t.Context()
	u := domain.User{ID: "retired-member", Name: "older name"}
	p := domain.Project{ID: "a", Lead: &u, Creator: &u, Comments: []domain.Comment{{ID: "child", Body: "keep"}}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	splitDetailCompactOne(t, f)
	raw := projectCompactData(t, f, p.ID)
	if !bytes.Contains(raw, []byte(`"lead":`)) {
		t.Fatal("missing legacy role fixture")
	}
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitCompact, projectSplitComplete}
	if err := f.verifyProjectSplitFinal(ctx, c); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("final scan accepted embedded roles: %v", err)
	}
	checkProjectCompactState(t, f, p.ID)
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "users", u.ID, u)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplitFinal(ctx, c); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("resolvable legacy row passed final scan: %v", err)
	}
	// Simulate a previously compressed row ahead of the maintenance cursor.
	splitDetailCompactPhase(t, f, projectSplitCompact)
	splitDetailCompactOne(t, f)
	got := projectCompactData(t, f, p.ID)
	prior := scrubCompactMarker(t, raw, p.ID)
	after := scrubCompactMarker(t, got, p.ID)
	if !after.v2 || after.serial != prior.serial+1 || after.shape != prior.shape || after.mask != prior.mask || bytes.Contains(got, []byte(`"lead":`)) {
		t.Fatal("failed to upgrade old roles")
	}
	if err := f.verifyProjectSplitFinal(ctx, c); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(splitWriteRecord(t, p).data, splitWriteRecord(t, expandedProgressFixture(t, f, p.ID)).data) {
		t.Fatal("changed logical project")
	}
}

func TestProjectSplitDisplayRepair(t *testing.T) {
	ctx := t.Context()
	u := domain.User{ID: "prior-member", Name: "legacy"}
	p := domain.Project{ID: "a", Creator: &u}
	f := projectCompactFixture(t, p, domain.Project{ID: "z"})
	w := f.data.Workspace
	splitDetailCompactOne(t, f)
	splitDetailCompactOne(t, f)
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitCompact, projectSplitCompact}
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	repair := func() (bool, error) { return f.RepairProjectSplitDisplay(ctx, w.URLKey, w.ID, p.ID, d) }
	if _, err := repair(); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("missing user accepted: %v", err)
	}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "users", u.ID, u)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := func() int64 {
		t.Helper()
		var seq int64
		if err := f.db.QueryRowContext(ctx, "SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?", w.ID).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	for _, want := range []bool{true, false} {
		before := head()
		got, err := repair()
		if err != nil || got != want || d.held {
			t.Fatalf("repair changed=%v err=%v", got, err)
		}
		checkProjectCompactState(t, f, "z")
		if want {
			before++
		}
		if head() != before {
			t.Fatal("unexpected journal advance")
		}
	}
	if err := f.verifyProjectSplitFinal(ctx, ProjectSplitChange{w.URLKey, w.ID, 4, 5}); err != nil {
		t.Fatal(err)
	}
}
