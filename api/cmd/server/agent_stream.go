package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type agentStreamEvent struct {
	Type       string                   `json:"type"`
	Session    *domain.AgentSession     `json:"session,omitempty"`
	MessageID  string                   `json:"messageId,omitempty"`
	Delta      string                   `json:"delta,omitempty"`
	Part       *domain.AgentMessagePart `json:"part,omitempty"`
	ApprovalID string                   `json:"approvalId,omitempty"`
	Decision   string                   `json:"decision,omitempty"`
	Error      string                   `json:"error,omitempty"`
	// BeforePartID places a new part ahead of an existing one (a phase title above the tool rows it names).
	BeforePartID string `json:"beforePartId,omitempty"`
}

// agentApproval coordinates a pending write tool call with the browser. The
// stream remains open while the user makes a decision, just like the native
// agent client. The channel is buffered so resolving an approval never blocks
// the HTTP handler while the stream is unwinding.
type agentApproval struct {
	WorkspaceKey string
	SessionID    string
	UserID       string
	Decision     chan string
}

type agentApprovalInput struct {
	Decision string `json:"decision"`
}

func (s *server) registerAgentApproval(approvalID string, approval *agentApproval) {
	s.agentApprovalsMu.Lock()
	if s.agentApprovals == nil {
		s.agentApprovals = make(map[string]*agentApproval)
	}
	s.agentApprovals[approvalID] = approval
	s.agentApprovalsMu.Unlock()
}

func (s *server) takeAgentApproval(approvalID string) *agentApproval {
	s.agentApprovalsMu.Lock()
	defer s.agentApprovalsMu.Unlock()
	approval := s.agentApprovals[approvalID]
	if approval != nil {
		delete(s.agentApprovals, approvalID)
	}
	return approval
}

func (s *server) resolveAgentApproval(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	var input agentApprovalInput
	if !decodeJSON(w, r, &input) {
		return
	}
	decision := strings.ToLower(strings.TrimSpace(input.Decision))
	switch decision {
	case "approve", "approved", "allow":
		decision = "approved"
	case "reject", "rejected", "deny", "decline":
		decision = "rejected"
	default:
		writeError(w, http.StatusBadRequest, "decision must be approve or reject")
		return
	}
	approvalID, sessionID := r.PathValue("approvalId"), r.PathValue("id")
	if approvalID == "" || sessionID == "" {
		writeError(w, http.StatusNotFound, "agent approval not found")
		return
	}
	data := s.workspaceData(r)
	session, err := ownedAgentSession(&data, sessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "agent approval not found")
		return
	}
	if s.answerAgentApproval(workspaceKey(r), session.ID, data.Viewer.ID, approvalID, decision) {
		writeJSON(w, http.StatusOK, map[string]string{"approvalId": approvalID, "decision": decision})
		return
	}
	// A call a reply on the agent worker holds (agent_worker_chat.go): the decision resumes the run.
	if handled, err := s.answerWorkerChatApproval(r, *session, approvalID, decision); handled {
		if err != nil {
			writeError(w, http.StatusNotFound, "agent approval not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"approvalId": approvalID, "decision": decision})
		return
	}
	// The reply may be running on another server: its saved copy shows the approval waiting (agent_live_answer.go).
	if _, waiting := s.storedAgentLivePart(r, *session, approvalID); waiting && s.coordinator != nil {
		if s.forwardAgentAnswer(r, agentForwardedAnswer{Kind: "approval", ID: approvalID, SessionID: session.ID, UserID: data.Viewer.ID, Decision: decision}) {
			writeJSON(w, http.StatusAccepted, map[string]string{"approvalId": approvalID, "decision": decision})
			return
		}
		writeError(w, http.StatusConflict, agentAnswerElsewhereError)
		return
	}
	writeError(w, http.StatusNotFound, "agent approval not found")
}

// answerAgentApproval hands decision to the run in this process waiting on approvalID; false when none is.
func (s *server) answerAgentApproval(workspace, sessionID, userID, approvalID, decision string) bool {
	s.agentApprovalsMu.Lock()
	approval := s.agentApprovals[approvalID]
	if approval == nil || approval.SessionID != sessionID || approval.WorkspaceKey != workspace || approval.UserID != userID {
		s.agentApprovalsMu.Unlock()
		return false
	}
	delete(s.agentApprovals, approvalID)
	s.agentApprovalsMu.Unlock()
	approval.Decision <- decision
	return true
}

// agentApprovalTimeout is how long a reply waits for the person's decision on a call before the call is rejected and
// the reply goes on without it (in-process here; a worker reply's held calls in expireWorkerChatRun).
const agentApprovalTimeout = 30 * time.Minute

func (s *server) waitForAgentApproval(ctx context.Context, approvalID string, approval *agentApproval) string {
	defer func() {
		// A timed-out/cancelled stream can leave an approval in the map. Removing
		// it here also makes a late browser click a harmless 404.
		s.agentApprovalsMu.Lock()
		if s.agentApprovals != nil {
			delete(s.agentApprovals, approvalID)
		}
		s.agentApprovalsMu.Unlock()
	}()
	timer := time.NewTimer(agentApprovalTimeout)
	defer timer.Stop()
	select {
	case decision := <-approval.Decision:
		return decision
	case <-ctx.Done():
		return "rejected"
	case <-timer.C:
		return "rejected"
	}
}

type agentEventWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	client  context.Context
	// A failed connection drops later events while the reply continues.
	detached bool
	// mu orders events and keep-alive comments written from the heartbeat.
	mu sync.Mutex
}

// agentStreamKeepAlive is how often a quiet reply stream gets a comment line. Reasoning is not streamed, so a model
// thinking for a minute sent nothing, and a reverse proxy's idle timeout (nginx: 60 s) closed the stream while the
// reply went on: the page took it as a failed send and offered to send the message again, which wrote everything
// a second time (two identical documents).
var agentStreamKeepAlive = 15 * time.Second

// keepAlive writes an SSE comment, which clients ignore, so the connection never looks idle.
func (w *agentEventWriter) keepAlive() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.detached || w.client.Err() != nil {
		return
	}
	if _, err := fmt.Fprint(w.w, ": keep-alive\n\n"); err == nil {
		w.flusher.Flush()
	} else {
		w.detached = true
	}
}

func newAgentEventWriter(w http.ResponseWriter, client context.Context) (*agentEventWriter, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("streaming is not supported")
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	return &agentEventWriter{w: w, flusher: flusher, client: client}, nil
}

func (w *agentEventWriter) send(event agentStreamEvent) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.detached || w.client.Err() != nil {
		return nil
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w.w, "event: %s\ndata: %s\n\n", event.Type, raw); err != nil {
		w.detached = true
		return nil
	}
	w.flusher.Flush()
	return nil
}

func (s *server) createAgentSessionStream(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	var input agentSessionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	var ok bool
	if input.Message, ok = validAgentMessage(w, input.Message); !ok || !validAgentMentionCounts(w, input.IssueIDs, input.ProjectIDs, input.DocumentIDs, input.InitiativeIDs) || !validAgentMentionList(w, input.Mentions, input.UserIDs) {
		return
	}
	if input.Location == "" {
		input.Location = "page"
	}
	if input.Location != "page" && input.Location != "toolbar" {
		writeError(w, http.StatusBadRequest, "location must be page or toolbar")
		return
	}
	s.runAgentCreate(w, r, http.StatusCreated, true, func() (string, error) {
		session, err := s.beginAgentSession(r, input)
		return session.ID, err
	})
}

type agentWorkPhaseKey struct{}

// The follow-up allocation test samples admitted work between the owned phases.
func observeAgentWorkPhase(ctx context.Context, phase string) {
	if observe, ok := ctx.Value(agentWorkPhaseKey{}).(func(string)); ok {
		observe(phase)
	}
}

func (s *server) createAgentSessionMessageStream(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	input, ok := s.decodeAgentMessageInput(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	s.runAgentCreate(w, r, http.StatusOK, true, func() (string, error) {
		err := s.appendAgentSessionMessage(r, id, input)
		observeAgentWorkPhase(r.Context(), "append_released")
		return id, err
	})
}

func (s *server) updateAgentSessionMessageStream(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	message, ok := decodeAgentMessage(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.replaceAgentSessionMessage(r, id, r.PathValue("messageId"), message); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	s.streamAgentSession(w, r, id)
}

func (s *server) streamAgentSession(w http.ResponseWriter, r *http.Request, id string) {
	writer, err := newAgentEventWriter(w, r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The heartbeat stops (and is waited for) before the handler returns: nothing writes to w after that.
	stopKeepAlive, keepAliveDone := make(chan struct{}), make(chan struct{})
	defer func() { close(stopKeepAlive); <-keepAliveDone }()
	go func() {
		defer close(keepAliveDone)
		ticker := time.NewTicker(agentStreamKeepAlive)
		defer ticker.Stop()
		for {
			select {
			case <-stopKeepAlive:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
				writer.keepAlive()
			}
		}
	}()
	completed, err := s.runAgentSession(r, id, writer)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		_ = writer.send(agentStreamEvent{Type: "error", Error: err.Error()})
		return
	}
	if r.Context().Err() != nil {
		return
	}
	s.withCompletedAgentSession(r, completed, func(session domain.AgentSession) {
		_ = writer.send(agentStreamEvent{Type: "session.completed", Session: &session})
	})
}

func (s *server) runAgentSession(r *http.Request, id string, writer *agentEventWriter) (domain.AgentSession, error) {
	telemetryCtx, timing := s.telemetry.BeginJob(r.Context(), "agent_run")
	defer timing.End()
	if s.telemetry != nil {
		r = r.WithContext(telemetryCtx)
	}
	// After the message commits, the reply survives a browser disconnect.
	parent := context.WithoutCancel(r.Context())
	if chatDMSessionOrigin(r.Context()) != "" {
		// Unlike a browser stream, a DM is owned by a renewable queue lease.
		parent = r.Context()
	}
	parent, stop := s.bindBackground(parent)
	defer stop()
	r = r.WithContext(store.AgentReplyContext(parent))
	policy, query, err := s.agentConversationPolicy(r)
	if err != nil {
		return domain.AgentSession{}, err
	}
	if err := agentWorkspacePolicy(policy.WorkspaceSettings, policy.ViewerRole); err != nil {
		return domain.AgentSession{}, err
	}
	read, err := s.readAgentConversationFor(r.Context(), policy, id, false)
	if err != nil {
		return domain.AgentSession{}, err
	}
	defer read.Close()
	session := &read.Session
	onWorker := s.agentChatOnWorker(*session)
	if err := read.LoadBodies(r.Context(), policy.Workspace.URLKey); err != nil {
		return domain.AgentSession{}, err
	}
	if onWorker {
		return s.runAgentSessionOnWorker(r, policy, query, read, writer)
	}
	runCtx, cancelRun := context.WithCancelCause(r.Context())
	defer cancelRun(nil)
	// A stop (stopAgentRun) cancels with errAgentReplyStopped, so the reply is saved as stopped, not interrupted.
	messageID := idgen.New("agent_message_")
	run := &agentRun{workspace: workspaceKey(r), messageID: messageID, cancel: func() { cancelRun(errAgentReplyStopped) }}
	// Keep each visible reply addressable while the session points to the latest.
	reply := [2]string{session.ID, messageID}
	s.agentRuns.Store(reply, run)
	defer s.agentRuns.CompareAndDelete(reply, run)
	s.agentRuns.Store(session.ID, run)
	defer s.agentRuns.CompareAndDelete(session.ID, run)
	r = r.WithContext(withAgentRunContext(runCtx))
	prompt, inputs, err := s.buildAgentChatPrompt(r, policy, query, *session)
	if err != nil {
		return domain.AgentSession{}, err
	}
	defer inputs.Close()
	data := inputs.Data
	mentions, messages := prompt.mentions, prompt.messages
	if prompt.web {
		r = r.WithContext(withAgentWebTools(r.Context()))
	}
	// Chat offers a tool subset picked for this request (see agent_chat_tools.go) and shares a prompt cache per user.
	r = r.WithContext(withAgentChatToolset(r.Context(), newAgentChatToolset(*session)))
	r = r.WithContext(context.WithValue(r.Context(), agentPromptCacheKey{}, agentChatCacheKey(workspaceKey(r), data.Viewer.ID)))
	// What the user has seen so far; this run's own assistant text does not ground a write (see agentUngroundedIssueTarget).
	historyEnd := len(messages)
	s.addLoopAttachmentInputs(r.Context(), data, *session, messages)
	r = r.WithContext(withAgentSessionFiles(r.Context(), *session))
	s.addAgentAttachmentInputs(r.Context(), messages)
	s.rememberAgentOrigin(r)
	titleDone := s.startAgentSessionTitle(r, *session, mentions, data.Loops)
	started := time.Now()
	parts := []domain.AgentMessagePart{}
	// The model and tools share the selected transcript during the run. Drop
	// preparation and history before a terminal write acquires its own work.
	identity := domain.AgentSession{ID: session.ID, UserID: session.UserID}
	finishInputs := func() {
		messages, prompt = nil, agentChatPrompt{}
		data = domain.Bootstrap{}
		inputs.Close()
		read.Close()
	}
	fail := func(r *http.Request, text, reason string, cause error) (domain.AgentSession, error) {
		finishInputs()
		return s.persistAgentFailure(r, identity, messageID, text, parts, started, reason, cause)
	}
	partIndex := map[string]int{}
	partText := map[string]*strings.Builder{}
	streamBytes := 0
	// While it runs, the reply is saved to the conversation so a reloaded page or another tab sees it (agent_live_reply.go).
	var live *agentLiveReply
	defer func() {
		finishInputs()
		live.release()
	}()
	send := func(event agentStreamEvent) error {
		live.observe(parts, agentLiveEventForcesSave(event.Type))
		return writer.send(event)
	}
	var elicitMu sync.Mutex
	connectorContext := connectorRequestContext{Workspace: workspaceKey(r), UserID: data.Viewer.ID}
	if writer != nil {
		connectorContext.Elicit = func(ctx context.Context, item applicationPolicy, params *mcp.ElicitParams) (*mcp.ElicitResult, error) {
			ctx, cancel := agentElicitationContext(ctx, r.Context())
			defer cancel()
			elicitMu.Lock()
			defer elicitMu.Unlock()
			return s.requestAgentElicitation(ctx, workspaceKey(r), session.ID, session.UserID, item, params, func(part domain.AgentMessagePart, kind string) error {
				index, found := partIndex[part.ID]
				if found {
					parts[index] = part
				} else {
					partIndex[part.ID] = len(parts)
					parts = append(parts, part)
				}
				return send(agentStreamEvent{Type: kind, MessageID: messageID, Part: &part})
			})
		}
	}
	// Chat can stop on a question with options (ask_user); a loop draft adds the loop builder's own question tool.
	extraTools := []agentProviderTool{askUserToolDefinition}
	if writer != nil && sessionHasDraftLoop(data, *session) {
		extraTools = append(extraTools, loopQuestionToolDefinition)
	}
	// A reply to a member in a Lark or Feishu group that takes requests can file one (chat_group_requests.go).
	if _, ok := chatGroupRequestsFrom(r.Context()); ok && s.agent.WriteTools {
		extraTools = append(extraTools, chatGroupRequestToolDefinition)
	}
	r = r.WithContext(context.WithValue(r.Context(), agentExtraToolsKey{}, extraTools))
	if writer != nil {
		live = s.startAgentLiveReply(r, session.ID, session.UserID, messageID, started)
		if err := send(agentStreamEvent{Type: "session.started", Session: session, MessageID: messageID}); err != nil {
			return domain.AgentSession{}, err
		}
	}

	connectorCtx, _, err := s.withConnectorTools(r.Context(), data, connectorContext)
	r = r.WithContext(connectorCtx)
	if err != nil {
		return fail(r, "", agentReasonRunFailed, err)
	}
	// The prompt, attachment inputs and connector setup consumed the resource
	// records. The run keeps the policy and its referenced loops for tools.
	data = domain.Bootstrap{Workspace: data.Workspace, Viewer: data.Viewer, ViewerRole: data.ViewerRole, WorkspaceSettings: data.WorkspaceSettings, Loops: data.Loops}
	emit := func(event agentProviderEvent) error {
		streamBytes += len(event.Delta)
		if streamBytes > 8<<20 || len(parts) > 1024 {
			return fmt.Errorf("agent response exceeds the stream budget")
		}
		switch event.Type {
		case "reasoning.delta":
			// Provider reasoning is the model's scratchpad (often English in a Chinese UI). Like the reference app, the user
			// sees status labels ("Thinking…", the running step) instead; it is neither streamed nor saved.
			return nil
		case "tool.hosted":
			// A provider-hosted tool (web search) shows as a step row; there is nothing to execute.
			if event.ToolCall == nil {
				return nil
			}
			key := "tool:" + event.ToolCall.ID
			index, ok := partIndex[key]
			call := cloneToolCall(event.ToolCall)
			if call.Status == "completed" && len(call.Result) == 0 {
				call.Result = json.RawMessage(`{"hosted":true}`)
			}
			if !ok {
				index = len(parts)
				partIndex[key] = index
				parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_tool_%d", messageID, index), Type: "toolCall", Status: call.Status, ToolCall: call})
			} else {
				if len(call.Arguments) == 0 || string(call.Arguments) == `{"query":""}` {
					call.Arguments = parts[index].ToolCall.Arguments
				}
				parts[index].Status, parts[index].ToolCall = call.Status, call
			}
			if writer != nil {
				part := parts[index]
				kind := "tool.started"
				if call.Status == "completed" {
					kind = "tool.completed"
				}
				return send(agentStreamEvent{Type: kind, MessageID: messageID, Part: &part})
			}
		case "text.delta":
			partType := "text"
			index, ok := partIndex[partType]
			if !ok {
				index = len(parts)
				partIndex[partType] = index
				parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_%s", messageID, partType), Type: partType, Status: "running"})
			}
			builder := partText[partType]
			if builder == nil {
				builder = &strings.Builder{}
				partText[partType] = builder
			}
			builder.WriteString(event.Delta)
			parts[index].Text = builder.String()
			if writer != nil {
				part := parts[index]
				if event.Type == "text.delta" {
					part.Text = ""
				}
				return send(agentStreamEvent{Type: event.Type, MessageID: messageID, Delta: event.Delta, Part: &part})
			}
		case "tool.started", "tool.delta":
			// load_tools is bookkeeping, not work the user needs to see. A streamed call whose name has not arrived
			// yet (some providers send the id first) gets its row once the name does, so a call that turns out to be
			// load_tools never leaves a nameless row behind.
			if event.ToolCall == nil || event.ToolCall.Name == "" || event.ToolCall.Name == agentLoadToolsTool {
				return nil
			}
			key := "tool:" + event.ToolCall.ID
			index, ok := partIndex[key]
			named := cloneToolCall(event.ToolCall)
			annotateConnectorCall(r.Context(), named)
			if !ok {
				index = len(parts)
				partIndex[key] = index
				parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_tool_%d", messageID, index), Type: "toolCall", Status: "running", ToolCall: named})
			} else if event.Type == "tool.started" {
				parts[index].ToolCall = named
			}
			if writer != nil {
				part := parts[index]
				// ask_user's question is the reply's closing text: stream it as it is written, like reply text, instead
				// of a hidden tool row that only turns into the question once the call ends. The finished question
				// replaces this part (it reuses the placeholder's id).
				if event.ToolCall.Name == askUserTool {
					part.Type, part.Status, part.ToolCall = "question", "running", nil
					part.Text = partialJSONStringField(event.ToolCall.Arguments, "question")
					part.Question = &domain.AgentQuestion{Options: []domain.AgentQuestionOption{}}
				}
				return send(agentStreamEvent{Type: event.Type, MessageID: messageID, Delta: event.Delta, Part: &part})
			}
		}
		return nil
	}

	// The user answered an approval the previous reply stopped on: run the held calls (or drop them) first.
	resumed, err := s.resumeAgentApproval(r, data, session, messageID, writer, &parts, partIndex)
	if err != nil {
		return fail(r, "", agentReasonRunFailed, err)
	}
	messages = append(messages, resumed...)
	finalText := ""
	// The question the reply stopped on (ask_user), which becomes the end of the reply.
	asked := ""
	seenNarration := map[string]bool{}
	textApprovalRetried := false
	// The reply's write calls and their outcomes (agent_action_outcomes.go); outcomeNudged is set once an answer
	// reporting outcomes no tool produced was sent back.
	ledger := &agentWriteLedger{audit: s.agentWriteAudit(r.Context(), data.Workspace.URLKey, data.Viewer, "agent_session", session.ID)}
	outcomeNudged := false
	chinese := containsHan(agentLatestUserMessage(*session))
	// The answer stopped at the provider's output limit instead of ending.
	truncated := false
	// The reply's tool budget (agent_tool_budget.go). Once it is spent (stopped names why), one more turn without
	// tools gives the reply's last word: what was done, what is left, and how to continue.
	maxTurns, maxCalls := s.agentMaxToolTurns(), s.agentMaxToolCalls()
	budget := newAgentToolBudget(maxCalls)
	stopped := ""
	// failCall ends a call that is not run (an ungrounded target, a spent budget, a repeat of a failed call) with
	// message as its error result.
	failCall := func(call domain.AgentToolCall, message string) error {
		call.Status, call.Error = "error", message
		call.Result, _ = json.Marshal(map[string]string{"error": message})
		key := "tool:" + call.ID
		index, found := partIndex[key]
		if found {
			parts[index].Status, parts[index].ToolCall = call.Status, cloneToolCall(&call)
		} else {
			index = len(parts)
			partIndex[key] = index
			parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_tool_%d", messageID, index), Type: "toolCall", Status: call.Status, ToolCall: cloneToolCall(&call)})
		}
		messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: message, IsError: true}})
		ledger.record(r.Context(), call, agentWriteNotRun, message)
		if writer != nil {
			part := parts[index]
			return send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &part})
		}
		return nil
	}
	// dropTurnText takes the turn's streamed text back out of the reply: it is not the answer.
	dropTurnText := func() error {
		if textIndex, ok := partIndex["text"]; ok {
			cleaned := &strings.Builder{}
			cleaned.WriteString(finalText)
			partText["text"] = cleaned
			parts[textIndex].Text = finalText
			if strings.TrimSpace(finalText) == "" {
				parts = removeAgentPart(parts, partIndex, textIndex)
				delete(partText, "text")
			}
		}
		if writer != nil {
			return send(agentStreamEvent{Type: "text.replaced", MessageID: messageID, Delta: finalText})
		}
		return nil
	}
	for turnIndex := 0; turnIndex <= maxTurns; turnIndex++ {
		turnStart := len(parts)
		// The loop builder's intro and later replies are separate paragraphs.
		if len(session.LoopIDs) > 0 && strings.TrimSpace(finalText) != "" && !strings.HasSuffix(finalText, "\n\n") {
			if err := emit(agentProviderEvent{Type: "text.delta", Delta: "\n\n"}); err == nil {
				finalText += "\n\n"
			}
		}
		wrapUp := stopped != ""
		turnCtx := r.Context()
		if wrapUp {
			nudge := agentToolBudgetNudge(stopped, maxTurns, maxCalls)
			if last := len(messages) - 1; last >= 0 && messages[last].ToolResult != nil {
				messages[last].ToolResult.Content += "\n\n" + nudge
			} else {
				messages = append(messages, agentProviderMessage{Role: "user", Content: nudge})
			}
			turnCtx = withAgentToolsWithheld(turnCtx)
		}
		turn, err := s.requestAgentChatTurn(turnCtx, messages, emit)
		if err != nil && wrapUp && r.Context().Err() == nil {
			// The summary turn failed: the reply still ends with what was done (agentToolBudgetFallback below).
			slog.WarnContext(r.Context(), "agent budget summary turn failed", "session", session.ID, "reason", stopped, "error", err)
			break
		}
		if err != nil {
			failureRequest := r
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				failureRequest = r.Clone(context.WithoutCancel(r.Context()))
			}
			return fail(failureRequest, finalText, agentTurnFailureReason(err), err)
		}
		if wrapUp && len(turn.ToolCalls) > 0 {
			// The last word calls no tools, even when the provider ignored tool_choice: its streamed rows go.
			for _, call := range turn.ToolCalls {
				if index, ok := partIndex["tool:"+call.ID]; ok && parts[index].Type == "toolCall" {
					parts = removeAgentPart(parts, partIndex, index)
				}
			}
			turn.ToolCalls = nil
		}
		// Some gateways let the model print report_progress as JSON text instead of a call; turn it back into steps.
		if leaked, rest := leakedProgressSteps(turn.Text); len(leaked) > 0 {
			turn.Text = rest
			steps := make([]domain.AgentMessagePart, 0, len(leaked))
			for index, step := range leaked {
				steps = append(steps, domain.AgentMessagePart{ID: fmt.Sprintf("%s_step_%d_%d", messageID, turnIndex, index), Type: "step", Title: step.Title, Text: step.Message, Status: "completed"})
			}
			parts = append(parts[:turnStart], append(steps, parts[turnStart:]...)...)
			for key, index := range partIndex {
				if index >= turnStart {
					partIndex[key] = index + len(steps)
				}
			}
			if textIndex, ok := partIndex["text"]; ok {
				cleaned := &strings.Builder{}
				cleaned.WriteString(finalText + rest)
				partText["text"] = cleaned
				parts[textIndex].Text = cleaned.String()
			}
		}
		narrationKey := strings.Join(strings.Fields(turn.Text), " ")
		repeated := narrationKey != "" && seenNarration[narrationKey]
		if narrationKey != "" {
			seenNarration[narrationKey] = true
		}
		// The loop builder speaks before its questions "I've opened a draft…";
		// that text is part of the reply, not folded narration.
		keepVisible := len(session.LoopIDs) > 0 && !repeated && slices.ContainsFunc(turn.ToolCalls, func(call domain.AgentToolCall) bool {
			return strings.TrimPrefix(call.Name, "mcp__flow.") == "ask_question"
		})
		// Text written with a question (for example the update awaiting approval) is part of the reply, not narration.
		if !repeated && slices.ContainsFunc(turn.ToolCalls, func(call domain.AgentToolCall) bool { return call.Name == askUserTool }) {
			keepVisible = true
		}
		if keepVisible {
			// Stays in the reply; separated from earlier text before the turn started.
		} else if len(turn.ToolCalls) > 0 && strings.TrimSpace(turn.Text) != "" {
			// The reference app keeps mid-task narration inside the work group; only the last turn's text is the answer.
			narration := strings.TrimSpace(turn.Text)
			turn.Text = ""
			if textIndex, ok := partIndex["text"]; ok {
				cleaned := &strings.Builder{}
				cleaned.WriteString(finalText)
				partText["text"] = cleaned
				parts[textIndex].Text = cleaned.String()
				if strings.TrimSpace(finalText) == "" {
					parts = removeAgentPart(parts, partIndex, textIndex)
					delete(partText, "text")
				}
			}
			if !repeated && !agentTurnHasProgressMessage(turn.ToolCalls) {
				insertAt := min(turnStart, len(parts))
				narrationPart := domain.AgentMessagePart{ID: fmt.Sprintf("%s_narration_%d", messageID, turnIndex), Type: "reasoning", Text: narration, Status: "completed"}
				parts = append(parts[:insertAt], append([]domain.AgentMessagePart{narrationPart}, parts[insertAt:]...)...)
				for key, index := range partIndex {
					if index >= insertAt {
						partIndex[key] = index + 1
					}
				}
			}
			if writer != nil {
				if err := send(agentStreamEvent{Type: "text.replaced", MessageID: messageID, Delta: finalText}); err != nil {
					return domain.AgentSession{}, err
				}
			}
		}
		// Asking for approval in text instead of calling the tool is not an answer (nothing ran, nothing to approve):
		// the text leaves the reply, the model is told to call the tool once, and a second such turn fails the reply.
		if !wrapUp && s.agentTextApprovalRequest(r.Context(), turn) {
			if err := dropTurnText(); err != nil {
				return domain.AgentSession{}, err
			}
			if textApprovalRetried {
				return fail(r, finalText, agentReasonTextApproval, errors.New(agentTextApprovalError))
			}
			textApprovalRetried = true
			messages = append(messages, agentProviderMessage{Role: "assistant", Content: turn.Text, Reasoning: turn.Reasoning}, agentProviderMessage{Role: "user", Content: agentTextApprovalNudge})
			continue
		}
		// An answer that reports change outcomes (failures, permission errors, successes) while no write ran is not
		// passed on: the model is told once to call the tool, and a second such answer becomes Flow's own statement.
		if !wrapUp && asked == "" && len(resumed) == 0 && s.agentUngroundedOutcome(agentLatestUserMessage(*session), turn, ledger) {
			slog.WarnContext(r.Context(), "agent reported change outcomes without a write call", "session", session.ID, "model", s.agent.Model, "retried", outcomeNudged, "text_bytes", len(turn.Text))
			if err := dropTurnText(); err != nil {
				return domain.AgentSession{}, err
			}
			if !outcomeNudged {
				outcomeNudged = true
				messages = append(messages, agentProviderMessage{Role: "assistant", Content: turn.Text, Reasoning: turn.Reasoning}, agentProviderMessage{Role: "user", Content: agentUngroundedOutcomeNudge})
				continue
			}
			statement := agentNothingExecutedText(chinese)
			if err := emit(agentProviderEvent{Type: "text.delta", Delta: statement}); err != nil {
				return domain.AgentSession{}, err
			}
			finalText += statement
			break
		}
		finalText += turn.Text
		if len(turn.ToolCalls) == 0 {
			truncated = agentTurnTruncated(turn.StopReason)
			break
		}
		// A call the stream delivered twice runs once (and is answered once).
		turn.ToolCalls = uniqueAgentToolCalls(turn.ToolCalls)
		for index := range turn.ToolCalls {
			annotateConnectorCall(r.Context(), &turn.ToolCalls[index])
		}
		messages = append(messages, agentProviderMessage{Role: "assistant", Content: turn.Text, ToolCalls: turn.ToolCalls, Reasoning: turn.Reasoning})
		// A turn running several tools gets a phase title above their rows, named from the calls (no model call).
		phaseKey := ""
		if title := agentPhaseTitle(turn.ToolCalls); title != "" {
			phaseKey = fmt.Sprintf("phase:%d", turnIndex)
			step := domain.AgentMessagePart{ID: fmt.Sprintf("%s_phase_%d", messageID, turnIndex), Type: "step", Title: title, Status: "completed"}
			at, before := len(parts), ""
			for _, call := range agentPhaseCalls(turn.ToolCalls) {
				if index, ok := partIndex["tool:"+call.ID]; ok && index < at {
					at = index
				}
			}
			if at < len(parts) {
				before = parts[at].ID
			}
			parts = append(parts[:at], append([]domain.AgentMessagePart{step}, parts[at:]...)...)
			for key, index := range partIndex {
				if index >= at {
					partIndex[key] = index + 1
				}
			}
			partIndex[phaseKey] = at
			if writer != nil {
				if err := send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &step, BeforePartID: before}); err != nil {
					return domain.AgentSession{}, err
				}
			}
		}
		executed := make([]domain.AgentToolCall, 0, len(turn.ToolCalls))
		// Updating or deleting an issue the conversation never showed is a guess: the call fails with an
		// explanation instead of running.
		ungrounded := map[string]string{}
		for _, call := range turn.ToolCalls {
			if ref := agentUngroundedIssueTarget(call, messages, historyEnd); ref != "" {
				ungrounded[call.ID] = ref
			}
		}
		for _, toolCall := range turn.ToolCalls {
			call := toolCall
			if err := normalizeAgentToolArguments(&call); err != nil {
				if err := failCall(call, err.Error()); err != nil {
					return domain.AgentSession{}, err
				}
				continue
			}
			if ref, ok := ungrounded[call.ID]; ok {
				if err := failCall(call, agentUngroundedIssueMessage(ref)); err != nil {
					return domain.AgentSession{}, err
				}
				continue
			}
			if call.Name == askUserTool {
				question, options, parseErr := parseAskUser(call)
				placeholder, hasPlaceholder := partIndex["tool:"+call.ID]
				if parseErr != nil || asked != "" {
					if hasPlaceholder && parts[placeholder].Type == "toolCall" {
						parts = removeAgentPart(parts, partIndex, placeholder)
						delete(partIndex, "tool:"+call.ID)
					}
					message := "Ask one question at a time."
					if parseErr != nil {
						message = parseErr.Error()
					}
					messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: message, IsError: true}})
					continue
				}
				call.Status = "pending"
				part := domain.AgentMessagePart{ID: fmt.Sprintf("%s_question_%d", messageID, turnIndex), Type: "question", Text: question, Status: "pending", ToolCall: cloneToolCall(&call), Question: &options}
				if hasPlaceholder {
					part.ID = parts[placeholder].ID
					parts[placeholder] = part
					delete(partIndex, "tool:"+call.ID)
					partIndex[part.ID] = placeholder
				} else {
					partIndex[part.ID] = len(parts)
					parts = append(parts, part)
				}
				asked = question
				if writer != nil {
					if err := send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &part}); err != nil {
						return domain.AgentSession{}, err
					}
				}
				continue
			}
			if call.Name == agentProgressTool {
				var progress struct {
					Title   string `json:"title"`
					Message string `json:"message"`
				}
				_ = json.Unmarshal(call.Arguments, &progress)
				placeholder, hasPlaceholder := partIndex["tool:"+call.ID]
				if title := strings.TrimSpace(progress.Title); title != "" {
					step := domain.AgentMessagePart{ID: fmt.Sprintf("%s_step_%d", messageID, len(parts)), Type: "step", Title: strings.TrimRight(title, ".…"), Text: strings.TrimSpace(progress.Message), Status: "completed"}
					index := len(parts)
					if hasPlaceholder {
						// Reuse the streamed tool row's slot so the step keeps its position and no empty tool row remains.
						index = placeholder
						step.ID = parts[index].ID
						parts[index] = step
						delete(partIndex, "tool:"+call.ID)
					} else {
						parts = append(parts, step)
					}
					if writer != nil {
						part := parts[index]
						if err := send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &part}); err != nil {
							return domain.AgentSession{}, err
						}
					}
				}
				if hasPlaceholder && parts[placeholder].Type == "toolCall" {
					parts = removeAgentPart(parts, partIndex, placeholder)
				}
				messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: `{"ok":true}`}})
				continue
			}
			if call.Name == agentLoadToolsTool {
				content, isError := `{"error":"load_tools is not available"}`, true
				if toolset := agentChatToolsetFrom(r.Context()); toolset != nil {
					available, _ := s.agentToolDefinitions()
					content, isError = toolset.load(call.Arguments, available)
				}
				if placeholder, ok := partIndex["tool:"+call.ID]; ok && parts[placeholder].Type == "toolCall" {
					parts = removeAgentPart(parts, partIndex, placeholder)
				}
				messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: content, IsError: isError}})
				continue
			}
			if call.Name == loopQuestionTool {
				content, isError := s.askLoopQuestion(r, session, call, func(part domain.AgentMessagePart, kind string) error {
					index, found := partIndex[part.ID]
					if found {
						parts[index] = part
					} else {
						partIndex[part.ID] = len(parts)
						parts = append(parts, part)
					}
					if writer == nil {
						return nil
					}
					return send(agentStreamEvent{Type: kind, MessageID: messageID, Part: &part})
				})
				if placeholder, ok := partIndex["tool:"+call.ID]; ok && parts[placeholder].Type == "toolCall" {
					parts = removeAgentPart(parts, partIndex, placeholder)
					delete(partIndex, "tool:"+call.ID)
				}
				messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: content, IsError: isError}})
				continue
			}
			if message, run := budget.before(call); !run {
				if err := failCall(call, message); err != nil {
					return domain.AgentSession{}, err
				}
				continue
			}
			if agentToolNeedsApproval(r.Context(), call.Name) && !sessionLoopTool(*session, call) {
				approvalID := idgen.New("agent_approval_")
				call.ApprovalID = approvalID
				call.Status = "pending"
				key := "tool:" + call.ID
				index, ok := partIndex[key]
				if !ok {
					index = len(parts)
					partIndex[key] = index
					parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_tool_%d", messageID, index), Type: "toolCall", Status: "pending", ToolCall: cloneToolCall(&call)})
				} else {
					parts[index].Status = "pending"
					parts[index].ToolCall = cloneToolCall(&call)
				}
				approval := &agentApproval{WorkspaceKey: workspaceKey(r), SessionID: session.ID, UserID: session.UserID, Decision: make(chan string, 1)}
				s.registerAgentApproval(approvalID, approval)
				if writer != nil {
					part := parts[index]
					if err := send(agentStreamEvent{Type: "tool.approval_required", MessageID: messageID, ApprovalID: approvalID, Part: &part}); err != nil {
						return domain.AgentSession{}, err
					}
				}
				decision := s.waitForAgentApproval(r.Context(), approvalID, approval)
				if decision != "approved" {
					call.Status = "error"
					call.Error = "Action declined by user"
					call.Result = json.RawMessage(`{"error":"Action declined by user"}`)
					parts[index].Status = "error"
					parts[index].ToolCall = cloneToolCall(&call)
					if writer != nil {
						part := parts[index]
						if err := send(agentStreamEvent{Type: "tool.approval_resolved", MessageID: messageID, ApprovalID: approvalID, Decision: "rejected", Part: &part}); err != nil {
							return domain.AgentSession{}, err
						}
					}
					messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: "Action declined by user", IsError: true}})
					continue
				}
				call.Status = "running"
				parts[index].Status = "running"
				parts[index].ToolCall = cloneToolCall(&call)
				if writer != nil {
					part := parts[index]
					if err := send(agentStreamEvent{Type: "tool.approval_resolved", MessageID: messageID, ApprovalID: approvalID, Decision: "approved", Part: &part}); err != nil {
						return domain.AgentSession{}, err
					}
				}
			}
			// Records the change for result cards and Undo; a write call that already ran answers with its first result.
			result, callErr := s.executeAgentToolCallOnce(r, data, *session, &call)
			call.Status = "completed"
			if callErr != nil {
				call.Status, call.Error = "error", callErr.Error()
			}
			call.Result = json.RawMessage(result)
			if callErr == nil && strings.TrimPrefix(call.Name, "mcp__flow.") == "save_loop" {
				call.Title = saveLoopToolTitle(result)
				var saveArgs struct {
					Publish bool `json:"publish"`
				}
				if _ = json.Unmarshal(call.Arguments, &saveArgs); saveArgs.Publish {
					call.Title = "Created automation"
				} else if call.Title == "" {
					call.Title = "Updated workflow definition draft"
				}
			}
			if callErr == nil && isAgentFileTool(call.Name) {
				call.Title = agentFileToolTitle(r.Context(), call)
			}
			if callErr == nil && agentToolBaseName(call.Name) == chatGroupRequestTool {
				call.Title = chatGroupRequestTitle(call.Result)
			}
			key := "tool:" + call.ID
			if index, ok := partIndex[key]; ok {
				parts[index].Status = call.Status
				parts[index].ToolCall = cloneToolCall(&call)
			} else {
				partIndex[key] = len(parts)
				parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_tool_%d", messageID, len(parts)), Type: "toolCall", Status: call.Status, ToolCall: cloneToolCall(&call)})
			}
			completed := agentToolResultParts(parts[partIndex[key]])
			parts = append(parts, completed[1:]...)
			for _, part := range completed {
				if writer == nil {
					break
				}
				if err := send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &part}); err != nil {
					return domain.AgentSession{}, err
				}
			}
			content := string(result)
			if callErr != nil {
				content = agentToolFailureText(result, callErr)
			}
			budget.after(call, content, callErr != nil)
			if callErr != nil {
				ledger.record(r.Context(), call, agentWriteFailed, content)
			} else {
				ledger.record(r.Context(), call, agentWriteSucceeded, "")
			}
			messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: call.ID, Content: content, IsError: callErr != nil}})
			executed = append(executed, call)
		}
		budget.endTurn()
		// Results can name what the arguments only referenced by id ("issue_16" → DEV-16).
		if index, ok := partIndex[phaseKey]; ok && phaseKey != "" && len(executed) == len(agentPhaseCalls(turn.ToolCalls)) {
			if title := agentPhaseTitle(executed); title != "" && title != parts[index].Title {
				parts[index].Title = title
				if writer != nil {
					part := parts[index]
					if err := send(agentStreamEvent{Type: "tool.completed", MessageID: messageID, Part: &part}); err != nil {
						return domain.AgentSession{}, err
					}
				}
			}
		}
		// Like the reference app, a question ends the reply: the run stops until the user answers with their next message.
		if asked != "" {
			break
		}
		if budget.stop != "" {
			stopped = budget.stop
		} else if turnIndex >= maxTurns-1 {
			stopped = agentBudgetTurns
		}
	}
	if stopped != "" {
		// A reply the budget stopped says so under its answer; without a summary from the model, Flow writes one.
		if strings.TrimSpace(finalText) == "" {
			changes := 0
			for _, part := range parts {
				if part.ToolCall != nil && part.ToolCall.Change != nil {
					changes++
				}
			}
			fallback := agentToolBudgetFallback(stopped, maxTurns, maxCalls, chinese, changes, true)
			if err := emit(agentProviderEvent{Type: "text.delta", Delta: fallback}); err != nil {
				return domain.AgentSession{}, err
			}
			finalText += fallback
		}
		parts = append(parts, domain.AgentMessagePart{ID: messageID + "_budget", Type: "event", Text: agentToolBudgetNotice(stopped, maxTurns, maxCalls, chinese), Status: "completed"})
	}
	// A sentence that says every change failed (or succeeded) against the tool results is rewritten into Flow's
	// count of them; the streamed text is replaced.
	if textIndex, ok := partIndex["text"]; ok && textIndex < len(parts) {
		if corrected := ledger.correct(parts[textIndex].Text, chinese); corrected != parts[textIndex].Text {
			finalText = ledger.correct(finalText, chinese)
			builder := &strings.Builder{}
			builder.WriteString(corrected)
			partText["text"] = builder
			parts[textIndex].Text = corrected
			if writer != nil {
				if err := send(agentStreamEvent{Type: "text.replaced", MessageID: messageID, Delta: corrected}); err != nil {
					return domain.AgentSession{}, err
				}
			}
		}
	}
	// When the writes did not all succeed, or the answer claims failures they did not have, the reply ends with
	// Flow's own count of them, taken from the tool results.
	if summary := ledger.summary(finalText, chinese); summary != "" {
		separator := ""
		if strings.TrimSpace(finalText) != "" {
			separator = "\n\n"
		}
		if err := emit(agentProviderEvent{Type: "text.delta", Delta: separator + summary}); err != nil {
			return domain.AgentSession{}, err
		}
		finalText += separator + summary
	}
	for index := range parts {
		if parts[index].Status == "running" {
			parts[index].Status = "completed"
		}
		if call := parts[index].ToolCall; call != nil && call.Status == "running" && strings.HasPrefix(call.ID, agentHostedToolPrefix) {
			call.Status = "completed"
		}
	}
	if asked != "" {
		// The reply's text (and what the model sees of it later) ends with the question; the part draws its options.
		finalText = strings.TrimSpace(strings.TrimSpace(finalText) + "\n\n" + asked)
	}
	outcome := domain.AgentReplyOutcome{Status: agentOutcomeCompleted}
	if strings.TrimSpace(finalText) == "" && !truncated {
		// An empty answer does not fail a run that ended normally. Like the reference app, an empty turn shows
		// nothing (no error row, no Retry); the reason says whether its tool work ran.
		outcome.Reason = agentReasonEmptyResponse
		if agentReplyDidWork(parts) {
			outcome.Reason = agentReasonNoReplyText
		}
	}
	// Links to this workspace's pages under a made-up host point at the app instead.
	linkBase := agentLinkBaseURL(r)
	if rebased := rebaseAgentWorkspaceLinks(finalText, data.Workspace.URLKey, linkBase); rebased != finalText {
		finalText = rebased
		for index := range parts {
			if parts[index].Type == "text" {
				parts[index].Text = rebaseAgentWorkspaceLinks(parts[index].Text, data.Workspace.URLKey, linkBase)
			}
		}
		if textIndex, ok := partIndex["text"]; ok && writer != nil && textIndex < len(parts) {
			if err := send(agentStreamEvent{Type: "text.replaced", MessageID: messageID, Delta: parts[textIndex].Text}); err != nil {
				return domain.AgentSession{}, err
			}
		}
	}
	// A reply cut off mid-sentence says so instead of reading as a finished answer (like a stopped reply, the text
	// stays and the error row offers Retry).
	if truncated {
		parts = append(parts, domain.AgentMessagePart{ID: messageID + "_error", Type: "error", Text: agentOutputLimitError, Status: "error"})
		outcome = domain.AgentReplyOutcome{Status: agentOutcomeFailed, Reason: agentReasonOutputLimit}
	}
	// Title generation is deliberately not on the reply's critical path. The
	// browser refreshes the title after completion while this goroutine persists
	// it independently, so a slow title model cannot delay the first answer.
	_ = titleDone
	finishInputs()
	return s.persistAgentCompletion(r, identity, domain.AgentMessage{ID: messageID, Role: "assistant", Content: strings.TrimSpace(finalText), Parts: parts, DurationMS: time.Since(started).Milliseconds(), CreatedAt: time.Now().UTC(), Outcome: &outcome})
}

// agentChatPrompt is what a chat reply starts from: the system prompt and the conversation so far (with the latest
// replies' tool calls and results), as both runtimes send it to the model.
type agentChatPrompt struct {
	system   string
	messages []agentProviderMessage
	// mentions describes the session's resources for the generated title.
	mentions string
	// web is set when the workspace gives the agent web access.
	web bool
}

// buildAgentChatPrompt renders the next turn from selected and readable records.
func (s *server) buildAgentChatPrompt(r *http.Request, policy domain.Bootstrap, query store.IssueRecordQuery, session domain.AgentSession) (agentChatPrompt, *store.AgentPromptRead, error) {
	latest := agentLatestUserMessage(session)
	projectLinks, documentLinks := agentMessageLinks(latest)
	inputs, err := s.readAgentPromptRecords(r, policy, query, store.AgentPromptSelection{
		Projects: session.ProjectIDs, Documents: session.DocumentIDs, Initiatives: session.InitiativeIDs,
		Users: session.UserIDs, Skills: session.SkillIDs, Loops: session.LoopIDs,
		ProjectLinks: projectLinks, DocumentLinks: documentLinks, Message: strings.ToLower(latest), IncludePrompt: true,
	})
	if err != nil {
		return agentChatPrompt{}, nil, err
	}
	data := &inputs.Data
	issues, err := s.loadAgentIssues(r, policy, query, "id", session.IssueIDs)
	if err != nil {
		inputs.Close()
		return agentChatPrompt{}, nil, err
	}
	data.Issues = issues
	skills := selectedAgentSkills(data.AgentSkills, session.SkillIDs, session.UserID)
	initiatives := selectedAgentInitiatives(data.Initiatives, session.InitiativeIDs)
	prompt := agentChatPrompt{web: agentWebAccess(data.WorkspaceSettings)}
	prompt.mentions = agentMentionPrompt(selectedAgentProjects(data.Projects, session.ProjectIDs), selectedAgentDocuments(data.Documents, session.DocumentIDs), selectedAgentUsers(data.Users, session.UserIDs)) + agentInitiativeTitleContext(initiatives)
	webNote := ""
	if prompt.web {
		webNote = s.agentWebNote()
	}
	// Resources the request names in plain text are loaded up front, so a simple question needs one model call.
	refs := findAgentMessageReferences(*data, latest)
	identifiers := slices.DeleteFunc(refs.IssueIdentifiers, func(identifier string) bool {
		return slices.ContainsFunc(issues, func(issue domain.Issue) bool { return strings.EqualFold(issue.Identifier, identifier) })
	})
	referenced, _ := s.loadAgentIssues(r, policy, query, "identifier", identifiers)
	for i := range referenced {
		referenced[i].Description = truncateSettingsText(strings.TrimSpace(referenced[i].Description), agentReferencedDescriptionRunes)
	}
	contextIssues := append(slices.Clone(issues), referenced...)
	contextMentions := agentMentionPrompt(mergeAgentProjects(selectedAgentProjects(data.Projects, session.ProjectIDs), refs.Projects), mergeAgentDocuments(selectedAgentDocuments(data.Documents, session.DocumentIDs), refs.Documents), selectedAgentUsers(data.Users, session.UserIDs))
	contextMentions += agentInitiativePrompt(*data, initiatives)
	contextTeams := append(agentProjectTeamIDs(mergeAgentProjects(selectedAgentProjects(data.Projects, session.ProjectIDs), refs.Projects)), agentInitiativeTeamIDs(initiatives)...)
	// A reply to a mention in a Lark or Feishu group also knows the group (chat_group_agent.go).
	group, _ := r.Context().Value(chatGroupContextKey{}).(chatGroupAgentContext)
	contextTeams = append(contextTeams, group.TeamIDs...)
	prompt.system = buildWorkspaceAgentPrompt(*data, contextIssues, skills, agentChatToolRule, s.agentWriteAccessNote()+webNote, contextMentions+loopBuilderPrompt(*data, session)+group.Prompt, contextTeams...)
	prompt.messages = agentProviderHistory(session, prompt.system, agentIssueTitles(contextIssues))
	return prompt, inputs, nil
}

// agentChatCacheKey groups one user's chat requests in a workspace for provider prompt caching: they share the
// static instructions and, mostly, the tool list.
func agentChatCacheKey(workspace, userID string) string {
	sum := sha256.Sum256([]byte(workspace + "\x00" + userID))
	return "flow-chat-" + hex.EncodeToString(sum[:10])
}

func mergeAgentProjects(current, extra []domain.Project) []domain.Project {
	for _, project := range extra {
		if !slices.ContainsFunc(current, func(item domain.Project) bool { return item.ID == project.ID }) {
			current = append(current, project)
		}
	}
	return current
}

func mergeAgentDocuments(current, extra []domain.Document) []domain.Document {
	for _, document := range extra {
		if !slices.ContainsFunc(current, func(item domain.Document) bool { return item.ID == document.ID }) {
			current = append(current, document)
		}
	}
	return current
}

// agentOutputLimitError ends a reply the provider cut off at its output limit (FLOW_AGENT_MAX_OUTPUT_TOKENS; a
// reasoning model's thinking counts toward it).
const agentOutputLimitError = "The reply reached the output limit and is incomplete."

// agentTurnTruncated reports a provider stop reason that means the output limit ended the turn: "length" (Chat
// Completions), "max_tokens" (Anthropic Messages) or "incomplete" (Responses).
func agentTurnTruncated(stopReason string) bool {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "length", "max_tokens", "max_output_tokens", "incomplete", "model_context_window_exceeded":
		return true
	}
	return false
}

// agentChatRetryDelay is the pause before a chat turn that failed transiently is asked again.
var agentChatRetryDelay = time.Second

// requestAgentChatTurn asks the provider for one chat turn, retrying once when the request failed transiently
// (connection error, 429/5xx, a stalled or overloaded gateway) before anything was streamed. A turn that already
// showed output is never repeated, so the reply cannot duplicate.
func (s *server) requestAgentChatTurn(ctx context.Context, messages []agentProviderMessage, emit func(agentProviderEvent) error) (agentProviderTurn, error) {
	for attempt := 0; ; attempt++ {
		emitted := false
		turn, err := s.requestAgentTurn(ctx, messages, func(event agentProviderEvent) error {
			emitted = true
			return emit(event)
		})
		if err == nil || emitted || attempt > 0 || ctx.Err() != nil || !loopTransientError(err) {
			return turn, err
		}
		select {
		case <-ctx.Done():
			return turn, ctx.Err()
		case <-time.After(agentChatRetryDelay):
		}
	}
}

const agentTitleSystemPrompt = `Write a short title for a chat that starts with the request below.
Rules: 3 to 7 words; use the language of the request; name the concrete subject (project, issue, or topic) when one is given; Title Case for English; no quotes, emoji, or trailing punctuation. Reply with the title only.`

// startAgentSessionTitle names a new chat the way the reference app does ("Summarize Compare Test Project Status")
// instead of echoing the first line. It runs beside the main turn and only replaces the default title.
func (s *server) startAgentSessionTitle(r *http.Request, session domain.AgentSession, extra string, loops []domain.Loop) <-chan struct{} {
	if !s.agentAutoTitle || s.store == nil || len(session.Messages) != 1 || session.Messages[0].Role != "user" || session.Title != agentSessionTitle(session.Messages[0].Content) {
		return nil
	}
	done := make(chan struct{})
	workspace, sessionID, userID := workspaceKey(r), session.ID, session.UserID
	// Setting up a loop from a template: the reference app titles the conversation with the loop's name.
	if len(session.LoopIDs) > 0 {
		if loop := loopByID(&domain.Bootstrap{Loops: loops}, session.LoopIDs[0]); loop != nil && loop.TemplateID != "" && strings.TrimSpace(loop.Name) != "" {
			_ = s.mutateAgentConversationFor(context.WithoutCancel(r.Context()), workspace, userID, sessionID, "agent.session_titled", nil, false, func(current *domain.AgentSession) (*domain.AgentActivity, error) {
				current.Title = loop.Name
				return nil, nil
			})
			close(done)
			return done
		}
	}
	request := session.Messages[0].Content
	if runes := []rune(request); len(runes) > 1200 {
		request = string(runes[:1200])
	}
	if extra = strings.TrimSpace(extra); extra != "" {
		if runes := []rune(extra); len(runes) > 800 {
			extra = string(runes[:800])
		}
		request += "\n\nContext:\n" + extra
	}
	if !s.goBackground(func(context.Context) {
		defer close(done)
		parent, release := s.detachedContext(r.Context())
		defer release()
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		defer cancel()
		turn, err := s.requestAgentTurnWithoutTools(ctx, []agentProviderMessage{{Role: "system", Content: agentTitleSystemPrompt}, {Role: "user", Content: request}})
		if err != nil {
			return
		}
		title := cleanAgentSessionTitle(turn.Text)
		if title == "" {
			return
		}
		_ = s.mutateAgentConversationFor(ctx, workspace, userID, sessionID, "agent.session_titled", nil, false, func(current *domain.AgentSession) (*domain.AgentActivity, error) {
			if len(current.Messages) == 0 || current.Title != agentSessionTitle(current.Messages[0].Content) {
				return nil, store.ErrNoMutation
			}
			current.Title = title
			return nil, nil
		})
	}) {
		close(done)
	}
	return done
}

func cleanAgentSessionTitle(text string) string {
	title := strings.TrimSpace(strings.Split(strings.TrimSpace(text), "\n")[0])
	title = strings.Trim(title, "\"'`“”‘’「」#*_ ")
	title = strings.TrimRight(title, ".。!！?？:：")
	if runes := []rune(title); len(runes) > 60 {
		title = string(runes[:60])
	}
	return strings.TrimSpace(title)
}

// agentToolNeedsApproval reports whether a chat or agent-thread tool call waits
// for the user. Flow writes (issues, documents, projects, views, deletes to
// trash…) apply immediately, and so do MCP connector tools, unless their
// connector is set to always ask (see connectorTool.needsApproval). A connector tool that is no longer offered
// does not wait: its execution is refused. A request filed from a group conversation (file_request,
// chat_group_requests.go) always waits for the member; where it is not offered its execution is refused.
func agentToolNeedsApproval(ctx context.Context, name string) bool {
	if agentToolBaseName(name) == chatGroupRequestTool {
		_, offered := chatGroupRequestsFrom(ctx)
		return offered
	}
	if !strings.HasPrefix(name, "external_") {
		return false
	}
	tool, ok := offeredConnectorTool(ctx, name)
	return ok && tool.needsApproval()
}

// agentToolRequiresApproval reports whether a tool writes workspace data (used
// by loop scope checks).
func (s *server) agentToolRequiresApproval(name string) bool {
	if !s.agent.WriteTools || !s.agent.ToolsEnabled {
		return false
	}
	var inventory []flowMCPTool
	if err := json.Unmarshal(flowMCPToolInventory, &inventory); err != nil {
		return false
	}
	name = strings.TrimPrefix(name, "mcp__flow.")
	for _, item := range inventory {
		if strings.TrimPrefix(item.Name, "mcp__flow.") == name {
			return item.Access == "write"
		}
	}
	return false
}

// executeAgentTool runs one tool call of the built-in agent, a loop, a run
// token or an application agent. Its error text reaches the model and the
// chat, so a database or driver error is replaced (publicToolError).
func (s *server) executeAgentTool(r *http.Request, data domain.Bootstrap, call domain.AgentToolCall) ([]byte, error) {
	r = r.WithContext(store.WithToolWriteOutcome(r.Context()))
	if err := normalizeAgentToolArguments(&call); err != nil {
		return nil, err
	}
	result, err := s.runAgentToolCall(r, data, call)
	if err == nil && !json.Valid(result) {
		return nil, fmt.Errorf("Invalid result from %s: expected JSON. Try the call again", call.Name)
	}
	return result, publicToolError(r.Context(), call.Name, err)
}

func normalizeAgentToolArguments(call *domain.AgentToolCall) error {
	if strings.TrimSpace(string(call.Arguments)) == "" {
		call.Arguments = json.RawMessage(`{}`)
	}
	var args map[string]any
	if json.Unmarshal(call.Arguments, &args) != nil || args == nil {
		return fmt.Errorf("Invalid arguments for %s: expected a complete JSON object. Send the call again with valid JSON arguments", call.Name)
	}
	return nil
}

func (s *server) requireAgentToolPolicy(r *http.Request, data domain.Bootstrap) error {
	if s.store != nil {
		// The policy check needs the workspace id and settings only.
		fresh, ok := s.store.WorkspaceSettingsMetadata(workspaceKey(r))
		if !ok {
			return errNotFound
		}
		role := data.ViewerRole
		if !s.authDisabled {
			var status string
			var err error
			role, status, err = s.store.WorkspaceRole(r.Context(), fresh.Workspace.ID, data.Viewer.ID)
			if err != nil || status != "active" {
				return fmt.Errorf("Workspace access was revoked")
			}
		}
		if err := agentWorkspacePolicy(fresh.WorkspaceSettings, role); err != nil {
			return err
		}
	}
	if !s.agent.ToolsEnabled {
		return fmt.Errorf("Agent tools are disabled")
	}
	return nil
}

func (s *server) runAgentToolCall(r *http.Request, data domain.Bootstrap, call domain.AgentToolCall) ([]byte, error) {
	if call.Name == agentProgressTool {
		return []byte(`{"ok":true}`), nil
	}
	if err := s.requireAgentToolPolicy(r, data); err != nil {
		return nil, err
	}
	if strings.HasPrefix(call.Name, "external_") {
		if invoker, ok := r.Context().Value(builtinInvokerContextKey{}).(domain.User); ok {
			data.Viewer = invoker
		}
		return s.executeConnectorTool(r, data, call)
	}
	if isWebTool(call.Name) {
		return s.executeWebTool(r.Context(), call.Name, call.Arguments)
	}
	if isAgentFileTool(call.Name) {
		return s.executeAgentFileTool(r.Context(), call)
	}
	if agentToolBaseName(call.Name) == chatGroupRequestTool {
		// As the member, exactly as their own “@Flow 提需求” (chat_group_requests.go).
		if !s.agent.WriteTools {
			return nil, fmt.Errorf("Agent tool is not enabled: %s", call.Name)
		}
		return s.executeChatGroupRequest(r.Context(), workspaceKey(r), data.Viewer, call)
	}
	definitions, err := s.agentToolDefinitions()
	if err != nil {
		return nil, err
	}
	name := agentToolBaseName(call.Name)
	allowed := name == attachSessionFileTool && s.canOfferAgentDocumentAttachment(r.Context())
	for _, definition := range definitions {
		if definition.Name == name {
			allowed = true
			break
		}
	}
	if _, run := agentRunFrom(r.Context()); run && !allowed && name != attachSessionFileTool {
		// A worker run calls through /mcp, which offers the whole Flow MCP inventory (count_issues too).
		access := agentChangeToolAccess()[name]
		allowed = access == "read" || access == "write" && s.agent.WriteTools
	}
	if !allowed && agentToolGranted(r.Context(), call.Name) {
		// MCP-only tools a runner grants itself (loop runs: count_issues).
		allowed = true
	}
	if !allowed {
		return nil, fmt.Errorf("Agent tool is not enabled: %s", call.Name)
	}
	var args map[string]any
	if len(call.Arguments) > 0 {
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return nil, fmt.Errorf("invalid arguments for %s", call.Name)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	// "DEV-42 Fix login", "[DEV-42](…/issue/DEV-42)" and app URLs in id arguments become the reference they name.
	normalizeAgentToolArgs(call.Name, args)
	// The same argument check as /mcp (flow_tool_contract.go): a call the schema rejects is a tool error that names
	// the field and the shape it needs, and nothing runs.
	tool, ok := flowToolByName(name)
	if name == attachSessionFileTool {
		tool, ok = agentRunSessionToolDefinitions()[name]
	}
	if ok {
		if err := checkFlowToolArgs(tool, args); err != nil {
			return nil, err
		}
	}
	args["__flowBaseURL"] = agentLinkBaseURL(r)
	// History reads "Flow <did X> on behalf of <User>" for what the tool writes.
	withAgentAttribution(r, &data)
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	if invoker, ok := r.Context().Value(builtinInvokerContextKey{}).(domain.User); ok {
		actor.AuthorizationUserID = invoker.ID
	}
	ctx := context.WithValue(r.Context(), authUserContextKey{}, data.Viewer)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspaceKey(r))
	ctx = store.ContextWithActor(ctx, data.Viewer)
	ctx, finish := beginIndependentMetadataOutputReads(store.WithColdTool(ctx))
	defer finish()
	// The agent's writes are made on the server, not by the tab that asked (it applies nothing itself): their realtime
	// events go to that tab too. With the asking tab's client id it dropped them as its own echo, so the document a
	// reply had just created was missing from that tab and the reply's link to it opened an empty page.
	ctx = store.ContextWithRealtimeClient(ctx, "")
	result, err := s.callFlowTool(ctx, actor, call.Name, args)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("could not encode result for %s", call.Name)
	}
	if len(raw) > 128<<10 {
		raw, _ = json.Marshal(map[string]any{"truncated": true, "preview": string(raw[:128<<10])})
	}
	return raw, nil
}

// agentHistoryMessages is how many stored chat messages (user and assistant) a reply sees; agentHistoryToolReplies is
// how many of the latest replies keep their tool calls and results. Older replies reach the model as their text only
// ("Created DEV-12 …"), so a long chat remembers what was asked and done without replaying every tool result, and
// the model never loses the start of the conversation to a window counted in tool messages.
const (
	agentHistoryMessages    = 80
	agentHistoryToolReplies = 6
)

func agentProviderHistory(session domain.AgentSession, system string, issueTitle func(string) string) []agentProviderMessage {
	messages := []agentProviderMessage{{Role: "system", Content: system}}
	start := len(session.Messages)
	bytes := len(system)
	for start > 0 && len(session.Messages)-start < agentHistoryMessages {
		raw, _ := json.Marshal(session.Messages[start-1])
		if start < len(session.Messages) && bytes+len(raw) > 8<<20 {
			break
		}
		bytes += len(raw)
		start--
	}
	if issueTitle == nil {
		issueTitle = func(string) string { return "" }
	}
	// The index from which assistant replies keep their tool calls and results.
	toolsFrom, replies := len(session.Messages), 0
	for toolsFrom > start && replies < agentHistoryToolReplies {
		toolsFrom--
		if session.Messages[toolsFrom].Role == "assistant" {
			replies++
		}
	}
	for offset, message := range session.Messages[start:] {
		if message.Status == agentMessageStreaming {
			// A reply still being written (another run of this chat) is not part of the conversation yet.
			continue
		}
		content := message.Content
		if message.Role == "user" {
			// Chips reach the model as copyable references (DEV-42 ("Title")), never as glued chip text.
			content = agentModelUserText(withoutAgentUploads(content, message.Attachments), message.Mentions, issueTitle)
		}
		providerMessage := agentProviderMessage{Role: message.Role, Content: content}
		if message.Role == "user" {
			providerMessage.attachments = message.Attachments
		}
		if start+offset < toolsFrom {
			messages = append(messages, providerMessage)
			continue
		}
		for _, part := range message.Parts {
			if part.ToolCall != nil && part.Type != "change" && !strings.HasPrefix(part.ToolCall.ID, agentHostedToolPrefix) {
				providerMessage.ToolCalls = append(providerMessage.ToolCalls, *part.ToolCall)
			}
		}
		messages = append(messages, providerMessage)
		for _, part := range message.Parts {
			if part.ToolCall == nil || part.Type == "change" || len(part.ToolCall.Result) == 0 || strings.HasPrefix(part.ToolCall.ID, agentHostedToolPrefix) {
				continue
			}
			messages = append(messages, agentProviderMessage{Role: "tool", ToolResult: &agentProviderToolResult{CallID: part.ToolCall.ID, Content: string(part.ToolCall.Result), IsError: part.ToolCall.Status == "error"}})
		}
	}
	if len(messages) > 241 {
		start := len(messages) - 240
		for start < len(messages) && messages[start].ToolResult != nil {
			start++
		}
		messages = append(messages[:1], messages[start:]...)
	}
	// Calls without results (a stopped or failed reply, an unanswered question) get a "cancelled" result.
	return sanitizeAgentProviderMessages(messages)
}

// agentIssueTitles looks up loaded issues' titles by identifier, for agentModelUserText.
func agentIssueTitles(issues []domain.Issue) func(string) string {
	return func(identifier string) string {
		for _, issue := range issues {
			if strings.EqualFold(issue.Identifier, identifier) {
				return issue.Title
			}
		}
		return ""
	}
}

// Keep only changes that finished after the last saved snapshot of a replaced reply.
// A separate message keeps Undo and the stored call result without answering the edited prompt.
func keepLateAgentChanges(current *domain.AgentSession, snapshot, reply domain.AgentMessage) bool {
	card := domain.AgentMessage{ID: reply.ID + "_changes", Role: "assistant", CreatedAt: reply.CreatedAt}
	saved := make(map[string]bool)
	for _, part := range snapshot.Parts {
		if part.ToolCall != nil && part.ToolCall.Change != nil {
			saved[part.ID] = true
		}
	}
	for _, part := range reply.Parts {
		call := part.ToolCall
		if saved[part.ID] || call == nil || call.Status != "completed" || call.Error != "" || call.Change == nil {
			continue
		}
		part.Type = "change"
		card.Parts = append(card.Parts, part)
	}
	if len(card.Parts) == 0 || slices.ContainsFunc(current.Messages, func(m domain.AgentMessage) bool { return m.ID == card.ID }) {
		return false
	}
	// Leave the replacement answer last, even if it has already finished.
	at := len(current.Messages)
	for at > 0 && current.Messages[at-1].Role == "assistant" {
		at--
	}
	current.Messages = slices.Insert(current.Messages, at, card)
	if card.CreatedAt.After(current.UpdatedAt) {
		current.UpdatedAt = card.CreatedAt
	}
	return true
}

func (s *server) persistAgentCompletion(r *http.Request, session domain.AgentSession, message domain.AgentMessage) (domain.AgentSession, error) {
	var completed domain.AgentSession
	// The reply saved while it was written (status "streaming") is replaced by its final form.
	s.finishAgentLiveReply(message.ID)
	live, _ := s.agentLiveReplies.Load(message.ID)
	observeAgentWorkPhase(r.Context(), "reply_inputs_released")
	// A stopped run still saves what it produced.
	err := s.mutateAgentConversationFor(context.WithoutCancel(r.Context()), workspaceKey(r), session.UserID, session.ID, "agent.message_completed", nil, false, func(current *domain.AgentSession) (*domain.AgentActivity, error) {
		if index := slices.IndexFunc(current.Messages, func(item domain.AgentMessage) bool { return item.ID == message.ID }); index >= 0 {
			current.Messages[index] = message
		} else if stream, _ := live.(*agentLiveReply); stream != nil && stream.written != nil {
			changed := keepLateAgentChanges(current, *stream.written, message)
			completed = *current
			if changed {
				return nil, nil
			}
			return nil, store.ErrNoMutation
		} else {
			current.Messages = append(current.Messages, message)
		}
		// The activity says how the run ended (agent_reply_outcome.go), not only that the reply was saved.
		activity := agentReplyActivity(session.ID, message, nil)
		current.UpdatedAt = message.CreatedAt
		completed = *current
		return &activity, nil
	})
	return completed, err
}

// persistAgentFailure saves a reply that did not finish: failed (reasonCode names the cause), stopped by its owner,
// or interrupted (its run was canceled by something else, such as a chat platform's lease that ran out).
func (s *server) persistAgentFailure(r *http.Request, session domain.AgentSession, messageID, text string, parts []domain.AgentMessagePart, started time.Time, reasonCode string, cause error) (domain.AgentSession, error) {
	canceled := errors.Is(cause, context.Canceled)
	stopped := canceled && agentReplyStoppedByOwner(r.Context())
	// Tool calls that never finished get a result, so the next message in this chat is a valid conversation.
	settleInterruptedAgentParts(parts, canceled)
	for index := range parts {
		if parts[index].Status == "running" {
			parts[index].Status = "error"
		}
	}
	reason := cause.Error()
	outcome := domain.AgentReplyOutcome{Status: agentOutcomeFailed, Reason: firstNonEmpty(reasonCode, agentReasonRunFailed)}
	switch {
	case stopped:
		reason, outcome = "Generation stopped", domain.AgentReplyOutcome{Status: agentOutcomeCanceled, Reason: agentReasonUserStop}
	case canceled:
		reason, outcome = agentReplyInterrupted, domain.AgentReplyOutcome{Status: agentOutcomeInterrupted, Reason: agentReasonConnectionLost}
	}
	parts = append(parts, domain.AgentMessagePart{ID: messageID + "_error", Type: "error", Text: reason, Status: "error"})
	// Always save the failed reply (with its error) so the question never
	// looks like it's still waiting for an answer when the chat is reopened.
	completed, err := s.persistAgentCompletion(r, session, domain.AgentMessage{ID: messageID, Role: "assistant", Content: strings.TrimSpace(text), Parts: parts, DurationMS: time.Since(started).Milliseconds(), CreatedAt: time.Now().UTC(), Outcome: &outcome})
	if err == nil && !slices.ContainsFunc(completed.Messages, func(m domain.AgentMessage) bool { return m.ID == messageID }) {
		return completed, nil
	}
	return domain.AgentSession{}, cause
}

type leakedProgressStep struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// leakedProgressSteps peels report_progress payloads ({"title":…,"message":…}) off the start of a turn's text.
func leakedProgressSteps(text string) ([]leakedProgressStep, string) {
	rest := strings.TrimLeft(text, " \n\t")
	var steps []leakedProgressStep
	for strings.HasPrefix(rest, "{") {
		decoder := json.NewDecoder(strings.NewReader(rest))
		var raw map[string]json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			break
		}
		var step leakedProgressStep
		if _, ok := raw["title"]; !ok || len(raw) > 2 {
			break
		}
		if data, err := json.Marshal(raw); err != nil || json.Unmarshal(data, &step) != nil || strings.TrimSpace(step.Title) == "" {
			break
		}
		step.Title = strings.TrimRight(strings.TrimSpace(step.Title), ".…")
		step.Message = strings.TrimSpace(step.Message)
		steps = append(steps, step)
		rest = strings.TrimLeft(rest[decoder.InputOffset():], " \n\t")
	}
	if len(steps) == 0 {
		return nil, text
	}
	return steps, rest
}

// removeAgentPart drops parts[index] and keeps partIndex pointing at the right slots.
func removeAgentPart(parts []domain.AgentMessagePart, partIndex map[string]int, index int) []domain.AgentMessagePart {
	parts = append(parts[:index], parts[index+1:]...)
	for key, value := range partIndex {
		switch {
		case value == index:
			delete(partIndex, key)
		case value > index:
			partIndex[key] = value - 1
		}
	}
	return parts
}

// agentTurnHasProgressMessage reports whether the turn already narrated its plan through report_progress.
func agentTurnHasProgressMessage(calls []domain.AgentToolCall) bool {
	for _, call := range calls {
		if call.Name != agentProgressTool {
			continue
		}
		var progress struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(call.Arguments, &progress) == nil && strings.TrimSpace(progress.Message) != "" {
			return true
		}
	}
	return false
}

// agentWriteAccessNote tells the model why it cannot change data when the server runs without write tools,
// so it gives the user the real reason instead of a vague "not available here".
func (s *server) agentWriteAccessNote() string {
	if s.agent.WriteTools && s.agent.ToolsEnabled {
		return ""
	}
	return "\nWrite access: this Flow server has Agent write actions turned off, so you can only read. When asked to create, change, or delete anything, say that write actions are disabled for Flow Agent on this server (an admin enables them with FLOW_AGENT_WRITE_TOOLS=true), then offer the exact values you would use.\n"
}

type agentRun struct {
	cancel    context.CancelFunc
	messageID string
	workspace string
}

// stopAgentRun cancels the reply this process runs for the session, if any.
func (s *server) stopAgentRun(workspace, sessionID string, messageID ...string) bool {
	run, ok := s.agentRuns.Load(sessionID)
	if len(messageID) > 0 && messageID[0] != "" && (!ok || run.(*agentRun).messageID != messageID[0]) {
		run, ok = s.agentRuns.Load([2]string{sessionID, messageID[0]})
	}
	if !ok || run.(*agentRun).workspace != workspace {
		return false
	}
	run.(*agentRun).cancel()
	return true
}

// stopAgentSession ends the reply running for the viewer's chat, if any.
func (s *server) stopAgentSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	read, err := s.readAgentConversation(r, id, false)
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	defer read.Close()
	session := &read.Session
	to := r.URL.Query().Get("messageId")
	if s.stopAgentRun(workspaceKey(r), session.ID, to) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	session.Messages = filterOwned(session.Messages, func(m domain.AgentMessage) bool { return m.Status == agentMessageStreaming && (to == "" || m.ID == to) })
	if stopped, err := s.stopWorkerChat(r.Context(), *session, workspaceKey(r), false); err != nil {
		writeStoreFailure(w, store.PreWriteDatabaseError(err), "Could not read worker runs")
		return
	} else if stopped {
		// The reply runs on the agent worker (agent_worker_chat.go).
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if to != "" || len(session.Messages) > 0 {
		// The reply may be running on another server.
		s.forwardAgentAnswer(r, agentForwardedAnswer{Kind: "stop", ID: to, SessionID: session.ID, UserID: session.UserID})
	}
	w.WriteHeader(http.StatusNoContent)
}
