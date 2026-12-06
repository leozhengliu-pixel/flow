package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

func labelBurstFixture(t *testing.T, labels int) (scaleFixture, []domain.IssueLabel) {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	values := make([]domain.IssueLabel, labels)
	for i := range values {
		id := fmt.Sprintf("burst-label-%02d", i)
		values[i] = domain.IssueLabel{ID: id, Name: id, Scope: "Workspace", ResourceType: "issue"}
	}
	if err := f.MutateWorkspace(t.Context(), f.data.Workspace.URLKey, "label.created", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, values...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, values
}

func prepareLabelBurstView(t *testing.T, f scaleFixture) *SQLiteStore {
	t.Helper()
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	return coldIncrementalReloadedView(t, f, f.data.Workspace.URLKey)
}

func labelBurstIssue(f scaleFixture, i int) domain.Issue {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	due := "2026-12-01"
	return domain.Issue{
		ID: fmt.Sprintf("burst-issue-%04d", i), Number: i + 1, Identifier: fmt.Sprintf("BURST-%d", i+1),
		Team: f.data.Teams[0], State: domain.WorkflowState{Type: "backlog"}, Creator: f.data.Viewer,
		Title: "Issue with labels", Description: "Original description", DueDate: &due, Version: 1, CreatedAt: at, UpdatedAt: at,
	}
}

func TestLabelDeletionBatchesReferencedIssues(t *testing.T) {
	f, labels := labelBurstFixture(t, 2)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const count = 3201
	for start := 0; start < count; start += 500 {
		var issues []domain.Issue
		for i := start; i < min(count, start+500); i++ {
			issue := labelBurstIssue(f, i)
			if i%2 == 0 {
				issue.Labels = labels
			}
			issue.SuggestedLabelIDs = []string{labels[0].ID}
			issues = append(issues, issue)
		}
		if err := f.ImportIssues(ctx, workspace, issues); err != nil {
			t.Fatal(err)
		}
	}
	view := prepareLabelBurstView(t, f)
	// Read the lock timestamp captured by production telemetry. SQLite has
	// no row lock timer, so measure from the first cascade statement there.
	recorder, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	recorder.Start()
	t.Cleanup(func() { recorder.Close(context.Background()) })
	var held, observed time.Time
	var duration time.Duration
	f.db.commitHooks.Store(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if observed.IsZero() || tx.numbering {
				return
			}
			held = tx.writeLockAcquired
			if tx.dialect == "sqlite" {
				held = observed
			}
		},
		afterCommit: func(tx *sqlTx) {
			if duration == 0 && !held.IsZero() && !tx.numbering {
				duration = time.Since(held)
			}
		},
	})
	statements, updates := 0, 0
	request := WithSQLStatementObserver(telemetry.WithRecorder(ctx, recorder), func(query string) {
		statements++
		if observed.IsZero() && strings.Contains(query, "UPDATE issue_records SET data=") {
			observed = time.Now()
		}
		if strings.Contains(query, "UPDATE issue_records SET data=") {
			updates++
		}
	})
	err = view.MutateLabelDeletion(request, workspace, "label.deleted", labels[0].ID, false, removeTestLabel(labels[0].ID))
	f.db.commitHooks.Store(nil)
	if err != nil {
		t.Fatal(err)
	}
	batches := (count + labelIssueCascadeBatch - 1) / labelIssueCascadeBatch
	t.Logf("%s: %d references, %d statements (%d issue updates), held %s", f.dialect, count, statements, updates, duration)
	if updates != batches || statements > 12*batches+150 || duration <= 0 {
		t.Fatalf("want %d issue updates and bounded statements with measured lock hold", batches)
	}
	checkLabelBurstRefs(t, f, labels[0].ID, 0, 0, 1)
	checkLabelBurstRefs(t, f, labels[1].ID, (count+1)/2, 0, 0)
	for i := range 2 {
		issue := labelBurstIssue(f, i)
		got, err := view.IssueRecord(ctx, workspace, issue.ID)
		if err != nil || got.Version != 2 || got.Description != issue.Description || len(got.SuggestedLabelIDs) != 0 {
			t.Fatalf("cascaded issue %s: version=%d description=%q suggestions=%v (%v)", issue.ID, got.Version, got.Description, got.SuggestedLabelIDs, err)
		}
		var raw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT list_data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, issue.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var list domain.Issue
		if err := json.Unmarshal(raw, &list); err != nil || list.Version != got.Version || !list.UpdatedAt.Equal(got.UpdatedAt) || !slices.EqualFunc(list.Labels, got.Labels, func(a, b domain.IssueLabel) bool { return a.ID == b.ID }) || len(list.SuggestedLabelIDs) != 0 {
			t.Fatalf("list/detail mismatch for %s: %v", issue.ID, err)
		}
		var first, due, pending string
		if err := f.db.QueryRowContext(ctx, `SELECT
			COALESCE(MAX(CASE WHEN field='firstLabel' THEN value END),''),
			MAX(CASE WHEN field='dueDate' THEN value END),MAX(CASE WHEN field=? THEN value END)
			FROM issue_attribute_records WHERE workspace_key=? AND issue_id=?`, triageRecoveryField(issue.Team.ID, true), workspace, issue.ID).Scan(&first, &due, &pending); err != nil {
			t.Fatal(err)
		}
		if (i == 0 && first != labels[1].ID) || (i == 1 && first != "") || due != *issue.DueDate || pending != got.UpdatedAt.Format(issueRecordTimestamp) {
			t.Fatalf("stale attributes for %s: first %q, due %q, pending %q", issue.ID, first, due, pending)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?`, workspace, issueFieldHistoryKind, issue.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var history issueFieldHistory
		if err := json.Unmarshal(raw, &history); err != nil || history.Version != 2 || history.BaseVersion != 1 || (history.Fields["labelIds"] == 2) != (i == 0) {
			t.Fatalf("field history for %s: %+v, %v", issue.ID, history, err)
		}
	}
}

func checkLabelBurstRefs(t *testing.T, f scaleFixture, label string, applied, suggested, events int) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	for _, check := range []struct {
		query string
		args  []any
		want  int
	}{
		{`SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND label_id=?`, []any{workspace, label}, applied},
		{`SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND field=?`, []any{workspace, indexKey("suggestedLabel:" + label)}, suggested},
		{`SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='label.deleted' AND aggregate_id=?`, []any{f.data.Workspace.ID, label}, events},
	} {
		var got int
		if err := f.db.QueryRowContext(t.Context(), check.query, check.args...).Scan(&got); err != nil || got != check.want {
			t.Fatalf("%s: %s returned %d, want %d (%v)", label, check.query, got, check.want, err)
		}
	}
}

func TestLabelDeletionBurstAndCancelledCommit(t *testing.T) {
	const deletes, referenced = 45, 23
	f, labels := labelBurstFixture(t, deletes+1)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	keep := labels[deletes]
	for i := range referenced {
		issue := labelBurstIssue(f, i)
		issue.Labels = []domain.IssueLabel{labels[i], labels[(i+1)%referenced], keep}
		issue.SuggestedLabelIDs = []string{labels[i].ID, keep.ID}
		if err := f.ImportIssues(ctx, workspace, []domain.Issue{issue}); err != nil {
			t.Fatal(err)
		}
	}
	view := prepareLabelBurstView(t, f)
	reader := coldIncrementalReloadedView(t, f, workspace)
	var mu sync.Mutex
	published := map[string]int{}
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		published[event.AggregateID]++
	})
	cancelled, cancel := context.WithCancel(ctx)
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(*sqlTx) { cancel() }})
	err := view.MutateLabelDeletion(cancelled, workspace, "label.deleted", labels[0].ID, false, removeTestLabel(labels[0].ID))
	f.db.commitHooks.Store(nil)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled delete: %v", err)
	}
	checkLabelBurstRefs(t, f, labels[0].ID, 2, 1, 0)
	if len(published) != 0 {
		t.Fatalf("cancelled delete published %v", published)
	}
	readLabels := func(page bool) (err error) {
		begin := reader.BeginLegacyLabelDirectoryRead
		if page {
			begin = reader.BeginIssueLabelDirectoryRead
		}
		read, err := begin(ctx, workspace, f.data.Viewer.ID, nil, nil)
		if err != nil {
			return err
		}
		defer read.Close()
		var tokens []ResourceDirectoryToken
		if err := read.Visit(ctx, func(row *ResourceDirectoryValue) error {
			if row.Label.ID == keep.ID {
				tokens = append(tokens, row.Token)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(tokens) != 1 {
			return fmt.Errorf("surviving label appeared %d times", len(tokens))
		}
		if err := read.CountLabelPage(ctx, tokens, true); err != nil {
			return err
		}
		return read.Validate(ctx)
	}
	start := make(chan struct{})
	results := make(chan error, deletes+2)
	for _, label := range labels[:deletes] {
		go func() {
			<-start
			results <- view.MutateLabelDeletion(ctx, workspace, "label.deleted", label.ID, false, removeTestLabel(label.ID))
		}()
	}
	for _, page := range []bool{false, true} {
		go func() {
			<-start
			for range 3 {
				if err := readLabels(page); err != nil {
					results <- fmt.Errorf("label read (paged=%t): %w", page, err)
					return
				}
			}
			results <- nil
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	for _, label := range labels[:deletes] {
		checkLabelBurstRefs(t, f, label.ID, 0, 0, 1)
		if published[label.ID] != 1 {
			t.Errorf("label %s published %d events", label.ID, published[label.ID])
		}
	}
	checkLabelBurstRefs(t, f, keep.ID, referenced, referenced, 0)
	for i := range referenced {
		issue, err := view.IssueRecord(ctx, workspace, labelBurstIssue(f, i).ID)
		if err != nil || issue.Version != 3 || len(issue.Labels) != 1 || issue.Labels[0].ID != keep.ID || !slices.Equal(issue.SuggestedLabelIDs, []string{keep.ID}) {
			t.Fatalf("issue %d after overlapping deletes: version=%d labels=%v suggestions=%v (%v)", i, issue.Version, issue.Labels, issue.SuggestedLabelIDs, err)
		}
	}
}
