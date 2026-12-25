package store

import "testing"

// Neither a document URL alias nor a scheduled batch marker identifies
// exactly one collection. Preserve imported nested IDs and slug precedence.
func TestAggregateImportedReferences(t *testing.T) {
	for _, key := range []struct{ event, id string }{
		{"settings.project_archive", "workspace"},
		{"document.attachment_created", "project-alias"},
		{"comment.created", "project_milestone_1"},
	} {
		if got := eventAggregateRef(key.event, key.id); got != (RecordKey{ID: key.id}) {
			t.Fatalf("unexpected reference for %s: %+v", key.event, got)
		}
	}
}
