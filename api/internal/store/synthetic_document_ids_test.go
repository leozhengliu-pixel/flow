//go:build loadtest

package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestSyntheticDocumentsAndNotificationsUseRealIDPrefixes keeps seeded
// documents and notifications on the lookup path real ones take. The API
// names them "document_...", "revision_..." and "notification_...", and an
// ID lookup finds the collection from that prefix; the old "lt-doc-" and
// "lt-notification-" fixture IDs sent every lookup through a search of the
// whole workspace, which real data never takes.
func TestSyntheticDocumentsAndNotificationsUseRealIDPrefixes(t *testing.T) {
	spec := SyntheticMetadata{Projects: 2, Documents: 3, DocumentBytes: 512, TeamIDs: []string{"team_load"}, Relations: true}
	resolves := func(id, want string) {
		t.Helper()
		if field, _ := metadataAggregatePrefixField(id); field != want {
			t.Errorf("seeded ID %q resolves to field %q, want %s", id, field, want)
		}
	}
	for i := range spec.Documents {
		document := scaleSyntheticDocument(domain.User{ID: "usr_load"}, spec, i, time.Unix(0, 0))
		resolves(document.ID, "documents")
		if len(document.Revisions) != 1 || !strings.HasPrefix(document.Revisions[0].ID, "revision_") {
			t.Errorf("document %d revisions %v, want one revision_ ID", i, document.Revisions)
		}
		resolves(SyntheticNotificationID(i), "notifications")
	}
}
