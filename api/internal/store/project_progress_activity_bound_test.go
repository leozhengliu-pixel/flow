package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A large history is not a large working set. Only the first applicable
// transition per sample matters. Unrelated fields must not accumulate across
// rows or prevent a claimed job from ever completing.
func TestProjectProgressOutboxActivityWindow(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	job := claimProjectProgressFixture(t, view, workspace)
	seq, err := f.RecordJournalEventSeq(ctx, job.Subject)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const limit = 16 << 20
	var total int
	for i := range 96 {
		stamp := issue.CreatedAt.AddDate(0, 0, 2+i/8)
		a := domain.ActivityEvent{ID: fmt.Sprintf("hist-%03d", i), Type: "issue.updated", CreatedAt: stamp, Metadata: domain.ActivityMetadata{"title": strings.Repeat("x", 24<<10)}}
		switch i % 4 {
		case 0:
			a.Metadata["estimateBefore"] = fmt.Sprint(i + 1)
		case 1:
			a.Metadata["stateBeforeId"] = "p21-started"
		case 2:
			a.Type = "comment.created"
		}
		row, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		total += len(row)
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'activity',?,?,?,?)`, workspace, issue.ID, a.ID, stamp.Format(issueRecordTimestamp), row); err != nil {
			t.Fatal(err)
		}
	}
	if total*8 <= limit {
		t.Fatal("fixture no longer exceeds whole-history admission")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The installed policy projection omits workflow states. The reference
	// must resolve historical state IDs just as the worker does.
	data, ok := f.WorkspaceMetadataForRead(ctx, workspace)
	if !ok {
		t.Fatal("missing fixture metadata")
	}
	states := progressStates(data)
	if states[issue.State.ID].Type != "started" || states["p21-completed"].Type != "completed" {
		t.Fatal("reference is missing the original or current workflow state")
	}
	expected := documentPointStoredProject(t, f, issue.Project.ID)
	read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	if changed, err := rebuildProjectProgress(ctx, read, workspace, &data, &expected, states, time.Now().UTC()); err != nil || !changed {
		t.Fatal("reference rebuild", err)
	}
	if err := read.Rollback(); err != nil {
		t.Fatal(err)
	}
	budget := view.metadataResidency.work
	budget.mu.Lock()
	old, prior := budget.limit, budget.used
	budget.limit = limit
	budget.mu.Unlock()
	defer func() { budget.mu.Lock(); budget.limit = old; budget.mu.Unlock() }()
	var width, reads atomic.Int64
	observed := WithSQLStatementObserver(ctx, func(sql string) {
		if !strings.Contains(sql, "FROM workspace_content_records a") || !strings.Contains(sql, "a.kind='activity'") {
			return
		}
		if strings.Contains(sql, "MAX(") {
			width.Add(1)
		} else {
			reads.Add(1)
		}
	})
	if err := view.RunProjectProgressJob(observed, job); err != nil {
		t.Fatalf("bounded worker did not converge for %d activity bytes under %d bytes: %v", total, limit, err)
	}
	if width.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("preflight=%d streams=%d", width.Load(), reads.Load())
	}
	budget.mu.Lock()
	held := budget.used
	budget.mu.Unlock()
	if held != prior {
		t.Fatalf("work retained: before=%d after=%d", prior, held)
	}
	got := documentPointStoredProject(t, f, issue.Project.ID)
	if len(expected.ProgressHistory) == 0 || !reflect.DeepEqual(got.ProgressHistory, expected.ProgressHistory) || !reflect.DeepEqual(got.IssueCountHistory, expected.IssueCountHistory) || !reflect.DeepEqual(got.ScopeHistory, expected.ScopeHistory) || !reflect.DeepEqual(got.CompletedScopeHistory, expected.CompletedScopeHistory) || !reflect.DeepEqual(got.InProgressScopeHistory, expected.InProgressScopeHistory) {
		t.Fatal("streamed progress differs from the full history")
	}
	if cursor := projectProgressFixtureCursor(t, f, issue.Project.ID); cursor != seq {
		t.Fatalf("cursor=%s want %s", cursor, seq)
	}
}

// Invalid metadata in a late, unrelated activity must fail the job even
// after the last date has a transition. Rejection leaves a retryable claim.
func TestProjectProgressOutboxActivityErrors(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	job := claimProjectProgressFixture(t, view, workspace)
	stamp := time.Now().UTC().AddDate(0, 0, 1).Format(issueRecordTimestamp)
	const insert = `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'activity',?,?,?,?)`
	for i, raw := range []string{
		`{"type":"issue.updated","createdAt":"2110-01-01T00:00:00Z","metadata":{"stateBeforeId":"missing","stateBeforeType":"started","estimateBefore":"4"}}`,
		`{"type":"ignored","metadata":{"unexpected":[]}}`,
	} {
		if _, err := f.db.ExecContext(ctx, insert, workspace, issue.ID, fmt.Sprintf("bad-activity-%d", i), stamp, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	baseline := view.MetadataWorkUsedForTesting()
	checkPending := func() {
		t.Helper()
		if held := view.MetadataWorkUsedForTesting(); held != baseline {
			t.Fatalf("work retained: %d want %d", held, baseline)
		}
		var pending int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=? AND claim_token=?", job.ID, job.Token).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("lost pending job: count=%d err=%v", pending, err)
		}
		if p := documentPointStoredProject(t, f, issue.Project.ID); len(p.ProgressHistory) > 0 {
			t.Fatal("partial publication")
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelCtx = WithSQLStatementObserver(cancelCtx, func(query string) {
		if strings.HasPrefix(query, "SELECT a.resource_id,a.data ") {
			cancel()
		}
	})
	if err := view.RunProjectProgressJob(cancelCtx, job); !errors.Is(err, context.Canceled) {
		t.Fatalf("stream cancellation: %v", err)
	}
	checkPending()
	if err := view.RunProjectProgressJob(ctx, job); err == nil || !strings.Contains(err.Error(), "activity metadata unexpected") {
		t.Fatalf("malformed activity was not rejected: %v", err)
	}
	checkPending()
	// The preflight must reject an oversized row before the query can hand
	// its body to the driver, even if the transition would have been ignored.
	large := []byte(`{"type":"ignored","metadata":{"title":"` + strings.Repeat("x", 1<<20) + `"}}`)
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='activity' AND resource_id=? AND id='bad-activity-1'`, large, workspace, issue.ID); err != nil {
		t.Fatal(err)
	}
	budget := view.metadataResidency.work
	budget.mu.Lock()
	old := budget.limit
	budget.limit = 10 << 20
	budget.mu.Unlock()
	defer func() { budget.mu.Lock(); budget.limit = old; budget.mu.Unlock() }()
	var checked, read atomic.Bool
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_content_records a") && strings.Contains(query, "a.kind='activity'") {
			if strings.Contains(query, "MAX(") {
				checked.Store(true)
			} else {
				read.Store(true)
			}
		}
	})
	if err := view.RunProjectProgressJob(observed, job); !errors.Is(err, ErrMetadataWorkBudget) || !checked.Load() || read.Load() {
		t.Fatalf("oversized activity: preflight=%t fetched=%t err=%v", checked.Load(), read.Load(), err)
	}
	checkPending()
}

// SQL ordering is independent of both ID ordering and the physical order of
// issues in the table. Include holes and same-day ties in a single batch.
func TestProjectProgressOutboxActivityOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	now := utcDay(time.Now().UTC())
	at := now.AddDate(0, 0, -15)
	ids := []string{"z", "a", "d", "c", "b"}
	var issues []progressIssue
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "scale_p21.issue_progress_seed", "", nil, func(data *domain.Bootstrap) error {
		for i, id := range ids {
			issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", data.Teams[0].Key, i+1), Number: i + 1, Version: 1, Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, CreatedAt: at}
			data.Issues = append(data.Issues, issue)
			issues = append(issues, progressIssue{id: id, created: at, state: domain.WorkflowState{Type: "completed"}, estimate: new(float64(i + 1))})
			if i == 1 || i == 4 {
				continue
			}
			data.Activities[id] = []domain.ActivityEvent{
				{ID: id + "-b", Type: "issue.updated", CreatedAt: now, Metadata: domain.ActivityMetadata{"estimateBefore": "11", "stateBeforeId": "historical", "stateBeforeType": "started"}},
				{ID: id + "-a", Type: "issue.updated", CreatedAt: now, Metadata: domain.ActivityMetadata{"estimateBefore": "0.1", "addedLabelIds": `["x"]`}},
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := scaleIssuePersistenceView(t, f, true, false)
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{States: []domain.WorkflowState{{ID: "historical", Type: "completed"}, {ID: "historical", Type: "backlog"}}}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	input := &issueHotInputs{source: source, store: view}
	defer input.close()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	activities, err := progressActivities(ctx, tx, workspace, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(activities) != 3 || len(activities["z"]) != 2 || activities["z"][0].Metadata["estimateBefore"] != "0.1" {
		t.Fatal("missing or unordered activities in fixture")
	}
	work := &issueProgressWork{inputs: input, states: map[string]domain.WorkflowState{}}
	h := newQueuedHistory(work.states, nil, at, now, false)
	var queries int
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_content_records a") {
			queries++
		}
	})
	if err := work.addQueuedActivityBatch(observed, tx, workspace, issues, h); err != nil {
		t.Fatal(err)
	}
	if queries != 2 {
		t.Fatalf("activity queries=%d want 2", queries)
	}
	for i, date := range h.grid {
		want := progressTotalsAt(map[string]domain.WorkflowState{"historical": {Type: "backlog"}}, activities, issues, date, nil)
		if h.totals[i] != want {
			t.Fatalf("sample %d: got=%+v want=%+v", i, h.totals[i], want)
		}
	}
}

func TestProjectProgressActivityExactResource(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	job := claimProjectProgressFixture(t, view, workspace)
	want, err := f.RecordJournalEventSeq(ctx, job.Subject)
	if err != nil {
		t.Fatal(err)
	}
	stamp := issue.CreatedAt.AddDate(0, 0, 2)
	other := strings.ToUpper(issue.ID)
	if other == issue.ID {
		t.Fatal("expected distinct resource IDs")
	}
	raw, err := json.Marshal(domain.ActivityEvent{ID: "other-resource", Type: "issue.updated", CreatedAt: stamp, Metadata: domain.ActivityMetadata{"estimateBefore": "42"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'activity',?,?,?,?)`, workspace, other, "other-resource", stamp.Format(issueRecordTimestamp), raw); err != nil {
		t.Fatal(err)
	}
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := projectProgressFixtureCursor(t, f, issue.Project.ID); got != want {
		t.Fatalf("progress cursor=%s want %s", got, want)
	}
}
