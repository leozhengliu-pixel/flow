package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func seedInlineWorkerTranscript(t *testing.T, database *scaleDatabase, workspace string, sessions []domain.AgentSession) []domain.AgentSession {
	t.Helper()
	rows := database.query(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
	var data []byte
	if !rows.Next() {
		rows.Close()
		t.Fatal("historical transcript fixture has no workspace row")
	}
	err := rows.Scan(&data)
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	transcript, err := json.Marshal(sessions)
	if err != nil {
		t.Fatal(err)
	}
	query := `UPDATE workspace_states SET data=? WHERE workspace_key=?`
	if database.config.Driver == "postgres" || database.config.Driver == "postgresql" {
		query = `UPDATE workspace_states SET data=$1 WHERE workspace_key=$2`
		// Journal capture parses the root as jsonb, which rejects \u0000.
		transcript = store.StripJSONNUL(transcript)
		sessions = nil
		if err := json.Unmarshal(transcript, &sessions); err != nil {
			t.Fatal(err)
		}
	}
	root["agentSessions"] = transcript
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	// Bind bytes so PostgreSQL's bytea text parser does not interpret JSON escapes.
	if _, err := database.reader.ExecContext(t.Context(), query, raw, workspace); err != nil {
		t.Fatal(err)
	}
	if err := database.repo.ReloadWorkspaceFromSQLForTesting(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	return sessions
}

func TestScaleWorkerChatSweepOutcomes(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	database := &scaleDatabase{config: config, repo: repo}
	t.Cleanup(func() {
		if database.reader != nil {
			_ = database.reader.Close()
		}
	})
	nonmatchingControl := "\x00"
	if config.Driver == "postgres" || config.Driver == "postgresql" {
		// Keep nonmatching message selectors distinct after PostgreSQL's fixture normalization.
		nonmatchingControl += "\x01"
	}
	for _, name := range []string{
		"queued-expired", "queued-recent", "deleted", "duplicate-sessions", "duplicate-messages",
		"empty-session", "empty-owner", "nul-session", "nul-owner", "nul-message", "nul-prefix", "nul-status",
		"finished", "non-worker", "nil-messages", "empty-messages",
		"missing-run-stale", "missing-run-recent", "missing-run-nil-stamp", "missing-workspace", "canceled",
	} {
		t.Run(name, func(t *testing.T) {
			type outcome struct {
				Swept               int
				Canceled, StateGone []bool
				Statements          []string
			}
			var outputs []outcome
			runSessionID := idgen.New("worker-sweep-session-")
			ownerID := idgen.New("worker-sweep-missing-owner-")
			runMessageID := workerChatMessagePrefix + idgen.New("sweep-")
			at := time.Now().UTC()
			for _, reload := range []bool{false, true} {
				f := resourceAccessScaleFixture(t, repo)
				workspace := f.data.Workspace.URLKey
				sessionID := runSessionID
				owner := ownerID
				messageID, status := runMessageID, agentMessageStreaming
				now := at.Add(2 * time.Hour)
				switch name {
				case "queued-recent", "missing-run-recent":
					now = at
				case "empty-session":
					sessionID = ""
				case "empty-owner":
					owner = ""
				case "nul-session":
					sessionID += "\x00"
				case "nul-owner":
					owner += "\x00"
				case "nul-message":
					messageID += nonmatchingControl
				case "nul-prefix":
					messageID = "agent_mes" + nonmatchingControl + "sage_" + strings.TrimPrefix(runMessageID, "agent_message_")
				case "nul-status":
					status += nonmatchingControl
				case "finished":
					status = ""
				case "non-worker":
					messageID = "legacy_" + runMessageID
				}
				message := domain.AgentMessage{ID: messageID, Status: status, UpdatedAt: &at, Content: strings.Repeat("ignored worker transcript ", 20000), Parts: []domain.AgentMessagePart{{ID: "ignored-part", Text: strings.Repeat("ignored worker part ", 20000)}}}
				if name == "missing-run-nil-stamp" {
					message.UpdatedAt = nil
				}
				session := domain.AgentSession{ID: sessionID, UserID: owner, Messages: []domain.AgentMessage{message}, Title: strings.Repeat("ignored session title ", 10000)}
				sessions := []domain.AgentSession{session}
				switch name {
				case "deleted":
					sessions[0].DeletedAt = &at
				case "duplicate-sessions":
					sessions = []domain.AgentSession{{ID: sessionID, UserID: owner}, session, session}
				case "duplicate-messages":
					sessions[0].Messages = append(sessions[0].Messages, message)
				case "nil-messages":
					sessions[0].Messages = nil
				case "empty-messages":
					sessions[0].Messages = []domain.AgentMessage{}
				}
				// A historical JSON row can contain selector text that current
				// request normalization strips before writing.
				if strings.HasPrefix(name, "nul-") {
					sessions = seedInlineWorkerTranscript(t, database, workspace, sessions)
				} else if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "agentSessions"), workspace, "scale_p21.worker_sweep", "", nil, func(data *domain.Bootstrap) error {
					data.AgentSessions = sessions
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				source := repo
				if reload {
					var err error
					source, err = store.OpenDatabaseContext(t.Context(), config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = source.Close() })
				}
				preimage, found := source.WorkspaceMetadataFields(workspace, "agentSessions")
				if !found {
					t.Fatal("owned installed session preimage missing")
				}
				if !reflect.DeepEqual(preimage.AgentSessions, sessions) {
					t.Fatalf("persisted worker fixture changed selector fields on reload=%t", reload)
				}
				var runIDs []string
				state := store.AgentSessionState{WorkspaceKey: workspace, SessionID: runSessionID, Data: []byte("retained resume state")}
				if !strings.HasPrefix(name, "missing-run-") {
					payload, _ := json.Marshal(map[string]any{"chat": workerChatRunInfo{MessageID: runMessageID, Resume: &workerChatResume{}}})
					// A real queued run exercises cancellation and resume-state deletion.
					// Its unusable principal keeps the independent full-message
					// recovery reader/writer outside this header adapter's proof.
					run, inserted, err := repo.EnqueueAgentRun(t.Context(), store.AgentRunInput{WorkspaceKey: workspace, SessionID: runSessionID, Kind: store.AgentRunKindChat, Payload: payload})
					if err != nil || !inserted {
						t.Fatal(inserted, err)
					}
					runIDs = append(runIDs, run.ID)
					state.RunID = run.ID
				}
				if err := repo.SaveAgentSessionState(t.Context(), state); err != nil {
					t.Fatal(err)
				}
				result := outcome{}
				ctx := store.WithSQLStatementObserver(t.Context(), func(query string) { result.Statements = append(result.Statements, query) })
				if name == "canceled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				key := workspace
				if name == "missing-workspace" {
					key += "-missing"
				}
				service := &server{store: source}
				before := source.WorkspaceMetadataDecodes()
				result.Swept = service.sweepWorkerChatWorkspace(ctx, key, now)
				for _, id := range runIDs {
					run, err := repo.AgentRun(t.Context(), id)
					if err != nil {
						t.Fatal(err)
					}
					result.Canceled = append(result.Canceled, run.Status == store.AgentRunCanceled && run.Error == workerChatNoWorker)
				}
				_, err := repo.AgentSessionStateFor(t.Context(), workspace, runSessionID)
				if err != nil && !errors.Is(err, store.ErrAgentRunNotFound) {
					t.Fatal(err)
				}
				result.StateGone = []bool{errors.Is(err, store.ErrAgentRunNotFound)}
				wantCancel := name == "queued-expired" || name == "deleted" || name == "duplicate-sessions" || name == "duplicate-messages" || name == "empty-owner" || name == "nul-owner"
				if name == "nul-session" && config.Driver != "sqlite" {
					// PostgreSQL's stored fixture strips NUL and MySQL's
					// utf8mb4_0900_ai_ci ignores it, so both find the run.
					wantCancel = true
				}
				if len(runIDs) != 0 && !reflect.DeepEqual(result.Canceled, []bool{wantCancel}) || result.StateGone[0] != wantCancel || result.Swept != 0 {
					t.Fatal("worker header selection changed queue/state effects", result)
				}
				if name == "canceled" {
					// The owned reader refuses a canceled construction before the
					// legacy loop would attempt its canceled SQL lookups.
					result.Statements = nil
					if got := service.sweepWorkerChatReplies(ctx, now); got != 0 {
						t.Fatal("canceled global wrapper continued", got)
					}
				}
				if source.WorkspaceMetadataDecodes() != before || source.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("worker sweep hydrated metadata or leaked header ownership")
				}
				after, found := source.WorkspaceMetadataFields(workspace, "agentSessions")
				if !found || !reflect.DeepEqual(after.AgentSessions, preimage.AgentSessions) {
					t.Fatal("header sweep changed native transcript data")
				}
				outputs = append(outputs, result)
			}
			if !reflect.DeepEqual(outputs[0], outputs[1]) {
				t.Fatal("warm and reloaded worker header sweeps differ", outputs[0], outputs[1])
			}
		})
	}
}
