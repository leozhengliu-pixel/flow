package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestAgentSessionErasureAfterPurge(t *testing.T) {
	stores, configs := configuredTestStores(t)
	for name, repo := range stores {
		t.Run(name, func(t *testing.T) {
			f := newPersonalDataFixture(t, repo, "purge")
			f.database.config = configs[name]
			db := f.database.sqlDB(t)
			ctx, key := t.Context(), f.database.key
			seed := func(session, user, kind string) store.AgentRun {
				t.Helper()
				principal, err := json.Marshal(agentRunPrincipal{Mode: agentRunModeUser, UserID: user})
				if err != nil {
					t.Fatal(err)
				}
				run, fresh, err := repo.EnqueueAgentRun(ctx, store.AgentRunInput{
					WorkspaceKey: key, SessionID: session, Kind: kind, Principal: principal,
					Payload: json.RawMessage(`{"chat":{"request":"private request"}}`), NotBefore: time.Now().Add(time.Hour),
				})
				if err != nil || !fresh {
					t.Fatalf("enqueue: fresh=%v err=%v", fresh, err)
				}
				raw := []byte(`{"title":"private title"}`)
				if _, err := repo.AppendAgentRunChange(ctx, run, "update_issue", raw, domain.AgentChange{After: raw}); err != nil {
					t.Fatal(err)
				}
				if err := repo.SaveAgentRunKey(ctx, run, workerChatContextKey, raw); err != nil {
					t.Fatal(err)
				}
				if err := repo.RecordAgentRunToolCall(ctx, run, "call", 1, raw); err != nil {
					t.Fatal(err)
				}
				if err := repo.ReplaceAgentRunState(ctx, run, "reply", raw); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.AppendAgentRunActivity(ctx, run, 1, raw); err != nil {
					t.Fatal(err)
				}
				if err := repo.CreateAgentRunToken(ctx, run, "test-"+run.ID, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				if err := repo.SaveAgentSessionState(ctx, store.AgentSessionState{WorkspaceKey: key, SessionID: session, RunID: run.ID, Data: raw}); err != nil {
					t.Fatal(err)
				}
				return run
			}
			moreTurns := func(run store.AgentRun) {
				t.Helper()
				for range 32 {
					_, fresh, err := repo.EnqueueAgentRun(ctx, store.AgentRunInput{
						WorkspaceKey: key, SessionID: run.SessionID, Kind: run.Kind, Principal: run.Principal,
						Payload: run.Payload, NotBefore: time.Now().Add(time.Hour),
					})
					if err != nil || !fresh {
						t.Fatalf("enqueue turn: fresh=%v err=%v", fresh, err)
					}
				}
			}
			check := func(run store.AgentRun, want int) {
				t.Helper()
				if turns, err := repo.SessionAgentRuns(ctx, key, run.SessionID, 1); err != nil || len(turns) != want {
					t.Errorf("%s: remaining turns = %d (limit 1), want %d, err=%v", run.SessionID, len(turns), want, err)
				}
				for _, table := range []string{"agent_runs", "agent_run_changes", "agent_run_keys", "agent_run_tool_calls", "agent_run_states", "agent_run_activities", "agent_run_tokens", "agent_session_states"} {
					column := "run_id"
					if table == "agent_runs" {
						column = "id"
					}
					query := pinnedRequestRebind(name, "SELECT COUNT(*) FROM "+table+" WHERE "+column+"=?")
					var got int
					if err := db.QueryRowContext(ctx, query, run.ID).Scan(&got); err != nil {
						t.Fatal(err)
					}
					if got != want {
						t.Errorf("%s: %s has %d rows, want %d", run.SessionID, table, got, want)
					}
				}
			}

			var id string
			for _, session := range f.database.bootstrap(t).AgentSessions {
				if session.UserID == f.user.ID {
					id = session.ID
				}
			}
			if id == "" {
				t.Fatal("missing member chat")
			}
			purged := seed(id, f.user.ID, store.AgentRunKindChat)
			other := seed("other-"+id, f.database.users[0].ID, store.AgentRunKindChat)
			thread := seed("thread-"+id, f.user.ID, store.AgentRunKindThread)
			moreTurns(purged)
			check(purged, 1)
			authRequest[any](t, f.member, http.MethodDelete, f.baseURL+"/api/agent/sessions/"+id, nil, "test-workspace", http.StatusNoContent)
			s := &server{store: repo}
			if n, err := s.purgeDeletedAgentSessions(ctx, key, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("purge = %d, %v", n, err)
			}
			check(purged, 0)
			check(other, 1)
			// A chat purged before run cleanup has no session in the workspace.
			old := seed("old-"+id, f.user.ID, store.AgentRunKindChat)
			moreTurns(old)
			check(old, 1)
			authRequest[any](t, f.member, http.MethodDelete, f.baseURL+"/api/account", map[string]string{"confirmation": f.user.Email}, "", http.StatusNoContent)
			check(purged, 0)
			check(old, 0)
			check(other, 1)
			check(thread, 1)
		})
	}
}
