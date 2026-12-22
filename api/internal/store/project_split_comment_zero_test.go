package store

import (
	"encoding/json"
	"math"
	"testing"

	"flow/api/internal/domain"
)

// A project import can replace its parent image while retaining comment
// versions. Compare the stored comment JSON, since ordinary Go equality
// cannot distinguish the two signs of zero inside rich text attributes.
func TestProjectSplitCommentSignedZero(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	var base []byte
	for _, tc := range []struct {
		name    string
		width   float64
		version int64
	}{
		{"initial", math.Copysign(0, -1), 1},
		{"reimport", 0, 1},
		{"reimport again", math.Copysign(0, -1), 1},
		{"edited", 0, 2},
	} {
		p := domain.Project{ID: "imported-project", Name: tc.name, Comments: []domain.Comment{{
			ID: "first", Version: tc.version, Body: "image",
			BodyData: map[string]any{"type": "doc", "content": []any{
				map[string]any{"type": "image", "attrs": map[string]any{"width": tc.width}},
			}},
		}}}
		raw := splitWriteRecord(t, p).data
		tx := projectSplitTx(t, f)
		changes := []metadataRecordChange{{field: "projects", key: p.ID, base: base, raw: raw, insert: base == nil}}
		if err := writeMetadataRecordChanges(ctx, tx, ws, newIssueReferences(f.data), changes); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		base = raw
		parent := documentPointStoredProject(t, f, p.ID)
		if parent.Name != tc.name || len(parent.Comments) != 1 || parent.Comments[0].Version != tc.version {
			t.Fatalf("unexpected parent after %s", tc.name)
		}
		got, err := json.Marshal(parent.Comments[0].BodyData)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(p.Comments[0].BodyData)
		if err != nil || string(got) != string(want) {
			t.Fatalf("%s parent body %s, want %s: %v", tc.name, got, want, err)
		}
		checkProjectChildRows(t, f, parent)
	}
}
