package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed flow_mcp_tools.json
var flowMCPToolInventory []byte

type flowMCPTool struct {
	Name        string          `json:"name"`
	Access      string          `json:"access"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	validator   *jsonschema.Resolved
	// scalars are the top-level arguments typed only integer, number or boolean (normalizeFlowToolArgs).
	scalars map[string]string
}

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string       `json:"jsonrpc"`
	ID      any          `json:"id"`
	Result  any          `json:"result,omitempty"`
	Error   *mcpRPCError `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpActor struct {
	WorkspaceKey        string
	User                domain.User
	APIKey              domain.APIKey
	AuthorizationUserID string
	// requester holds the person's role and teams for checks on stored records.
	requester *domain.Bootstrap
	// Public status of the key's teams before filtering out their parents.
	mentionPublicTeams map[string]bool
	// Run is set for an agent run token (agent_run_tokens.go): tool calls then act as the run's principal.
	Run *agentRunGrant
}

func (s *server) mcpHTTP(readonly bool) http.HandlerFunc {
	tools := flowToolContract()
	return func(w http.ResponseWriter, r *http.Request) {
		op := telemetry.BeginOperation(r.Context(), telemetry.MCPProtocol, "")
		status := &statusRecorder{ResponseWriter: w}
		call := &mcpCallWriter{ResponseWriter: status, category: "none"}
		w = call
		timing := telemetry.Begin(r.Context(), telemetry.Authentication)
		actor, authenticated := s.authenticateMCP(w, r)
		timing.End()
		var reported atomic.Bool
		defer func() {
			call.category = telemetry.MCPError(status.status, call.category)
			op.EndMCP(call.category)
			if authenticated && !reported.Load() && call.category != "none" && call.category != "invalid" && !slices.Contains([]int{401, 403, 429}, status.status) {
				requestLoggerFrom(r.Context()).WarnContext(r.Context(), "mcp request failed", "tool", logToolName(r.Context(), ""), "cause", call.category)
			}
		}()
		if !authenticated {
			return
		}
		if actor.Run == nil {
			defer func() {
				// The answer is out: the client may have gone.
				_ = s.store.RecordAPIKeyUse(context.WithoutCancel(r.Context()), actor.WorkspaceKey, actor.APIKey.ID, actor.APIKey.AuthorizationID)
			}()
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "MCP uses Streamable HTTP POST requests")
			return
		}
		var request mcpRPCRequest
		if unsupportedJSONEncoding(r) {
			writeMCPParseError(w)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, jsonRequestLimit())
		stripRequestJSONNUL(r)
		decoder := json.NewDecoder(r.Body)
		var envelope json.RawMessage
		err := decoder.Decode(&envelope)
		if err == nil {
			if err = decoder.Decode(new(json.RawMessage)); err == io.EOF {
				err = nil
			} else if err == nil {
				err = errAuthorizationJSON
			}
		}
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				requestDecodeError(w, err)
			} else {
				writeMCPParseError(w)
			}
			return
		}
		decoder = json.NewDecoder(bytes.NewReader(envelope))
		decoder.UseNumber()
		if err := decoder.Decode(&request); err != nil {
			s.writeMCPError(w, nil, -32600, "Invalid Request", nil)
			return
		}
		var params mcpToolParams
		if request.Method == "tools/call" {
			params.err = json.Unmarshal(request.Params, &params)
			if params.Arguments == nil {
				params.Arguments = map[string]any{}
			}
			r = r.WithContext(context.WithValue(r.Context(), mcpLogToolKey{}, logToolName(r.Context(), params.Name)))
			r = r.WithContext(context.WithValue(r.Context(), mcpReportedKey{}, &reported))
			op = telemetry.BeginOperation(r.Context(), telemetry.MCP, params.Name)
		}
		// Key authentication already checked live SQL. The handshake and
		// public tool list are static. Run tools and their lists use workspace data.
		static := actor.Run == nil && (request.Method == "initialize" || request.Method == "notifications/initialized" ||
			request.Method == "ping" || request.Method == "tools/list")
		if !static && !s.requireCurrentWorkspace(w, r, actor.WorkspaceKey) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("MCP-Protocol-Version", "2025-11-25")
		if request.JSONRPC != "2.0" || request.Method == "" || request.ID != nil && !validMCPRequestID(request.ID) {
			s.writeMCPError(w, nil, -32600, "Invalid Request", nil)
			return
		}
		if request.ID == nil {
			if strings.HasPrefix(request.Method, "notifications/") {
				w.WriteHeader(http.StatusAccepted)
			} else {
				s.writeMCPError(w, nil, -32600, "Request ID is required", nil)
			}
			return
		}
		if request.Method == "tools/call" {
			ctx, start := r.Context(), time.Now()
			var stage atomic.Value
			stage.Store(telemetry.MCPRun.String())
			r = r.WithContext(context.WithValue(ctx, mcpStageKey{}, &stage))
			done, stopped := make(chan struct{}), make(chan struct{})
			timer := time.AfterFunc(30*time.Second, func() {
				defer close(stopped)
				logger := requestLoggerFrom(ctx).With("tool", ctx.Value(mcpLogToolKey{}))
				logger.WarnContext(ctx, "mcp tool still running", "stage", stage.Load(), "elapsed_ms", time.Since(start).Milliseconds())
				var message, cause string
				select {
				case <-ctx.Done():
					message, cause = "mcp caller gone", requestErrorCode(ctx.Err())
				case <-done:
					message, cause = "mcp tool finished", call.category
				}
				if !reported.Swap(true) {
					logger.WarnContext(ctx, message, "stage", stage.Load(), "elapsed_ms", time.Since(start).Milliseconds(), "cause", cause)
				}
			})
			defer func() {
				if !timer.Stop() {
					close(done)
					<-stopped
				}
			}()
		}
		if actor.Run != nil && (request.Method == "tools/list" || request.Method == "tools/call") {
			if info, loop := workerLoopInfo(actor.Run.run); loop {
				// A loop run on the agent worker: the loop's tools, through its gates (agent_worker_loop.go).
				s.serveMCPLoopRun(w, r, request, params, actor.Run, info)
				return
			}
		}
		switch request.Method {
		case "initialize":
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if len(request.Params) > 0 && json.Unmarshal(request.Params, &params) != nil {
				s.writeMCPError(w, request.ID, -32602, "Invalid initialize parameters", nil)
				return
			}
			protocol := "2025-11-25"
			if slices.Contains([]string{"2025-03-26", "2025-06-18", "2025-11-25"}, params.ProtocolVersion) {
				protocol = params.ProtocolVersion
			}
			w.Header().Set("MCP-Protocol-Version", protocol)
			if actor.Run == nil {
				w.Header().Set(mcpSessionHeader, rand.Text())
			}
			writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]string{"name": "Flow", "version": version}, "instructions": "Manage Flow issues, projects, initiatives, cycles, documents, customers, releases, reviews, teams, views, loops, and comments."}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "ping":
			writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{}})
		case "tools/list":
			listed := make([]map[string]any, 0, len(tools))
			for _, tool := range tools {
				if readonly && tool.Access == "write" || actor.Run != nil && !actor.Run.allows(s, tool, readonly) {
					continue
				}
				listed = append(listed, map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": json.RawMessage(tool.InputSchema), "annotations": map[string]any{"readOnlyHint": tool.Access == "read", "destructiveHint": strings.HasPrefix(tool.Name, "delete_") || tool.Name == "merge_diff"}})
			}
			if actor.Run != nil {
				// A run token is also offered its acting user's connector tools (agent_runtime_connectors.go).
				listed = append(listed, s.agentRunListedConnectors(r, actor.Run, readonly)...)
				// And the tools its session gives it (agent_runtime_session_tools.go).
				for _, tool := range s.agentRunSessionTools(r.Context(), actor.Run.run) {
					if actor.Run.allows(s, tool, readonly) {
						entry := map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": json.RawMessage(tool.InputSchema), "annotations": map[string]any{"readOnlyHint": tool.Access == "read", "destructiveHint": false}}
						if agentRunSessionToolNeedsApproval(tool.Name) {
							// The worker holds every call for the person's approval and sends it approved.
							entry["_meta"] = map[string]any{agentRunApprovalMeta: connectorToolApprovalAlways}
						}
						listed = append(listed, entry)
					}
				}
			}
			writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{"tools": listed}})
		case "tools/call":
			if !s.validMCPParams(w, r, request.ID, params) {
				return
			}
			if actor.Run != nil && strings.HasPrefix(params.Name, "external_") {
				s.callMCPRunConnector(w, r, request.ID, actor.Run, params.Name, params.Arguments, params.Meta, readonly)
				return
			}
			if actor.Run != nil {
				if tool, ok := s.agentRunSessionTool(r.Context(), actor.Run.run, params.Name); ok {
					if tool.Name == loopQuestionTool {
						// A question to the person, not a tool call: outside the reply's tool budget, as in-process.
						if err := checkFlowToolArgs(tool, params.Arguments); err != nil {
							noteMCPError(w, "invalid")
							s.writeMCPToolResult(w, r, request.ID, nil, err)
							return
						}
						s.callMCPRunLoopQuestion(w, r, request.ID, actor.Run, params.Arguments)
						return
					}
					if agentRunSessionToolNeedsApproval(tool.Name) && params.Meta[agentRunApprovedMeta] != true {
						noteMCPError(w, "denied")
						err := fmt.Errorf("%s waits for the user's approval; it was not run", tool.Name)
						s.recordAgentRunFlowWrite(r.Context(), actor.Run.run, tool.Name, nil, nil, agentWriteNotRun, err.Error())
						s.writeMCPToolResult(w, r, request.ID, nil, err)
						return
					}
					s.callMCPRunTool(w, r, request.ID, actor.Run, tool, params.Arguments, readonly)
					return
				}
				if _, known := agentRunSessionToolDefinitions()[params.Name]; known {
					noteMCPError(w, "denied")
					// A session tool the run no longer has (the files are gone, web access was turned off).
					s.writeMCPToolResult(w, r, request.ID, nil, fmt.Errorf("%s is not available to this agent run", params.Name))
					return
				}
			}
			index := slices.IndexFunc(tools, func(tool flowMCPTool) bool { return tool.Name == params.Name })
			if index < 0 {
				s.writeMCPError(w, request.ID, -32602, "Unknown tool", map[string]string{"name": params.Name})
				return
			}
			tool := tools[index]
			if actor.Run != nil {
				s.callMCPRunTool(w, r, request.ID, actor.Run, tool, params.Arguments, readonly)
				return
			}
			if !mcpToolAllowed(tool, actor.APIKey, readonly, params.Arguments) {
				noteMCPError(w, "denied")
				s.writeMCPToolResult(w, r, request.ID, nil, fmt.Errorf("write scope is required"))
				return
			}
			if err := checkFlowToolArgs(tool, params.Arguments); err != nil {
				noteMCPError(w, "invalid")
				s.writeMCPToolResult(w, r, request.ID, nil, err)
				return
			}
			ctx := context.WithValue(r.Context(), authUserContextKey{}, actor.User)
			ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: actor.User.ID, apiKey: &actor.APIKey})
			ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, actor.WorkspaceKey)
			ctx = store.ContextWithActor(ctx, actor.User)
			s.callMCPPublicTool(w, r, request.ID, ctx, actor, tool, params.Arguments)
		default:
			s.writeMCPError(w, request.ID, -32601, "Method not found", nil)
		}
	}
}

func validMCPRequestID(id any) bool {
	switch value := id.(type) {
	case string:
		return true
	case json.Number:
		number, err := strconv.ParseFloat(string(value), 64)
		return err == nil && !math.IsInf(number, 0) && math.Trunc(number) == number
	default:
		return false
	}
}

func publicMCPToolContext(ctx context.Context, grant *agentRunGrant, tool flowMCPTool) (context.Context, context.CancelFunc) {
	if grant == nil {
		ctx = context.WithValue(ctx, publicToolSlotKey{}, true)
		if tool.Access == "read" && slices.Contains([]string{
			"get_agent_skill", "get_customer", "get_diff", "get_diff_threads", "get_initiative", "get_issue", "get_issue_status", "get_project",
			"get_status_updates", "get_team", "get_user", "get_workspace", "list_agent_skills", "list_comment_actions", "list_comments", "list_customers",
			"list_cycles", "list_diffs", "list_initiative_labels", "list_initiatives", "list_issue_history", "list_issue_labels", "list_issue_statuses", "list_issues",
			"list_milestones", "list_notifications", "list_project_activity", "list_project_labels", "list_projects", "list_release_notes", "list_release_pipelines", "list_releases",
			"list_teams", "list_templates", "list_users", "list_views", "search_issues",
		}, tool.Name) {
			return context.WithTimeoutCause(ctx, time.Minute, errPublicReadTimeout)
		}
	}
	return ctx, func() {}
}

func mcpToolAllowed(tool flowMCPTool, key domain.APIKey, readonly bool, args map[string]any) bool {
	if key.Actor == "app" {
		if key.ID != "" && key.SecretHash != "" && tool.Name == "save_status_update" && stringArg(args, "type") == "initiative" && !apiKeyHasScope(key, "initiative:write") {
			return false
		}
		if strings.Contains(tool.Name, "release") {
			if tool.Access == "read" {
				return apiKeyHasScope(key, "release:read")
			}
			if readonly || tool.Name != "save_release" {
				return false
			}
			if stringArg(args, "id") == "" {
				return apiKeyHasScope(key, "release:create")
			}
			if !apiKeyHasScope(key, "releaseStage:update") {
				return false
			}
			for field := range args {
				if field != "id" && field != "stage" && field != "idempotencyKey" {
					return false
				}
			}
			return stringArg(args, "stage") != ""
		}
		for _, group := range []string{"customer", "initiative", "release"} {
			if strings.Contains(tool.Name, group) {
				permission := group + ":read"
				writePermission := group + ":write"
				if group == "release" {
					writePermission = "release:create"
				}
				if tool.Access != "read" {
					return !readonly && apiKeyHasScope(key, writePermission)
				}
				return apiKeyHasScope(key, permission) || apiKeyHasScope(key, writePermission)
			}
		}
	}
	if tool.Access == "read" {
		return mcpAPIKeyHasScope(key, "read")
	}
	if readonly {
		return false
	}
	name := strings.ToLower(tool.Name)
	if strings.Contains(name, "save_issue") {
		if !mcpAPIKeyHasScope(key, "create_issues") {
			return false
		}
		// Creating/updating an issue is a narrower capability than mutating
		// links, relations, estimates, or release associations. Those
		// secondary resources require the broad write scope.
		return !mcpIssueNeedsWriteScope(args) || mcpAPIKeyHasScope(key, "write")
	}
	if strings.Contains(name, "save_comment") {
		if mcpCommentNeedsWriteScope(args) {
			return mcpAPIKeyHasScope(key, "write")
		}
		return mcpAPIKeyHasScope(key, "create_comments")
	}
	return mcpAPIKeyHasScope(key, "write")
}

func mcpIssueNeedsWriteScope(args map[string]any) bool {
	for _, name := range []string{"links", "blockedBy", "blocks", "relatedTo", "removeBlockedBy", "removeBlocks", "removeRelatedTo", "duplicateOf", "estimate", "addReleases", "removeReleases", "setReleases"} {
		if mcpArgumentHasValue(args, name) {
			return true
		}
	}
	return false
}

func mcpIssueChangesReleases(args map[string]any) bool {
	_, replace := args["setReleases"]
	return replace || mcpArgumentHasValue(args, "addReleases") || mcpArgumentHasValue(args, "removeReleases")
}

func mcpCommentNeedsWriteScope(args map[string]any) bool {
	// Updating/replying to an existing comment can target any resource, so
	// keep those operations behind the broad write permission.
	if mcpArgumentHasValue(args, "id") || mcpArgumentHasValue(args, "parentId") {
		return true
	}
	for _, name := range []string{"projectId", "initiativeId", "documentId", "milestoneId", "statusUpdateId", "statusUpdateType"} {
		if mcpArgumentHasValue(args, name) {
			return true
		}
	}
	return false
}

func mcpArgumentHasValue(args map[string]any, name string) bool {
	value, ok := args[name]
	if !ok || value == nil {
		return false
	}
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value) != ""
	case []any:
		return name == "setReleases" || len(value) > 0
	case []string:
		return name == "setReleases" || len(value) > 0
	default:
		return true
	}
}

func mcpAPIKeyHasScope(key domain.APIKey, required string) bool {
	// A nil scope is the full-access representation used by personal keys.
	if key.Scopes == nil {
		return true
	}
	if apiKeyHasScope(key, required) {
		return true
	}
	if required == "read" {
		return apiKeyHasScope(key, "write")
	}
	if required == "create_issues" || required == "create_comments" {
		return apiKeyHasScope(key, "write")
	}
	return false
}

func (s *server) authenticateMCP(w http.ResponseWriter, r *http.Request) (mcpActor, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(header), "bearer ") {
		s.mcpUnauthorized(w, r, "Bearer token is required")
		return mcpActor{}, false
	}
	if token := strings.TrimSpace(header[len("Bearer "):]); strings.HasPrefix(token, agentRunTokenPrefix) {
		grant, err := s.authenticateAgentRunToken(r.Context(), token)
		if err != nil {
			if writeOAuthStoreUnavailable(w, err) {
				return mcpActor{}, false
			}
			if s.limitInvalidRunToken(w, r) {
				s.mcpUnauthorized(w, r, "Run token is invalid, expired, or its run has ended")
			}
			return mcpActor{}, false
		}
		if attempt := r.Header.Get("Flow-Run-Attempt"); attempt != "" && attempt != strconv.Itoa(grant.run.Attempts) {
			writeError(w, http.StatusConflict, "This worker does not hold the run")
			return mcpActor{}, false
		}
		if !s.limitAgentRun(w, r, grant.run) {
			return mcpActor{}, false
		}
		if call, ok := strings.CutPrefix(r.Header.Get("Idempotency-Key"), grant.run.ID+":"); ok && strings.HasPrefix(grant.run.IdempotencyKey, store.AgentChatResumePrefix) {
			if info, chat := workerChatInfo(grant.run); chat && info.Resume != nil {
				r.Header.Set("Idempotency-Key", strings.TrimPrefix(info.MessageID, "agent_message_")+":"+call)
			}
		}
		return mcpActor{WorkspaceKey: grant.run.WorkspaceKey, Run: grant}, true
	}
	authentication, err := s.store.AuthenticateAPIKeyRecord(r.Context(), "", secretHash(strings.TrimSpace(header[len("Bearer "):])), applicationApproved)
	if writeOAuthStoreUnavailable(w, err) {
		return mcpActor{}, false
	}
	if err != nil && !errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, sql.ErrNoRows) {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not check access token")
		return mcpActor{}, false
	}
	key := authentication.Key
	if err != nil || key.Scopes != nil && !slices.ContainsFunc(key.Scopes, func(scope string) bool {
		return slices.Contains([]string{"read", "write", "admin", "create_issues", "create_comments"}, canonicalAPIKeyScope(scope))
	}) {
		// A rejected token spends its address's unauthenticated budget.
		if s.limitInvalidRunToken(w, r) {
			s.mcpUnauthorized(w, r, "Token is invalid, expired, or lacks read access")
		}
		return mcpActor{}, false
	}
	if !s.limitVerifiedKey(w, r, key, authentication.User.ID) {
		return mcpActor{}, false
	}
	user := authentication.User
	if key.OAuthClientID != "" && key.Actor != "app" {
		// MCP clients authorized as the user: "<User> via <client>".
		name, icon := s.oauthClientDisplay(r, key.OAuthClientID)
		user.Via = &domain.ActorBot{ID: key.OAuthClientID, Type: domain.ActorBotTypeOAuthApplication, Name: name, AvatarURL: icon}
	}
	return mcpActor{WorkspaceKey: authentication.Workspace.URLKey, User: user, APIKey: key}, true
}

func (s *server) mcpUnauthorized(w http.ResponseWriter, r *http.Request, message string) {
	metadata := externalBaseURL(r) + "/.well-known/oauth-protected-resource/mcp"
	if strings.HasSuffix(r.URL.Path, "/readonly") {
		metadata += "/readonly"
	}
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+metadata+`"`)
	writeOAuthError(w, http.StatusUnauthorized, "invalid_token", message)
}

// mcpInvalidArguments is the tool error for arguments that fail the tool's input schema. MCP treats input
// validation as a tool execution error (isError), not a JSON-RPC protocol error: the reason reaches the model as the
// result text, so it can correct the call. Malformed JSON-RPC requests and unknown tools stay protocol errors.
func mcpInvalidArguments(tool flowMCPTool, args map[string]any, err error) error {
	hint := ""
	if mcpPatchNotAList(args) {
		hint = " " + mcpPatchShapeHint + "."
	}
	return fmt.Errorf("Invalid arguments for %s: %s.%s Check the tool's input schema and call it again with corrected arguments.", tool.Name, strings.TrimSuffix(err.Error(), "."), hint)
}

// mcpPatchShapeHint names the shape of the patch argument of the save tools
// (save_issue, save_project, save_initiative, save_document): a list of edits.
// The usual mistake is one edit passed as an object.
const mcpPatchShapeHint = `patch is a list of edits, for example [{"op":"append","text":"..."}]`

// mcpPatchNotAList reports a patch argument that is not a list of edits.
func mcpPatchNotAList(args map[string]any) bool {
	patch, present := args["patch"]
	if !present || patch == nil {
		return false
	}
	_, list := patch.([]any)
	return !list
}

type mcpToolParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	Meta      map[string]any `json:"_meta"`
	err       error
}

func (s *server) validMCPParams(w http.ResponseWriter, r *http.Request, id any, params mcpToolParams) bool {
	if params.err == nil {
		return true
	}
	var argumentErr *json.UnmarshalTypeError
	if errors.As(params.err, &argumentErr) && argumentErr.Field == "arguments" {
		noteMCPError(w, "invalid")
		s.writeMCPToolResult(w, r, id, nil, fmt.Errorf("Invalid tool arguments: expected a complete JSON object. Send the call again with valid JSON arguments"))
	} else {
		s.writeMCPError(w, id, -32602, "Invalid params", nil)
	}
	return false
}

// Tool failures and RPC errors both use HTTP 200. Track the outcome at
// the response sites without capturing the response bytes.
type mcpCallWriter struct {
	http.ResponseWriter
	category string
}

func enterMCPStage(ctx context.Context, stage string) {
	if current, ok := ctx.Value(mcpStageKey{}).(*atomic.Value); ok {
		current.Store(stage)
	}
}

func (w *mcpCallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func noteMCPError(w http.ResponseWriter, category string) {
	if call, ok := w.(*mcpCallWriter); ok {
		call.category = category
	}
}

func noteMCPResult(w http.ResponseWriter, body map[string]any, err error) {
	call, ok := w.(*mcpCallWriter)
	if !ok || call.category != "none" || err == nil && body["isError"] != true {
		return
	}
	var busy *toolBusyError
	var internal *toolInternalError
	switch {
	case err == errPublicReadTimeout:
		call.category = "timeout"
	case errors.Is(err, context.DeadlineExceeded):
		call.category = "deadline"
	case errors.Is(err, context.Canceled):
		call.category = "canceled"
	case errors.As(err, &busy), errors.Is(err, errToolSlotBusy):
		call.category = "busy"
	case err == nil, errors.As(err, &internal):
		call.category = "internal"
	default:
		call.category = "tool"
	}
}

func (s *server) writeMCPError(w http.ResponseWriter, id any, code int, message string, data any) {
	if code == -32603 {
		noteMCPError(w, "internal")
	} else {
		noteMCPError(w, "invalid")
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: code, Message: message, Data: data}})
}

func writeMCPParseError(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, mcpRPCResponse{JSONRPC: "2.0", Error: &mcpRPCError{Code: -32700, Message: "Parse error"}})
}

// toolInternalError replaces a database or driver error in a tool result: the
// client gets a generic sentence with its request ID.
type toolInternalError struct {
	requestID string
	read      bool
}

func (e *toolInternalError) Error() string {
	if e.read {
		return fmt.Sprintf("Flow could not read this data because of an internal server error (request id %s). Try again later.", e.requestID)
	}
	return fmt.Sprintf("The change could not be saved because of an internal server error (request id %s). Try again later.", e.requestID)
}

type toolBusyError struct {
	afterCommit bool
	message     string
	cause       error
}

func (e *toolBusyError) Error() string {
	return firstNonEmpty(e.message, "The workspace is busy, retry in a moment")
}
func (e *toolBusyError) Unwrap() error { return e.cause }

// publicToolError is the error a tool call reports to an MCP client or an
// agent model. Tool errors are written for the caller ("issue not found",
// "title is required"), except database, driver and object-storage errors
// (isInternalError) and 500s from REST handlers run in process. Those
// errors are logged with a safe cause code and a server-generated ID.
func publicToolError(ctx context.Context, tool string, err error) error {
	var busy *toolBusyError
	if err == nil {
		return nil
	}
	// A caller may sanitize the result again outside the tool's context.
	if errors.As(err, &busy) && busy.afterCommit {
		return err
	}
	access := agentChangeToolAccess()[agentToolBaseName(tool)]
	var handlerErr *internalHandlerError
	if access == "write" && (store.MayHaveCommitted(err) ||
		store.WriteMayHaveCommitted(ctx) && (busy != nil || refusedWrite(err) || isInternalError(err) ||
			errors.As(err, &handlerErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, store.ErrResourceAccessChanged))) {
		return &toolBusyError{cause: err, afterCommit: true, message: unconfirmedChangeMessage}
	}
	if access == "write" && databaseUnavailable(err) {
		return &toolBusyError{cause: err, message: databaseUnavailableMessage}
	}
	if access == "write" && refusedWrite(err) {
		message := writeLockBusyMessage
		if errors.Is(err, store.ErrMetadataWorkBudget) && !store.MetadataWorkContended(err) {
			message = metadataWorkRefusedMessage
		}
		return &toolBusyError{cause: err, message: message}
	}
	if busy != nil {
		return err
	}
	var projection workspaceProjectionError
	read := errors.As(err, &projection) || access == "read"
	if read && (storeReadRetryAfter(err) > 0 || store.InteractiveWrite(ctx) && isRetryableBusy(err)) {
		return &toolBusyError{cause: err}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	if !isInternalError(err) && !errors.As(err, &handlerErr) {
		return err
	}
	logger := requestLoggerFrom(ctx)
	requestID := requestIDFrom(ctx)
	if requestID == "" {
		id := newRequestID()
		logger = logger.With("request_id", id)
		requestID = id
	}
	if loop, _ := ctx.Value(loopRunRequestKey{}).(bool); loop {
		logger.ErrorContext(ctx, "loop tool internal error", "tool", logToolName(ctx, tool), "cause", requestErrorCode(err))
	} else {
		logger.ErrorContext(ctx, "flow tool internal error", "tool", logToolName(ctx, tool), "cause", requestErrorCode(err))
	}
	tool = strings.TrimPrefix(tool, "mcp__flow.")
	return &toolInternalError{requestID: requestID, read: agentChangeToolAccess()[tool] == "read"}
}

func (s *server) writeMCPToolResult(w http.ResponseWriter, r *http.Request, id any, result any, err error) {
	err = publicToolError(r.Context(), "", err)
	body, ok := mcpToolCallResult(result, err, nil)
	noteMCPResult(w, body, err)
	if !ok {
		s.writeMCPError(w, id, -32603, "Internal error", nil)
		return
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: body})
}

// mcpToolCallResult is a tools/call result: the tool's JSON as text content and as structuredContent. The MCP spec
// requires structuredContent to be an object, and strict clients (Claude Code, the OpenAI Agents SDK) reject
// anything else, so a list result such as list_cycles' becomes {items: […]} and another non-object value
// {value: …}; the text content keeps the tool's own JSON. extra adds fields to structuredContent. ok is false when
// the result cannot be encoded.
func mcpToolCallResult(result any, err error, extra map[string]any) (map[string]any, bool) {
	if err != nil {
		message := err.Error()
		var busy *toolBusyError
		if store.MayHaveCommitted(err) || errors.As(err, &busy) && busy.afterCommit {
			message = unconfirmedChangeMessage
		} else if errors.Is(err, store.ErrResourceAccessChanged) {
			message = "Workspace data changed during the read. Try again in a moment."
		}
		return map[string]any{"content": []map[string]string{{"type": "text", "text": message}}, "isError": true}, true
	}
	raw, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return map[string]any{"content": []map[string]string{{"type": "text", "text": "The tool returned an invalid result. Try the call again."}}, "isError": true}, true
	}
	body := map[string]any{"content": []map[string]string{{"type": "text", "text": string(raw)}}, "isError": false}
	if structured := mcpStructuredContent(raw, extra); structured != nil {
		body["structuredContent"] = structured
	}
	return body, true
}

func mcpStructuredContent(raw json.RawMessage, extra map[string]any) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if len(extra) == 0 {
			return nil
		}
		return extra
	}
	if trimmed[0] != '{' {
		key := "value"
		if trimmed[0] == '[' {
			key = "items"
		}
		wrapped := map[string]any{key: raw}
		maps.Copy(wrapped, extra)
		return wrapped
	}
	if len(extra) == 0 {
		return raw
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil {
		return raw
	}
	maps.Copy(object, extra)
	return object
}

// callMCPRunTool answers tools/call for an agent run token. An Idempotency-Key header (the worker sends
// "<runId>:<toolUseId>") makes a retried write return the first result instead of writing twice.
func (s *server) callMCPRunTool(w http.ResponseWriter, r *http.Request, id any, grant *agentRunGrant, tool flowMCPTool, args map[string]any, readonly bool) {
	r = r.WithContext(store.WithToolWriteOutcome(r.Context()))
	if !grant.allows(s, tool, readonly) {
		noteMCPError(w, "denied")
		err := fmt.Errorf("%s is not available to this agent run", tool.Name)
		s.recordAgentRunFlowWrite(r.Context(), grant.run, tool.Name, nil, nil, agentWriteNotRun, err.Error())
		s.writeMCPToolResult(w, r, id, nil, err)
		return
	}
	if err := checkFlowToolArgs(tool, args); err != nil {
		noteMCPError(w, "invalid")
		s.writeMCPToolResult(w, r, id, nil, err)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) > createKeyLimit {
		s.writeMCPError(w, id, -32602, "Idempotency-Key is too long", nil)
		return
	}
	if slices.Contains(mcpCreateTools, tool.Name) {
		key = firstNonEmpty(key, stringArg(args, "idempotencyKey"))
		delete(args, "idempotencyKey")
	}
	keyed := key != "" && tool.Access == "write"
	if keyed {
		enterMCPStage(r.Context(), "mcp.claim")
		if !s.claimMCPRunCall(w, r, id, grant.run, "mcp:"+key) {
			return
		}
		enterMCPStage(r.Context(), telemetry.MCPRun.String())
		// The ledger groups this call's entries under the same key.
		r = r.WithContext(withAgentRunCallKey(r.Context(), key))
	}
	var result any
	var changes []agentRunChangeRef
	var err error
	// A chat reply's tool budget (agent_worker_chat.go): a call over it, or a repeat of a failed one, is not run.
	if content, run := s.workerChatToolBefore(r.Context(), grant.run, tool.Name, args); !run {
		s.recordAgentRunFlowWrite(r.Context(), grant.run, tool.Name, nil, nil, agentWriteNotRun, content)
		err = errors.New(content)
	} else {
		started := time.Now()
		result, changes, err = s.callAgentRunTool(r, grant, tool.Name, args)
		if mcpProjectReadTool(tool.Name) && errors.Is(err, store.ErrResourceAccessChanged) || retryIssueProject(tool.Name, args, err) {
			_, token, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
			current, authErr := s.authenticateAgentRunToken(r.Context(), strings.TrimSpace(token))
			if authErr != nil || current.run.ID != grant.run.ID || current.run.Attempts != grant.run.Attempts || !current.allows(s, tool, readonly) {
				err = toolAccessError(authErr, errors.New("the run's user or application no longer has access"))
			} else {
				result, changes, err = s.callAgentRunTool(r, current, tool.Name, args)
			}
		}
		if err != nil {
			if reported, ok := r.Context().Value(mcpReportedKey{}).(*atomic.Bool); ok && !reported.Load() && requestErrorCode(err) == "access_changed" {
				logToolFailure(r.Context(), tool.Name, started, err)
			}
			s.workerChatToolAfter(r.Context(), grant.run, tool.Name, args, publicToolError(r.Context(), tool.Name, err).Error(), true)
		} else {
			s.workerChatToolAfter(r.Context(), grant.run, tool.Name, args, "", false)
		}
	}
	var extra map[string]any
	switch {
	case len(changes) == 1:
		extra = map[string]any{"change": changes[0]}
	case len(changes) > 1:
		extra = map[string]any{"changes": changes}
	}
	err = publicToolError(r.Context(), tool.Name, err)
	body, ok := mcpToolCallResult(result, err, extra)
	noteMCPResult(w, body, err)
	if !ok {
		s.writeMCPError(w, id, -32603, "Internal error", nil)
		return
	}
	if keyed {
		enterMCPStage(r.Context(), "mcp.receipt")
		// A disconnected caller can replay this result. If storage fails,
		// the durable claim still prevents running an ambiguous write twice.
		if raw, marshalErr := json.Marshal(body); marshalErr == nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			defer cancel()
			if err := s.store.ReplaceAgentRunKey(ctx, grant.run, "mcp:"+key, raw); err != nil {
				requestLoggerFrom(ctx).WarnContext(ctx, "agent run tool receipt could not be saved", "run_id", grant.run.ID, "tool", logToolName(ctx, tool.Name), "cause", requestErrorCode(err))
			}
		}
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: body})
}

// claimMCPRunCall writes a replay or a tool error when this request cannot run
// the tool. The insert arbitrates among API servers using the same database.
func (s *server) claimMCPRunCall(w http.ResponseWriter, r *http.Request, id any, run store.AgentRun, key string) bool {
	ctx := r.Context()
	cached, found, err := s.store.AgentRunKey(ctx, run.ID, key)
	if err == nil && !found {
		var claimed bool
		claimed, err = s.store.ClaimAgentRunKey(ctx, run, key)
		if err == nil && claimed {
			return true
		}
		if err == nil {
			cached, _, err = s.store.AgentRunKey(ctx, run.ID, key)
		}
	}
	if err != nil {
		s.writeMCPToolResult(w, r, id, nil, errors.New("Could not check the saved tool result. Retry with the same idempotency key."))
	} else if len(cached) == 0 {
		s.writeMCPToolResult(w, r, id, nil, errors.New("This call is running or its outcome could not be saved. Check the resource before starting another write."))
	} else {
		// A saved run result can also be a tool failure.
		if _, tracked := w.(*mcpCallWriter); tracked {
			var replay struct {
				IsError bool `json:"isError"`
			}
			if json.Unmarshal(cached, &replay) == nil && replay.IsError {
				noteMCPError(w, "tool")
			}
		}
		writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: json.RawMessage(cached)})
	}
	return false
}
