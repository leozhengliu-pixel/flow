package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const createKeyLimit = 160
const maxCreateResponseBytes = 32 << 20

const createPendingMessage = "This create is still running or its result is unavailable. Retry with the same idempotency key."

var createHTTPPatterns = func() map[string]bool {
	patterns := make(map[string]bool, len(publicapi.CreateRoutes))
	for _, path := range publicapi.CreateRoutes {
		patterns["POST "+path] = true
	}
	return patterns
}()

func createReceiptKey(parts ...any) string {
	// Keep arbitrary caller keys out of storage and retain JSON-RPC ID types.
	raw, _ := json.Marshal(parts)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func receiptCredentialScope(key domain.APIKey) string {
	return firstNonEmpty(key.AuthorizationID, key.ID)
}

func receiptCredentialPolicy(key domain.APIKey) string {
	scopes, teams := slices.Clone(key.Scopes), slices.Clone(key.TeamIDs)
	slices.Sort(scopes)
	slices.Sort(teams)
	return createReceiptKey(key.Actor, scopes, key.TeamRestriction, teams)
}

func replayAccess(allowed bool) error {
	if !allowed {
		return store.ErrAuthForbidden
	}
	return nil
}

// A replay has a saved result. A temporary lookup failure must leave it intact.
func replayLookupUnavailable(err error) bool {
	return storeReadRetryAfter(err) > 0 || store.IsDatabaseError(err) || store.MayHaveCommitted(err)
}

func (s *server) checkReplayDocument(ctx context.Context, workspace, userID, ref string, key *domain.APIKey) error {
	if s.authDisabled && key == nil {
		return nil
	}
	read, err := s.store.BeginDocumentRead(ctx, workspace, userID, key, store.DocumentReadRequest{
		Ref: ref, AuthorizationOnly: true, PointPolicy: true, ProjectionFallback: true,
	})
	if err != nil {
		return err
	}
	defer read.Close()
	document, err := documentByID(&read.Data, ref)
	r := (&http.Request{}).WithContext(ctx)
	if err != nil {
		return err
	}
	if store.DocumentRole(read.Data, *document, key) == "none" || apiKeyDocumentOutsideScope(r, read.Data, *document) {
		return store.ErrAuthForbidden
	}
	if s.store.BoundedMetadataEnabled() {
		return read.ValidateAuthority(ctx)
	}
	return nil
}

func (s *server) checkReplayCreateTarget(ctx context.Context, workspace, userID string, key *domain.APIKey, kind, ref string) error {
	if ref == "" || s.authDisabled && key == nil {
		return nil
	}
	switch kind {
	case "documents":
		return s.checkReplayDocument(ctx, workspace, userID, ref, key)
	case "issues", "issue-records":
		actor := mcpActor{WorkspaceKey: workspace, User: domain.User{ID: userID}}
		if key != nil {
			actor.APIKey = *key
		}
		query, err := s.mcpIssueQuery(ctx, actor)
		if err != nil {
			return err
		}
		_, err = s.store.AuthorizedIssueRecordID(ctx, query, ref)
		return err
	case "projects", "initiatives":
		access, err := s.store.ResolveAccess(ctx, workspace, userID, key)
		if err != nil {
			return err
		}
		read, err := s.store.BeginResourceRead(ctx, access, kind, ref)
		if err != nil {
			return err
		}
		defer read.Close()
		return replayAccess(read.Allowed && (len(read.Data.Projects) > 0 || len(read.Data.Initiatives) > 0))
	}
	return nil // The current HTTP or MCP ingress policy still applies.
}

func (s *server) checkReplayLoop(r *http.Request, ref string) error {
	data, err := s.loopViewerData(r)
	if err != nil {
		return err
	}
	index := domain.LoopIndexBySlugRef(data.Loops, ref)
	return replayAccess(index >= 0 && s.loopReadable(&data, data.Loops[index]))
}

func (s *server) checkReplayCodingSession(r *http.Request, workspace, id string) error {
	if s.coding == nil || s.coding.service == nil || id == "" {
		return store.ErrAuthForbidden
	}
	session, err := s.coding.service.Get(r.Context(), workspace, id)
	if err != nil {
		return err
	}
	return s.lookupCodingSessionAnchor(r, session, false)
}

func (s *server) checkReplayCodingEnvironment(r *http.Request, workspace, id string) error {
	data, ok := s.store.WorkspaceSettingsMetadata(workspace)
	if !ok || !workspaceFeatureEnabled(data.WorkspaceSettings, "coding-sessions") {
		return store.ErrAuthForbidden
	}
	user := authUser(r)
	role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, user.ID)
	if err != nil {
		return err
	}
	if status != "active" || role == "" || role == "guest" {
		return store.ErrAuthForbidden
	}
	environment, err := s.store.CodingEnvironment(r.Context(), workspace, id)
	access := codingEnvironmentRequest{user: user, admin: workspaceAdminRole(role)}
	if err != nil {
		return err
	}
	return replayAccess(access.canManage(environment))
}

func receiptEntityID(body []byte) string {
	var entity struct{ ID string }
	_ = json.Unmarshal(body, &entity)
	return entity.ID
}

func (s *server) finishCreateReceipt(ctx context.Context, key string, claim int64, body []byte) {
	defer telemetry.Begin(ctx, telemetry.CreateReceiptFinish).End()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.store.FinishCreateReceipt(ctx, key, claim, body); err != nil {
		requestLoggerFrom(ctx).WarnContext(ctx, "could not finalize create receipt", "tool", logToolName(ctx, ""), "cause", requestErrorCode(err))
	}
}

// Some creates return credentials that otherwise live only as hashes or
// encrypted values. Bind those receipts to the caller's secret as well.
func (s *server) createReceiptCipher(r *http.Request, receiptKey string) (cipher.AEAD, error) {
	var secret []byte
	if scheme, value, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
		secret = []byte(strings.TrimSpace(value))
	} else if cookie, err := r.Cookie(sessionCookieName); err == nil {
		secret = []byte(cookie.Value)
	}
	if len(secret) == 0 {
		if !s.authDisabled {
			return nil, errors.New("credential required for private create receipt")
		}
		var err error
		secret, err = s.fileSigningKey(r.Context())
		if err != nil {
			return nil, err
		}
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("flow create receipt\x00" + receiptKey))
	block, _ := aes.NewCipher(mac.Sum(nil))
	return cipher.NewGCMWithRandomNonce(block)
}

func privateHTTPCreateReceipt(pattern string) bool {
	switch pattern {
	case "POST /api/api-keys", "POST /api/files", "POST /api/oauth-applications",
		"POST /api/oauth-applications/manifest", "POST /api/oauth-applications/{id}/developer-token",
		"POST /api/scim/tokens", "POST /api/webhooks", "POST /api/cycles/{id}/calendar-token",
		"POST /api/application-installations", "POST /api/release-pipelines", "POST /api/teams/{id}/email-intake-addresses",
		"POST /api/workspaces/{workspaceKey}/invite-link", "POST /api/workspaces/{workspaceKey}/invitations",
		"POST /api/workspace/audit-log-stream", "POST /api/views/{id}/share", "POST /api/dashboards/{id}/share",
		"POST /api/issues/{id}/share", "POST /api/issue-records/{id}/share":
		return true
	}
	return false
}

// A successful response stays buffered until the receipt is durable. Error
// responses still go through the normal error and admission middleware.
type createResponseWriter struct {
	http.ResponseWriter
	status    int
	refused   bool
	forwarded bool
	body      bytes.Buffer
}

func (w *createResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *createResponseWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.status != 0 {
		return
	}
	w.status = status
	if !w.success() {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *createResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.success() && !w.forwarded {
		if len(p) > maxCreateResponseBytes-w.body.Len() {
			// Preserve the original large response and leave the claim in
			// place so a disconnected client still cannot repeat the write.
			w.forwarded = true
			w.ResponseWriter.WriteHeader(w.status)
			if _, err := w.body.WriteTo(w.ResponseWriter); err != nil {
				return 0, err
			}
			return w.ResponseWriter.Write(p)
		}
		return w.body.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *createResponseWriter) success() bool { return w.status >= 200 && w.status < 300 }

func noteCreateReceiptRefusal(w http.ResponseWriter, err error) {
	// Busy describes only the last operation of a request.
	if store.MayHaveCommitted(err) || !createStoreRefusal(err) && !errors.Is(err, store.ErrMetadataPageBudget) {
		return
	}
	markCreateReceiptRefused(w)
}

func markCreateReceiptRefused(w http.ResponseWriter) {
	setCreateReceiptRefused(w, true)
}

// Issue and project creates can release the claim throughout preflight.
// Clear that assurance before entering the writer, including on a retry.
func setCreateReceiptRefused(w http.ResponseWriter, refused bool) {
	for {
		if capture, ok := w.(*createResponseWriter); ok {
			capture.refused = refused
			return
		}
		wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = wrapped.Unwrap()
	}
}

func createStoreRefusal(err error) bool {
	return refusedWrite(err)
}

type httpCreateReceipt struct {
	Status           int
	Header           http.Header
	Body             []byte
	CredentialPolicy string
}

func (result httpCreateReceipt) write(w http.ResponseWriter) {
	maps.Copy(w.Header(), result.Header)
	if len(result.Body) == 0 {
		w.WriteHeader(result.Status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(result.Status)
	_, _ = w.Write(result.Body)
}

func (s *server) withHTTPCreateReceipts(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deferredBodyError(r) && writeAuthorizationBodyError(w, r) {
			return
		}
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if r.Method != http.MethodPost || key == "" || authUser(r).ID == "" {
			next.ServeHTTP(w, r)
			return
		}
		_, pattern := mux.Handler(r)
		if !createHTTPPatterns[pattern] || usesHandlerCreateReceipt(pattern) {
			next.ServeHTTP(w, r)
			return
		}
		workspace, key, ok := s.httpCreateReceiptKey(w, r, key)
		if !ok {
			return
		}
		credential, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		policy := receiptCredentialPolicy(credential)
		var aead cipher.AEAD
		var err error
		if privateHTTPCreateReceipt(pattern) {
			aead, err = s.createReceiptCipher(r, key)
			if err != nil {
				writeCreateReceiptUnavailable(w)
				return
			}
		}
		claimTiming := telemetry.Begin(r.Context(), telemetry.CreateReceiptClaim)
		claim, cached, err := s.store.ClaimCreateReceipt(r.Context(), workspace, key, time.Now())
		claimTiming.End()
		if err != nil || claim == 0 {
			if err == nil && len(cached) > 0 {
				if aead != nil {
					cached, err = aead.Open(cached[:0], nil, cached, nil)
				}
				var result httpCreateReceipt
				if err == nil && json.Unmarshal(cached, &result) == nil {
					if err := s.checkHTTPCreateReplay(r, workspace, policy, result); err != nil {
						if replayLookupUnavailable(err) {
							setStoreRetryAfter(w, err, max(time.Second, storeReadRetryAfter(err)))
							writeError(w, http.StatusServiceUnavailable, databaseUnavailableMessage)
							return
						}
						writeError(w, http.StatusForbidden, "The create result is no longer accessible")
						return
					}
					defer telemetry.Begin(r.Context(), telemetry.ResponseGenerate).End()
					result.write(w)
					return
				}
			}
			writeCreateReceiptUnavailable(w)
			return
		}

		capture := &createResponseWriter{ResponseWriter: w}
		next.ServeHTTP(capture, r)
		if capture.forwarded {
			return
		}
		if !capture.success() {
			restart := writeRestartFrom(r)
			if !store.WriteMayHaveCommitted(r.Context()) && (capture.refused || createClientRefusal(r, capture.status) || restart != nil && restart.rolledBack) {
				s.finishCreateReceipt(r.Context(), key, claim, nil)
			}
			return
		}
		responseTiming := telemetry.Begin(r.Context(), telemetry.ResponseGenerate)
		header := make(http.Header)
		for _, name := range []string{"Content-Type", "Cache-Control", "Location", "Warning"} {
			if values := w.Header().Values(name); len(values) > 0 {
				header[name] = values
			}
		}
		result := httpCreateReceipt{Status: capture.status, Header: header, Body: capture.body.Bytes(), CredentialPolicy: policy}
		body, _ := json.Marshal(result)
		if aead != nil {
			body = aead.Seal(nil, nil, body, nil)
		}
		responseTiming.End()
		s.finishCreateReceipt(r.Context(), key, claim, body)
		defer telemetry.Begin(r.Context(), telemetry.ResponseGenerate).End()
		result.write(w)
	})
}

func (s *server) checkHTTPCreateReplay(r *http.Request, workspace, policy string, result httpCreateReceipt) error {
	if result.CredentialPolicy != policy {
		return store.ErrAuthForbidden
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	if strings.HasPrefix(path, "workspace/documents/") {
		path = strings.TrimPrefix(path, "workspace/")
	}
	kind, tail, named := strings.Cut(path, "/")
	ref, action, _ := strings.Cut(tail, "/")
	if !named {
		switch kind {
		case "workspaces":
			var data struct{ Workspace domain.Workspace }
			if json.Unmarshal(result.Body, &data) != nil || data.Workspace.ID == "" {
				return store.ErrAuthForbidden
			}
			_, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, authUser(r).ID)
			if err != nil {
				return err
			}
			return replayAccess(status == "active")
		case "documents", "issues", "issue-records", "projects", "initiatives":
			ref = receiptEntityID(result.Body)
		}
	}
	if !s.authDisabled {
		// These handlers enforce access to the created object or anchor themselves.
		switch kind {
		case "agent-tasks":
			_, _, err := s.lookupAuthorizedAgentTask(r, firstNonEmpty(ref, receiptEntityID(result.Body)), false)
			return err
		case "loops":
			if ref != "attachments" {
				if err := s.checkReplayLoop(r, firstNonEmpty(ref, receiptEntityID(result.Body))); err != nil {
					return err
				}
			}
			if action == "duplicate" {
				return s.checkReplayLoop(r, receiptEntityID(result.Body))
			}
		case "coding":
			id, _, _ := strings.Cut(action, "/")
			id = firstNonEmpty(id, receiptEntityID(result.Body))
			switch ref {
			case "sessions":
				return s.checkReplayCodingSession(r, workspace, id)
			case "environments":
				return s.checkReplayCodingEnvironment(r, workspace, id)
			}
		}
	}
	// The create target can change teams or grants after the original submission.
	return s.checkReplayCreateTarget(r.Context(), workspace, authUser(r).ID, documentRecordCredential(r), kind, ref)
}

func (s *server) httpCreateReceiptKey(w http.ResponseWriter, r *http.Request, key string) (workspace, scopedKey string, ok bool) {
	if len(key) > createKeyLimit {
		writeError(w, http.StatusBadRequest, "Idempotency-Key is too long")
		return "", "", false
	}
	workspace = workspaceKey(r)
	if accountScopedPath(r) || r.URL.Path == "/api/workspaces" {
		// Session retries share a receipt whenever they select the same workspace.
		if s.authDisabled || r.Context().Value(apiKeyContextKey{}) != nil || !accountWorkspacePath(r) {
			workspace = ""
		}
	} else if pathWorkspace, found := strings.CutPrefix(r.URL.Path, "/api/workspaces/"); found {
		workspace, _, _ = strings.Cut(pathWorkspace, "/")
	} else if workspace == "" && s.authDisabled {
		if data, found := s.store.WorkspaceSettingsMetadata(""); found {
			workspace = data.Workspace.URLKey
		}
	}
	credential, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	return workspace, createReceiptKey("http", workspace, authUser(r).ID, receiptCredentialScope(credential), r.URL.EscapedPath(), r.URL.Query().Encode(), key), true
}

func createClientRefusal(r *http.Request, status int) bool {
	return r.Context().Err() == nil && status >= 400 && status < 499 && status != http.StatusRequestTimeout
}

func writeCreateReceiptUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, createPendingMessage)
}

func usesHandlerCreateReceipt(pattern string) bool {
	switch pattern {
	case "POST /api/agent/sessions", "POST /api/agent/sessions/stream",
		"POST /api/agent/sessions/{id}/messages", "POST /api/agent/sessions/{id}/messages/stream":
		// Save the session ID before running the model or opening the stream.
		return true
	case "POST /api/coding/sessions":
		// The session store already honors the key and returns 200 on replay.
		return true
	}
	return false
}

func (s *server) runAgentCreate(w http.ResponseWriter, r *http.Request, status int, stream bool, create func() (string, error)) {
	var key string
	var claim int64
	if header := strings.TrimSpace(r.Header.Get("Idempotency-Key")); header != "" && authUser(r).ID != "" {
		workspace, scopedKey, ok := s.httpCreateReceiptKey(w, r, header)
		if !ok {
			return
		}
		key = scopedKey
		var cached []byte
		var err error
		claim, cached, err = s.store.ClaimCreateReceipt(r.Context(), workspace, key, time.Now())
		if err != nil || claim == 0 {
			if len(cached) == 0 || err != nil {
				writeCreateReceiptUnavailable(w)
			} else {
				s.writeAgentCreateReplay(w, r, status, stream, string(cached))
			}
			return
		}
	}
	id, err := create()
	if err != nil {
		if claim != 0 && !store.MayHaveCommitted(err) && !store.WriteMayHaveCommitted(r.Context()) && (createStoreRefusal(err) || errors.Is(err, errInvalid) || errors.Is(err, errNotFound) || errors.Is(err, store.ErrAuthForbidden)) {
			s.finishCreateReceipt(r.Context(), key, claim, nil)
		}
		respondMutation(w, err, status, nil)
		return
	}
	if claim != 0 {
		s.finishCreateReceipt(r.Context(), key, claim, []byte(id))
	}
	if stream {
		s.streamAgentSession(w, r, id)
		return
	}
	s.completeAgentSessionResponse(w, r, id, status)
}

func (s *server) writeAgentCreateReplay(w http.ResponseWriter, r *http.Request, status int, stream bool, id string) {
	read, err := s.readAgentConversation(r, id, true)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "agent chat not found")
		return
	}
	if err != nil {
		respondMutation(w, err, status, nil)
		return
	}
	defer read.Close()
	if stream {
		writer, err := newAgentEventWriter(w, r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = writer.send(agentStreamEvent{Type: "session.completed", Session: &read.Session})
		return
	}
	writeJSON(w, status, read.Session)
}

const mcpSessionHeader = "Mcp-Session-Id"

var mcpCreateTools = []string{
	"create_attachment", "create_attachment_from_upload", "create_initiative_label", "create_issue_label",
	"create_reminder", "prepare_attachment_upload", "save_agent_skill", "save_attachment", "save_comment",
	"save_customer", "save_customer_request", "save_cycle", "save_document", "save_draft", "save_initiative", "save_issue",
	"save_label", "save_loop", "save_milestone", "save_project", "save_reaction", "save_release", "save_status_update",
	"save_subscription", "save_team", "save_template", "save_view", "start_coding_session", "submit_diff_review",
}

type mcpCreateReceipt struct {
	ArgumentsHash    string
	CredentialPolicy string
	Result           json.RawMessage
}

func (s *server) checkMCPCreateReplay(ctx context.Context, actor mcpActor, tool string, args map[string]any, receipt mcpCreateReceipt) error {
	if receipt.CredentialPolicy != receiptCredentialPolicy(actor.APIKey) {
		return store.ErrAuthForbidden
	}
	check := func(kind, ref string) error {
		return s.checkReplayCreateTarget(ctx, actor.WorkspaceKey, actor.User.ID, &actor.APIKey, kind, ref)
	}
	switch tool {
	case "save_document", "save_issue", "save_project", "save_initiative", "save_loop":
		var body struct{ StructuredContent json.RawMessage }
		_ = json.Unmarshal(receipt.Result, &body)
		id := receiptEntityID(body.StructuredContent)
		if id == "" {
			return store.ErrAuthForbidden
		}
		if tool == "save_loop" {
			return s.checkReplayLoop((&http.Request{}).WithContext(ctx), id)
		}
		return check(strings.TrimPrefix(tool, "save_")+"s", id)
	}
	for _, target := range []struct{ kind, ref string }{
		{"documents", mcpSlugRef(firstNonEmpty(stringArg(args, "documentId"), stringArg(args, "document")), "document")},
		{"issues", firstNonEmpty(stringArg(args, "issueId"), stringArg(args, "issue"))},
		{"projects", stringArg(args, "projectId")},
		{"initiatives", stringArg(args, "initiativeId")},
	} {
		if err := check(target.kind, target.ref); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) callMCPPublicTool(w http.ResponseWriter, r *http.Request, id any, ctx context.Context, actor mcpActor, tool flowMCPTool, args map[string]any) {
	ctx, cancel := publicMCPToolContext(ctx, actor.Run, tool)
	defer cancel()
	ctx = store.WithToolWriteOutcome(ctx)
	var key string
	argumentsHash := ""
	if slices.Contains(mcpCreateTools, tool.Name) {
		explicit := stringArg(args, "idempotencyKey")
		delete(args, "idempotencyKey")
		credential := receiptCredentialScope(actor.APIKey)
		switch session := r.Header.Get(mcpSessionHeader); {
		case explicit != "":
			key = createReceiptKey("mcp", actor.WorkspaceKey, actor.User.ID, credential, tool.Name, "explicit", explicit)
		case session != "":
			key = createReceiptKey("mcp", actor.WorkspaceKey, actor.User.ID, credential, tool.Name, "session", session, id)
		}
		if key != "" {
			argumentsHash = createReceiptKey(args)
		}
	}
	args["__flowBaseURL"] = externalBaseURL(r)
	if key == "" {
		result, err := s.callFlowTool(ctx, actor, tool.Name, args)
		s.writeMCPToolResult(w, r, id, result, publicToolError(ctx, tool.Name, err))
		return
	}
	var aead cipher.AEAD
	var err error
	// Sharing a view can return a bearer link in the tool result.
	if tool.Name == "prepare_attachment_upload" || tool.Name == "save_view" {
		aead, err = s.createReceiptCipher(r, key)
		if err != nil {
			s.writeMCPToolResult(w, r, id, nil, errors.New(createPendingMessage))
			return
		}
	}
	policy := receiptCredentialPolicy(actor.APIKey)
	enterMCPStage(ctx, "mcp.claim")
	claim, cached, err := s.store.ClaimCreateReceipt(ctx, actor.WorkspaceKey, key, time.Now())
	if err != nil || claim == 0 {
		if err == nil && len(cached) > 0 {
			if aead != nil {
				cached, err = aead.Open(cached[:0], nil, cached, nil)
			}
			var receipt mcpCreateReceipt
			if err == nil && json.Unmarshal(cached, &receipt) == nil {
				if receipt.ArgumentsHash != argumentsHash {
					s.writeMCPToolResult(w, r, id, nil, errors.New("This idempotency key belongs to a different submission"))
				} else if err := s.checkMCPCreateReplay(ctx, actor, tool.Name, args, receipt); err != nil {
					message := "The create result is no longer accessible"
					if replayLookupUnavailable(err) {
						message = databaseUnavailableMessage
					}
					s.writeMCPToolResult(w, r, id, nil, errors.New(message))
				} else {
					writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: receipt.Result})
				}
				return
			}
		}
		s.writeMCPToolResult(w, r, id, nil, errors.New(createPendingMessage))
		return
	}
	result, err := s.callFlowTool(ctx, actor, tool.Name, args)
	enterMCPStage(ctx, "mcp.receipt")
	publicErr := publicToolError(ctx, tool.Name, err)
	body, ok := mcpToolCallResult(result, publicErr, nil)
	noteMCPResult(w, body, publicErr)
	if !ok {
		s.writeMCPError(w, id, -32603, "Internal error", nil)
		return
	}
	if body["isError"] == false {
		result, _ := json.Marshal(body)
		receipt := mcpCreateReceipt{ArgumentsHash: argumentsHash, CredentialPolicy: policy, Result: result}
		if raw, err := json.Marshal(receipt); err == nil && len(raw) <= maxCreateResponseBytes {
			if aead != nil {
				raw = aead.Seal(nil, nil, raw, nil)
			}
			s.finishCreateReceipt(ctx, key, claim, raw)
		}
	} else if (createStoreRefusal(err) || errors.Is(err, errDocumentSaveNotStarted)) && !store.MayHaveCommitted(err) && !store.WriteMayHaveCommitted(ctx) {
		s.finishCreateReceipt(ctx, key, claim, nil)
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: body})
}
