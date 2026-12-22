package store

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Write a real project with children after the dual-write barrier. Keep
// the other parents in the legacy format to exercise the mixed phase.
func summaryCompactFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	w := f.data.Workspace
	enableProjectSplitWrites(t, f)
	var p domain.Project
	if err := json.Unmarshal(projectCompactData(t, f, summaryProjectID), &p); err != nil {
		t.Fatal(err)
	}
	p.Comments = []domain.Comment{{ID: "summary-comment", Body: "original"}}
	p.DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "summary-revision", Description: "earlier"}}
	p.Milestones = []domain.ProjectMilestone{{ID: "summary-milestone", Name: "original"}}
	p.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: time.Unix(86400, 0).UTC(), Value: 7}}
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitDualWrite}, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		batch, err := f.backfillProjectSplit(ctx, ws, w.ID, projectSplitBatchParents)
		if err != nil {
			t.Fatal(err)
		}
		if batch.exhausted {
			break
		}
		if i == 9 {
			t.Fatal("backfill stalled")
		}
	}
	splitDetailCompactPhase(t, f, projectSplitCompact)
	for i := 0; i < 32; i++ {
		if bytes.Contains(projectCompactData(t, f, p.ID), []byte(projectSplitCompactKey)) {
			break
		}
		splitDetailCompactOne(t, f)
	}
	original := projectCompactData(t, f, p.ID)
	if !bytes.Contains(original, []byte(projectSplitCompactKey)) {
		t.Fatal("missing marker")
	}
	return f, view, ws
}
func TestProjectSummaryCompactChildren(t *testing.T) {
	f, view, ws := summaryCompactFixture(t)
	ctx := t.Context()
	for i, summary := range []string{"peer behind", "exact installed"} {
		if i == 1 {
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
		}
		var called int
		err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, summary, func(data *domain.Bootstrap) error {
			called++
			got := data.Projects[0]
			if len(got.DescriptionRevisions) != 1 || got.DescriptionRevisions[0].Description != "earlier" || len(got.Comments) != 1 || got.Comments[0].Body != "original" || len(got.Milestones) != 1 || got.Milestones[0].Name != "original" || len(got.ProgressHistory) != 1 || got.ProgressHistory[0].Value != 7 {
				t.Fatal("incomplete callback")
			}
			return nil
		})
		if err != nil || called != 1 {
			t.Fatalf("summary calls=%d err=%v", called, err)
		}
		after := projectCompactData(t, f, summaryProjectID)
		if !bytes.Contains(after, []byte(projectSplitCompactKey)) || bytes.Contains(after, []byte("summary-comment")) || !bytes.Contains(after, []byte(summary)) {
			t.Fatal("invalid physical summary")
		}
	}
}
