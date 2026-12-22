package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitDisplayResource(t *testing.T) {
	f, view, ws := summaryCompactFixture(t)
	const id = summaryProjectID
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	p := compactDocumentProject(t, f, id)
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?", ws, f.data.Viewer.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var u domain.User
	if err := json.Unmarshal(raw, &u); err != nil {
		t.Fatal(err)
	}
	p.Lead, p.Creator, p.CreatorID = &u, &u, ""
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", id}, splitWriteRecord(t, p), nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(projectCompactData(t, f, id), []byte(`"v2:`)) {
		t.Fatal("expected an ID-only display")
	}
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
	for i, key := range []string{"first", "second"} {
		if i == 1 {
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
		}
		if err := pointProjectAdd(ctx, view, ws, id, key, nil); err != nil {
			t.Fatal(err)
		}
		if len(events) != i+1 {
			t.Fatalf("events=%d", len(events))
		}
		var event struct{ Entity domain.Project }
		if err := json.Unmarshal(events[i].Payload, &event); err != nil {
			t.Fatal(err)
		}
		for _, v := range []domain.Project{event.Entity, compactDocumentProject(t, f, id)} {
			if v.Lead == nil || v.Creator == nil || v.Lead.ID != u.ID || v.Creator.ID != u.ID || v.CreatorID != "" || v.Lead.DisplayName != u.DisplayName || v.Creator.DisplayName != u.DisplayName {
				t.Fatalf("lost role or presence on edit %d", i)
			}
		}
	}
}
