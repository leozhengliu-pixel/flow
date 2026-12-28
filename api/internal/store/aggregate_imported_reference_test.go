package store

import "testing"

// Neither a document URL alias nor a scheduled batch marker identifies
// exactly one collection. Preserve imported nested IDs and slug precedence.
func TestAggregateImportedReferences(t *testing.T) {
	for _, key := range []struct{ event, id string }{
		{"settings.project_archive", "workspace"},
		{"cycles.automatically_maintained", "cycle_48"},
		{"webhook.deleted", "webhook_stream"},
		{"webhook.updated", "webhook_app_42"},
		{"webhook.updated", "imported"},
		{"webhook.deleted", "application_webhooks"},
		{"document.attachment_created", "project-alias"},
		{"comment.created", "project_milestone_1"},
	} {
		if got := eventAggregateRef(key.event, key.id); got != (RecordKey{ID: key.id}) {
			t.Fatalf("unexpected reference for %s: %+v", key.event, got)
		}
	}
}
