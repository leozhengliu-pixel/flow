package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func bulkLoopFixture(t *testing.T, count int, edit func(*domain.Bootstrap, []string)) (scaleIssueUpdateFixture, *server, []string, string, string) {
	t.Helper()
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, count+2)[2:]
	all, priority := idgen.New("loop_"), idgen.New("loop_")
	f.editBaseline = func(data *domain.Bootstrap) {
		at := time.Now().UTC()
		data.Loops = nil
		data.WorkspaceSettings.FeatureFlags["loops"] = true
		for _, id := range []string{all, priority} {
			config := map[string]any{"event": "updated"}
			if id == priority {
				config = map[string]any{"event": "priority", "value": 2}
			}
			data.Loops = append(data.Loops, domain.Loop{ID: id, Name: id, Status: "published", Enabled: true, Level: "workspace", OwnerID: f.principals[2].user.ID, Creator: f.principals[2].user, Instructions: "Read the issue.", TriggerType: "issue", TriggerConfig: config, CreatedAt: at, UpdatedAt: at, PublishedAt: &at})
		}
		for i := range data.Issues {
			data.Issues[i].SubscriberIDs = nil
		}
		if edit != nil {
			edit(data, ids)
		}
	}
	s := newEventLoopServer(f.reset(t, "installed").store)
	cleanupTestServer(t, s)
	return f, s, ids, all, priority
}

func bulkLoopRuns(t *testing.T, s *server, workspace, loop string, want int) []domain.LoopRun {
	t.Helper()
	waitBulkDispatch(t, s)
	runs, err := s.store.ListLoopRuns(t.Context(), workspace, loop, 50)
	if err != nil || len(runs) != want {
		t.Fatalf("loop %s got %d runs, want %d: %v", loop, len(runs), want, err)
	}
	return runs
}

func dispatchIdle(s *server) bool {
	b := s.backgroundWork()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running == 0
}

func waitBulkDispatch(t *testing.T, s *server) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if dispatchIdle(s) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bulk dispatch did not finish")
		}
	}
}

func TestBulkLoopsIssueReadRetry(t *testing.T) {
	f, s, ids, loop, _ := bulkLoopFixture(t, 1, nil)
	ws := f.data.Workspace.URLKey
	trigger := loopTrigger{bulkRunID: idgen.New("loop_run_"), Kind: "event", EventType: "issue.updated", EntityType: "issue", EntityID: ids[0]}
	ctx := store.WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID)
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	attempt = store.WithSQLStatementObserver(attempt, func(query string) {
		if strings.Contains(query, " FROM issue_records ") && calledFrom(".IssueRecord") {
			cancel()
		}
	})
	if _, err := s.startLoopRun(attempt, ws, loop, trigger, ""); !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrEventReceiversUnavailable) || errors.Is(err, errConflict) {
		t.Fatalf("interrupted read: %v", err)
	}
	if run, err := s.startLoopRun(ctx, ws, loop, trigger, ""); err != nil || run.ID != trigger.bulkRunID {
		t.Fatalf("immediate retry: run %s, err %v", run.ID, err)
	}
	trigger.EntityID, trigger.bulkRunID = "missing", idgen.New("loop_run_")
	if _, err := s.startLoopRun(ctx, ws, loop, trigger, ""); !isNoRows(err) || !errors.Is(err, errConflict) || errors.Is(err, store.ErrEventReceiversUnavailable) {
		t.Fatalf("missing issue: %v", err)
	}
	bulkLoopRuns(t, s, ws, loop, 1)
}

func TestBulkLoopsOwnerReadRetry(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 1, nil)
	ws := f.data.Workspace.URLKey
	issue, err := s.store.IssueRecord(t.Context(), ws, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	issue.Priority = 2
	raw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	e := &routedEvent{workspace: ws, workspaceID: f.data.Workspace.ID, step: 3,
		event: domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: "batch"},
		bulk:  []domain.DomainEvent{{Snapshot: raw, PreviousValues: json.RawMessage(`{"priority":1}`)}}}
	attempt, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempt = store.WithSQLStatementObserver(attempt, func(string) {
		if calledFrom(".resolveAccess") {
			cancel()
		}
	})
	if err := s.routeEvent(attempt, e, false); !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrEventReceiversUnavailable) || e.bulkRetry != nil {
		t.Fatalf("interrupted owner read: %v, pending starts: %v", err, e.bulkRetry)
	}
	for range 2 {
		if err := s.routeEvent(t.Context(), e, false); err != nil || e.failed != nil {
			t.Fatal(err, e.failed)
		}
	}
	for _, loop := range []string{all, priority} {
		bulkLoopRuns(t, s, ws, loop, 1)
	}
}

func TestBulkLoopsRefreshRetry(t *testing.T) {
	f, s, ids, loop, _ := bulkLoopFixture(t, 1, nil)
	ws, id := f.data.Workspace.URLKey, idgen.New("loop_run_")
	e := &routedEvent{workspace: ws, workspaceID: f.data.Workspace.ID, event: domain.DomainEvent{ID: "event", Type: "issue.updated"},
		start: &waitingLoopStart{loopID: loop, queued: time.Now(), trigger: loopTrigger{bulkRunID: id, Kind: "event", EventType: "issue.updated", EntityType: "issue", EntityID: ids[0]}}}
	size := e.size()
	e.start.trigger.bulkRunID = ""
	if charged := size - e.size(); charged != len(id) {
		t.Fatalf("charged %d bytes for the run ID, want %d", charged, len(id))
	}
	e.start.trigger.bulkRunID = id
	var slow sync.Once
	ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
		if calledFrom(".RefreshInstalledMetadataSource") {
			slow.Do(func() { time.Sleep(waitingEventsDrain + 100*time.Millisecond) })
		}
	})
	if err := s.routeLoopStart(ctx, e, false); !errors.Is(err, store.ErrEventReceiversUnavailable) || e.failed != nil {
		t.Fatalf("slow refresh ended the start: %v, %v", err, e.failed)
	}
	if err := s.routeLoopStart(ctx, e, false); err != nil || e.failed != nil {
		t.Fatalf("retry: %v, %v", err, e.failed)
	}
	if run := bulkLoopRuns(t, s, ws, loop, 1)[0]; run.ID != id {
		t.Fatalf("started run %s, want %s", run.ID, id)
	}
}

func TestBulkLoopsLimits(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 27, func(data *domain.Bootstrap, ids []string) {
		for i := range data.Issues {
			issue := &data.Issues[i]
			if slices.Contains(ids[25:], issue.ID) {
				issue.Priority, issue.PriorityLabel = 2, priorityLabel(2)
			}
			if issue.ID == ids[26] {
				issue.Title = "Updated"
			}
		}
	})
	ws := f.data.Workspace.URLKey
	var eventID string
	var browser, hooks atomic.Int32
	s.store.SetWebhookSink(func(_ string, e domain.DomainEvent) {
		if strings.HasPrefix(e.Type, "issue.") {
			hooks.Add(1)
			eventID = e.ID
		}
	})
	s.store.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if strings.HasPrefix(e.Type, "issue.") {
			browser.Add(1)
		}
	})
	for attempt := range 2 {
		if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 2, "title": "Updated"}, false); w.Code != 200 {
			t.Fatalf("batch %d: %.250s", w.Code, w.Body.String())
		}
		if attempt == 0 {
			bulkLoopRuns(t, s, ws, all, 1)
		}
	}
	skip := bulkLoopRuns(t, s, ws, all, 1)[0]
	if skip.Summary == nil || skip.Summary.Status != "skipped" || skip.TriggerReason != "bulk_limit" || skip.TriggerValue != "26" || skip.Output != "" || skip.Summary.SkipReason != "" || skip.Summary.Summary != "" || skip.EntityID != "" {
		t.Fatalf("expected one structured skip for 26: %+v", skip.Summary)
	}
	counts, err := s.store.LoopRunCounts(t.Context(), ws, time.Time{})
	if err != nil || counts[all] != 0 || counts[priority] != 25 {
		t.Fatalf("unexpected run counts %v: %v", counts, err)
	}
	if eventID == "" || hooks.Load() != 1 || browser.Load() != 1 {
		t.Fatalf("hooks=%d browser=%d", hooks.Load(), browser.Load())
	}
	seen := map[string]bool{}
	for _, run := range bulkLoopRuns(t, s, ws, priority, 25) {
		if !slices.Contains(ids[:25], run.EntityID) || seen[run.EntityID] || run.TriggerReason != "priority" || run.ID != "loop_run_"+chatKey(eventID, run.EntityID, priority) {
			t.Fatalf("unexpected run %s for %s: %s", run.ID, run.EntityID, run.TriggerReason)
		}
		seen[run.EntityID] = true
	}
}

func TestBulkLoopsCommittedValues(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 1, func(data *domain.Bootstrap, ids []string) {
		for i := range data.Loops {
			data.Loops[i].TeamAccess = "selected"
			var teams []any
			for _, team := range data.Teams {
				teams = append(teams, team.ID)
			}
			data.Loops[i].TriggerConfig["teamIds"] = teams
		}
	})
	ws := f.data.Workspace.URLKey
	later := 0
	s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.batch_updated" {
			later = f.patch(s, f.data.Viewer, nil, ids[0], map[string]any{"priority": 3}, false).Code
		}
	})
	w := f.batch(s, f.principals[1].user, nil, []string{ids[0], ids[0], f.hidden.ID}, map[string]any{"priority": 2, "title": "Edited"}, false)
	if w.Code != 200 || later != 200 {
		t.Fatalf("batch=%d next edit=%d: %.250s", w.Code, later, w.Body.String())
	}
	for _, loop := range []string{all, priority} {
		run := bulkLoopRuns(t, s, ws, loop, 1)[0]
		if run.EntityID != ids[0] || loop == priority && run.TriggerValue != priorityLabel(2) {
			t.Fatalf("issue=%s value=%s", run.EntityID, run.TriggerValue)
		}
	}
}

func TestBulkLoopsEmptyEstimateToZero(t *testing.T) {
	f, s, ids, all, _ := bulkLoopFixture(t, 1, func(data *domain.Bootstrap, ids []string) {
		issue, err := issueByID(data, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		settings := data.TeamSettings[issue.Team.ID]
		settings.EstimateAllowZero = true
		data.TeamSettings[issue.Team.ID] = settings
		issue.Estimate = nil
	})
	if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"estimate": 0}, false); w.Code != 200 {
		t.Fatalf("batch %d: %.250s", w.Code, w.Body.String())
	}
	ws := f.data.Workspace.URLKey
	issue, err := s.store.IssueRecord(t.Context(), ws, ids[0])
	if err != nil || issue.Estimate == nil || *issue.Estimate != 0 || issue.Version <= 1 {
		t.Fatalf("expected a saved zero estimate, version %d: %v", issue.Version, err)
	}
	if run := bulkLoopRuns(t, s, ws, all, 1)[0]; run.EntityID != ids[0] {
		t.Fatalf("unexpected issue %s", run.EntityID)
	}
}

func TestBulkLoopsFailedCommit(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 1, nil)
	var failed atomic.Bool
	s.store.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		failed.Store(true)
		_ = tx.Rollback()
		return errors.New("test commit refused")
	}, false)
	if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 2}, false); w.Code == 200 || !failed.Load() {
		t.Fatalf("commit failure status %d", w.Code)
	}
	for _, loop := range []string{all, priority} {
		bulkLoopRuns(t, s, f.data.Workspace.URLKey, loop, 0)
	}
}

func TestBulkLoopsNoReceivers(t *testing.T) {
	f, s, ids, all, _ := bulkLoopFixture(t, 1, func(data *domain.Bootstrap, ids []string) {
		data.Loops[0].Enabled = false
		data.Loops[1].TriggerType = "schedule"
	})
	var statements atomic.Int64
	b := s.backgroundWork()
	b.ctx = store.WithSQLStatementObserver(b.ctx, func(string) { statements.Add(1) })
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "loop_run_records") || strings.Contains(query, "'loops'") && !strings.Contains(query, "workspace_cache_revisions") {
			t.Error("separate loop statement during the request")
		}
	})
	if w := f.batchRequest(ctx, s, f.data.Viewer, nil, ids, map[string]any{"priority": 2}, nil, false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	bulkLoopRuns(t, s, f.data.Workspace.URLKey, all, 0)
	if statements.Load() != 0 {
		t.Fatalf("background statements=%d", statements.Load())
	}
}

func TestBulkLoopsRetryDecision(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 26, nil)
	ws := f.data.Workspace.URLKey
	e := &routedEvent{workspace: ws, workspaceID: f.data.Workspace.ID, step: 3, event: domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: "batch"}}
	for i, id := range ids {
		issue, err := s.store.IssueRecord(t.Context(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		issue.Priority = 3
		if i < 2 {
			issue.Priority = 2
		}
		raw, err := json.Marshal(issue)
		if err != nil {
			t.Fatal(err)
		}
		e.bulk = append(e.bulk, domain.DomainEvent{Snapshot: raw, PreviousValues: json.RawMessage(`{"priority":1}`)})
	}
	var release func()
	s.store.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "loop.run_started" && release == nil {
			var err error
			release, err = s.store.HoldMetadataReadWorkForTesting(s.store.MetadataWorkReadRoomForTesting())
			if err != nil {
				t.Error(err)
			}
		}
	})
	before := e.size()
	ctx, _ := s.store.WithMetadataReadDemand(t.Context())
	err := s.routeEvent(ctx, e, false)
	if release == nil {
		t.Fatalf("first match did not start: %v", err)
	}
	release()
	s.store.SetWebhookSink(nil)
	if !store.MetadataWorkContended(err) {
		t.Fatalf("expected a pending match: %v", err)
	}
	if len(e.bulkRetry) != 1 {
		t.Fatalf("pending starts: %d", len(e.bulkRetry))
	}
	pending := e.bulkRetry[0]
	trigger := pending.trigger
	minimum := int(reflect.TypeFor[waitingLoopStart]().Size()) + len(pending.loopID) + len(trigger.bulkRunID) +
		len(trigger.Kind) + len(trigger.EventType) + len(trigger.EntityType) + len(trigger.EntityID) +
		len(trigger.Label) + len(trigger.Reason.Code) + len(trigger.Reason.Value)
	if charged := e.size() - before; charged < minimum {
		t.Fatalf("charged %d bytes for pending start, want at least %d", charged, minimum)
	}
	bulkLoopRuns(t, s, ws, priority, 1)
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.loop_filters", all, nil, func(data *domain.Bootstrap) error {
		for i := range data.Loops {
			data.Loops[i].TriggerConfig = map[string]any{"event": "priority", "value": 3}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.routeEvent(t.Context(), e, false); err != nil {
		t.Fatal(err)
	}
	if run := bulkLoopRuns(t, s, ws, all, 1)[0]; run.Summary == nil || run.Summary.Status != "skipped" {
		t.Fatal("the original skip must stand")
	}
	for _, run := range bulkLoopRuns(t, s, ws, priority, 2) {
		if !slices.Contains(ids[:2], run.EntityID) {
			t.Fatal("retry changed the original matches")
		}
	}
}

func TestBulkLoopsSelectedCascade(t *testing.T) {
	var completed string
	f, s, ids, all, _ := bulkLoopFixture(t, 3, func(data *domain.Bootstrap, ids []string) {
		parent, err := issueByID(data, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		settings := data.TeamSettings[parent.Team.ID]
		settings.AutoCloseSubIssues = true
		data.TeamSettings[parent.Team.ID] = settings
		done := firstStateOfType(data, parent.Team.ID, "completed")
		if done == nil {
			t.Fatal("missing completed state")
		}
		completed = done.ID
		parent.SubIssueIDs = ids[1:]
		for _, id := range ids[1:] {
			child, err := issueByID(data, id)
			if err != nil {
				t.Fatal(err)
			}
			child.ParentID = &parent.ID
		}
	})
	if w := f.batch(s, f.data.Viewer, nil, ids[:2], map[string]any{"stateId": completed}, false); w.Code != 200 {
		t.Fatalf("batch %d: %.250s", w.Code, w.Body.String())
	}
	ws := f.data.Workspace.URLKey
	for _, id := range ids[1:] {
		if issue, err := s.store.IssueRecord(t.Context(), ws, id); err != nil || issue.State.ID != completed {
			t.Fatalf("child %s: state=%s err=%v", id, issue.State.ID, err)
		}
	}
	for _, run := range bulkLoopRuns(t, s, ws, all, 2) {
		if !slices.Contains(ids[:2], run.EntityID) {
			t.Fatal("unselected child started a loop")
		}
	}
}

func TestBulkLoopsTrashed(t *testing.T) {
	f, s, ids, all, priority := bulkLoopFixture(t, 1, nil)
	ws := f.data.Workspace.URLKey
	s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.batch_updated" {
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+ids[0], nil, ws, http.StatusNoContent)
		}
	})
	if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 2}, false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, err := s.store.IssueRecord(t.Context(), ws, ids[0]); !isNoRows(err) {
		t.Fatalf("expected the issue in trash: %v", err)
	}
	for _, loop := range []string{all, priority} {
		bulkLoopRuns(t, s, ws, loop, 0)
	}
}

func TestBulkLoopsSkipHistory(t *testing.T) {
	f, s, ids, all, _ := bulkLoopFixture(t, 26, nil)
	ws := f.data.Workspace.URLKey
	for i := range loopRunHistory {
		at := time.Now().UTC().Add(time.Duration(i-loopRunHistory) * time.Minute)
		run := domain.LoopRun{ID: idgen.New("loop_run_"), LoopID: all, Status: "completed", StartedAt: at, FinishedAt: &at}
		if err := s.store.CreateLoopRun(t.Context(), ws, run, store.LoopRunLease{}); err != nil {
			t.Fatal(err)
		}
	}
	if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"title": "Edited"}, false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if newest := bulkLoopRuns(t, s, ws, all, loopRunHistory)[0]; newest.TriggerReason != "bulk_limit" {
		t.Fatal("skip missing from history")
	}
	counts, err := s.store.LoopRunCounts(t.Context(), ws, time.Time{})
	if err != nil || counts[all] != loopRunHistory-1 {
		t.Fatalf("after trimming and excluding the skip: %v %v", counts, err)
	}
	if w := f.batch(s, f.data.Viewer, nil, ids[:1], map[string]any{"title": "Again"}, false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if run := bulkLoopRuns(t, s, ws, all, loopRunHistory)[0]; run.EntityID != ids[0] || run.Status != "running" {
		t.Fatal("skip prevented the next run")
	}
}
