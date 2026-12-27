package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Run the local maintenance that precedes leader election without scheduling deliveries.
func tickLocalMaintenance(t *testing.T, s *server) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.workspaceLastSweep.Store(0) // Advance to the next local sweep.
	s.settingsLastSweep.Store(time.Now().Unix() / 60)
	_ = s.runDeliverySchedulerTick(ctx)
}

func triageRecoveryPages(t *testing.T) (*server, string, map[string]domain.TeamSettings, time.Time) {
	t.Helper()
	repo := selectedFixtureStore(t)
	s := &server{store: repo}
	s.agent.Enabled = true
	workspace := repo.Bootstrap().Workspace.URLKey
	now := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)
	var teams map[string]domain.TeamSettings
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.triage_recovery", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0]
		teams = map[string]domain.TeamSettings{team.ID: {TriageEnabled: true}}
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		backlog := *stateForTeamByType(data, team.ID, "backlog")
		for i := range 9 {
			data.Issues = append(data.Issues, domain.Issue{ID: fmt.Sprintf("cursor-%d", i), Identifier: fmt.Sprintf("REC-%d", i+1000), Number: i + 1000,
				Team: team, State: backlog, Creator: data.Viewer, Title: "Import progress", CreatedAt: old, UpdatedAt: old, Version: 1})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s, workspace, teams, now
}

func TestTriageRecoveryCursorReplacement(t *testing.T) {
	s, workspace, teams, now := triageRecoveryPages(t)
	queue := func() {
		t.Helper()
		if err := s.queueTriageRecovery(t.Context(), workspace, teams, now); err != nil {
			t.Fatal(err)
		}
	}
	queue()
	replaced := false
	s.pruneAbsentWorkspaceState(func(key string) bool {
		if key != workspace || replaced {
			return false
		}
		// The absence check saw the old workspace leave. The same URL
		// gets a fresh first page before the sweep removes the old one.
		replaced = true
		s.triageRecoveryCursor.Delete(key)
		queue()
		return true
	})
	if _, ok := s.triageRecoveryCursor.Load(workspace); !replaced || !ok {
		t.Fatal("sweep did not preserve the replacement page")
	}
	queue()
	if _, ok := s.triageRecoveryCursor.Load(workspace); ok {
		t.Fatal("recovery repeated the first page")
	}
}

func TestTriageRecoveryCursorRetirement(t *testing.T) {
	s, workspace, teams, now := triageRecoveryPages(t)
	repo := s.store
	queue := func(settings map[string]domain.TeamSettings) {
		t.Helper()
		if err := s.queueTriageRecovery(t.Context(), workspace, settings, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		found := false
		for range s.triageRecoveryCursor.Range {
			found = true
			break
		}
		if found != want {
			t.Fatalf("cursor retained = %t, want %t", found, want)
		}
	}
	queue(teams)
	tickLocalMaintenance(t, s)
	check(true)
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.queueTriageRecovery(stopped, workspace, teams, now); err == nil {
		t.Fatal("canceled page read succeeded")
	}
	queue(teams)
	check(false) // The ninth issue completes the scan even after a failed read.
	queue(teams)
	check(true)
	queue(nil)
	check(false)
	queue(teams)
	check(true)
	setTriage := func(enabled bool) {
		applyAIPolicy(t, repo, workspace, func(settings *domain.WorkspaceSettings) {
			settings.FeatureFlags["triage-intelligence"] = enabled
		})
	}
	setTriage(false)
	queue(teams)
	check(false)
	setTriage(true)
	queue(teams)
	check(true) // Start again with the first eight issues.
	if err := repo.DeleteWorkspace(workspaceFixtureContext(t.Context()), workspace); err != nil {
		t.Fatal(err)
	}
	tickLocalMaintenance(t, s)
	check(false)
}

func TestCoverageLogReplacement(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	const pass, workspace = "test pass", "reused"
	record := func() {
		t.Helper()
		if !s.skipUncoveredWorkspace(pass, workspace, store.ErrBoundedMetadataCoverage) {
			t.Fatal("coverage error not recorded")
		}
	}
	record()
	replaced := false
	s.pruneAbsentWorkspaceState(func(key string) bool {
		if key != workspace || replaced {
			return false
		}
		s.coveredWorkspacePassed(pass, key)
		record()
		replaced = true
		return true
	})
	if _, ok := s.coverageLogs.Load([2]string{pass, workspace}); !replaced || !ok {
		t.Fatal("sweep did not preserve the new coverage log marker")
	}
}

func TestCoverageLogRetirement(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	logs := newWorkspaceCapture(t)
	live := s.store.DefaultWorkspaceKey()
	const retired = "retired-key"
	for range 2 {
		for _, key := range []string{live, retired} {
			if !s.skipUncoveredWorkspace("test pass", key, store.ErrBoundedMetadataCoverage) {
				t.Fatal("coverage error not recorded")
			}
		}
		tickLocalMaintenance(t, s)
	}
	for key, want := range map[string]int{live: 1, retired: 2} {
		if count := strings.Count(logs.String(), "test pass: skipping workspace="+key+" "); count != want {
			t.Errorf("logged %q %d times, want %d", key, count, want)
		}
	}
	s.coveredWorkspacePassed("test pass", live)
	s.skipUncoveredWorkspace("test pass", live, store.ErrBoundedMetadataCoverage)
	if strings.Count(logs.String(), "test pass: skipping workspace="+live+" ") != 2 {
		t.Error("successful pass did not reset logging")
	}
}

func TestRecurringNormalizationRetirement(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	live := s.store.DefaultWorkspaceKey()
	s.recurringNormalized.Store(live, true)
	s.recurringNormalized.Store("removed", true)
	tickLocalMaintenance(t, s)
	if _, ok := s.recurringNormalized.Load("removed"); ok {
		t.Error("removed workspace still marked normalized")
	}
	if _, ok := s.recurringNormalized.Load(live); !ok {
		t.Error("live workspace lost its normalization marker")
	}
}

func TestAppliedVersionRetirement(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	live := s.store.DefaultWorkspaceKey()
	v := &s.workspaceVersions
	v.record(live, 7)
	v.record("removed", 15)
	tickLocalMaintenance(t, s)
	if v.current("removed") != 0 || v.current(live) != 7 {
		t.Errorf("remaining applied versions = %v", v.applied)
	}
	v.record("removed", 2)
	if v.current("removed") != 2 {
		t.Error("new workspace did not start with its own version")
	}
}

func TestWebhookReconcileRetirement(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	idle := applicationReconcileKey{"removed", true}
	waiting := applicationReconcileKey{"pending", true}
	recent := applicationReconcileKey{"cooling", true}
	pending := &applicationReconcile{}
	pending.waiting.Store(true)
	s.webhookReconciles.Store(waiting, pending)
	s.webhookReconciles.Store(idle, &applicationReconcile{})
	s.webhookReconciles.Store(recent, &applicationReconcile{started: time.Now().Add(time.Hour)})
	tickLocalMaintenance(t, s)
	if _, ok := s.webhookReconciles.Load(idle); ok {
		t.Error("idle reconcile retained")
	}
	if value, _ := s.webhookReconciles.Load(waiting); value != pending {
		t.Error("waiting reconcile lost")
	}
	if _, ok := s.webhookReconciles.Load(recent); !ok {
		t.Error("member pause lost")
	}
	pending.waiting.Store(false)
	tickLocalMaintenance(t, s)
	if _, ok := s.webhookReconciles.Load(waiting); ok {
		t.Error("finished reconcile retained")
	}
}

func TestRealtimeRulesRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	live := s.store.DefaultWorkspaceKey()
	snapshot := &store.PulseFeedSnapshot{Projects: []domain.Project{{ID: "project"}}}
	kept := h.pulseRulesFor(live, snapshot)
	old := h.pulseRulesFor("removed", snapshot)
	building := &pulseRulesEntry{ready: make(chan struct{})}
	h.rules.entries["building"] = building
	tickLocalMaintenance(t, s)
	if h.rules.entries["building"] != building {
		t.Fatal("in-progress rules build evicted")
	}
	close(building.ready)
	tickLocalMaintenance(t, s)
	if h.rules.entries["building"] != nil {
		t.Error("completed rules build retained")
	}
	if h.pulseRulesFor(live, snapshot) != kept {
		t.Error("live index evicted")
	}
	if rebuilt := h.pulseRulesFor("removed", snapshot); rebuilt == old || rebuilt.projects["project"] == nil {
		t.Error("expected a fresh project index")
	}
}

func TestRealtimeReplayRetirement(t *testing.T) {
	h := newRealtimeHub()
	h.ordered = true
	s := &server{store: selectedFixtureStore(t), realtime: h}
	live := s.store.DefaultWorkspaceKey()
	_, stop := h.subscribeLockedMode("removed", "old-id", "", "", false, false, h.budget.acquire)
	for _, key := range []string{live, "removed"} {
		h.followPeerReplay(key, 1)
		h.publish(key, domain.RealtimeEvent{ID: "second", Seq: 2, Type: "issue.updated"})
		h.publish(key, domain.RealtimeEvent{ID: "fourth", Seq: 4, Type: "issue.updated"})
	}
	tickLocalMaintenance(t, s)
	if h.order["removed"] == nil {
		t.Fatal("active stream lost replay")
	}
	stop()
	before := h.budget.used.Load()
	pending := h.order["removed"].pendingBytes
	tickLocalMaintenance(t, s)
	if h.order["removed"] != nil || h.workspaceIDs["removed"] != "" || h.history["removed"] != nil || h.historyTotal != h.historyBytes[live] || pending == 0 || before-h.budget.used.Load() != pending {
		t.Error("retired replay still holds state or budget")
	}
	h.publish(live, domain.RealtimeEvent{ID: "third", Seq: 3, Type: "issue.updated"})
	if got := h.history[live]; len(got) != 3 || got[2].ID != "fourth" {
		t.Fatalf("live replay lost ordering: %v", got)
	}
}

func TestReplayIdentityAfterHistoryEviction(t *testing.T) {
	h := newRealtimeHub()
	_, stop := h.subscribeLockedMode("released", "old-id", "", "", false, false, h.budget.acquire)
	// The replay byte limit already evicted the history. Order still owns the identity.
	h.order = map[string]*realtimeSeqOrder{"released": {last: 2}}
	stop()
	if h.workspaceIDs["released"] == "" {
		t.Fatal("live order lost identity")
	}
	h.resyncAll()
	if h.workspaceIDs["released"] != "" {
		t.Error("identity retained without replay or stream")
	}
}

func TestIdlePresenceRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	live := s.store.DefaultWorkspaceKey()
	old := domain.Presence{LastSeenAt: time.Now().Add(-2 * presenceTTL)}
	h.presence[live] = map[string]domain.Presence{"idle": old, "current": {LastSeenAt: time.Now()}}
	h.presence["empty"] = map[string]domain.Presence{"idle": old}
	_, stop := h.subscribe("stream")
	h.presence["stream"] = map[string]domain.Presence{"idle": old}
	tickLocalMaintenance(t, s)
	if len(h.presence[live]) != 1 || h.presence[live]["current"].LastSeenAt.IsZero() || h.presence["empty"] != nil {
		t.Error("idle roster did not retain just the current client")
	}
	if len(h.presence["stream"]) != 1 {
		t.Error("stream heartbeat lost its pending roster change")
	}
	stop()
	tickLocalMaintenance(t, s)
	if h.presence["stream"] != nil {
		t.Error("disconnected roster retained")
	}
}

func TestPresenceSignatureRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	live := s.store.DefaultWorkspaceKey()
	for _, key := range []string{live, "removed"} {
		h.sendPresence(key, nil)
	}
	if !h.presenceUnchanged("removed", nil) {
		t.Fatal("missing roster signature")
	}
	tickLocalMaintenance(t, s)
	if h.presenceUnchanged("removed", nil) || !h.presenceUnchanged(live, nil) {
		t.Error("expected only the live signature")
	}
}

func TestPresenceBroadcastRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	old := time.Now().Add(-2 * presenceTTL)
	h.presenceBroadcasts = map[string]*presenceBroadcastState{
		"idle": {last: old}, "pending": {last: old, timer: &serverTimer{}}, "recent": {last: time.Now()},
	}
	tickLocalMaintenance(t, s)
	if h.presenceBroadcasts["idle"] != nil || h.presenceBroadcasts["pending"] == nil || h.presenceBroadcasts["recent"] == nil {
		t.Error("expected pending and recent broadcasts only")
	}
}

func TestPresenceCleanupRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	h.presenceCleanups = map[string]time.Time{"idle": time.Now().Add(-2 * presenceTTL), "recent": time.Now()}
	tickLocalMaintenance(t, s)
	if _, ok := h.presenceCleanups["idle"]; ok || h.presenceCleanupDue("recent", 15*time.Second) {
		t.Error("expected only the recent cleanup timestamp")
	}
}

func TestWorkspaceRetirementBusyCatalog(t *testing.T) {
	h := newRealtimeHub()
	s := &server{store: selectedFixtureStore(t), realtime: h}
	h.sendPresence("removed", nil)
	done := make(chan struct{})
	observed := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		// Notification selection runs inside the catalog write lock.
		if observed || !strings.Contains(query, "SELECT n.resource_id,") {
			return
		}
		observed = true
		go func() { s.pruneWorkspaceState(); close(done) }()
		select {
		case <-done:
			if !h.presenceUnchanged("removed", nil) {
				t.Error("busy catalog treated as absence")
			}
		case <-time.After(2 * time.Second):
			t.Error("workspace cleanup waited on the catalog writer")
		}
	})
	_, err := s.store.UpdateNotificationRecord(ctx, s.store.DefaultWorkspaceKey(), "missing", "missing", "notification.updated", nil, func(*domain.Notification) {})
	if !observed {
		t.Fatalf("notification selection not reached: %v", err)
	}
	<-done
	s.pruneWorkspaceState()
	if h.presenceUnchanged("removed", nil) {
		t.Error("idle signature survived the next sweep")
	}
}

func TestWorkspaceRetirementInterval(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	tickLocalMaintenance(t, s)
	s.workspaceVersions.record("removed", 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = s.runDeliverySchedulerTick(ctx)
	if s.workspaceVersions.current("removed") != 1 {
		t.Fatal("repeated workspace sweep within a minute")
	}
	tickLocalMaintenance(t, s)
	if s.workspaceVersions.current("removed") != 0 {
		t.Fatal("next sweep retained a removed workspace")
	}
}

func TestStandaloneReplayRetirement(t *testing.T) {
	h := newRealtimeHub()
	s := &server{realtime: h}
	_, stop := h.subscribeLockedMode("gone", "old", "", "", false, false, h.budget.acquire)
	for _, key := range []string{"gone", "live", "unwatched"} {
		h.publish(key, domain.RealtimeEvent{ID: "first", Type: "issue.updated"})
	}
	absent := func(key string) bool { return key != "live" }
	s.pruneAbsentWorkspaceState(absent)
	if len(h.history["gone"]) != 1 || h.workspaceIDs["gone"] != "old" {
		t.Error("active replay lost")
	}
	stop()
	s.pruneAbsentWorkspaceState(absent)
	if len(h.history) != 1 || len(h.history["live"]) != 1 || len(h.historyBytes) != 1 || h.historyTotal != h.historyBytes["live"] || len(h.workspaceIDs) != 0 {
		t.Error("inactive replay or its accounting survived retirement")
	}
	h.publish("reused", domain.RealtimeEvent{ID: "old", Type: "issue.updated"})
	s.pruneAbsentWorkspaceState(func(key string) bool {
		if key != "reused" {
			return false
		}
		h.mu.Lock()
		h.clearReplayLocked(key)
		h.mu.Unlock()
		h.publish(key, domain.RealtimeEvent{ID: "new", Type: "issue.updated"})
		return true
	})
	if events := h.history["reused"]; len(events) != 1 || events[0].ID != "new" {
		t.Error("sweep removed replacement history of the same size")
	}
}
