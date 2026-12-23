package store

import (
	"encoding/json"
	"testing"
)

func TestProjectSplitEventOnly(t *testing.T) {
	for _, tc := range []struct {
		name                string
		dirty, oversize, ok bool
	}{{"audit", false, false, true}, {"hidden record", true, false, false}, {"overflow", false, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := pendingRecordJournal{change: CommittedChange{Invalidations: []string{"workspace"}}, events: []string{"audit"}, hasDirty: tc.dirty, oversize: tc.oversize}
			raw, err := p.marshal()
			if err != nil {
				t.Fatal(err)
			}
			var entry projectJournalEntry
			if err := json.Unmarshal(raw, &entry); err != nil {
				t.Fatal(err)
			}
			var proof projectChangeProof
			if proof.acceptEntry(entry) != tc.ok || proof.accept(entry.CommittedChange) {
				t.Fatal("unexpected workspace proof")
			}
		})
	}
	for _, invalid := range []CommittedChange{
		{},
		{Invalidations: []string{"authz"}},
		{Invalidations: []string{"workspace", "authz"}},
		{Invalidations: []string{"workspace"}, Records: []RecordDelta{{Key: RecordKey{"issues", "i"}, Version: "1"}}},
	} {
		var proof projectChangeProof
		if proof.acceptEntry(projectJournalEntry{invalid, true}) {
			t.Fatal("accepted malformed event marker")
		}
	}
}
