package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const leaseTT = time.Hour

type loopRunStartCase struct {
	name string
	// mode is manual (startLoopRun), schedule (runDueLoops), event
	// (dispatchLoopTriggers) or concurrent (two manual starts at once).
	mode   string
	event  domain.DomainEvent
	entity [2]string
	loopID string
	seed   func(data *domain.Bootstrap)
	// local runs in process; async marks a local run whose execution
	// continues after the start, so the running lease is checked first.
	local, async                bool
	agentOff, guard             bool
	workerBudget, localBudget   bool
	rejectCreate, rejectEnqueue bool
	rejectSchedule, repeatTick  bool
	wantRuns                    int
	wantErr                     error
	wantVersion                 string
}

func TestLoopRunStartOutcomes(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	fixtureService := &server{store: repo, uploadPath: t.TempDir()}
	// loop run start drives its own clock. A live reconciler can renew the queued
	// runs' leases between a dispatch and the snapshot that checks it.
	host := httptest.NewServer(newTestHandler(t, fixtureService))
	t.Cleanup(host.Close)
	f := scaleCreateFixture(t, repo, fixtureService, host)
	workspace, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
	reader := &scaleDatabase{config: config}
	t.Cleanup(func() {
		if reader.reader != nil {
			_ = reader.reader.Close()
		}
	})
	prefix := idgen.New("sw260-")
	target, second, third, held := prefix+"target", prefix+"second", prefix+"third", prefix+"held"
	unrelated, other := prefix+"unrelated", prefix+"other"
	private, project, privateProject, issue := prefix+"private-team", prefix+"project", prefix+"private-project", prefix+"issue"
	loopIDs := []string{target, second, third, unrelated, other, held}
	at := time.Date(2026, 11, 16, 1, 2, 3, 0, time.UTC)
	due := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	tick := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	daily := map[string]any{"unit": "day", "interval": 1, "time": "09:00", "timezone": "UTC"}

	// Teams, projects and the issue are not written by a run start.
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw260_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "SWP", Name: "Private loops", Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.Projects = append([]domain.Project{
			{ID: project, Name: "Large project <&>", TeamIDs: []string{public}, Description: strings.Repeat("legal large project description ", 32000)},
			{ID: privateProject, Name: "Private project", TeamIDs: []string{private}},
		}, data.Projects...)
		data.Issues = append(data.Issues, domain.Issue{ID: issue, Identifier: "SWL-1", Title: "Loop trigger", Team: domain.Team{ID: public}, State: domain.WorkflowState{Type: "backlog"}, CreatedAt: at, UpdatedAt: at})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: prefix + "hook", Enabled: true, URL: "https://example.test/sw260"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	loop := func(id, trigger string, config map[string]any) domain.Loop {
		return domain.Loop{ID: id, Name: "Loop " + id, Status: "published", Enabled: true, Level: "workspace",
			OwnerID: f.data.Viewer.ID, Creator: f.data.Viewer, Instructions: "Summarize the work and reply.",
			InstructionsData: map[string]any{"type": "doc", "native": int64(9007199254740993)},
			TriggerType:      trigger, TriggerConfig: config, ConnectorIDs: []string{prefix + "connector"},
			ExpectedOutputs: []string{"document"}, WebSearch: true, CreatedAt: at, UpdatedAt: at, PublishedAt: &at,
			OutputContract: &domain.LoopOutputContract{Source: "person"}}
	}
	versions := func(loopID string) []domain.LoopVersion {
		definition := domain.LoopDefinition{Name: "Old", Instructions: strings.Repeat("retained version body ", 4000)}
		return []domain.LoopVersion{
			{ID: loopID + "_v2", LoopID: loopID, Version: 2, PublishedAt: at, Definition: definition},
			{ID: other + "_v1", LoopID: other, Version: 9, PublishedAt: at, Definition: definition},
			{ID: loopID + "-v7-first", LoopID: loopID, Version: 7, PublishedAt: at, Definition: definition},
			{ID: loopID + "-v7-second", LoopID: loopID, Version: 7, PublishedAt: at, Definition: definition},
		}
	}
	scheduled := func(id string) domain.Loop {
		item := loop(id, "schedule", daily)
		item.NextRunAt = &due
		return item
	}
	projectLoop := func(id string, config map[string]any) domain.Loop { return loop(id, "project", config) }
	cases := []loopRunStartCase{
		{name: "manual-create-v1", mode: "manual", wantRuns: 1, wantVersion: target + "_v1"},
		{name: "manual-current-version-ties", mode: "manual", wantRuns: 1, wantVersion: target + "-v7-first", seed: func(data *domain.Bootstrap) {
			data.LoopVersions = versions(target)
		}},
		{name: "manual-long-instructions-v1", mode: "manual", wantRuns: 1, wantVersion: target + "_v1", seed: func(data *domain.Bootstrap) {
			data.Loops[1].Instructions = strings.Repeat("legal long loop instructions <&> ", 8500)
		}},
		{name: "manual-on-project-entity", mode: "manual", entity: [2]string{"project", project}, wantRuns: 1},
		{name: "manual-on-team-entity", mode: "manual", entity: [2]string{"team", private}, wantRuns: 1},
		{name: "manual-missing-entity", mode: "manual", entity: [2]string{"cycle", prefix + "missing-cycle"}, wantRuns: 1},
		{name: "paused", mode: "manual", wantErr: errLoopUnavailable, seed: func(data *domain.Bootstrap) { data.Loops[1].Enabled = false }},
		{name: "draft", mode: "manual", wantErr: errLoopUnavailable, seed: func(data *domain.Bootstrap) { data.Loops[1].Status = "draft" }},
		{name: "loops-disabled", mode: "manual", wantErr: errLoopUnavailable, seed: func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["loops"] = false
		}},
		{name: "agent-disabled", mode: "manual", agentOff: true, wantErr: errLoopUnavailable},
		{name: "missing-loop", mode: "manual", loopID: prefix + "missing", wantErr: errNotFound},
		{name: "guard-held", mode: "manual", guard: true, wantErr: errConflict},
		{name: "worker-budget-exhausted", mode: "manual", workerBudget: true, wantRuns: 2},
		{name: "local-budget-exhausted", mode: "manual", local: true, localBudget: true, wantRuns: 1},
		{name: "local-handoff", mode: "manual", local: true, async: true, wantRuns: 1},
		{name: "local-create-failure", mode: "manual", local: true, rejectCreate: true},
		{name: "worker-enqueue-failure", mode: "manual", rejectEnqueue: true, wantRuns: 1},
		{name: "concurrent-starts", mode: "concurrent", wantRuns: 1},
		{name: "duplicate-loop-occurrences", mode: "manual", wantRuns: 1, seed: func(data *domain.Bootstrap) {
			copy := data.Loops[1]
			copy.Name, copy.Instructions = "Second occurrence", "Must not be stamped"
			data.Loops = append(data.Loops, copy)
		}},
		{name: "v1-id-collision", mode: "manual", wantRuns: 1, seed: func(data *domain.Bootstrap) {
			data.LoopVersions = []domain.LoopVersion{{ID: target + "_v1", LoopID: other, Version: 4, PublishedAt: at}}
		}},
		{name: "nested-aggregate-collision", mode: "manual", wantRuns: 1, seed: func(data *domain.Bootstrap) {
			data.Documents = []domain.Document{{ID: prefix + "document", Title: "Witness", ContentData: map[string]any{
				"nested": map[string]any{"id": target, "name": "Earlier nested aggregate"},
			}}}
		}},
		{name: "schedule-one", mode: "schedule", wantRuns: 1, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = scheduled(target)
		}},
		{name: "schedule-save-failure", mode: "schedule", rejectSchedule: true, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = scheduled(target)
		}},
		{name: "schedule-same-occurrence", mode: "schedule", repeatTick: true, wantRuns: 1, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = scheduled(target)
		}},
		{name: "schedule-several", mode: "schedule", wantRuns: 2, seed: func(data *domain.Bootstrap) {
			future := tick.Add(time.Hour)
			data.Loops[1] = scheduled(target)
			later := scheduled(third)
			later.NextRunAt = &future
			data.Loops = append(data.Loops, scheduled(second), later)
			data.LoopVersions = versions(second)
		}},
		{name: "event-project-one", mode: "event", event: domain.DomainEvent{Type: "project.updated", AggregateID: project}, wantRuns: 1, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = projectLoop(target, map[string]any{"event": "updated"})
		}},
		{name: "event-project-several", mode: "event", event: domain.DomainEvent{Type: "project.updated", AggregateID: project}, wantRuns: 2, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = projectLoop(target, map[string]any{"event": "updated"})
			data.Loops = append(data.Loops, projectLoop(second, map[string]any{"event": "updated"}), projectLoop(third, map[string]any{"event": "created"}))
			data.LoopVersions = versions(second)
		}},
		{name: "event-issue-created", mode: "event", event: domain.DomainEvent{Type: "issue.created", AggregateID: issue}, wantRuns: 2, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = loop(target, "issue", map[string]any{"event": "created"})
			data.Loops = append(data.Loops, loop(second, "issue", map[string]any{"event": "created"}), loop(third, "issue", map[string]any{"event": "comment"}))
		}},
		{name: "event-private-team-entity", mode: "event", event: domain.DomainEvent{Type: "project.updated", AggregateID: privateProject}, wantRuns: 1, seed: func(data *domain.Bootstrap) {
			scoped := projectLoop(target, map[string]any{"event": "updated", "teamIds": []string{private}})
			scoped.Level, scoped.TeamID, scoped.TeamAccess = "team", private, "selected"
			outsider := projectLoop(second, map[string]any{"event": "updated", "teamIds": []string{public}})
			outsider.Level, outsider.TeamID = "team", public
			data.Loops[1] = scoped
			data.Loops = append(data.Loops, outsider)
		}},
		{name: "event-paused-loop", mode: "event", event: domain.DomainEvent{Type: "project.updated", AggregateID: project}, seed: func(data *domain.Bootstrap) {
			data.Loops[1] = projectLoop(target, map[string]any{"event": "updated"})
			data.Loops[1].Enabled = false
		}},
	}
	provider := &fakeLoopProvider{}
	upstream := httptest.NewServer(http.HandlerFunc(provider.serve))
	t.Cleanup(upstream.Close)
	exec := func(t *testing.T, statement string) {
		t.Helper()
		if reader.reader == nil {
			rows := reader.query(t, `SELECT workspace_key FROM workspace_states WHERE workspace_key=?`, workspace)
			_ = rows.Close()
		}
		if _, err := reader.reader.ExecContext(context.Background(), statement); err != nil {
			t.Fatal(err)
		}
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	clearGuards := func() {
		loopGuards.mu.Lock()
		defer loopGuards.mu.Unlock()
		for key := range loopGuards.inFlight {
			if strings.HasPrefix(key, prefix) {
				delete(loopGuards.inFlight, key)
			}
		}
		for key := range loopGuards.recent {
			if strings.HasPrefix(key, prefix) {
				delete(loopGuards.recent, key)
			}
		}
	}
	for _, spec := range cases {
		for _, reload := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reload=%t", spec.name, reload), func(t *testing.T) {
				if (spec.rejectCreate || spec.rejectEnqueue) && config.Driver != "sqlite" {
					t.Skip("row rejection uses a SQLite trigger; the other cases cover the configured database")
				}
				{
					if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
					for _, id := range loopIDs {
						if err := repo.DeleteLoopRuns(t.Context(), workspace, id); err != nil {
							t.Fatal(err)
						}
					}
					clearGuards()
					resetCtx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "loops", "loopVersions", "documents", "workspaceSettings")
					if err := repo.MutateWorkspace(resetCtx, workspace, "scale_p21.sw260_reset", "", nil, func(data *domain.Bootstrap) error {
						big := loop(unrelated, "issue", map[string]any{"event": "comment"})
						big.Instructions = strings.Repeat("unrelated loop instructions ", 16000)
						data.Loops = []domain.Loop{big, loop(target, "schedule", daily)}
						data.LoopVersions = nil
						data.Documents = nil
						if data.WorkspaceSettings.FeatureFlags == nil {
							data.WorkspaceSettings.FeatureFlags = map[string]bool{}
						}
						data.WorkspaceSettings.FeatureFlags["loops"] = true
						if spec.seed != nil {
							spec.seed(data)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					source := repo
					if reload {
						source, err = store.OpenDatabaseContext(t.Context(), config)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = source.Close() })
					}
					before := loopRunStartRows(t, reader, workspace)
					journal := recurringOccurrenceJournal(t, source, f.data.Workspace.ID, "")
					service := &server{store: source, agent: appconfig.AgentConfig{Enabled: !spec.agentOff, Runtime: appconfig.AgentRuntimeWorker,
						WorkerSecret: testWorkerSecret, Protocol: "openai-responses", BaseURL: upstream.URL, Model: "flow-test", MaxOutputTokens: 256}, agentClient: upstream.Client()}
					if spec.local {
						service.agent.Runtime, service.agent.WorkerSecret = "", ""
					}
					limits := testLoopLimits()
					limits.MaxConcurrent, limits.MaxConcurrentPerWorkspace, limits.LeaseTTL = 0, 4, leaseTT
					if spec.localBudget {
						limits.MaxConcurrentPerWorkspace = 1
						registry := service.loopRunRegistry()
						registry.total, registry.perWorkspace[workspace] = 1, 1
					}
					if spec.workerBudget {
						limits.MaxConcurrentPerWorkspace = 1
						if err := repo.CreateLoopRun(t.Context(), workspace, domain.LoopRun{ID: prefix + "held-run", LoopID: held, Status: "running", StartedAt: at},
							store.LoopRunLease{Owner: prefix + "elsewhere", ExpiresAt: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
							t.Fatal(err)
						}
					}
					service.loopRunLimits.Store(limits)
					loopID := firstNonEmpty(spec.loopID, target)
					guardKey := loopID + "|" + spec.entity[1]
					if spec.guard && !loopGuards.claim(guardKey, false, time.Now(), nil) {
						t.Fatal("fixture did not claim the run guard")
					}
					rejection := strings.ReplaceAll(prefix, "-", "_") + "reject"
					dropRejection := func() { exec(t, `DROP TRIGGER IF EXISTS "`+rejection+`"`) }
					if spec.rejectCreate || spec.rejectEnqueue {
						t.Cleanup(dropRejection)
					}
					if spec.rejectCreate {
						exec(t, `CREATE TRIGGER "`+rejection+`" BEFORE INSERT ON loop_run_records WHEN NEW.workspace_key=`+quote(workspace)+` AND NEW.loop_id=`+quote(target)+` BEGIN SELECT RAISE(ABORT,'SW260 injected run record failure'); END`)
					}
					if spec.rejectEnqueue {
						exec(t, `CREATE TRIGGER "`+rejection+`" BEFORE INSERT ON agent_runs WHEN NEW.workspace_key=`+quote(workspace)+` BEGIN SELECT RAISE(ABORT,'SW260 injected queue failure'); END`)
					}
					prior := map[string]bool{}
					for _, id := range loopIDs {
						events, err := repo.Events(t.Context(), id)
						if err != nil {
							t.Fatal(err)
						}
						for _, event := range events {
							prior[event.ID] = true
						}
					}
					var mu sync.Mutex
					var webhooks []domain.DomainEvent
					var realtime []domain.RealtimeEvent
					source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						mu.Lock()
						webhooks = append(webhooks, event)
						mu.Unlock()
					})
					source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						mu.Lock()
						realtime = append(realtime, event)
						mu.Unlock()
					})
					decodes := source.WorkspaceMetadataDecodes()
					started := time.Now().UTC()
					type outcome struct {
						Run   domain.LoopRun
						Error string
					}
					var results []outcome
					start := func() outcome {
						trigger := loopTrigger{Kind: "manual", EntityType: spec.entity[0], EntityID: spec.entity[1]}
						run, err := service.startLoopRun(t.Context(), workspace, loopID, trigger, f.data.Viewer.ID)
						switch {
						case spec.wantErr != nil && !errors.Is(err, spec.wantErr):
							t.Errorf("start error %v, want %v", err, spec.wantErr)
						case spec.wantErr == nil && spec.mode != "concurrent" && !spec.rejectCreate && err != nil:
							t.Errorf("start failed: %v", err)
						}
						result := outcome{Run: run}
						if err != nil {
							result.Error = err.Error()
						}
						return result
					}
					var resume func()
					if spec.async {
						reply := make(chan struct{})
						resume = sync.OnceFunc(func() { close(reply) })
						defer resume()
						provider.mu.Lock()
						provider.wait = func(int) { <-reply }
						provider.mu.Unlock()
					}
					switch spec.mode {
					case "manual":
						results = append(results, start())
					case "concurrent":
						var wait sync.WaitGroup
						gate := make(chan struct{})
						results = make([]outcome, 2)
						for index := range results {
							wait.Add(1)
							go func() {
								defer wait.Done()
								<-gate
								results[index] = start()
							}()
						}
						close(gate)
						wait.Wait()
						sort.Slice(results, func(i, j int) bool { return results[i].Error < results[j].Error })
						if results[0].Error != "" || !strings.Contains(results[1].Error, errConflict.Error()) {
							t.Fatalf("concurrent starts did not refuse exactly one: %+v", results)
						}
					case "schedule":
						// Intervene once between the due read and the schedule write.
						intervened := false
						if spec.rejectSchedule || spec.repeatTick {
							source.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
								if !intervened {
									intervened = true
									if spec.rejectSchedule {
										return errors.New("schedule write refused")
									}
									service.runDueLoops(workspace, tick)
								}
								return apply()
							}))
							defer source.SetWorkspaceCoordinator(nil)
						}
						service.runDueLoops(workspace, tick)
						if (spec.rejectSchedule || spec.repeatTick) && !intervened {
							t.Fatal("schedule write was not attempted")
						}
					case "event":
						event := spec.event
						event.ID, event.Payload, event.CreatedAt = prefix+"event", json.RawMessage(`{}`), started
						service.dispatchLoopTriggers(t.Context(), &routedEvent{workspace: workspace, event: event})
					}
					if spec.rejectCreate || spec.rejectEnqueue {
						dropRejection()
					}
					if spec.async {
						if source.MetadataWorkUsedForTesting() == 0 {
							t.Error("the local run released its captured loop allowance before it finished")
						}
						resume()
						deadline := time.Now().Add(20 * time.Second)
						for {
							loopGuards.mu.Lock()
							_, running := loopGuards.inFlight[guardKey]
							loopGuards.mu.Unlock()
							if !running && source.MetadataWorkUsedForTesting() == 0 {
								break
							}
							if time.Now().After(deadline) {
								t.Fatal("local run did not finish and release its allowance")
							}
							time.Sleep(20 * time.Millisecond)
						}
					}
					if spec.guard {
						loopGuards.release(guardKey)
					}
					if spec.rejectCreate {
						registry := service.loopRunRegistry()
						registry.mu.Lock()
						total, reserved := registry.total, registry.perWorkspace[workspace]
						registry.mu.Unlock()
						loopGuards.mu.Lock()
						_, inFlight := loopGuards.inFlight[guardKey]
						loopGuards.mu.Unlock()
						if results[0].Error == "" || total != 0 || reserved != 0 || inFlight {
							t.Fatal("failed run record did not unwind", results[0].Error, total, reserved, inFlight)
						}
					}
					source.SetWebhookSink(nil)
					source.SetRealtimeSink(nil)
					finished := time.Now().UTC()
					runs := map[string]domain.LoopRun{}
					for _, id := range loopIDs {
						items, err := source.ListLoopRuns(t.Context(), workspace, id, 100)
						if err != nil {
							t.Fatal(err)
						}
						if len(items) > 1 {
							t.Fatalf("loop %s started %d runs", id, len(items))
						}
						if len(items) == 1 {
							runs[id] = items[0]
						}
					}
					if len(runs) != spec.wantRuns || spec.wantRuns > 0 && runs[target].ID == "" {
						t.Fatalf("started %d persisted runs, want %d including the target", len(runs), spec.wantRuns)
					}
					if spec.wantRuns == 2 && !spec.workerBudget && runs[second].ID == "" {
						t.Fatal("the second matching loop did not start")
					}
					for id, item := range runs {
						if id == held {
							if item.ID != prefix+"held-run" || item.Status != "running" {
								t.Fatal("the budget probe changed the held run")
							}
							continue
						}
						wantTrigger := spec.mode
						if wantTrigger == "concurrent" {
							wantTrigger = "manual"
						}
						if item.LoopID != id || item.StartedAt.Before(started) || item.StartedAt.After(finished) || item.VersionID == "" || item.Trigger != wantTrigger {
							t.Fatalf("stored run has invalid loop, time, version, or trigger: %+v", item)
						}
						if spec.wantVersion != "" && item.VersionID != spec.wantVersion {
							t.Fatalf("run selected version %s, want %s", item.VersionID, spec.wantVersion)
						}
						queued := !(spec.local || spec.workerBudget || spec.rejectEnqueue)
						checkLoopRunStartLease(t, source, reader, workspace, item, queued, f.data.Viewer.ID)
						if (spec.workerBudget || spec.localBudget) && (item.Status != "failed" || item.FailureReason != "budget_exhausted") ||
							spec.rejectEnqueue && (item.Status != "failed" || item.FailureReason != "unavailable") {
							t.Fatalf("failed start stored the wrong outcome: %+v", item)
						}
					}
					var events []domain.DomainEvent
					for _, id := range loopIDs {
						all, err := repo.Events(t.Context(), id)
						if err != nil {
							t.Fatal(err)
						}
						for _, event := range all {
							if prior[event.ID] {
								continue
							}
							events = append(events, event)
						}
					}
					mu.Lock()
					hooks, live := slices.Clone(webhooks), slices.Clone(realtime)
					mu.Unlock()
					wants := []string{}
					for _, id := range []string{target, second} {
						if runs[id].ID == "" && !(id == target && spec.rejectCreate) {
							continue
						}
						if spec.mode == "schedule" {
							wants = append(wants, "loop.scheduled:"+id)
						}
						wants = append(wants, "loop.run_started:"+id)
					}
					checkLoopRunStartPublications(t, source, f.data.Workspace.ID, journal, wants, events, hooks, live, runs)
					checkLoopRunStartRows(t, before, loopRunStartRows(t, reader, workspace), wants, runs, started, finished)
					if used := source.MetadataWorkUsedForTesting(); used != 0 {
						t.Fatalf("bounded start retained %d bytes of metadata work", used)
					}
					if source.WorkspaceMetadataDecodes() != decodes {
						t.Fatal("bounded start decoded complete workspace metadata")
					}
				}
			})
		}
	}
}

type loopRunStartState struct {
	loops     []domain.Loop
	versions  []domain.LoopVersion
	documents []metadataRow
	root      map[string]json.RawMessage
	shapes    map[string]string
}

func loopRunStartRows(t *testing.T, reader *scaleDatabase, workspace string) loopRunStartState {
	t.Helper()
	var state loopRunStartState
	rows := reader.query(t, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('loops','loopVersions','documents') ORDER BY field,collection_order,record_key`, workspace)
	defer rows.Close()
	for rows.Next() {
		var row metadataRow
		var raw []byte
		if err := rows.Scan(&row.Field, &row.Key, &row.Order, &raw); err != nil {
			t.Fatal(err)
		}
		switch row.Field {
		case "loops":
			var loop domain.Loop
			if err := json.Unmarshal(raw, &loop); err != nil || loop.ID != row.Key {
				t.Fatalf("invalid canonical loop %s: %v", row.Key, err)
			}
			state.loops = append(state.loops, loop)
		case "loopVersions":
			var version domain.LoopVersion
			if err := json.Unmarshal(raw, &version); err != nil || version.ID != row.Key {
				t.Fatalf("invalid canonical version %s: %v", row.Key, err)
			}
			state.versions = append(state.versions, version)
		case "documents":
			row.Data = raw
			state.documents = append(state.documents, row)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	rows = reader.query(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("workspace root missing", rows.Err())
	}
	var raw []byte
	if err := rows.Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &state.root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(state.root["_flowCollections"], &state.shapes); err != nil {
		t.Fatal(err)
	}
	delete(state.root, "_flowCollections")
	// Duplicate IDs live inline in the workspace root in native order.
	for field, target := range map[string]any{"loops": &state.loops, "loopVersions": &state.versions} {
		if raw := state.root[field]; len(raw) > 0 && string(raw) != "null" && string(raw) != "[]" {
			if err := json.Unmarshal(raw, target); err != nil {
				t.Fatal(err)
			}
		}
		delete(state.root, field)
	}
	return state
}

func checkLoopRunStartRows(t *testing.T, before, after loopRunStartState, wants []string, runs map[string]domain.LoopRun, started, finished time.Time) {
	t.Helper()
	if !reflect.DeepEqual(before.root, after.root) || !reflect.DeepEqual(before.documents, after.documents) || len(before.loops) != len(after.loops) {
		t.Fatal("loop start changed the workspace root, documents or loop count")
	}
	versions := slices.Clone(before.versions)
	stamped := map[string]bool{}
	for i, item := range before.loops {
		stored := after.loops[i]
		if !stamped[item.ID] && slices.Contains(wants, "loop.run_started:"+item.ID) {
			stamped[item.ID] = true
			if stored.LastRunAt == nil || stored.LastRunAt.Before(started) || stored.LastRunAt.After(finished) {
				t.Fatalf("loop %s did not persist a start timestamp", item.ID)
			}
			if run := runs[item.ID]; run.ID != "" && !stored.LastRunAt.Equal(run.StartedAt) {
				t.Fatalf("lastRunAt differs from the committed run for %s", item.ID)
			}
			item.LastRunAt = stored.LastRunAt
			if !slices.ContainsFunc(before.versions, func(v domain.LoopVersion) bool { return v.LoopID == item.ID }) {
				item.Version, item.VersionID = 1, item.ID+"_v1"
				if len(after.versions) <= len(versions) {
					t.Fatalf("missing published v1 for %s", item.ID)
				}
				v := after.versions[len(versions)]
				if v.ID != item.VersionID || v.LoopID != item.ID || v.Version != 1 || v.Definition.Name != item.Name || v.Definition.Instructions != item.Instructions {
					t.Fatalf("invalid appended v1 for %s", item.ID)
				}
				before.shapes["loopVersions"] = "array"
				if slices.ContainsFunc(versions, func(old domain.LoopVersion) bool { return old.ID == v.ID }) {
					delete(before.shapes, "loopVersions")
				}
				versions = append(versions, v)
			}
			if slices.Contains(wants, "loop.scheduled:"+item.ID) {
				if stored.NextRunAt == nil || item.NextRunAt == nil || !stored.NextRunAt.Equal(item.NextRunAt.AddDate(0, 0, 1)) {
					t.Fatalf("loop %s did not persist the next daily schedule", item.ID)
				}
				item.NextRunAt = stored.NextRunAt
			}
		}
		if !reflect.DeepEqual(item, stored) {
			t.Fatalf("stored loop fields or order changed at position %d (%s)", i, item.ID)
		}
	}
	if !slices.EqualFunc(versions, after.versions, func(a, b domain.LoopVersion) bool { return reflect.DeepEqual(a, b) }) {
		t.Fatal("loop start changed existing versions or their order")
	}
	if !reflect.DeepEqual(before.shapes, after.shapes) {
		t.Fatal("loop start changed unrelated collection shapes")
	}
}

func checkLoopRunStartLease(t *testing.T, repo *store.SQLiteStore, reader *scaleDatabase, workspace string, run domain.LoopRun, queued bool, ownerID string) {
	t.Helper()
	items, err := repo.SessionAgentRuns(t.Context(), workspace, run.ID, 100)
	if err != nil || queued && len(items) != 1 || !queued && len(items) != 0 {
		t.Fatalf("loop run queue size %d, want queued=%t: %v", len(items), queued, err)
	}
	rows := reader.query(t, `SELECT workspace_key,status,lease_owner,lease_expires_at,heartbeat_at,cancel_requested FROM loop_run_records WHERE id=?`, run.ID)
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("run record missing", rows.Err())
	}
	var key, status, owner, expiry, heartbeat string
	var cancelled int
	if err := rows.Scan(&key, &status, &owner, &expiry, &heartbeat, &cancelled); err != nil {
		t.Fatal(err)
	}
	if key != workspace || status != run.Status || cancelled != 0 {
		t.Fatalf("run lease status %q cancelled=%d, want %q", status, cancelled, run.Status)
	}
	if queued {
		item := items[0]
		var principal agentRunPrincipal
		if err := json.Unmarshal(item.Principal, &principal); err != nil || principal.UserID != ownerID || principal.Mode != agentRunModeUser ||
			item.Kind != store.AgentRunKindLoop || item.SessionID != run.ID || item.IdempotencyKey != "loop-run:"+run.ID || status != "running" || owner != workerLoopLeaseOwner(item.ID) {
			t.Fatalf("worker queue or lease did not bind to run %s and its owner: %v", run.ID, err)
		}
		until, untilErr := time.Parse(time.RFC3339Nano, expiry)
		beat, beatErr := time.Parse(time.RFC3339Nano, heartbeat)
		if untilErr != nil || beatErr != nil || until.Sub(beat) != leaseTT || run.HeartbeatAt == nil || !run.HeartbeatAt.Equal(beat) {
			t.Fatalf("incorrect queued loop lease expiry (%s) or heartbeat (%s)", expiry, heartbeat)
		}
	}
}

func checkLoopRunStartPublications(t *testing.T, repo *store.SQLiteStore, workspaceID string, before store.CommittedPage, wants []string, events, hooks []domain.DomainEvent, live []domain.RealtimeEvent, runs map[string]domain.LoopRun) {
	t.Helper()
	after := recurringOccurrenceJournal(t, repo, workspaceID, before.Head)
	hooks = slices.DeleteFunc(hooks, func(event domain.DomainEvent) bool { return !strings.HasPrefix(event.Type, "loop.") })
	live = slices.DeleteFunc(live, func(event domain.RealtimeEvent) bool { return !strings.HasPrefix(event.Type, "loop.") })
	if after.AuthzEpoch != before.AuthzEpoch || len(wants) != len(events) || len(wants) != len(hooks) || len(wants) != len(live) {
		t.Fatalf("loop start wanted %d commits at epoch %s, got %d/%d/%d events/hooks/realtime at epoch %s", len(wants), before.AuthzEpoch, len(events), len(hooks), len(live), after.AuthzEpoch)
	}
	if len(wants) == 0 && after.Head != before.Head {
		t.Fatal("refused loop start advanced the journal")
	}
	priorIndex := -1
	for i, want := range wants {
		event := hooks[i]
		if want != event.Type+":"+event.AggregateID || live[i].ID != event.ID || live[i].Type != event.Type || live[i].AggregateID != event.AggregateID {
			t.Fatalf("ordered loop publication %d was %s:%s, want %s", i, event.Type, event.AggregateID, want)
		}
		if !slices.ContainsFunc(events, func(stored domain.DomainEvent) bool {
			return stored.ID == event.ID && stored.Type == event.Type && stored.AggregateID == event.AggregateID && string(stored.Payload) == string(event.Payload)
		}) {
			t.Fatalf("published event %s does not match its persisted event", want)
		}
		if event.Type == "loop.run_started" {
			var payload struct{ RunID string }
			if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.RunID == "" || runs[event.AggregateID].ID != "" && payload.RunID != runs[event.AggregateID].ID {
				t.Fatalf("invalid run-start event binding: %v", err)
			}
		}
		seq, err := repo.RecordJournalEventSeq(t.Context(), event.ID)
		index := slices.IndexFunc(after.Transactions, func(tx store.CommittedChange) bool { return tx.Seq == seq })
		if err != nil || index <= priorIndex {
			t.Fatalf("loop start event did not advance the replay cursor in order: %d after %d, %v", index, priorIndex, err)
		}
		priorIndex = index
	}
}
