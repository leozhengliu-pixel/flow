package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func workerRunFixture(t *testing.T, repo *store.SQLiteStore) (workerLoopHarness, domain.Bootstrap) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	s := f.service
	s.authDisabled = true // Allow the fixture's loopback connector, as in newWorkerLoopHarness.
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	s.agent.WorkerSecret, s.agent.Runtime = testWorkerSecret, appconfig.AgentRuntimeWorker
	return workerLoopHarness{s: s, handler: f.host.Config.Handler}, f.data
}

func TestWorkerLoopRequiresWriteMarker(t *testing.T) {
	for _, outcome := range []string{"refused", "unconfirmed", "committed"} {
		t.Run(outcome, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				h, data := workerRunFixture(t, repo)
				notes := newAnnotatedMCP(t)
				workspace := data.Workspace.URLKey
				loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID, Name: "Notes", Instructions: "Post a note.", Status: "published", ConnectorIDs: []string{"notes"}, AllowExternalSync: true}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "application_policy.updated", "notes", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.MCPConnectorsEnabled = true
					setApplicationPolicies(data, []applicationPolicy{{ID: "notes", Kind: "mcp", Name: "Notes", URL: notes.URL, Status: "approved", Shared: true}})
					data.Loops = append(data.Loops, loop)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
				if _, err := h.s.queueLoopRunOnWorker(t.Context(), workspace, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
					t.Fatal(err)
				}
				run := h.claim(t)
				token := h.call(t, run, "/token", nil, http.StatusCreated)["token"].(string)
				name := connectorToolName("notes", "post_note")
				if listedRunTools(t, h.handler, token)[name] == nil {
					t.Fatal("missing connector tool")
				}
				// The first request reads and stores the loop's output contract in the background.
				h.s.loopContractFor(t.Context(), workspace, loop)

				var marker, injected atomic.Bool
				repo.SetWriteCommitForTesting(t, false, func() error {
					if outcome == "refused" && marker.Swap(false) {
						injected.Store(true)
						return errors.New("marker refused")
					}
					return nil
				}, func(tx *sql.Tx) error {
					if !marker.Swap(false) {
						return tx.Commit()
					}
					injected.Store(true)
					if outcome == "committed" {
						if err := tx.Commit(); err != nil {
							return err
						}
					} else if err := tx.Rollback(); err != nil {
						return err
					}
					return store.ErrCommitOutcomeUnknown
				}, false)
				observed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
						if strings.HasPrefix(q, "UPDATE agent_runs SET wrote=1") && !injected.Load() {
							marker.Store(true)
						}
					})
					h.handler.ServeHTTP(w, r.WithContext(ctx))
				})
				result := callRunTool(t, observed, token, name, map[string]any{}, nil)
				if notes.called("post_note") != 0 || result["isError"] != true || !strings.Contains(runToolText(result), "not executed") {
					t.Fatalf("calls %d, result %v", notes.called("post_note"), result)
				}
				if !injected.Load() {
					t.Fatal("marker failure not exercised")
				}
				saved, err := repo.LoopRun(t.Context(), workspace, record.ID)
				step := loopRunCall(saved, name, 0)
				if err != nil || step.Status != "blocked" || !strings.Contains(step.Error, "not executed") {
					t.Fatalf("step %+v: %v", step, err)
				}
				_, _, err = repo.ReleaseExpiredAgentRuns(t.Context(), time.UnixMilli(run.LeaseUntil+1), 2)
				if err != nil {
					t.Fatal(err)
				}
				current, err := repo.AgentRun(t.Context(), run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "refused" {
					if current.Wrote || current.Status != store.AgentRunQueued {
						t.Fatalf("refusal: %s wrote=%v", current.Status, current.Wrote)
					}
					if _, err := repo.CancelAgentRun(t.Context(), run.ID); err != nil {
						t.Fatal(err)
					}
				} else if !current.Wrote || current.Status != store.AgentRunInterrupted {
					t.Fatalf("uncertain: %s wrote=%v", current.Status, current.Wrote)
				}
			}
		})
	}
}

func TestAgentRunRequeueChecksMarker(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run, _ := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{WorkspaceKey: data.Workspace.URLKey, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: data.Viewer.ID})
		marked := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "UPDATE agent_runs SET status='queued'") && !marked {
				marked = true
				if err := repo.MarkAgentRunWrote(t.Context(), run.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
		expiry := time.UnixMilli(run.LeaseUntil + 1)
		if _, _, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.ReleaseExpiredAgentRuns(t.Context(), expiry, 2); err != nil {
			t.Fatal(err)
		}
		current, err := repo.AgentRun(t.Context(), run.ID)
		if !marked || err != nil || !current.Wrote || current.Status != store.AgentRunInterrupted {
			t.Fatalf("marked=%v status=%s wrote=%v err=%v", marked, current.Status, current.Wrote, err)
		}
	}
}
