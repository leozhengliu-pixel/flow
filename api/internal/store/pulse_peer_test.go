package store

import (
	"context"
	"testing"
)

func TestPulseUnreadConstructionPanic(t *testing.T) {
	_, view, key := coldIncrementalFixture(t)
	snapshot, err := view.BeginIssueReadSnapshot(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	before := view.MetadataWorkUsedForTesting()
	budget := view.metadataResidency.work
	armed := false
	observe := func(_ context.Context, bytes int, refused bool) {
		if armed {
			panic("during Pulse projection")
		}
		armed = bytes == 128<<10 && !refused
	}
	func() {
		budget.mu.Lock()
		budget.observeAdmission = &observe
		budget.mu.Unlock()
		defer func() {
			budget.mu.Lock()
			budget.observeAdmission = nil
			budget.mu.Unlock()
			if recover() != "during Pulse projection" {
				t.Fatal("expected interruption after reserving the unread projection")
			}
		}()
		read, _, _ := view.BeginPulseUnreadRead(snapshot.Context(), key)
		read.Close()
	}()
	if after := view.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("Pulse construction retained %d bytes", after-before)
	}
}
