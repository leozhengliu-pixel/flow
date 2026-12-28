package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Loop runs on the agent worker (FLOW_AGENT_RUNTIME=worker, docs/agent-runtime-design.md §6.7, §7.3). The loop run
// record is unchanged — the run page, its steps, tool calls, output, contract and acceptance are the in-process
// run's — and only the model loop moves to the worker:
//
//   - start: startLoopRun records the run as running (its lease held for an agent run, workerLoopLeaseOwner) and
//     queues a run of kind loop whose payload names the loop run and its trigger. The concurrency budget counts the
//     running loop runs in the database, so it holds across API servers.
//   - setup: every server builds the run's context the way executeLoopRun does (prepareLoopRun: the owner, scope,
//     team-restricted key, the loop's connectors as discovered for the run, extra tools, the output contract — resolved
//     once and kept on the run). The payload's system prompt is the in-process run's.
//   - tools: /mcp lists the loop's tools (finish_run and report_progress included) and runs every call through
//     loopRunContext.runToolCall, the in-process run's gates and recorder; finish_run records the report and the
//     calls after it are refused, as in-process. The worker runs the calls of a turn one at a time, as in-process.
//   - turns: the run guard gives the in-process turn rules — at FLOW_LOOP_MAX_TURNS the tools are withheld with the
//     summary prompt, a reply without tools goes through the completion check (sent back with its nudge, or the run
//     ends incomplete), an empty run fails as empty, and the output is the replies and the finish_run report.
//   - end: completing the agent run finishes the loop run with finishLoopRun (failure classification or the
//     acceptance check). Heartbeats keep the loop run's lease and carry its cancel; Cancel reaches the worker at once;
//     a dead worker's run is restarted from scratch when nothing was written, else interrupted.

// workerLoopRunInfo is what a loop run's payload says (agent_runs.payload "loop").
type workerLoopRunInfo struct {
	LoopRunID string      `json:"loopRunId"`
	LoopID    string      `json:"loopId"`
	Trigger   loopTrigger `json:"trigger"`
	MaxTurns  int         `json:"maxTurns"`
	// TimeoutMS is the run's wall-clock limit (FLOW_LOOP_RUN_TIMEOUT).
	TimeoutMS int64 `json:"timeoutMs"`
	// Started is when the loop run started (unix ms).
	Started         int64                       `json:"started"`
	ReplyID         string                      `json:"replyId,omitempty"`
	Skills          []domain.PersonalAgentSkill `json:"skills,omitempty"`
	History         []agentRunPromptMessage     `json:"history,omitempty"`
	MaxContextBytes int                         `json:"maxContextBytes"`
}

func workerLoopInfo(run store.AgentRun) (workerLoopRunInfo, bool) {
	if run.Kind != store.AgentRunKindLoop || len(run.Payload) == 0 {
		return workerLoopRunInfo{}, false
	}
	var payload struct {
		Loop *workerLoopRunInfo `json:"loop"`
	}
	if json.Unmarshal(run.Payload, &payload) != nil || payload.Loop == nil || payload.Loop.LoopRunID == "" {
		return workerLoopRunInfo{}, false
	}
	return *payload.Loop, true
}

// loopRunsOnWorker reports whether loop runs execute on the agent worker.
func (s *server) loopRunsOnWorker() bool {
	return s.agentRuntimeWorker() && s.agentRuntimeEnabled()
}

// workerLoopLeaseOwner holds a loop run's lease for its agent run.
func workerLoopLeaseOwner(agentRunID string) string { return "agent-run:" + agentRunID }

// workerLoopStateKey keeps what a loop run's model loop decided so far (agent_run_states).
const workerLoopStateKey = store.AgentLoopStateKey

// workerLoopState is a loop run's model-loop state between the worker's calls.
type workerLoopState struct {
	Sequence      int                     `json:"sequence,omitempty"`
	OutputSavedAt int64                   `json:"outputSavedAt,omitempty"`
	Draft         string                  `json:"draft,omitempty"`
	Summary       *domain.LoopRunSummary  `json:"summary,omitempty"`
	RecoverySeen  map[loopTurnOutcome]int `json:"recoverySeen,omitempty"`
	RecoveryUsed  map[loopTurnOutcome]int `json:"recoveryUsed,omitempty"`
	RecoveryTotal int                     `json:"recoveryTotal,omitempty"`
	RecoveryWait  time.Duration           `json:"recoveryWait,omitempty"`
	RecoveryNudge string                  `json:"recoveryNudge,omitempty"`
	ToolCalls     int                     `json:"toolCalls"`
	Corrections   int                     `json:"corrections"`
	Output        string                  `json:"output,omitempty"`
	Final         bool                    `json:"final,omitempty"`
	Nudged        bool                    `json:"nudged,omitempty"`
	FinishRound   int                     `json:"finishRound,omitempty"`
	FinishNudge   string                  `json:"finishNudge,omitempty"`
	Finished      bool                    `json:"finished,omitempty"`
	// Ending is how the agent stopped without finishing (loopRunEnding).
	EndReason  string `json:"endReason,omitempty"`
	EndMessage string `json:"endMessage,omitempty"`
	// Failure is the run's failure Flow decided (a budget, an empty run, an unavailable setup).
	FailReason  string `json:"failReason,omitempty"`
	FailMessage string `json:"failMessage,omitempty"`
}

func (s *server) workerLoopStateOf(ctx context.Context, runID string) workerLoopState {
	state, _ := s.readWorkerLoopState(ctx, runID)
	return state
}

func (s *server) readWorkerLoopState(ctx context.Context, runID string) (workerLoopState, error) {
	var state workerLoopState
	raw, _, found, err := s.agentRunStateOf(ctx, runID, workerLoopStateKey)
	if err == nil && found {
		if err = json.Unmarshal(raw, &state); err != nil {
			return workerLoopState{}, errors.Join(store.ErrStoredValueInvalid, err)
		}
	}
	return state, err
}

func (s *server) updateWorkerLoopState(ctx context.Context, run store.AgentRun, change func(*workerLoopState)) (workerLoopState, error) {
	var result workerLoopState
	err := s.updateAgentRunState(ctx, run, workerLoopStateKey, func(raw []byte, _ bool) ([]byte, error) {
		var state workerLoopState
		_ = json.Unmarshal(raw, &state)
		change(&state)
		result = state
		return json.Marshal(state)
	})
	if err != nil {
		requestLoggerFrom(ctx).WarnContext(ctx, "agent run loop state not saved", "run_id", run.ID, "tool", logToolName(ctx, ""), "cause", requestErrorCode(err))
	}
	return result, err
}

// reserveWorkerLoopRun is the loop concurrency budget for runs on the worker: the running loop runs in the database,
// in the workspace and in all.
func (s *server) reserveWorkerLoopRun(ctx context.Context, workspace string, limits loopRunLimits, start *domain.LoopRun) error {
	running, err := s.store.RunningLoopRuns(ctx)
	if err != nil {
		return errors.Join(store.ErrEventReceiversUnavailable, err)
	}
	inWorkspace := 0
	for _, item := range running {
		if item.Workspace == workspace {
			inWorkspace++
		}
		if start != nil && item.Workspace == workspace && item.LoopID == start.LoopID {
			run, err := s.store.LoopRun(ctx, workspace, item.ID)
			if storeReadRetryAfter(err) > 0 || store.IsDatabaseLockConflict(err) {
				return errors.Join(store.ErrEventReceiversUnavailable, err)
			}
			if err == nil && run.Status == "running" && run.EntityID == start.EntityID {
				return errConflict
			}
		}
	}
	if limits.MaxConcurrent > 0 && len(running) >= limits.MaxConcurrent {
		return loopBudgetError("Too many loop runs are in progress on this server (limit %d); try again when one finishes", limits.MaxConcurrent)
	}
	if limits.MaxConcurrentPerWorkspace > 0 && inWorkspace >= limits.MaxConcurrentPerWorkspace {
		return loopBudgetError("Too many loop runs are in progress in this workspace (limit %d); try again when one finishes", limits.MaxConcurrentPerWorkspace)
	}
	return nil
}

// queueLoopRunOnWorker stores the running loop run and queues its agent run.
func (s *server) queueLoopRunOnWorker(ctx context.Context, workspace string, loop domain.Loop, trigger loopTrigger, run domain.LoopRun, limits loopRunLimits) (domain.LoopRun, error) {
	agentRunID := newWorkerChatRunID()
	now := time.Now().UTC()
	run.HeartbeatAt = &now
	if err := s.store.CreateLoopRun(ctx, workspace, run, store.LoopRunLease{Owner: workerLoopLeaseOwner(agentRunID), ExpiresAt: now.Add(limits.LeaseTTL)}); err != nil {
		return domain.LoopRun{}, err
	}
	principal, _ := json.Marshal(agentRunPrincipal{Mode: agentRunModeUser, UserID: loop.OwnerID, Connectors: slices.Clone(loop.ConnectorIDs)})
	payload, _ := json.Marshal(map[string]any{"loop": workerLoopRunInfo{LoopRunID: run.ID, LoopID: loop.ID, Trigger: trigger, MaxTurns: limits.MaxTurns, TimeoutMS: limits.Timeout.Milliseconds(), Started: now.UnixMilli(), MaxContextBytes: limits.MaxContextBytes}})
	if _, _, err := s.store.EnqueueAgentRun(ctx, store.AgentRunInput{ID: agentRunID, WorkspaceKey: workspace, SessionID: run.ID, Kind: store.AgentRunKindLoop, IdempotencyKey: "loop-run:" + run.ID, Principal: principal, Payload: payload}); err != nil {
		if ctx.Err() != nil {
			// Leave the lease for reconciliation when the drain ends.
			return run, err
		}
		if _, checkErr := s.store.AgentRun(ctx, agentRunID); store.MayHaveCommitted(err) || !errors.Is(checkErr, store.ErrAgentRunNotFound) {
			return run, nil
		}
		rec := &loopRunRecorder{s: s, workspace: workspace, run: run, leaseOwner: workerLoopLeaseOwner(agentRunID)}
		s.finishLoopRunWithContext(ctx, ctx, workspace, loop, rec, &loopRunError{reason: "unavailable", message: "The run could not be queued for the agent worker", err: err})
		return rec.run, nil
	}
	return run, nil
}

// workerLoopRecorder is the loop run's recorder as stored now: a worker run's calls may reach any server, one at a
// time, and each records on the run as it is stored.
func (s *server) workerLoopRecorder(ctx context.Context, run store.AgentRun, info workerLoopRunInfo) (*loopRunRecorder, error) {
	record, err := s.store.LoopRun(ctx, run.WorkspaceKey, info.LoopRunID)
	if err != nil {
		return nil, err
	}
	rec := &loopRunRecorder{s: s, workspace: run.WorkspaceKey, run: record, leaseOwner: workerLoopLeaseOwner(run.ID), attempt: &run}
	if info.ReplyID != "" {
		reply := loopRunReplyByID(&rec.run, info.ReplyID)
		if reply == nil {
			return nil, errNotFound
		}
		rec.reply = reply
		intent := loopReplyIntent(reply.Body)
		rec.answering, rec.noTools = intent != loopReplyContinue, intent == loopReplyStatus
		rec.skills, rec.contextPrompt = info.Skills, loopReplyContextPrompt(record, reply.ID, intent)
		rec.completedWrites = loopCompletedWrites(record)
	}
	steps, calls, _ := rec.parts()
	for _, step := range *steps {
		rec.order = max(rec.order, step.Order)
	}
	for _, call := range *calls {
		rec.order = max(rec.order, call.Order)
	}
	state, err := s.readWorkerLoopState(ctx, run.ID)
	rec.workerState, rec.stateErr = &state, err
	rec.replySummary = state.Summary
	if state.EndReason != "" {
		rec.ending = &loopRunEnding{reason: state.EndReason, message: state.EndMessage}
	}
	return rec, nil
}

// workerLoopContext is the loop run's context for one of its worker run's requests.
func (s *server) workerLoopContext(ctx context.Context, run store.AgentRun, info workerLoopRunInfo) (*loopRunContext, error) {
	rec, err := s.workerLoopRecorder(ctx, run, info)
	if err != nil {
		return nil, err
	}
	if !workerLoopRecorderRunning(rec) {
		return nil, &loopRunError{reason: "unavailable", message: "The loop run is no longer running"}
	}
	loop, ok, err := s.workerLoopDefinition(ctx, run.WorkspaceKey, info.LoopID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound
	}
	if loop == nil {
		return nil, &loopRunError{reason: "unavailable", message: "The loop no longer exists"}
	}
	grant := s.agentRunGrantOf(run)
	connectors := func(request *http.Request, _ domain.Bootstrap, owner domain.User) (context.Context, error) {
		// The loop's selected connectors, discovered for the run once (a skipped one is noticed on the run).
		tools, err := s.agentRunConnectorTools(ctx, grant)
		if err != nil {
			return nil, &loopRunError{reason: "unavailable", message: "A selected connector is unavailable: " + err.Error(), err: err}
		}
		connectorCtx := context.WithValue(request.Context(), connectorContextKey{}, connectorRequestContext{Workspace: run.WorkspaceKey, UserID: owner.ID})
		return context.WithValue(connectorCtx, connectorToolsKey{}, tools), nil
	}
	lc, err := s.prepareLoopRun(ctx, run.WorkspaceKey, *loop, info.Trigger, rec, connectors)
	if err != nil {
		return nil, err
	}
	lc.request = lc.request.WithContext(withAgentRun(lc.request.Context(), run))
	return lc, nil
}

// workerLoopPayload is the context of a loop run's payload: the in-process run's system prompt and first message. A
// run whose setup fails is told so (failure) and ends with it.
func (s *server) workerLoopPayload(ctx context.Context, run store.AgentRun, info workerLoopRunInfo) (*agentRunPromptContext, string) {
	lc, err := s.workerLoopContext(ctx, run, info)
	var prompt string
	if err == nil {
		prompt, err = lc.systemPrompt(ctx)
	}
	if ctx.Err() != nil || run.CancelRequested {
		return nil, ""
	}
	if err != nil {
		reason, message := "error", err.Error()
		var runErr *loopRunError
		if errors.As(err, &runErr) {
			reason, message = runErr.reason, runErr.message
		}
		s.updateWorkerLoopState(ctx, run, func(state *workerLoopState) { state.FailReason, state.FailMessage = reason, message })
		return nil, message
	}
	messages := append([]agentRunPromptMessage{{Role: "user", Content: "Run this loop now and follow its instructions."}}, info.History...)
	return &agentRunPromptContext{System: prompt, Messages: messages, WebAccess: lc.loop.WebSearch}, ""
}

// serveMCPLoopRun answers a loop run token's tools/list and tools/call: the loop's tools, through its gates.
func (s *server) serveMCPLoopRun(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, params mcpToolParams, grant *agentRunGrant, info workerLoopRunInfo) {
	ctx := r.Context()
	lc, err := s.workerLoopContext(ctx, grant.run, info)
	if err != nil {
		if request.Method == "tools/list" {
			writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{"tools": []any{}}})
			return
		}
		s.writeMCPToolResult(w, r, request.ID, nil, err)
		return
	}
	definitions := s.agentTurnTools(lc.request.Context())
	if lc.rec.noTools {
		definitions = nil
	}
	if request.Method == "tools/list" {
		listed := make([]map[string]any, 0, len(definitions))
		for _, tool := range definitions {
			name := strings.TrimPrefix(tool.Name, "mcp__flow.")
			listed = append(listed, map[string]any{"name": name, "description": tool.Description, "inputSchema": json.RawMessage(tool.Parameters), "annotations": map[string]any{"readOnlyHint": tool.Access == "read", "destructiveHint": strings.HasPrefix(name, "delete_")}})
		}
		writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{"tools": listed}})
		return
	}
	if !s.validMCPParams(w, r, request.ID, params) {
		return
	}
	if !slices.ContainsFunc(definitions, func(tool agentProviderTool) bool { return strings.TrimPrefix(tool.Name, "mcp__flow.") == params.Name }) {
		noteMCPError(w, "denied")
		s.writeMCPToolResult(w, r, request.ID, nil, fmt.Errorf("%s is not available to this loop run", params.Name))
		return
	}
	arguments, _ := json.Marshal(params.Arguments)
	call := domain.AgentToolCall{ID: "run_" + grant.run.ID, Name: params.Name, Arguments: arguments}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" && len(key) <= 160 {
		call.ID = key
	}
	result := func(content string, failed bool) {
		var value any = content
		if json.Valid([]byte(content)) {
			value = json.RawMessage(content)
		}
		if failed {
			s.writeMCPToolResult(w, r, request.ID, nil, errors.New(content))
			return
		}
		s.writeMCPToolResult(w, r, request.ID, value, nil)
	}
	if lc.rec.summary() != nil {
		result("The run already finished with finish_run; this call was not executed.", true)
		return
	}
	switch params.Name {
	case agentProgressTool:
		lc.progressStep(call)
		result(`{"ok":true}`, false)
		return
	case loopFinishToolName:
		summary, err := parseLoopSummary(call.Arguments)
		if err != nil {
			result(err.Error(), true)
			return
		}
		lc.rec.setSummary(summary)
		if info.ReplyID != "" {
			if _, err := s.updateWorkerLoopState(ctx, grant.run, func(state *workerLoopState) { state.Summary = summary }); err != nil {
				result("The run could not save the reply summary.", true)
				return
			}
		}
		lc.rec.save(true)
		result(`{"ok":true}`, false)
		return
	}
	limits := lc.limits
	state, err := s.updateWorkerLoopState(ctx, grant.run, func(state *workerLoopState) {
		state.ToolCalls++
		if limits.MaxToolCalls > 0 && state.ToolCalls > limits.MaxToolCalls {
			state.FailReason = "budget_exhausted"
			state.FailMessage = fmt.Sprintf("The run made more than %d tool calls, its budget. Narrow the instructions or raise FLOW_LOOP_MAX_TOOL_CALLS.", limits.MaxToolCalls)
		}
	})
	if err != nil {
		result("The tool was not executed because the run could not record the call.", true)
		return
	}
	if limits.MaxToolCalls > 0 && state.ToolCalls > limits.MaxToolCalls {
		if err := s.store.CancelAgentRunAttempt(context.WithoutCancel(ctx), grant.run); err != nil {
			requestLoggerFrom(ctx).WarnContext(ctx, "agent run budget cancellation failed", "run_id", grant.run.ID, "tool", logToolName(ctx, ""), "cause", requestErrorCode(err))
		}
		result(state.FailMessage, true)
		return
	}
	if !lc.readOnly[params.Name] {
		// A change (or a connector call) may land: a run that may have written is never restarted.
		if err := s.markAgentRunWrite(ctx, grant.run); err != nil {
			index := lc.rec.startTool(lc.request.Context(), call)
			lc.rec.finishTool(index, "blocked", err, false, nil, nil)
			result(err.Error(), true)
			return
		}
	}
	content, failed, image := lc.runToolCall(ctx, call)
	inspectImage, _ := params.Meta["flow/inspect-image"].(bool)
	if image != nil && !failed && inspectImage {
		// Opted-in workers inspect the image with their own configured model.
		writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{
			"content": []map[string]string{
				{"type": "text", "text": content},
				{"type": "image", "mimeType": image.MediaType, "data": image.Data},
			},
			"_meta": map[string]string{"flow/image-prompt": loopImagePrompt},
		}})
		return
	}
	result(content, failed)
}

// workerLoopGuardOp is a loop run's guard: the in-process model loop's turn rules (agent_runtime_guard.go).
func (s *server) workerLoopGuardOp(ctx context.Context, run store.AgentRun, info workerLoopRunInfo, input workerRunGuardRequest) (workerRunGuardResponse, error) {
	response := workerRunGuardResponse{Enabled: true, DecisionRound: -1}
	maxTurns := info.MaxTurns
	if maxTurns <= 0 {
		maxTurns = s.loopLimits().MaxTurns
	}
	switch input.Op {
	case "input", "model":
		return s.workerLoopModelGuard(ctx, run, info, input)
	case "start", "before", "after", "coding":
		return response, nil
	case "turn":
		if rec, err := s.workerLoopRecorder(ctx, run, info); err == nil && rec.noTools {
			response.Withhold = true
		}
		if input.Round < maxTurns {
			return response, nil
		}
		// The tool turns are used up: the last turn has no tools and writes the summary.
		s.updateWorkerLoopState(ctx, run, func(state *workerLoopState) {
			state.Final = true
			response.Withhold = true
			if !state.Nudged {
				response.Nudge, state.Nudged = "\n\n"+loopSummaryPrompt, true
			}
		})
		return response, nil
	case "finish":
	default:
		return response, store.ErrAgentRunInput
	}
	rec, err := s.workerLoopRecorder(ctx, run, info)
	if err != nil {
		return response, err
	}
	if !workerLoopRecorderRunning(rec) {
		return response, store.ErrLoopRunLeaseLost
	}
	ctx = context.WithoutCancel(ctx)
	var state workerLoopState
	tx, err := s.store.BeginLoopFinish(ctx, run, &state)
	if tx != nil {
		defer tx.Rollback()
	}
	if err != nil {
		return response, err
	}
	if state.FailReason != "" {
		response.Error = state.FailMessage
		return response, nil
	}
	// A repeated finish returns the saved answer without appending the text again.
	if state.Finished {
		response.Reply = state.Output
		return response, nil
	}
	if state.FinishRound > 0 && state.FinishRound >= input.Round {
		response.Nudge = state.FinishNudge
		return response, nil
	}
	final := state.Final || input.Phase == "turnLimit"
	text := strings.TrimSpace(input.Text)
	nudge := ""
	switch {
	case state.RecoveryNudge != "":
		nudge, state.RecoveryNudge = state.RecoveryNudge, ""
	case rec.summary() != nil:
		// finish_run reported the run: its report ends the output (the turn's own text is narration).
		state.Output = strings.TrimSpace(state.Output + "\n\n" + renderLoopSummary(rec.summary()))
		rec.setOutputNow(state.Output)
	case text == "" && strings.TrimSpace(state.Output) == "" && rec.toolCount() == 0:
		rec.setOutputNow("")
		state.FailReason, state.FailMessage = "empty_response", "Flow Agent returned an empty response"
		response.Error = state.FailMessage
	default:
		if text != "" {
			state.Output = strings.TrimSpace(strings.TrimSpace(state.Output) + "\n\n" + text)
		}
		rec.setOutputNow(state.Output)
		if final {
			// The tool turns ran out before the agent reported it was done.
			rec.endUnfinished("budget_exhausted", fmt.Sprintf("The run used all %d tool turns before it finished; the summary is what it had done by then", maxTurns), text)
			break
		}
		var ending *loopRunEnding
		nudge, ending = loopCompletionCheck(rec, text, state.Corrections)
		if nudge != "" {
			state.Corrections++
			break
		}
		if ending != nil {
			rec.endUnfinished(ending.reason, ending.message, text)
		}
	}
	if rec.ending != nil {
		state.EndReason, state.EndMessage = rec.ending.reason, rec.ending.message
	}
	state.Finished = nudge == ""
	state.FinishRound, state.FinishNudge = input.Round, nudge
	raw, _ := json.Marshal(state)
	updated, err := tx.SaveLoopFinish(ctx, run, raw, rec.events, func(current *domain.LoopRun) error {
		if rec.reply == nil && current.Status == "running" {
			current.Output, current.Summary = rec.run.Output, rec.run.Summary
		} else if reply := loopRunReplyByID(current, info.ReplyID); rec.reply != nil && reply != nil && reply.Status == "running" {
			reply.Output = rec.reply.Output
		} else {
			return store.ErrLoopRunLeaseLost
		}
		return nil
	})
	if err != nil {
		return response, err
	}
	rec.publishProgress(updated)
	if nudge != "" {
		response.Nudge = nudge
		return response, nil
	}
	if response.Error == "" {
		response.Reply = firstNonEmpty(state.Output, text)
	}
	return response, nil
}

// finishWorkerLoopRun finishes the loop run of a worker run that ended: with Flow's own failure (a budget, an empty
// run, an unavailable setup), as the run ended (cancelled, timed out, interrupted, the provider failed), or through the
// acceptance check of what it produced.
func (s *server) finishWorkerLoopRun(ctx context.Context, run store.AgentRun, info workerLoopRunInfo, status, failure string) {
	ctx = context.WithoutCancel(ctx)
	rec, err := s.workerLoopRecorder(ctx, run, info)
	if err != nil || retryAgentRead(rec.stateErr, run.Attempts) || !workerLoopRecorderRunning(rec) {
		return
	}
	// Finalization uses the persisted run; finishLoopRun does not read loop
	// fields. Keep the old loop read off mode and only workspace existence on.
	data, ok, err := s.store.WorkspaceMetadataFieldsScoped(ctx, run.WorkspaceKey, store.MetadataRecordScope{}, "loops")
	if err != nil {
		log.Printf("Loop run finish workspace=%s run=%s: read loop: %v", run.WorkspaceKey, run.ID, err)
		return
	}
	if !ok {
		return
	}
	loop := loopByID(&data, info.LoopID)
	if loop == nil {
		loop = &domain.Loop{ID: info.LoopID}
	}
	state := rec.workerState
	runCtx := ctx
	var runErr error
	cancelWith := func(cause error) {
		canceled, cancel := context.WithCancelCause(ctx)
		cancel(cause)
		runCtx, runErr = canceled, context.Canceled
	}
	switch {
	case status == store.AgentRunCanceled && run.CancelRequested:
		cancelWith(errLoopRunCancelled)
	case rec.stateErr != nil:
		runErr = errors.New("The saved loop run state could not be read.")
	case state.FailReason != "":
		runErr = &loopRunError{reason: state.FailReason, message: state.FailMessage}
	case status == store.AgentRunCanceled:
		cancelWith(errLoopRunCancelled)
	case status == store.AgentRunInterrupted:
		cancelWith(errLoopLeaseLost)
	case status == store.AgentRunFailed && info.TimeoutMS > 0 && time.Since(time.UnixMilli(info.Started)) >= time.Duration(info.TimeoutMS)*time.Millisecond:
		cancelWith(errLoopRunTimedOut)
	case status == store.AgentRunFailed:
		runErr = loopProviderFailure(errors.New(firstNonEmpty(strings.TrimSpace(failure), "the agent run failed")))
	case !state.Finished:
		// The worker ended without the run's last word: what it had is kept and the run is incomplete.
		rec.endUnfinished("incomplete", loopStoppedMessage, state.Output)
	}
	if rec.reply != nil {
		s.finishLoopRunReply(runCtx, run.WorkspaceKey, rec, runErr)
	} else {
		s.finishLoopRun(runCtx, run.WorkspaceKey, *loop, rec, runErr)
	}
}

func workerLoopRecorderRunning(rec *loopRunRecorder) bool {
	if rec.reply != nil {
		return rec.reply.Status == "running"
	}
	return rec.run.Status == "running"
}

// workerLoopHeartbeat keeps a worker loop run's lease; cancel is true when the run should stop (a person cancelled
// it, or its lease is gone).
func (s *server) workerLoopHeartbeat(ctx context.Context, run store.AgentRun, info workerLoopRunInfo) (cancel bool) {
	now := time.Now().UTC()
	requested, err := s.store.HeartbeatLoopRun(ctx, run.WorkspaceKey, info.LoopRunID, workerLoopLeaseOwner(run.ID), now, now.Add(s.loopLimits().LeaseTTL))
	switch {
	case errors.Is(err, store.ErrLoopRunLeaseLost):
		return true
	case err != nil:
		log.Printf("Loop run heartbeat workspace=%s run=%s: %v", run.WorkspaceKey, info.LoopRunID, err)
		return false
	}
	return requested
}

// workerLoopRunOf is the agent run of a worker loop run, if any.
func (s *server) workerLoopRunOf(ctx context.Context, workspace, loopRunID string) (store.AgentRun, workerLoopRunInfo, bool) {
	runs, err := s.store.SessionAgentRuns(ctx, workspace, loopRunID, 5)
	if err != nil {
		return store.AgentRun{}, workerLoopRunInfo{}, false
	}
	for _, run := range runs {
		if info, ok := workerLoopInfo(run); ok {
			return run, info, true
		}
	}
	return store.AgentRun{}, workerLoopRunInfo{}, false
}

// cancelWorkerLoopRun stops a loop run on the worker at once: its agent run is cancelled (the worker learns it from
// the cancel long-poll), and a run no worker took yet ends here as cancelled. It reports whether the run is one.
func (s *server) cancelWorkerLoopRun(ctx context.Context, workspace, loopRunID string) bool {
	run, info, ok := s.workerLoopRunOf(ctx, workspace, loopRunID)
	if !ok {
		return false
	}
	canceled, err := s.store.CancelAgentRun(ctx, run.ID)
	if err == nil && !store.AgentRunHeld(canceled.Status) {
		s.finishWorkerLoopRun(ctx, canceled, info, store.AgentRunCanceled, "")
	}
	return true
}

// workerLoopRunPending reports whether a running loop run is held for its agent run, which is queued or held: the
// loop reconciler leaves it alone (its lease is renewed here while it waits for a worker). A queued run no worker
// takes within FLOW_AGENT_WORKER_CLAIM_TIMEOUT ends the loop run as unavailable.
func (s *server) workerLoopRunPending(ctx context.Context, item store.RunningLoopRun) bool {
	agentRunID, ok := strings.CutPrefix(item.LeaseOwner, "agent-run:")
	if !ok {
		return false
	}
	run, err := s.store.AgentRun(ctx, agentRunID)
	if err != nil {
		return !errors.Is(err, store.ErrAgentRunNotFound)
	}
	info, ok := workerLoopInfo(run)
	if !ok {
		return false
	}
	switch {
	case run.Status == store.AgentRunQueued:
		if canceled, expired, err := s.store.CancelUnclaimedAgentRun(ctx, run.ID, workerChatNoWorker, time.Now().Add(-s.agentWorkerClaimTimeout())); err == nil && expired {
			s.updateWorkerLoopState(ctx, canceled, func(state *workerLoopState) { state.FailReason, state.FailMessage = "unavailable", workerChatNoWorker })
			s.finishWorkerLoopRun(ctx, canceled, info, store.AgentRunCanceled, "")
			return true
		}
		now := time.Now().UTC()
		_, _ = s.store.HeartbeatLoopRun(ctx, item.Workspace, item.ID, item.LeaseOwner, now, now.Add(s.loopLimits().LeaseTTL))
		return true
	case store.AgentRunHeld(run.Status):
		return time.Now().Before(item.LeaseExpiresAt)
	}
	// The agent run ended without finishing the loop run (its completion was lost): finish it now.
	s.finishWorkerLoopRun(ctx, run, info, run.Status, run.Error)
	return true
}

// Requeued loops already restarted in the transaction that released the lease.
func (s *server) recoverWorkerLoopRun(ctx context.Context, run store.AgentRun, requeued bool) bool {
	info, ok := workerLoopInfo(run)
	if ok && !requeued {
		s.finishWorkerLoopRun(ctx, run, info, store.AgentRunInterrupted, "")
	}
	return ok
}
