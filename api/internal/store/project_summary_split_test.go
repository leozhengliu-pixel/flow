package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Only move the phase in this fixture. No compactor runs, so neither a
// changed record version nor a changed body can hide a missing phase check.
func TestProjectSummarySplitPhase(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	w := f.data.Workspace
	ctx := summaryEditContext(t.Context(), f.data.Viewer)
	advance := func(phase int) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: phase - 1}, projectSplitState{phase: phase}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= projectSplitReadRows; i++ {
		advance(i)
	}
	var published int
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
	read := func() (string, int64, int) {
		t.Helper()
		var data string
		var version int64
		var events int
		if err := f.db.QueryRowContext(ctx, `SELECT p.data,v.version,(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?) FROM workspace_metadata_records p JOIN record_versions v ON v.workspace_key=p.workspace_key AND v.field=p.field AND v.record_key=p.record_key WHERE p.workspace_key=? AND p.field='projects' AND p.record_key=?`, w.ID, summaryProjectID, ws, summaryProjectID).Scan(&data, &version, &events); err != nil {
			t.Fatal(err)
		}
		return data, version, events
	}
	old, v, n := read()
	summary := "refuse compact write"
	calls := 0
	scope := MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}
	handled, err := view.TryProjectSummary(ctx, ws, w.ID, summaryProjectID, domain.ProjectMutationInput{Summary: &summary}, scope, func(b *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			advance(projectSplitCompact)
		}
		b.Projects[0].Summary = summary
		b.Projects[0].UpdatedAt = b.Projects[0].UpdatedAt.Add(time.Second)
		return nil
	})
	now, version, events := read()
	if !handled || !errors.Is(err, errProjectChildRows) || calls != 1 || old != now || v != version || n != events || published != 0 {
		t.Fatalf("phase changed during summary handled=%v err=%v calls=%d rowChanged=%v versionDelta=%d events=%d published=%d", handled, err, calls, old != now, version-v, events-n, published)
	}
}
