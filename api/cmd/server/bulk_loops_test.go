package main

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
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
	b := s.backgroundWork()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b.mu.Lock()
		idle := b.running == 0
		b.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bulk loop dispatch did not finish")
		}
	}
	runs, err := s.store.ListLoopRuns(t.Context(), workspace, loop, 50)
	if err != nil || len(runs) != want {
		t.Fatalf("loop %s got %d runs, want %d: %v", loop, len(runs), want, err)
	}
	return runs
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
	if skip.Summary == nil || skip.Summary.Status != "skipped" || !strings.Contains(skip.Summary.SkipReason, "Bulk edit matched 26 issues; loops start for at most 25") || !strings.Contains(skip.Summary.SkipReason, "事项") || skip.EntityID != "" {
		t.Fatalf("expected a bilingual skip for 26: %+v", skip.Summary)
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
