package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueBatchLabelRepeatedTargets(t *testing.T) {
	f, ids, labels := batchLabelFixture(t, 1, 800)
	repeated := make([]string, 1000)
	for i := range repeated {
		repeated[i] = ids[0]
	}
	w := httptest.NewRecorder()
	input := domain.BatchIssueUpdateInput{IssueIDs: repeated, Update: domain.IssueUpdateInput{LabelIDs: &labels}}
	f.host.Config.Handler.ServeHTTP(w, f.request(t, http.MethodPost, rowAuthorizationPath, input))
	checkBatchLabels(t, w, map[string][]string{ids[0]: labels}, 2)
}

func TestIssueBatchLabelHistoryWork(t *testing.T) {
	useProductionAggregateLookups(t)
	const count, size = 256, 800
	labels := make([]string, size)
	f := seedReferenceRows(t, count, 1, 3, referenceSeedOptions{
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			for i := range labels {
				id := fmt.Sprintf("%s%03d", strings.Repeat("&", 188), i)
				labels[i] = id
				d.Labels = append(d.Labels, domain.IssueLabel{ID: id, Name: fmt.Sprintf("area-%04d", i), Scope: "workspace", ResourceType: "issue"})
			}
		},
	})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = referenceIssue(i)
	}
	// Use the real activity merge and encode only one row.
	var perIssue int
	err := runLabelReplacement(t, f, ids[:1], labels, func(d *domain.Bootstrap) error {
		row := &d.Issues[0]
		changes, err := applyUpdate(d, row, domain.IssueUpdateInput{LabelIDs: &labels})
		if err != nil {
			return err
		}
		activity := appendIssueUpdateActivity(d, row.ID, changes)
		perIssue = len(activity.Metadata["labels"]) + len(activity.Metadata["addedLabelIds"])
		return store.ErrNoMutation
	})
	if err != nil || perIssue*count <= f.repository.MetadataWorkLimitForTesting() {
		t.Fatalf("single activity bytes %d, err %v", perIssue, err)
	}
	reached := false
	err = runLabelReplacement(t, f, ids, labels, func(*domain.Bootstrap) error {
		reached = true
		return fmt.Errorf("history needs %d bytes, all work held %d", count*perIssue, f.repository.MetadataWorkUsedForTesting())
	})
	if reached || !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("expected history admission before the callback, got %v", err)
	}
}

func TestIssueBatchLabelIndexPairs(t *testing.T) {
	useProductionAggregateLookups(t)
	ids := []string{"area", "area&"}
	labels := []string{"&east", "east"}
	f := seedReferenceRows(t, len(ids), 1, 3, referenceSeedOptions{
		issueID: func(i int) string { return ids[i] },
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			for _, id := range labels {
				d.Labels = append(d.Labels, domain.IssueLabel{ID: id, Name: id, Scope: "workspace", ResourceType: "issue"})
			}
		},
	})
	for i := range labels {
		selection := labels[i:]
		w := httptest.NewRecorder()
		input := domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{LabelIDs: &selection}}
		f.host.Config.Handler.ServeHTTP(w, f.request(t, http.MethodPost, rowAuthorizationPath, input))
		checkBatchLabels(t, w, map[string][]string{ids[0]: selection, ids[1]: selection}, int64(i+2))
		for _, issue := range ids {
			for j, label := range labels {
				want := 0
				if j >= i {
					want = 1
				}
				var rows int
				err := f.db.QueryRow("SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND issue_id=? AND label_id=?", f.data.Workspace.URLKey, issue, label).Scan(&rows)
				if err != nil || rows != want {
					t.Fatalf("issue %q label %q after edit %d: rows %d, err %v", issue, label, i, rows, err)
				}
			}
		}
	}
}

func TestIssueBatchLabelIndexWork(t *testing.T) {
	useProductionAggregateLookups(t)
	const count, size = 320, 800
	ids := make([]string, count)
	labels := make([]string, size)
	f := seedReferenceRows(t, count, 1, 3, referenceSeedOptions{
		issueID: func(i int) string {
			ids[i] = fmt.Sprintf("%s%03d", strings.Repeat("&", 188), i)
			return ids[i]
		},
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			for i := range labels {
				id := fmt.Sprintf("area-%04d", i)
				labels[i] = id
				d.Labels = append(d.Labels, domain.IssueLabel{ID: id, Name: id, Scope: "workspace", ResourceType: "issue"})
			}
		},
	})
	// Every row has a distinct key of the same encoded size. Check admission
	// without materializing the full index or writing any issue.
	keyBytes := (len(mustJSON(t, ids[0])) + len(labels[0])) * count * size
	if keyBytes <= f.repository.MetadataWorkLimitForTesting() {
		t.Fatalf("fixture needs keys above the work limit, got %d", keyBytes)
	}
	reached := false
	err := runLabelReplacement(t, f, ids, labels, func(d *domain.Bootstrap) error {
		reached = true
		return fmt.Errorf("admitted %d targets with %d bytes of index keys and %d bytes held", len(d.Issues), keyBytes, f.repository.MetadataWorkUsedForTesting())
	})
	if reached || !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("expected index admission before the callback, got %v", err)
	}
}

func TestIssueBatchMixedReplacementWork(t *testing.T) {
	useProductionAggregateLookups(t)
	const count = 800
	team := domain.Team{ID: "move-destination", Key: "DST", Name: "Destination"}
	labels := []string{"shared-area"}
	f := seedReferenceRows(t, count, 1, 3, referenceSeedOptions{
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			d.Teams = append(d.Teams, team)
			d.Labels = append(d.Labels, domain.IssueLabel{ID: labels[0], Name: "Area", Scope: "workspace", ResourceType: "issue"})
		},
	})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = referenceIssue(i)
	}
	// The replacement keeps every position even when only one member needs lookup.
	limit := f.repository.MetadataWorkLimitForTesting()
	slot := int(reflect.TypeFor[string]().Size())
	subscribers := make([]string, limit/(slot*count)+1)
	for i := range subscribers {
		subscribers[i] = f.viewer.ID
	}
	run := func(targets []string, people []string, edit func(*domain.Bootstrap) error) error {
		update := domain.IssueUpdateInput{TeamID: &team.ID, LabelIDs: &labels, SubscriberIDs: &people}
		payload := &issueBatchPayload{BatchIssueUpdateInput: domain.BatchIssueUpdateInput{IssueIDs: targets, Update: update}}
		ctx, closeReads := beginIndependentMetadataOutputReads(store.ContextWithActor(t.Context(), f.viewer))
		defer closeReads()
		ctx = store.ContextWithIssueBatchUpdate(store.WithIssueRecordMutations(store.WithIssueRenumbering(ctx), targets...), update)
		return f.repository.MutateWorkspace(ctx, f.data.Workspace.URLKey, "issue.batch_updated", "issue_batch_mixed", payload, edit)
	}
	base := f.repository.MetadataWorkUsedForTesting()
	var perIssue int
	if err := run(ids[:1], subscribers, func(d *domain.Bootstrap) error {
		issue := &d.Issues[0]
		input := domain.IssueUpdateInput{TeamID: &team.ID, LabelIDs: &labels, SubscriberIDs: &subscribers}
		if _, err := applyUpdateWithLabels(d, issue, input, labelsByID(d, labels)); err != nil {
			return err
		}
		if issue.Team.ID != team.ID || len(issue.Labels) != 1 || len(issue.SubscriberIDs) != len(subscribers) {
			return errors.New("incomplete mixed edit")
		}
		perIssue = len(issue.SubscriberIDs) * slot
		return store.ErrNoMutation
	}); err != nil || perIssue*count <= limit {
		t.Fatalf("one edit %d bytes, limit %d, err %v", perIssue, limit, err)
	}
	small := false
	if err := run(ids, subscribers[:1], func(*domain.Bootstrap) error { small = true; return store.ErrNoMutation }); err != nil || !small {
		t.Fatalf("small list reached=%t err=%v", small, err)
	}
	reached := false
	err := run(ids, subscribers, func(*domain.Bootstrap) error {
		reached = true
		return fmt.Errorf("subscriber slots need %d bytes, work limit %d", perIssue*count, limit)
	})
	if reached || !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("expected refusal before the first edit, got %v", err)
	}
	if held := f.repository.MetadataWorkUsedForTesting() - base; held != 0 {
		t.Fatalf("retained %d bytes", held)
	}
}
