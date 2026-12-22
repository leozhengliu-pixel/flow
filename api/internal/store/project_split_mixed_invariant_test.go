package store

import (
	"bytes"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitMixedInvariant(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "mixed", TeamIDs: []string{"team"}, Milestones: []domain.ProjectMilestone{{ID: "mile", Name: "before"}}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	old := projectCompactData(t, f, p.ID)
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET checkpoint=? WHERE workspace_id=?", p.ID, w.ID); err != nil {
		t.Fatal(err)
	}
	tx := projectSplitTx(t, f)
	p.Milestones[0].Name = "after"
	err := writeMetadataRecordRow(ctx, tx, w.URLKey, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil)
	tx.Rollback()
	if !errors.Is(err, errProjectChildRows) {
		t.Fatalf("legacy row behind checkpoint: %v", err)
	}
	if !bytes.Equal(old, projectCompactData(t, f, p.ID)) {
		t.Fatal("replaced a legacy row behind checkpoint")
	}
}

func TestProjectSummaryLegacyMarkerValue(t *testing.T) {
	f, _, _ := coldIncrementalFixture(t)
	a := &smallRecordAttempt{store: f.SQLiteStore, owner: &ResourceRead{store: f.SQLiteStore}}
	defer a.owner.Close()
	fence := &projectResourceFence{}
	for _, s := range []string{`{"summary":"_flowProjectSplit"}`, `{"comments":[{"_flowProjectSplit":false}]}`} {
		raw, err := fence.summaryProjectImage(t.Context(), a, []byte(s))
		if err != nil || string(raw) != s {
			t.Fatalf("marker outside parent keys: %v", err)
		}
	}
	if _, err := fence.summaryProjectImage(t.Context(), a, []byte(`{"_flowProjectSplit":false}`)); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("accepted physical parent: %v", err)
	}
}

func TestProjectSplitMixedMissingChild(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "mixed", TeamIDs: []string{"team"}, Milestones: []domain.ProjectMilestone{{ID: "mile", Name: "before"}}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	key := projectMilestoneKey(p.ID, "mile")
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", w.URLKey, key.Kind, key.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = projectSplitTx(t, f)
	defer tx.Rollback()
	p.Summary = "update"
	if err := writeMetadataRecordRow(ctx, tx, w.URLKey, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err == nil || tx.writeErr == nil {
		t.Fatal("missing unchanged child accepted")
	}
}

func TestProjectSplitMixedSerialLimit(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "serial", TeamIDs: []string{"team"}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	tx := projectSplitTx(t, f)
	physical, release, err := tx.compactReplacement(ctx, p.ID, ^uint64(0), splitWriteRecord(t, p).data)
	defer release()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", physical, w.URLKey, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = projectSplitTx(t, f)
	defer tx.Rollback()
	if err := writeMetadataRecordRow(ctx, tx, w.URLKey, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); !errors.Is(err, errProjectSplitMismatch) || tx.writeErr == nil {
		t.Fatalf("serial wrapped: %v", err)
	}
}
