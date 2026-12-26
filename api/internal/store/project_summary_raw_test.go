package store

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectScopedSummaryPreservesRawProjectBytes(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	project := documentPointStoredProject(t, f, summaryProjectID)
	project.ProgressHistory = []domain.ProjectProgressHistoryPoint{
		{Date: project.CreatedAt, Value: math.Copysign(0, -1)},
	}
	// Keep the extension outside json.Marshal. Even compacting its whitespace
	// would hide the sqlite json_set regression. Nested names are not targets.
	encode := func(p domain.Project) []byte {
		t.Helper()
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return append([]byte(`{
  "futureMetadata" : { "wide" : 9007199254740993, "summary" : "旧", "updatedAt" : null },
  `), raw[1:]...)
	}
	before := encode(project)
	if !bytes.Contains(before, []byte(`"value":-0`)) {
		t.Fatal("fixture has no negative zero in progress history")
	}
	const row = " WHERE workspace_key=? AND field='projects' AND record_key=?"
	if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=?"+row, before, ws, summaryProjectID); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	read := func() []byte {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records"+row, ws, summaryProjectID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if !bytes.Equal(read(), before) {
		t.Fatal("project bytes changed during fixture setup")
	}

	var published int
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
	ctx := summaryEditContext(t.Context(), f.data.Viewer)
	summary := "新摘要 \"quoted\"\nsecond line"
	updatedAt := project.UpdatedAt.Add(time.Second + 123*time.Nanosecond)
	scope := MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}
	handled, err := view.TryProjectSummary(ctx, ws, f.data.Workspace.ID, summaryProjectID, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
		data.Projects[0].Summary = summary
		data.Projects[0].UpdatedAt = updatedAt
		return nil
	})
	if err != nil || !handled {
		t.Fatalf("scoped summary handled=%t err=%v", handled, err)
	}

	project.Summary = summary
	project.UpdatedAt = updatedAt
	if got, want := read(), encode(project); !bytes.Equal(got, want) {
		t.Errorf("expected only summary and updatedAt to change\ngot  %s\nwant %s", got, want)
	}
	var events int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 || published != 1 {
		t.Fatalf("expected one project update, stored=%d published=%d", events, published)
	}
}
