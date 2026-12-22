package store

import (
	"flow/api/internal/domain"
	"testing"
)

func TestProjectSplitProgressMirror(t *testing.T) {
	f := journalScaleDatabase(t)
	enableProjectSplitWrites(t, f)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "mirror", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}, ProgressHistoryCompact: true}
	key := metadataRecordKey{"projects", p.ID}
	save := func() {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := writeMetadataRecordRow(ctx, tx, ws, key, splitWriteRecord(t, p), nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		checkProjectSplitProgress(t, f, p)
	}
	save()
	version := func() string {
		t.Helper()
		v, deleted, err := f.RecordVersion(ctx, ws, projectSplitProgressKey(p.ID))
		if err != nil || deleted {
			t.Fatalf("missing mirror: %v", err)
		}
		return v
	}
	before := version()
	p.Summary = "unchanged history"
	save()
	if version() != before {
		t.Fatal("summary rewrote project progress")
	}
	p.ProgressHistory[0].Value = 8
	save()
	if version() == before {
		t.Fatal("history update missing from journal")
	}
	tx := projectSplitTx(t, f)
	if err := deleteMetadataRecordRow(ctx, tx, ws, key); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, deleted, err := f.RecordVersion(ctx, ws, projectSplitProgressKey(p.ID)); err != nil || !deleted {
		t.Fatalf("live history after project deletion: %v", err)
	}
	save()
}
