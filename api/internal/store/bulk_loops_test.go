package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestBulkLoopsSnapshotBudget(t *testing.T) {
	s := &SQLiteStore{metadataResidency: newMetadataResidency()}
	plan := PostCommitPlan{BatchRemaining: MaxBulkTriggerBytes}
	if plan.BatchRemaining != 2<<20 {
		t.Fatal("expected a separate 2 MiB snapshot limit")
	}
	excluded := strings.Repeat("unrelated issue description", 400000)
	before := domain.Issue{ID: "first", Version: 4, Description: excluded, Priority: 1, Labels: []domain.IssueLabel{{ID: "known", Name: "Before", Description: excluded}}}
	after := before
	after.Version, after.Priority = 5, 2
	after.Labels = append(after.Labels, domain.IssueLabel{ID: "added", Name: "New"})
	plan.captureBatchChange(t.Context(), s, before, after)
	if len(plan.BatchChanges) != 1 {
		t.Fatal("a field outside the trigger should not consume the snapshot budget")
	}
	change := plan.BatchChanges[0]
	var current domain.Issue
	var previous map[string]json.RawMessage
	if json.Unmarshal(change.Snapshot, &current) != nil || json.Unmarshal(change.PreviousValues, &previous) != nil || current.Version != 5 || current.ID != "first" || current.Priority != 2 || string(previous["priority"]) != "1" || len(current.Labels) != 2 || !bytes.Contains(previous["labels"], []byte("known")) || bytes.Contains(change.Snapshot, []byte("unrelated")) || bytes.Contains(change.PreviousValues, []byte("unrelated")) {
		t.Fatal("expected only trigger values, with the previous priority and labels")
	}
	// Accumulate more than 2 MiB across distinct issues, each of which fits alone.
	name := strings.Repeat("x", 32<<10)
	for i := 0; i < 65 && plan.BatchRemaining >= 0; i++ {
		issue := domain.Issue{ID: fmt.Sprintf("bulk-%d", i), Version: 1, Creator: domain.User{ID: "creator", Name: name}}
		next := issue
		next.Priority, next.Version = 1, 2
		plan.captureBatchChange(t.Context(), s, issue, next)
		if i == 10 && len(plan.BatchChanges) != 12 {
			t.Fatal("small prefix did not fit")
		}
	}
	if plan.BatchRemaining >= 0 || plan.BatchChanges != nil || s.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("on overflow: %d bytes left, %d snapshots, %d charged", plan.BatchRemaining, len(plan.BatchChanges), s.MetadataWorkUsedForTesting())
	}
}
