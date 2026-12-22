package store

import (
	"encoding/json"
	"math"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSummarySplitCompactHistory(t *testing.T) {
	p := domain.Project{
		ID: summaryProjectID, Name: "Patch", Resources: []domain.ProjectResource{},
		Comments:               []domain.Comment{{ID: "comment", Body: "keep"}},
		IssueCountHistory:      []domain.ProjectProgressHistoryPoint{{Value: 3}},
		ScopeHistory:           []domain.ProjectProgressHistoryPoint{},
		InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 1}},
		ProgressHistory:        []domain.ProjectProgressHistoryPoint{{Value: math.Copysign(0, -1)}},
		ProgressHistoryCompact: true,
	}
	f := projectBackfillFixture(t, p)
	ctx, w := ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace
	// Keep the legacy explicit [] and null that a typed marshal omits.
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, struct {
		domain.Project
		Scope     []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
		Completed []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
	}{p, p.ScopeHistory, nil})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || page.completed != 1 {
		t.Fatalf("backfill %+v: %v", page, err)
	}
	view := coldIncrementalReloadedView(t, f, w.URLKey)
	if !view.SmallRecordWritesEnabled() {
		t.Fatal("resource patch writer disabled")
	}

	check := func(stage string) {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["scopeHistory"]) != "[]" || string(fields["completedScopeHistory"]) != "null" {
			t.Errorf("%s scopeHistory=%q completedScopeHistory=%q", stage, fields["scopeHistory"], fields["completedScopeHistory"])
		}
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
			t.Fatalf("%s inconsistent history: %v", stage, err)
		}
		checkProjectSplitProgress(t, f, p)
	}
	check("before")
	if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), view, w.URLKey, "new summary", nil); err != nil {
		t.Fatal(err)
	}
	check("after")
}
