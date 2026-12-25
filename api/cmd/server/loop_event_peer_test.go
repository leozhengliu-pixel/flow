package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func editEventLoops(t *testing.T, f *eventLoopFixture, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.loop_edit", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Install the initial definitions once. Only the stamp's own coordination
// can advance the serving copy during dispatch.
func installEventLoops(t *testing.T, f *eventLoopFixture) {
	t.Helper()
	if err := f.reader.ReloadWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	f.reader.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		return apply()
	}))
}

func TestLoopEventPeerDefinition(t *testing.T) {
	for _, mode := range []string{"worker", "local", "paused", "deleted", "current", "outputs"} {
		t.Run(mode, func(t *testing.T) {
			id := idgen.New("event-loop-")
			f := newEventLoopFixture(t, false, id)
			ctx := t.Context()
			var owner string
			editEventLoops(t, f, func(data *domain.Bootstrap) {
				item := loopByID(data, id)
				owner = item.OwnerID
				item.TeamAccess, item.TeamID = "selected", "scope-public"
				item.TriggerConfig["teamIds"] = []any{"scope-public", "scope-private"}
				item.WebSearch, item.ConnectorIDs = true, []string{"previous"}
				item.ExpectedOutputs = []string{"document"}
				if mode == "worker" {
					item.OwnerID = "previous-owner"
				}
				ensureLoopVersion(data, item)
			})
			installEventLoops(t, f)
			if mode != "current" {
				editEventLoops(t, f, func(data *domain.Bootstrap) {
					item := loopByID(data, id)
					switch mode {
					case "paused":
						item.Enabled = false
					case "deleted":
						data.Loops = nil
					case "outputs":
						item.ExpectedOutputs = []string{"issue"}
					default:
						before := *item
						item.OwnerID, item.WebSearch, item.ConnectorIDs = owner, false, []string{}
						item.TriggerConfig = map[string]any{"event": "updated", "teamIds": []any{"scope-public"}}
						item.Instructions, item.ExpectedOutputs = "Report the current project list.", []string{"none"}
						recordLoopVersion(data, &before, item, time.Now().UTC(), 0)
					}
				})
				if state, err := f.reader.WorkspacePeerState(ctx, f.workspace); err != nil || state.Current {
					t.Fatal("expected a pending edit", err)
				}
			}
			if mode == "paused" || mode == "deleted" {
				// The edit commits after routing has selected the loop.
				trigger := loopTrigger{Kind: "event", EntityType: "project", EntityID: "scope-allowed-project"}
				_, err := f.service.startLoopRun(ctx, f.workspace, id, trigger, "")
				want := errLoopUnavailable
				if mode == "deleted" {
					want = errNotFound
				}
				if !errors.Is(err, want) || f.runs(t, id) != 0 {
					t.Fatalf("start returned %v, want %v and no run", err, want)
				}
				events, err := f.writer.Events(ctx, id)
				if err != nil || slices.ContainsFunc(events, func(e domain.DomainEvent) bool { return e.Type == "loop.run_started" }) {
					t.Fatal("unexpected run stamp", err)
				}
				return
			}
			provider := &fakeLoopProvider{}
			if mode == "local" {
				provider.script(`tool:list_projects {"limit":20}`, `tool:finish_run {"status":"done","summary":"Listed."}`)
				upstream := httptest.NewServer(http.HandlerFunc(provider.serve))
				t.Cleanup(upstream.Close)
				agent := &f.service.agent
				agent.Runtime, agent.WorkerSecret, agent.BaseURL, agent.ToolsEnabled = "", "", upstream.URL, true
				f.service.agentClient = upstream.Client()
				setLoopLimits(f.service, func(limits *loopRunLimits) { limits.MaxConcurrentPerWorkspace = 1 })
			}
			statements := 0
			observed := store.WithSQLStatementObserver(ctx, func(string) { statements++ })
			route, finish := f.reader.WithEventReceivers(observed, store.EventReach{Loops: true}, false)
			event := domain.DomainEvent{Type: "project.updated", AggregateID: "scope-allowed-project"}
			err := f.service.dispatchLoopTriggers(route, &routedEvent{workspace: f.workspace, event: event})
			if copied := finish(); err != nil || copied != nil {
				t.Fatal(err, copied)
			}
			if mode == "current" && statements != 1 {
				t.Fatalf("routing and start read used %d statements, want one stamp check", statements)
			}
			var run domain.LoopRun
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				runs, err := f.reader.ListLoopRuns(ctx, f.workspace, id, 2)
				if err != nil || len(runs) != 1 {
					t.Fatalf("got %d runs, want one: %v", len(runs), err)
				}
				run = runs[0]
				if mode != "local" || run.Status != "running" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("local run did not finish")
				}
			}
			if mode == "current" {
				if run.Version != 1 || !slices.Equal(run.ExpectedOutputs, []string{"document"}) {
					t.Fatal("unexpected initial version or outputs", run.Version, run.ExpectedOutputs)
				}
				return
			}
			if mode == "outputs" {
				if run.Version != 1 || !slices.Equal(run.ExpectedOutputs, []string{"issue"}) {
					t.Fatal("expected edited outputs on version one", run.Version, run.ExpectedOutputs)
				}
				return
			}
			if run.VersionID != loopVersionID(id, 2) || run.Version != 2 || len(run.ExpectedOutputs) != 0 || slices.Contains(run.Notices, loopWebSearchUnavailable) {
				t.Errorf("version %s, outputs %v, notices %v", run.VersionID, run.ExpectedOutputs, run.Notices)
			}
			if mode == "local" {
				if run.Status != "completed" || provider.calls() == 0 || !strings.Contains(provider.lastInput(), "Report the current project list.") {
					t.Errorf("local status=%s, error=%s, current instructions expected", run.Status, run.Error)
				}
				result := loopToolResult(t, provider, 0)
				if !strings.Contains(result, "Allowed project") || strings.Contains(result, "Hidden project") {
					t.Error("project list did not match the selected team")
				}
				return
			}
			queued, info, ok := f.service.workerLoopRunOf(ctx, f.workspace, run.ID)
			var principal agentRunPrincipal
			if !ok || json.Unmarshal(queued.Principal, &principal) != nil || principal.UserID != owner || len(principal.Connectors) != 0 {
				t.Error("expected the current owner and no connectors")
			}
			// Each worker payload request owns its cold workspace projection.
			payload := func() (*loopRunContext, error) {
				request, scope := store.WithColdScope(ctx, "GET /internal/agent-runtime/runs/{id}/payload")
				defer scope.Close()
				return f.service.workerLoopContext(request, queued, info)
			}
			lc, err := payload()
			if err != nil {
				t.Fatal(err)
			}
			if lc.loop.OwnerID != owner || lc.data.Viewer.ID != owner || lc.loop.Instructions != "Report the current project list." {
				t.Error("worker definition and viewer must match the queued owner and instructions")
			}
			if lc.loop.WebSearch || !slices.Equal(lc.scope.toolKey().TeamIDs, []string{"scope-public"}) {
				t.Error("worker tools did not match the current loop")
			}
			// Leave another admin in the workspace and revoke the queued owner
			// on the writer while the worker still has its original directory.
			resourceAccessScaleJoin(t, f.platform, "Second admin", idgen.New("loop-admin-")+"@example.test", "admin", "scope-public")
			if err := f.writer.SuspendMember(ctx, lc.data.Workspace.ID, owner); err != nil {
				t.Fatal(err)
			}
			if got, err := payload(); got != nil || err == nil || err.Error() != "the loop owner cannot access this workspace" {
				t.Fatalf("expected suspended owner to be refused, got %v", err)
			}
		})
	}
}

func TestLoopEventPeerProject(t *testing.T) {
	for _, change := range []string{"created", "moved", "missing", "teamless"} {
		t.Run(change, func(t *testing.T) {
			first, second := idgen.New("first-"), idgen.New("second-")
			f := newEventLoopFixture(t, false, first, second)
			var actor domain.User
			var workspaceID string
			editEventLoops(t, f, func(data *domain.Bootstrap) {
				actor, workspaceID = data.Viewer, data.Workspace.ID
				for id, team := range map[string]string{first: "scope-public", second: "scope-private"} {
					item := loopByID(data, id)
					item.Level, item.TeamAccess, item.TeamID = "team", "selected", team
				}
			})
			installEventLoops(t, f)
			id := "new-project"
			if change != "missing" {
				editEventLoops(t, f, func(data *domain.Bootstrap) {
					if change == "moved" {
						id = "scope-allowed-project"
						for i := range data.Projects {
							if data.Projects[i].ID == id {
								data.Projects[i].Name = "Moved project"
								data.Projects[i].TeamIDs = []string{"scope-private"}
							}
						}
						return
					}
					p := domain.Project{ID: id, Name: "Recently added"}
					if change == "created" {
						p.TeamIDs = []string{"scope-private"}
					}
					data.Projects = append(data.Projects, p)
				})
			}
			event := domain.DomainEvent{Type: "project.updated", AggregateID: id}
			ctx := t.Context()
			checkPeer := change == "created" || change == "moved"
			keyed := false
			if checkPeer {
				// Summary preparation takes its source after the edit callback.
				// Install a different generation after SQL commit, before the
				// prepared image compares its source with the installed one.
				restore := f.reader.SetObservedCommitAnswerForTesting(func() error {
					return f.reader.EditInstalledMetadataFixtureForTesting(ctx, f.workspace, []string{"projects"}, func(data *domain.Bootstrap) {
						for i := range data.Projects {
							if data.Projects[i].ID == "scope-hidden-project" {
								data.Projects[i].Summary = "Concurrent edit"
							}
						}
					})
				})
				write, _ := store.WithPostCommitPlan(store.ContextWithActor(ctx, actor), event.Type)
				write = store.WithSQLStatementObserver(store.WithScopedSelectionWrite(write), func(string) {})
				scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "projects", ID: id}}}
				summary := "edited on peer"
				ok, err := f.reader.TryProjectSummary(write, f.workspace, workspaceID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
					data.Projects[0].Summary, data.Projects[0].UpdatedAt = summary, time.Now().UTC()
					return nil
				})
				restore()
				if err != nil || !ok {
					t.Fatalf("summary handled=%t err=%v", ok, err)
				}
				installed, ok, err := f.reader.BeginLoopRunStartRead(t.Context(), f.workspace, first)
				if err != nil || !ok {
					t.Fatal(err)
				}
				err = installed.LoadEntity(t.Context(), "project", id)
				projects := installed.Data.Projects
				behind := change == "created" && len(projects) == 0 ||
					change == "moved" && len(projects) == 1 && projects[0].Name == "Allowed project"
				installed.Close()
				if err != nil || !behind {
					t.Fatal("expected the previous installed project after the overlapping edit", err)
				}
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
					if len(args) >= 3 && args[0] == f.workspace && args[1] == "projects" && args[2] == id &&
						strings.Contains(query, "FROM workspace_metadata_records WHERE") && strings.Contains(query, "record_key") {
						keyed = true
					}
				})
			}
			if err := f.service.dispatchLoopTriggers(ctx, &routedEvent{workspace: f.workspace, event: event}); err != nil {
				t.Fatal(err)
			}
			if checkPeer && !keyed {
				t.Error("expected routing to read the project by key")
			}
			a, b := f.runs(t, first), f.runs(t, second)
			want := map[string][2]int{"created": {0, 1}, "moved": {0, 1}, "missing": {0, 0}, "teamless": {1, 1}}[change]
			if [2]int{a, b} != want {
				t.Fatalf("team runs: first=%d second=%d, want %v", a, b, want)
			}
		})
	}
}
