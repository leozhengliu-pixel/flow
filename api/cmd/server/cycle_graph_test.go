package main

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func graphTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func graphIssue(id, cycleID, stateType string, estimate *float64) domain.Issue {
	issue := domain.Issue{ID: id, CreatedAt: graphTime("2026-08-30T00:00:00Z"), Team: domain.Team{ID: "team"}, State: domain.WorkflowState{ID: "state_" + stateType, Type: stateType, TeamID: "team"}, Estimate: estimate}
	if cycleID != "" {
		issue.CycleID = stringPointer(cycleID)
	}
	return issue
}

func graphEvent(at string, eventType string, metadata map[string]string) domain.ActivityEvent {
	return domain.ActivityEvent{ID: at + eventType, Type: eventType, CreatedAt: graphTime(at), Metadata: metadata}
}

func float(value float64) *float64 { return &value }

var graphCycle = domain.Cycle{ID: "cycle", TeamID: "team", StartsAt: graphTime("2026-09-01T00:00:00Z"), EndsAt: graphTime("2026-09-05T00:00:00Z")}

func graphDay(t *testing.T, graph cycleGraph, date string) cycleGraphPoint {
	t.Helper()
	for _, day := range graph.Days {
		if day.Date == date {
			return day
		}
	}
	t.Fatalf("missing day %s in %#v", date, graph.Days)
	return cycleGraphPoint{}
}

func TestCycleGraphScopeHistory(t *testing.T) {
	created := func(cycle string) domain.ActivityEvent {
		return graphEvent("2026-08-30T00:00:00Z", "issue.created", map[string]string{"initialCycle": cycle})
	}
	issues := []domain.Issue{
		graphIssue("steady", "cycle", "unstarted", nil),
		graphIssue("added", "cycle", "started", nil),
		graphIssue("removed", "", "unstarted", nil),
		graphIssue("reopened", "cycle", "unstarted", nil),
		graphIssue("canceled", "cycle", "canceled", nil),
		graphIssue("elsewhere", "other", "completed", nil),
	}
	events := map[string][]domain.ActivityEvent{
		"steady":  {created("cycle")},
		"added":   {created(""), graphEvent("2026-09-02T10:00:00Z", "issue.updated", map[string]string{"cycle": "cycle", "cycleBefore": ""}), graphEvent("2026-09-03T08:00:00Z", "issue.updated", map[string]string{"stateBeforeType": "unstarted", "stateType": "started"})},
		"removed": {created("cycle"), graphEvent("2026-09-02T10:00:00Z", "issue.updated", map[string]string{"cycle": "", "cycleBefore": "cycle"})},
		"reopened": {created("cycle"),
			graphEvent("2026-09-01T09:00:00Z", "issue.updated", map[string]string{"stateBeforeType": "unstarted", "stateType": "completed"}),
			graphEvent("2026-09-02T09:00:00Z", "issue.updated", map[string]string{"stateBeforeType": "completed", "stateType": "unstarted"})},
		"canceled":  {created("cycle"), graphEvent("2026-09-02T09:00:00Z", "issue.updated", map[string]string{"stateBeforeType": "started", "stateType": "canceled"})},
		"elsewhere": {created("other")},
	}
	graph := buildCycleGraph(cycleGraphInput{Cycle: graphCycle, Issues: issues, Events: events, Settings: domain.TeamSettings{Timezone: "Etc/UTC"}, Now: graphTime("2026-09-03T12:00:00Z")})
	if len(graph.Days) != 5 || graph.StartDate != "2026-09-01" || graph.EndDate != "2026-09-05" || graph.Today != "2026-09-03" {
		t.Fatalf("graph frame=%#v", graph)
	}
	// Sep 1: steady, removed, reopened (completed), canceled (started).
	if day := graphDay(t, graph, "2026-09-01"); day.Scope != 4 || day.Started != 2 || day.Completed != 1 {
		t.Fatalf("day 1=%#v", day)
	}
	// Sep 2: added joins, removed leaves, reopened is open again, canceled drops out.
	if day := graphDay(t, graph, "2026-09-02"); day.Scope != 3 || day.Started != 0 || day.Completed != 0 {
		t.Fatalf("day 2=%#v", day)
	}
	if day := graphDay(t, graph, "2026-09-03"); day.Scope != 3 || day.Started != 1 || day.Completed != 0 {
		t.Fatalf("day 3=%#v", day)
	}
	if day := graphDay(t, graph, "2026-09-04"); !day.Future || day.Scope != 0 {
		t.Fatalf("future day=%#v", day)
	}
	summary := graph.Summary
	if summary.Scope != 3 || summary.Started != 1 || summary.Completed != 0 || summary.Added != 1 || summary.Removed != 2 {
		t.Fatalf("summary=%#v", summary)
	}
}

func TestCycleGraphPointsAndLegacyTimestamps(t *testing.T) {
	legacy := graphIssue("legacy", "cycle", "completed", float(3))
	legacy.StartedAt = pointerTime(graphTime("2026-09-01T12:00:00Z"))
	legacy.CompletedAt = pointerTime(graphTime("2026-09-02T12:00:00Z"))
	resized := graphIssue("resized", "cycle", "unstarted", float(5))
	unestimated := graphIssue("unestimated", "cycle", "unstarted", nil)
	events := map[string][]domain.ActivityEvent{
		"resized": {graphEvent("2026-09-02T06:00:00Z", "issue.updated", map[string]string{"estimate": "5", "estimateBefore": "2"})},
	}
	count := true
	graph := buildCycleGraph(cycleGraphInput{Cycle: graphCycle, Issues: []domain.Issue{legacy, resized, unestimated}, Events: events, Settings: domain.TeamSettings{EstimateType: "fibonacci", EstimateCountUnestimated: &count}, Now: graphTime("2026-09-10T00:00:00Z")})
	if !graph.Estimates || graph.Today != "" {
		t.Fatalf("graph=%#v", graph)
	}
	if day := graphDay(t, graph, "2026-09-01"); day.ScopePoints != 3+2+1 || day.StartedPoints != 3 || day.CompletedPoints != 0 || day.Scope != 3 {
		t.Fatalf("day 1=%#v", day)
	}
	if day := graphDay(t, graph, "2026-09-02"); day.ScopePoints != 3+5+1 || day.CompletedPoints != 3 || day.Completed != 1 {
		t.Fatalf("day 2=%#v", day)
	}
	if graph.Summary.ScopePoints != 9 || graph.Summary.CompletedPoints != 3 {
		t.Fatalf("summary=%#v", graph.Summary)
	}
	count = false
	graph = buildCycleGraph(cycleGraphInput{Cycle: graphCycle, Issues: []domain.Issue{legacy, resized, unestimated}, Events: events, Settings: domain.TeamSettings{EstimateType: "fibonacci", EstimateCountUnestimated: &count}, Now: graphTime("2026-09-10T00:00:00Z")})
	if graph.Summary.ScopePoints != 8 || graph.Summary.Scope != 3 {
		t.Fatalf("unestimated excluded summary=%#v", graph.Summary)
	}
}

func TestCycleGraphTimezoneDayBoundaries(t *testing.T) {
	// 03:00 UTC on Sep 2 is still the evening of Sep 1 in Los Angeles.
	issue := graphIssue("late", "cycle", "unstarted", nil)
	events := map[string][]domain.ActivityEvent{"late": {graphEvent("2026-09-02T03:00:00Z", "issue.updated", map[string]string{"cycle": "cycle", "cycleBefore": ""})}}
	input := cycleGraphInput{Cycle: graphCycle, Issues: []domain.Issue{issue}, Events: events, Now: graphTime("2026-09-10T00:00:00Z")}
	utc := buildCycleGraph(input)
	if utc.Timezone != "UTC" || graphDay(t, utc, "2026-09-01").Scope != 0 || graphDay(t, utc, "2026-09-02").Scope != 1 {
		t.Fatalf("utc=%#v", utc)
	}
	input.Settings.Timezone = "America/Los_Angeles"
	pacific := buildCycleGraph(input)
	if pacific.Timezone != "America/Los_Angeles" || graphDay(t, pacific, "2026-09-01").Scope != 1 {
		t.Fatalf("pacific=%#v", pacific)
	}
	// Today is judged in the team timezone as well.
	input.Now = graphTime("2026-09-02T05:00:00Z")
	if graph := buildCycleGraph(input); graph.Today != "2026-09-01" || !graphDay(t, graph, "2026-09-02").Future {
		t.Fatalf("pacific today=%#v", graph)
	}
	input.Settings.Timezone = "Not/AZone"
	if graph := buildCycleGraph(input); graph.Timezone != "UTC" {
		t.Fatalf("invalid timezone=%#v", graph)
	}
}

func TestCycleGraphEndpointTracksRemovedIssues(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	var cycle domain.Cycle
	for _, candidate := range bootstrap.Cycles {
		if candidate.Status == "current" {
			cycle = candidate
			break
		}
	}
	if cycle.ID == "" {
		t.Skip("fixture has no current cycle")
	}
	var issue domain.Issue
	for _, candidate := range bootstrap.Issues {
		if candidate.Team.ID == cycle.TeamID && optionalID(candidate.CycleID) != cycle.ID && candidate.State.Type != "canceled" && candidate.State.Type != "triage" {
			issue = candidate
			break
		}
	}
	if issue.ID == "" {
		t.Skip("fixture has no issue outside the current cycle")
	}
	before := requestJSON[cycleGraph](t, handler, http.MethodGet, "/api/cycles/"+cycle.ID+"/graph", nil, http.StatusOK)
	requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+issue.ID, map[string]any{"cycleId": cycle.ID}, http.StatusOK)
	added := requestJSON[cycleGraph](t, handler, http.MethodGet, "/api/cycles/"+cycle.ID+"/graph", nil, http.StatusOK)
	if added.Summary.Scope != before.Summary.Scope+1 || added.Today == "" {
		t.Fatalf("before=%#v added=%#v", before.Summary, added.Summary)
	}
	// A comment ends the edit burst, so the removal is its own record
	// instead of cancelling the addition.
	requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]any{"body": "Moving this out of the cycle"}, http.StatusCreated)
	requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+issue.ID, map[string]any{"cycleId": ""}, http.StatusOK)
	_, events, err := repository.IssueContent(t.Context(), bootstrap.Workspace.URLKey, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Metadata["cycle"] != "" || last.Metadata["cycleBefore"] != cycle.ID {
		t.Fatalf("removal activity=%#v", last)
	}
	ids, err := repository.CycleHistoryIssueIDs(t.Context(), bootstrap.Workspace.URLKey, cycle.ID)
	if err != nil || !contains(ids, issue.ID) {
		t.Fatalf("history ids=%v err=%v", ids, err)
	}
	removed := requestJSON[cycleGraph](t, handler, http.MethodGet, "/api/cycles/"+cycle.ID+"/graph", nil, http.StatusOK)
	if removed.Summary.Scope != before.Summary.Scope {
		t.Fatalf("removed=%#v", removed.Summary)
	}
	requestJSON[any](t, handler, http.MethodGet, "/api/cycles/missing/graph", nil, http.StatusNotFound)
}

func pointerTime(value time.Time) *time.Time { return &value }

func TestCycleGraphUsesInheritedEstimateOptions(t *testing.T) {
	f := projectTemplateFixtureForStore(t, selectedFixtureStore(t))
	requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, "/api/teams/"+f.teamB.ID+"/settings", map[string]any{
		"parentTeamId": f.teamA.ID, "timezone": "Asia/Tokyo", "estimateType": "notUsed", "inheritCycles": false,
	}, http.StatusOK)
	now := time.Now().UTC()
	if err := f.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.bootstrap.Workspace.URLKey, "test.cycle", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "graph-child", Number: 101, TeamID: f.teamB.ID, Status: "completed", StartsAt: now.AddDate(0, 0, -10), EndsAt: now.AddDate(0, 0, -3)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, scale := range []string{"fibonacci", "notUsed"} {
		requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, "/api/teams/"+f.teamA.ID+"/settings", map[string]any{"estimateType": scale}, http.StatusOK)
		graph := requestJSON[cycleGraph](t, f.handler, http.MethodGet, "/api/cycles/graph-child/graph", nil, http.StatusOK)
		if graph.Estimates != (scale == "fibonacci") || graph.Timezone != "Asia/Tokyo" {
			t.Fatalf("scale=%s timezone=%s estimates=%v", scale, graph.Timezone, graph.Estimates)
		}
	}
}

func TestCycleGraphEmptyAndZeroEstimateHistory(t *testing.T) {
	issue := graphIssue("resized", "cycle", "unstarted", float(5))
	events := []domain.ActivityEvent{
		graphEvent("2026-09-02T06:00:00Z", "issue.updated", map[string]string{"estimateBefore": "", "estimate": "0"}),
		graphEvent("2026-09-03T06:00:00Z", "issue.updated", map[string]string{"estimateBefore": "0", "estimate": "5"}),
	}
	tracker := newCycleGraphTracker(issue, events, nil, 1)
	for day, want := range map[string]float64{"01": 1, "02": 0, "03": 5} {
		if got := tracker.weightAt(graphTime("2026-09-" + day + "T12:00:00Z")); got != want {
			t.Errorf("day %s: got %v, want %v", day, got, want)
		}
	}
}

func TestCycleGraphStatusEntryType(t *testing.T) {
	f := projectTemplateFixtureForStore(t, selectedFixtureStore(t))
	ws := f.bootstrap.Workspace.URLKey
	issue := graphIssue("graph-status", graphCycle.ID, "started", float(3))
	issue.Team, issue.Creator = f.teamA, f.bootstrap.Viewer
	issue.Number, issue.Identifier, issue.Title = 100001, "GRAPH-100001", "Status history"
	issue.UpdatedAt, issue.Version = issue.CreatedAt, 1
	state := stateForTeamByType(&f.bootstrap, f.teamA.ID, "started")
	if state == nil {
		t.Fatal("missing started state")
	}
	issue.State = *state
	if err := f.store.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.cycle", "", nil, func(data *domain.Bootstrap) error {
		cycle := graphCycle
		cycle.TeamID = f.teamA.ID
		data.Cycles = append(data.Cycles, cycle)
		data.Issues = append(data.Issues, issue)
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		data.Activities[issue.ID] = []domain.ActivityEvent{
			graphEvent("2026-08-30T00:00:00Z", "issue.created", map[string]string{"stateId": state.ID, "stateType": "started"}),
			graphEvent("2026-09-02T09:00:00Z", "issue.updated", map[string]string{"stateBeforeId": state.ID, "stateBeforeType": "unstarted", "stateId": "review", "stateType": "unstarted"}),
			graphEvent("2026-09-03T09:00:00Z", "issue.updated", map[string]string{"stateBeforeId": "review", "stateBeforeType": "started", "stateId": state.ID, "stateType": "completed"}),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issues := []domain.Issue{issue}
	history, err := f.store.IssueInsightIntervals(t.Context(), store.IssueRecordQuery{Workspace: ws}, issues, f.bootstrap.States)
	if err != nil {
		t.Fatal(err)
	}
	if got := history[issue.ID]; len(got) != 3 || got[0].StateType != "started" || got[1].StateType != "unstarted" || got[2].StateType != "completed" {
		t.Fatalf("status history = %+v", got)
	}
	events, err := f.store.IssueHistoryEvents(t.Context(), ws, []string{issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	graph := buildCycleGraph(cycleGraphInput{Cycle: graphCycle, Issues: issues, Events: events, States: f.bootstrap.States, Now: graphCycle.EndsAt})
	if day := graphDay(t, graph, "2026-09-01"); day.Started != 1 || day.Completed != 0 {
		t.Errorf("initial day = %+v", day)
	}
	if day := graphDay(t, graph, "2026-09-02"); day.Scope != 1 || day.Started != 0 || day.StartedPoints != 0 {
		t.Errorf("review day = %+v", day)
	}
	if graph.Summary.Completed != 1 || graph.Summary.CompletedPoints != 3 {
		t.Errorf("last interval = %+v", graph.Summary)
	}

	// Exercise the creation writer too. Retyping the same status preserves
	// its entry type, while a replacement without an activity uses timestamps.
	created := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issue-records", map[string]string{
		"title": "Initial status", "teamId": f.teamA.ID, "stateId": state.ID,
	}, http.StatusCreated)
	stored, err := f.store.IssueHistoryEvents(t.Context(), ws, []string{created.ID})
	if err != nil {
		t.Fatal(err)
	}
	at := created.CreatedAt.Add(time.Hour)
	created.State.Type = "unstarted"
	if got := newCycleGraphTracker(created, stored[created.ID], nil, 1).stateTypeAt(at); got != "started" {
		t.Errorf("initial status after retyping = %q", got)
	}
	created.State = domain.WorkflowState{ID: "replacement", Type: "completed"}
	created.CompletedAt = pointerTime(at.Add(time.Hour))
	created.StartedAt = nil
	if got := newCycleGraphTracker(created, stored[created.ID], nil, 1).stateTypeAt(at); got != "unstarted" {
		t.Errorf("before replacement = %q", got)
	}
}

func TestCycleGraphFormerIssueLimit(t *testing.T) {
	f := projectTemplateFixtureForStore(t, selectedFixtureStore(t))
	ws := f.bootstrap.Workspace.URLKey
	now := time.Now().UTC()
	cycle := domain.Cycle{ID: "graph-limit", Number: 777, TeamID: f.teamA.ID, Status: "completed", StartsAt: now.AddDate(0, 0, -7), EndsAt: now.AddDate(0, 0, -5)}
	state := stateForTeamByType(&f.bootstrap, f.teamA.ID, "started")
	if state == nil {
		t.Fatal("missing started state")
	}
	issue := func(n int) domain.Issue {
		id := fmt.Sprintf("graph-limit-%05d", n)
		return domain.Issue{ID: id, Number: 100000 + n, Identifier: fmt.Sprintf("LIMIT-%d", n), Title: id, Team: f.teamA, Creator: f.bootstrap.Viewer, State: *state, CreatedAt: now.AddDate(0, 0, -10), UpdatedAt: now, Version: 1}
	}
	if err := f.store.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.cycle", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles, cycle)
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		for i := 0; i < 2; i++ {
			item := issue(i)
			data.Issues = append(data.Issues, item)
			data.Activities[item.ID] = []domain.ActivityEvent{{ID: "left-" + item.ID, Type: "issue.updated", Actor: data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"cycleBefore": cycle.ID, "cycle": ""}}}
		}
		unrelated := issue(20000)
		data.Issues = append(data.Issues, unrelated)
		data.Releases = append(data.Releases, domain.Release{ID: "graph-release", Name: "Release", IssueIDs: []string{issue(0).ID, unrelated.ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(want int, truncated bool) {
		t.Helper()
		graph := requestJSON[struct {
			Days      []cycleGraphPoint `json:"days"`
			Truncated bool              `json:"truncated"`
		}](t, f.handler, "GET", "/api/cycles/"+cycle.ID+"/graph", nil, 200)
		if len(graph.Days) == 0 || graph.Days[0].Scope != want || graph.Truncated != truncated {
			t.Fatalf("want %d truncated=%v, got %+v", want, truncated, graph)
		}
	}
	check(2, false)
	// Only the former member in this release should consume a history slot.
	historyIDs := 0
	observed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT resource_id,data FROM workspace_content_records") && strings.Contains(q, "ORDER BY resource_id,created_at,id") {
				historyIDs += len(args) - 1
			}
		})
		f.handler.ServeHTTP(w, r.WithContext(ctx))
	})
	released := requestJSON[cycleGraph](t, observed, "GET", "/api/cycles/"+cycle.ID+"/graph?releaseId=graph-release", nil, 200)
	if historyIDs != 1 || released.Truncated || len(released.Days) == 0 || released.Days[0].Scope != 1 {
		t.Fatalf("release history IDs=%d, graph=%+v", historyIDs, released)
	}
	addCurrent := func(start, end int) {
		t.Helper()
		var batch []domain.Issue
		for i := start; i < end; i++ {
			item := issue(i)
			item.CycleID = &cycle.ID
			batch = append(batch, item)
		}
		if err := f.store.ImportIssues(t.Context(), ws, batch); err != nil {
			t.Fatal(err)
		}
	}
	for start := 2; start < cycleGraphMaxIssues; start += 1000 {
		addCurrent(start, min(start+1000, cycleGraphMaxIssues))
	}
	check(cycleGraphMaxIssues, false)
	addCurrent(cycleGraphMaxIssues, cycleGraphMaxIssues+1)
	check(cycleGraphMaxIssues, true) // One former issue exceeds the remaining slots.
	addCurrent(0, 1)
	check(cycleGraphMaxIssues, true) // All slots filled before checking former issues.
	addCurrent(1, 2)
	check(cycleGraphMaxIssues, true) // Current issues alone exceed the limit.
}
