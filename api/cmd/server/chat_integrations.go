package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"golang.org/x/oauth2"
)

type chatCredentials struct {
	AppSecret         string `json:"appSecret"`
	EncryptKey        string `json:"encryptKey"`
	VerificationToken string `json:"verificationToken"`
}

type chatPlatformError struct {
	Code          int
	Status        int
	RetryAfter    time.Duration
	Retryable     bool
	SendTimedOut  bool
	WindowExpired bool
	Incomplete    bool
}

func (e *chatPlatformError) Error() string {
	if e.Incomplete {
		return "Chat thread is incomplete. Some waiting comments expired."
	}
	if e.WindowExpired {
		return "Chat delivery is unconfirmed. Another attempt would exceed the 55-minute retry window."
	}
	if e.SendTimedOut {
		return "Chat message timed out. Delivery is unconfirmed."
	}
	return fmt.Sprintf("Chat platform request failed (HTTP %d, code %d)", e.Status, e.Code)
}

type chatCachedToken struct {
	Token     string
	ExpiresAt time.Time
}

var chatTokenCache = struct {
	sync.Mutex
	items map[string]chatCachedToken
}{items: map[string]chatCachedToken{}}
var chatTokenLocks [64]sync.Mutex
var chatConfigLocks [64]sync.Mutex

func chatProvider(provider string) bool { return provider == "feishu" || provider == "lark" }
func chatBaseURL(provider string) string {
	if provider == "feishu" {
		return "https://open.feishu.cn"
	}
	if provider == "lark" {
		return "https://open.larksuite.com"
	}
	return ""
}
func chatCredentialID(record domain.ChatIntegrationRecord) string {
	return store.ChatCredentialID(record.ConnectionID)
}
func (s *server) chatCredentials(ctx context.Context, record domain.ChatIntegrationRecord) (chatCredentials, error) {
	var credential chatCredentials
	raw, err := s.store.ReadConnectorSecret(ctx, chatCredentialID(record), false)
	if err == nil {
		err = json.Unmarshal(raw, &credential)
	}
	return credential, err
}
func chatHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, Transport: operatorCATransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func chatMessageUUID(body any) string {
	var uuid string
	switch fields := body.(type) {
	case map[string]any:
		uuid, _ = fields["uuid"].(string)
	case map[string]string:
		uuid = fields["uuid"]
	}
	return strings.TrimSpace(uuid)
}

// Only fixed provider hosts are reachable; neither connection metadata nor
// callback payloads can choose an OAuth issuer or API origin.
func chatRequest(ctx context.Context, endpoint, method, token string, body any, result any) error {
	_, err := chatRequestStatus(ctx, endpoint, method, token, body, result)
	return err
}

func chatRequestStatus(ctx context.Context, endpoint, method, token string, body any, result any) (int, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || !slices.Contains([]string{"open.feishu.cn", "open.larksuite.com", "accounts.feishu.cn"}, u.Hostname()) {
		return 0, errInvalid
	}
	var data []byte
	contentType := "application/json"
	if form, ok := body.(url.Values); ok {
		data = []byte(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	} else if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	message := (method == http.MethodPost || method == http.MethodPatch) && strings.Contains(u.Path, "/im/v1/messages")
	unsafePost := message && method == http.MethodPost && chatMessageUUID(body) == ""
	// A timeout acquiring a connection precedes the send. A transport
	// without trace hooks leaves receipt unknown.
	var connecting atomic.Bool
	if message {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GetConn: func(string) { connecting.Store(true) },
			GotConn: func(httptrace.GotConnInfo) { connecting.Store(false) },
		}))
	}
	requestFailure := func(status int, err error) error {
		timedOut := message && !connecting.Load() && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
		return &chatPlatformError{Status: status, SendTimedOut: timedOut, Retryable: !timedOut || !unsafePost}
	}
	if progress, _ := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress); message && progress != nil && progress.beforeSend != nil {
		if err := progress.beforeSend(ctx); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	response, err := chatHTTPClient().Do(req)
	if err != nil {
		return 0, requestFailure(0, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return response.StatusCode, requestFailure(response.StatusCode, err)
	}
	var envelope struct {
		Code  int             `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
		return response.StatusCode, &chatPlatformError{Status: response.StatusCode}
	}
	hasError := len(envelope.Error) > 0 && string(envelope.Error) != `""` && string(envelope.Error) != "null"
	if response.StatusCode < 200 || response.StatusCode >= 300 || envelope.Code != 0 || hasError {
		retryAfter, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		if retryAfter == 0 {
			if retryAt, e := http.ParseTime(response.Header.Get("Retry-After")); e == nil {
				retryAfter = int((time.Until(retryAt) + time.Second - 1) / time.Second)
			}
		}
		// The platform is still processing the earlier send with this UUID.
		sending := envelope.Code == 230049 && message && method == http.MethodPost && !unsafePost
		return response.StatusCode, &chatPlatformError{
			Code: envelope.Code, Status: response.StatusCode,
			RetryAfter: time.Duration(max(0, min(retryAfter, 3600))) * time.Second,
			Retryable:  sending || response.StatusCode == 429 || response.StatusCode >= 500 || envelope.Code == 99991400 || envelope.Code == 99991401,
		}
	}
	if result != nil && json.Unmarshal(raw, result) != nil {
		return response.StatusCode, errors.New("Invalid chat platform response")
	}
	return response.StatusCode, nil
}

func chatIdentityFailure(provider, stage string, status int, err error) string {
	var platform *chatPlatformError
	code := 0
	if errors.As(err, &platform) {
		code = platform.Code
	}
	// Never log the request, callback, response body or error text: any can
	// contain credentials, authorization codes or user access tokens.
	log.Printf("chat_identity_oauth provider=%s stage=%s http_status=%d platform_code=%d invalid_response=%t", provider, stage, status, code, err == nil)
	switch code {
	case 99991672, 99991679, 20027, 20067, 20068:
		return chatOAuthPermissionMessage
	case 20010:
		return chatAppUnavailableMessage
	}
	if stage == "code_exchange" {
		return chatCodeExchangeMessage
	}
	return chatIdentityReadMessage
}

func obtainChatTenantToken(ctx context.Context, record domain.ChatIntegrationRecord, credential chatCredentials) (chatCachedToken, error) {
	var response struct {
		Token  string `json:"tenant_access_token"`
		Expire int    `json:"expire"`
	}
	err := chatRequest(ctx, chatBaseURL(record.Provider)+"/open-apis/auth/v3/tenant_access_token/internal", http.MethodPost, "", map[string]string{"app_id": record.AppID, "app_secret": credential.AppSecret}, &response)
	if err != nil {
		return chatCachedToken{}, err
	}
	if response.Token == "" || response.Expire < 1 {
		return chatCachedToken{}, errors.New("Chat application did not return a tenant token")
	}
	return chatCachedToken{Token: response.Token, ExpiresAt: time.Now().Add(time.Duration(min(response.Expire, 24*3600)) * time.Second)}, nil
}
func (s *server) chatTenantToken(ctx context.Context, record domain.ChatIntegrationRecord) (string, error) {
	credential, err := s.chatCredentials(ctx, record)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(record.Provider + "\x00" + record.AppID + "\x00" + credential.AppSecret))
	key := fmt.Sprintf("%x", digest)
	lock := &chatTokenLocks[int(digest[0])%len(chatTokenLocks)]
	lock.Lock()
	defer lock.Unlock()
	chatTokenCache.Lock()
	cached := chatTokenCache.items[key]
	chatTokenCache.Unlock()
	if cached.Token != "" && cached.ExpiresAt.After(time.Now().Add(30*time.Second)) {
		return cached.Token, nil
	}
	cached, err = obtainChatTenantToken(ctx, record, credential)
	if err != nil {
		return "", chatTokenError{err}
	}
	chatTokenCache.Lock()
	if len(chatTokenCache.items) >= 256 {
		clear(chatTokenCache.items)
	}
	chatTokenCache.items[key] = cached
	chatTokenCache.Unlock()
	return cached.Token, nil
}
func (s *server) chatPlatformRequest(ctx context.Context, record domain.ChatIntegrationRecord, method, path string, body any, result any) error {
	if !strings.HasPrefix(path, "/open-apis/") || strings.Contains(path, "\\") || strings.Contains(path, "//") {
		return errInvalid
	}
	progress, _ := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress)
	if progress != nil && (method == http.MethodPost || method == http.MethodPatch) {
		// A later message or card edit has its own retry policy.
		progress.retryUntil = time.Time{}
	}
	token, err := s.chatTenantToken(ctx, record)
	if err != nil {
		return err
	}
	var scope string
	if (method == http.MethodPost || method == http.MethodPatch) && strings.Contains(path, "/im/v1/messages") {
		scope = store.ChatRecordID("rate", record.Provider, record.AppID, record.TenantKey)
		at, err := s.store.ReserveChatRequest(ctx, scope, 250*time.Millisecond, time.Now())
		if err != nil {
			return &chatPlatformError{Retryable: true, RetryAfter: max(time.Second, time.Until(at))}
		}
		if wait := time.Until(at); wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
		if uuid := chatMessageUUID(body); progress != nil && progress.jobID != "" && method == http.MethodPost && uuid != "" {
			until, err := s.store.ChatMessageRetryDeadline(ctx, progress.jobID, uuid, time.Now())
			if err != nil {
				return err
			}
			progress.retryUntil = until
			if !time.Now().Before(until) {
				return &chatPlatformError{WindowExpired: true}
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, until)
			defer cancel()
		}
	}
	err = chatRequest(ctx, chatBaseURL(record.Provider)+path, method, token, body, result)
	var platformErr *chatPlatformError
	if errors.As(err, &platformErr) && (platformErr.Status == 401 || platformErr.Code == 99991663 || platformErr.Code == 99991668) {
		if credential, e := s.chatCredentials(ctx, record); e == nil {
			invalidateChatTenantToken(record, credential)
			token, e = s.chatTenantToken(ctx, record)
			if e != nil {
				return e
			}
			err = chatRequest(ctx, chatBaseURL(record.Provider)+path, method, token, body, result)
		}
	}
	if scope != "" && errors.As(err, &platformErr) && platformErr.Retryable && platformErr.RetryAfter > 0 {
		if saveErr := s.store.DeferChatRequests(ctx, scope, time.Now().Add(platformErr.RetryAfter)); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	return err
}
func invalidateChatTenantToken(record domain.ChatIntegrationRecord, credential chatCredentials) {
	digest := sha256.Sum256([]byte(record.Provider + "\x00" + record.AppID + "\x00" + credential.AppSecret))
	chatTokenCache.Lock()
	delete(chatTokenCache.items, fmt.Sprintf("%x", digest))
	chatTokenCache.Unlock()
}

func (s *server) registerChatIntegrationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/integrations/{provider}/chat", s.chatSettings)
	mux.HandleFunc("PUT /api/integrations/{provider}/chat", s.chatConfigurationMutation(s.saveChatIntegration))
	mux.HandleFunc("DELETE /api/integrations/{provider}/chat", s.chatConfigurationMutation(s.disconnectChatIntegration))
	mux.HandleFunc("POST /api/integrations/{provider}/chat/test", s.chatConfigurationMutation(s.testChatIntegration))
	mux.HandleFunc("GET /api/integrations/{provider}/chat/chats", s.listChatGroups)
	mux.HandleFunc("POST /api/integrations/{provider}/chat/bindings", s.chatConfigurationMutation(s.saveChatBinding))
	mux.HandleFunc("DELETE /api/integrations/{provider}/chat/bindings/{id}", s.chatConfigurationMutation(s.deleteChatBinding))
	mux.HandleFunc("POST /api/integrations/{provider}/chat/bindings/{id}/revoke", s.chatConfigurationMutation(s.revokeChatBinding))
	mux.HandleFunc("POST /api/integrations/{provider}/chat/identity/start", s.chatConfigurationMutation(s.startChatIdentity))
	mux.HandleFunc("DELETE /api/integrations/{provider}/chat/identity", s.chatConfigurationMutation(s.deleteChatIdentity))
	mux.HandleFunc("GET /api/integrations/{provider}/chat/identity/oauth/callback", s.finishChatIdentity)
	s.registerChatInitiativeBindingRoutes(mux)
	s.registerChatProjectGroupRoutes(mux)
}
func (s *server) withChatConfigurationLock(ctx context.Context, workspace, provider string, action func() error) error {
	digest := sha256.Sum256([]byte(workspace + "\x00" + provider))
	lock := &chatConfigLocks[int(digest[0])%len(chatConfigLocks)]
	lock.Lock()
	defer lock.Unlock()
	if s.coordinator != nil {
		return s.coordinator.WithWorkspaceLock(ctx, "chat-configuration-"+fmt.Sprintf("%x", digest), action)
	}
	return action()
}
func (s *server) chatConfigurationMutation(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := s.withChatConfigurationLock(r.Context(), workspaceKey(r), r.PathValue("provider"), func() error { next(w, r); return nil })
		if err != nil {
			writeChatError(w, 503, "Chat configuration is busy; retry shortly")
		}
	}
}
func (s *server) chatSettingsMetadata(r *http.Request) (domain.Bootstrap, error) {
	if s.authDisabled {
		data, ok := s.store.WorkspaceMetadata(workspaceKey(r))
		if !ok {
			return data, errNotFound
		}
		data.ViewerRole = "admin"
		return data, nil
	}
	if !s.store.BoundedMetadataEnabled() && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if data, ok := takePagedMetadata(r, workspaceKey(r), authUser(r).ID); ok {
			return data, nil
		}
	}
	return s.store.PagedWorkspaceMetadata(r.Context(), workspaceKey(r), authUser(r).ID)
}
func (s *server) chatSession(w http.ResponseWriter, r *http.Request, admin bool) (domain.Bootstrap, bool) {
	if !chatProvider(r.PathValue("provider")) {
		writeChatError(w, 404, "Unsupported chat provider")
		return domain.Bootstrap{}, false
	}
	data, err := s.chatSettingsMetadata(r)
	if err != nil {
		if errors.Is(err, errNotFound) || !writeAuthCheckFailure(w, err) {
			writeChatError(w, 403, "Workspace access required")
		}
		return data, false
	}
	if !s.authDisabled {
		if r.Header.Get("Authorization") != "" {
			writeChatError(w, 403, "Interactive sign-in required")
			return data, false
		}
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			writeChatError(w, 401, "Interactive sign-in required")
			return data, false
		}
		user, err := s.store.AuthenticateSession(r.Context(), cookie.Value)
		if writeAuthCheckFailure(w, err) {
			return data, false
		}
		if err != nil || user.ID != data.Viewer.ID {
			writeChatError(w, 401, "Interactive sign-in required")
			return data, false
		}
		policy, exists := s.store.WorkspaceMetadataFields(workspaceKey(r), "identityProviders")
		if !exists {
			writeChatError(w, 403, "Workspace policy unavailable")
			return data, false
		}
		data.IdentityProviders = policy.IdentityProviders
		auth, err := s.store.SessionAuthentication(r.Context(), cookie.Value)
		if err != nil {
			if !writeAuthCheckFailure(w, err) {
				writeChatError(w, 401, "Interactive sign-in required")
			}
			return data, false
		}
		if !allowedAuthenticationMethod(data, data.ViewerRole, auth) || (data.WorkspaceSettings.RequireTwoFactor && auth.MFAVerifiedAt == nil) {
			writeChatError(w, 403, "Your session does not meet the workspace authentication policy")
			return data, false
		}
	}
	if admin && !s.applicationPolicyAdmin(r, data) {
		writeChatError(w, 403, chatWorkspacePermissionMessage)
		return data, false
	}
	return data, true
}

func (s *server) chatAppOrigin() string {
	return strings.TrimRight(firstNonEmpty(s.allowedOrigin, os.Getenv("FLOW_APP_URL"), "http://localhost:5173"), "/")
}
func (s *server) chatCallbackURL(provider string) string {
	return s.chatAppOrigin() + "/api/integrations/" + provider + "/chat/identity/oauth/callback"
}
func (s *server) chatSettings(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, false)
	if !ok {
		return
	}
	s.writeChatSettings(w, r, data)
}
func (s *server) writeChatSettings(w http.ResponseWriter, r *http.Request, data domain.Bootstrap) {
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeChatError(w, 500, "Could not read chat integration")
		return
	}
	result, release := s.readChatSettings(w, r, data, record)
	if result == nil {
		return
	}
	defer release()
	if errors.Is(err, sql.ErrNoRows) {
		for _, item := range data.IntegrationConnections {
			if item.Provider == r.PathValue("provider") {
				safe := redactIntegrationConnection(item)
				safe.Status = "error"
				safe.LastError = "Application setup is incomplete; disconnect and configure it again"
				result["connection"] = safe
				break
			}
		}
	}
	if err == nil {
		for _, item := range data.IntegrationConnections {
			if item.ID == record.ConnectionID {
				safe := redactIntegrationConnection(item)
				result["connection"] = safe
				break
			}
		}
		if result["connection"] == nil {
			result["connection"] = domain.IntegrationConnection{ID: record.ConnectionID, Provider: record.Provider, Name: record.Name, Status: chatConnectionStatus(record), UpdatedAt: record.UpdatedAt, Config: map[string]string{"appId": record.AppID, "tenantKey": record.TenantKey, "botOpenId": record.BotOpenID}, Scopes: []string{}, Channels: []string{}}
		}
		_, credentialErr := s.chatCredentials(r.Context(), record)
		result["credentialsConfigured"] = credentialErr == nil
		if credentialErr != nil {
			item := result["connection"].(domain.IntegrationConnection)
			item.Status = "error"
			item.LastError = "Application credentials are unavailable; restore the encryption key or reconnect the application"
			result["connection"] = item
		}
	}
	writeChatSettingsResult(w, result)
}

// Settings writes retain the ancillary settings before changing the connection.
// The written connection supplies the fields that the mutation changed.
func (s *server) readChatSettings(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, record domain.ChatIntegrationRecord) (map[string]any, func()) {
	canManage := s.applicationPolicyAdmin(r, data)
	manageable, _ := s.chatManageableTeamIDs(r, data)
	exists := record.ConnectionID != ""
	result := map[string]any{"connection": nil, "identity": nil, "bindings": []domain.ChatBinding{}, "bindableTeamIds": []string{}, "credentialsConfigured": false, "webhookURL": "", "canManage": canManage, "permissions": s.chatPermissions(r, data, record, exists, canManage, manageable)}
	release := func() {}
	if exists {
		if canManage || len(manageable) > 0 {
			bindings, err := s.store.ChatBindings(r.Context(), record.WorkspaceKey, record.ConnectionID)
			if err != nil {
				writeChatError(w, 500, "Could not read group bindings")
				return nil, nil
			}
			// A team's bindings are visible only to those who may manage
			// them, so a private team's group never shows to other members.
			visible := []domain.ChatBinding{}
			for _, binding := range bindings {
				if slices.Contains(manageable, binding.TeamID) {
					visible = append(visible, binding)
				}
			}
			views, err := s.chatBindingViews(r.Context(), record.WorkspaceKey, visible)
			if err != nil {
				writeChatError(w, 500, "Could not read group bindings")
				return nil, nil
			}
			result["bindings"] = views
			ids, policy, err := s.chatBindableTeamIDsRead(r.Context(), record.WorkspaceKey, manageable)
			if err != nil {
				writeChatError(w, 500, "Could not read chat integration")
				return nil, nil
			}
			release = policy.Close
			result["bindableTeamIds"] = ids
		}
		if canManage {
			result["webhookURL"] = s.chatAppOrigin() + "/api/integrations/" + record.Provider + "/" + record.ConnectionID + "/chat/webhook"
		}
		identity, err := s.store.ChatIdentityForUser(r.Context(), record.WorkspaceKey, record.ConnectionID, data.Viewer.ID)
		if err == nil {
			result["identity"] = identity
			// Expired links still show, so the member can reconnect them.
			result["identityExpired"] = !s.authDisabled && !chatIdentityWithinSession(identity, workspaceSessionDuration(data.WorkspaceSettings), time.Now())
		}
	}
	return result, release
}

func writeChatSettingsResult(w http.ResponseWriter, result map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	if connection, ok := result["connection"].(domain.IntegrationConnection); ok && connection.LastError != "" {
		result["lastErrorCode"] = chatErrorCode(connection.LastError)
	}
	writeJSON(w, 200, result)
}

func writeSavedChatSettings(w http.ResponseWriter, result map[string]any, record domain.ChatIntegrationRecord, connection domain.IntegrationConnection) {
	result["connection"] = redactIntegrationConnection(connection)
	result["credentialsConfigured"] = true
	result["permissions"].(map[string]any)["tenant"] = chatTenantPermission(record, true, connection.ConnectedBy)
	writeChatSettingsResult(w, result)
}

// chatBindableTeamIDs lists the teams among manageable a group binding may
// share, by the same rule saveChatBinding enforces, so the settings page never
// copies it. A private team is bindable by those who administer it; the
// binding then records that authorization.
func (s *server) chatBindableTeamIDs(workspace string, manageable []string) []string {
	if s.store.BoundedMetadataEnabled() {
		ids, policy, err := s.chatBindableTeamIDsRead(context.Background(), workspace, manageable)
		if err != nil {
			log.Printf("chat bindable team policy workspace=%s: %v", workspace, err)
			return []string{}
		}
		defer policy.Close()
		return ids
	}
	ids := []string{}
	data, ok := s.store.WorkspaceMetadataFields(workspace, "teams", "teamSettings", "workspaceSettings")
	if !ok {
		return ids
	}
	for _, team := range data.Teams {
		if !slices.Contains(manageable, team.ID) {
			continue
		}
		_, private := chatTeamState(data, team.ID)
		probe := domain.ChatBinding{TeamID: team.ID}
		if private {
			probe.Authorization = &domain.ChatBindingAuthorization{PrivateTeam: true}
		}
		if chatBindingScopePermitted(data, probe) {
			ids = append(ids, team.ID)
		}
	}
	return ids
}

func (s *server) chatBindableTeamIDsRead(ctx context.Context, workspace string, manageable []string) ([]string, *store.ChatTeamPolicyRead, error) {
	if !s.store.BoundedMetadataEnabled() {
		return s.chatBindableTeamIDs(workspace, manageable), nil, nil
	}
	policy, found, err := s.store.BeginChatTeamPolicyRead(ctx, workspace)
	if err != nil || !found {
		return []string{}, nil, err
	}
	data := policy.Metadata()
	ids := []string{}
	for _, team := range data.Teams {
		if err := ctx.Err(); err != nil {
			policy.Close()
			return nil, nil, err
		}
		if !slices.Contains(manageable, team.ID) {
			continue
		}
		_, private := chatTeamState(data, team.ID)
		probe := domain.ChatBinding{TeamID: team.ID}
		if private {
			probe.Authorization = &domain.ChatBindingAuthorization{PrivateTeam: true}
		}
		if chatBindingScopePermitted(data, probe) {
			ids = append(ids, team.ID)
		}
	}
	if err := ctx.Err(); err != nil {
		policy.Close()
		return nil, nil, err
	}
	return ids, policy, nil
}

func (s *server) syncChatConnection(ctx context.Context, record domain.ChatIntegrationRecord, userID, status, testStatus, lastError string) error {
	_, err := s.writeChatConnection(ctx, record, userID, status, testStatus, lastError)
	return err
}

func (s *server) writeChatConnection(ctx context.Context, record domain.ChatIntegrationRecord, userID, status, testStatus, lastError string) (domain.IntegrationConnection, error) {
	var saved domain.IntegrationConnection
	err := s.store.MutateWorkspaceAppending(store.WithMetadataFields(ctx, "integrationConnections"), record.WorkspaceKey, "integration.updated", record.ConnectionID, nil, store.MetadataAppendScope{
		MetadataRecordScope: store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: record.ConnectionID}}},
		AppendKinds:         []string{"integrationConnections"},
	}, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		index := slices.IndexFunc(data.IntegrationConnections, func(c domain.IntegrationConnection) bool { return c.ID == record.ConnectionID })
		if index < 0 {
			data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: record.ConnectionID, Provider: record.Provider, ConnectedBy: userID, CreatedAt: now, Scopes: []string{"im:message:send_as_bot", "im:message.group_at_msg:readonly", "im:chat:read"}, Channels: []string{}})
			index = len(data.IntegrationConnections) - 1
		}
		item := &data.IntegrationConnections[index]
		item.Name = record.Name
		item.Status = status
		item.UpdatedAt = now
		item.Config = map[string]string{"appId": record.AppID, "tenantKey": record.TenantKey, "botOpenId": record.BotOpenID}
		item.OAuthAuthorized = false
		item.OAuthState = ""
		item.LastError = lastError
		if testStatus != "" {
			item.LastTestAt = &now
			item.LastTestStatus = testStatus
			if testStatus == "success" {
				item.LastTestStatus = "ready"
			}
			if testStatus == "failed" {
				item.LastTestStatus = "error"
			}
		}
		saved = *item
		return nil
	})
	return saved, err
}

// chatProcessingErrorPrefix starts the lastError of a chat job that failed
// inside Flow (not on the platform); the next successful delivery clears it.
const chatProcessingErrorPrefix = "Chat processing: "

// chatProcessingErrorMessage is the lastError of a job that failed inside
// Flow: an internal operation that cannot succeed (chatOperationError), or
// any other error once the job ran out of attempts; empty for a platform
// failure or an expected refusal.
func chatProcessingErrorMessage(err error) string {
	var platform *chatPlatformError
	var permanent chatPermanentError
	var operation *chatOperationError
	switch {
	case errors.As(err, &operation):
		return chatProcessingErrorPrefix + "an internal operation failed (" + operation.Path + ": " + operation.Reason + "). Members' chat requests stop at this step; see the server log entries \"chat operation\"."
	case err == nil || errors.As(err, &platform) || errors.As(err, &permanent):
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return chatProcessingErrorPrefix + "a chat operation timed out."
	}
	return chatProcessingErrorPrefix + "a chat request kept failing inside Flow and was given up. See the server log for \"chat direct message\" or \"chat callback\" entries."
}

func (s *server) recordChatDeliveryResult(ctx context.Context, record domain.ChatIntegrationRecord, deliveryErr error) error {
	err := s.recordChatDeliveryResultLocked(ctx, record, deliveryErr)
	// A refused tenant token: find out whether the app is still approved.
	s.recheckChatTenantAfterFailure(ctx, record, deliveryErr)
	return err
}

func (s *server) recordChatDeliveryResultLocked(ctx context.Context, record domain.ChatIntegrationRecord, deliveryErr error) error {
	return s.withChatConfigurationLock(ctx, record.WorkspaceKey, record.Provider, func() error {
		current, err := s.store.ChatIntegrationByID(ctx, record.Provider, record.ConnectionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.WorkspaceKey != record.WorkspaceKey || !current.Connected {
			return nil
		}
		return s.store.MutateWorkspaceScoped(store.WithMetadataFields(ctx, "integrationConnections"), record.WorkspaceKey, "integration.updated", record.ConnectionID, nil, store.MetadataRecordScope{
			Write: []store.RecordKey{{Kind: "integrationConnections", ID: record.ConnectionID}},
		}, func(data *domain.Bootstrap) error {
			for index := range data.IntegrationConnections {
				item := &data.IntegrationConnections[index]
				if item.ID != record.ConnectionID {
					continue
				}
				now := time.Now().UTC()
				if deliveryErr == nil {
					item.LastDeliveryAt = &now
					if strings.HasPrefix(item.LastError, "Chat delivery: ") || strings.HasPrefix(item.LastError, chatProcessingErrorPrefix) {
						item.LastError = ""
					}
				} else if processing := chatProcessingErrorMessage(deliveryErr); processing != "" {
					if item.LastError == processing {
						return store.ErrNoMutation
					}
					item.LastError = processing
				} else {
					message := "Chat delivery: request failed. Check bot permissions, group access and application credentials."
					var platformErr *chatPlatformError
					if errors.As(deliveryErr, &platformErr) {
						message = "Chat delivery: " + platformErr.Error()
					}
					if item.LastError == message {
						return store.ErrNoMutation
					}
					item.LastError = message
				}
				item.UpdatedAt = now
				break
			}
			return nil
		})
	})
}

func (s *server) saveChatIntegration(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, true)
	if !ok {
		return
	}
	if !store.ConnectorSecretsConfigured() {
		writeChatError(w, 503, "Configure FLOW_CONNECTOR_SECRET_KEY before connecting chat applications")
		return
	}
	var input struct {
		Name              string `json:"name"`
		AppID             string `json:"appId"`
		AppSecret         string `json:"appSecret"`
		EncryptKey        string `json:"encryptKey"`
		VerificationToken string `json:"verificationToken"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.AppID = strings.TrimSpace(input.AppID)
	input.Name = strings.TrimSpace(input.Name)
	if input.AppID == "" || len(input.AppID) > 191 || len(input.Name) > 200 || len(input.AppSecret) > 4096 || len(input.EncryptKey) > 4096 || len(input.VerificationToken) > 4096 {
		writeChatError(w, 400, "Invalid application configuration")
		return
	}
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeChatError(w, 500, "Could not read chat integration")
		return
	}
	credential := chatCredentials{}
	if err == nil {
		credential, err = s.chatCredentials(r.Context(), record)
		if err != nil {
			writeChatError(w, 500, "Could not read encrypted application credentials")
			return
		}
	}
	if record.ConnectionID != "" && record.AppID != input.AppID {
		writeChatError(w, 400, "Disconnect the current application before changing App ID")
		return
	}
	if record.ConnectionID == "" {
		id, err := randomSecret("chat_")
		if err != nil {
			writeChatError(w, 500, "Could not create connection")
			return
		}
		record = domain.ChatIntegrationRecord{WorkspaceKey: workspaceKey(r), Provider: r.PathValue("provider"), ConnectionID: id, AppID: input.AppID}
	}
	if input.AppSecret != "" {
		credential.AppSecret = input.AppSecret
	}
	if input.EncryptKey != "" {
		credential.EncryptKey = input.EncryptKey
	}
	if input.VerificationToken != "" {
		credential.VerificationToken = input.VerificationToken
	}
	if credential.AppSecret == "" || credential.EncryptKey == "" || credential.VerificationToken == "" {
		writeChatError(w, 400, "App Secret, Encrypt Key and Verification Token are required")
		return
	}
	// Saving runs the automatic tenant check: credentials that obtain a
	// tenant token and read the bot's info authorize the tenant, and the
	// tenant information names it.
	probe, err := chatProbe(r.Context(), record, credential)
	if err != nil {
		writeChatError(w, chatCheckStatus(err), chatCheckMessage(err))
		return
	}
	keyBefore := record.TenantKey
	changed := applyChatTenantCheck(&record, probe, nil, data.Viewer.ID, time.Now().UTC())
	discoverChatTenantKey(r.Context(), &record, probe)
	record.Name = firstNonEmpty(input.Name, probe.BotName, record.Provider)
	settings, release := s.readChatSettings(w, r, data, record)
	if settings == nil {
		return
	}
	defer release()
	if err = s.store.InitializeChatDomainCursor(r.Context(), record.WorkspaceKey); err != nil {
		writeChatError(w, 500, "Could not initialize notification cursor")
		return
	}
	raw, _ := json.Marshal(credential)
	if err = s.store.PutChatIntegration(r.Context(), record); err != nil {
		writeChatError(w, 409, "Application is already connected to another workspace")
		return
	}
	if err = s.store.PutConnectorSecret(r.Context(), chatCredentialID(record), raw, time.Now().AddDate(10, 0, 0)); err != nil {
		writeChatError(w, 500, "Could not save encrypted application credentials")
		return
	}
	connection, err := s.writeChatConnection(r.Context(), record, data.Viewer.ID, chatConnectionStatus(record), "success", "")
	if err != nil {
		writeChatError(w, 500, "Could not save connection metadata")
		return
	}
	if changed {
		s.auditChatTenant(r.Context(), record)
	}
	if record.TenantKey != keyBefore {
		s.auditChatTenantKey(r.Context(), record)
	}
	writeSavedChatSettings(w, settings, record, connection)
}

func (s *server) disconnectChatIntegration(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, true)
	if !ok {
		return
	}
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeChatError(w, 500, "Could not read integration")
		return
	}
	ids := []string{}
	if record.ConnectionID != "" {
		ids = append(ids, record.ConnectionID)
	}
	for _, item := range data.IntegrationConnections {
		if item.Provider == r.PathValue("provider") && !slices.Contains(ids, item.ID) {
			ids = append(ids, item.ID)
		}
	}
	err = nil
	for _, id := range ids {
		candidate := domain.ChatIntegrationRecord{WorkspaceKey: workspaceKey(r), Provider: r.PathValue("provider"), ConnectionID: id}
		if credential, e := s.chatCredentials(r.Context(), candidate); e == nil {
			candidate.AppID = record.AppID
			invalidateChatTenantToken(candidate, credential)
		}
		if err = s.store.DeleteChatIntegration(r.Context(), candidate.WorkspaceKey, id); err != nil {
			break
		}
		if err = s.store.DeleteConnectorSecret(r.Context(), chatCredentialID(candidate)); err != nil {
			break
		}
	}
	if err == nil {
		err = s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.disconnected", record.ConnectionID, nil, store.MetadataRecordScope{Fields: []string{"integrationConnections"}}, func(data *domain.Bootstrap) error {
			data.IntegrationConnections = slices.DeleteFunc(data.IntegrationConnections, func(c domain.IntegrationConnection) bool { return c.Provider == r.PathValue("provider") })
			return nil
		})
	}
	respondMutation(w, err, 204, nil)
}
func (s *server) testChatIntegration(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, true)
	if !ok {
		return
	}
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if err != nil {
		writeChatError(w, 404, "Chat application not configured")
		return
	}
	if _, err = s.chatCredentials(r.Context(), record); err != nil {
		_ = s.syncChatConnection(r.Context(), record, data.Viewer.ID, "error", "failed", "Application credentials are unavailable; restore the encryption key or reconnect the application")
		writeChatError(w, 500, "Application credentials unavailable")
		return
	}
	// Test connection re-runs the automatic tenant check.
	settings, release := s.readChatSettings(w, r, data, record)
	if settings == nil {
		return
	}
	defer release()
	record, connection, err := s.runChatTenantCheck(r.Context(), record, data.Viewer.ID)
	if err != nil {
		if chatTransient(err) || errors.As(err, new(chatTenantCheckError)) {
			writeChatError(w, chatCheckStatus(err), chatCheckMessage(err))
		} else {
			writeChatError(w, 500, "Could not save application health")
		}
		return
	}
	writeSavedChatSettings(w, settings, record, connection)
}

// chatOAuthState is a pending sign-in of a member linking their own account.
type chatOAuthState struct {
	WorkspaceKey, ConnectionID, Provider, AppID, UserID, Verifier, SessionHash, RedirectURI string
	Authentication                                                                          store.SessionAuthentication
}

func (s *server) startChatIdentity(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, false)
	if !ok {
		return
	}
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if err != nil {
		writeChatError(w, 400, "Configure the application first")
		return
	}
	// Linking only maps the member's chat account to their Flow account; it
	// needs a healthy connection, and never establishes the tenant.
	if !chatTenantAuthorized(record) {
		writeChatError(w, 409, chatTenantRefusal(record))
		return
	}
	state, err := randomSecret("chat_oauth_")
	if err != nil {
		writeChatError(w, 500, "Could not begin authorization")
		return
	}
	pending := chatOAuthState{WorkspaceKey: record.WorkspaceKey, ConnectionID: record.ConnectionID, Provider: record.Provider, AppID: record.AppID, UserID: data.Viewer.ID, Verifier: oauth2.GenerateVerifier(), RedirectURI: s.chatCallbackURL(record.Provider)}
	if !s.authDisabled {
		cookie, _ := r.Cookie(sessionCookieName)
		pending.SessionHash = secretHash(cookie.Value)
		pending.Authentication, err = s.store.SessionAuthentication(r.Context(), cookie.Value)
		if err != nil {
			writeChatError(w, 500, "Could not verify session authentication")
			return
		}
	} else {
		pending.Authentication.Provider = "development"
	}
	raw, _ := json.Marshal(pending)
	if err = s.store.PutConnectorSecret(r.Context(), state, raw, time.Now().Add(10*time.Minute)); err != nil {
		writeChatError(w, 500, "Could not save authorization state")
		return
	}
	// The action row makes pending OAuth states revocable by disconnect.
	if err = s.store.PutChatAction(r.Context(), domain.ChatAction{ID: state, WorkspaceKey: record.WorkspaceKey, ConnectionID: record.ConnectionID, UserID: data.Viewer.ID, Payload: json.RawMessage(`{"kind":"oauth"}`), ExpiresAt: time.Now().Add(10 * time.Minute)}); err != nil {
		_ = s.store.DeleteConnectorSecret(r.Context(), state)
		writeChatError(w, 500, "Could not save authorization state")
		return
	}
	host := "https://accounts.feishu.cn"
	if record.Provider == "lark" {
		host = "https://accounts.larksuite.com"
	}
	config := oauth2.Config{ClientID: record.AppID, RedirectURL: pending.RedirectURI, Endpoint: oauth2.Endpoint{AuthURL: host + "/open-apis/authen/v1/authorize"}}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"authorizeUrl": config.AuthCodeURL(state, oauth2.S256ChallengeOption(pending.Verifier))})
}

func (s *server) finishChatIdentity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	state := r.URL.Query().Get("state")
	if !chatProvider(r.PathValue("provider")) || !strings.HasPrefix(state, "chat_oauth_") || len(state) > 150 {
		writeChatError(w, 400, "Invalid authorization state")
		return
	}
	raw, err := s.store.ReadConnectorSecret(r.Context(), state, false)
	var pending chatOAuthState
	if err != nil || json.Unmarshal(raw, &pending) != nil || pending.Provider != r.PathValue("provider") {
		writeChatError(w, 400, "Authorization expired")
		return
	}
	err = s.withChatConfigurationLock(r.Context(), pending.WorkspaceKey, pending.Provider, func() error { s.finishChatIdentityLocked(w, r, state, pending); return nil })
	if err != nil {
		writeChatError(w, 503, "Chat configuration is busy; restart authorization")
	}
}

func (s *server) finishChatIdentityLocked(w http.ResponseWriter, r *http.Request, state string, pending chatOAuthState) {
	// The redirect carries only the stable code; the web app translates it.
	landing := s.chatAppOrigin() + "/" + url.PathEscape(pending.WorkspaceKey) + "/settings/account/connections"
	failWith := func(status int, message string) {
		if wantsHTMLRedirect(r) {
			http.Redirect(w, r, landing+"?chat_auth=error&chat_provider="+pending.Provider+"&chat_auth_error="+url.QueryEscape(chatErrorCode(message)), http.StatusSeeOther)
		} else {
			writeChatError(w, status, message)
		}
	}
	fail := func(message string) { failWith(http.StatusBadRequest, message) }
	if !s.authDisabled {
		cookie, e := r.Cookie(sessionCookieName)
		if e != nil || secretHash(cookie.Value) != pending.SessionHash {
			failWith(http.StatusForbidden, "Complete authorization in the same signed-in browser")
			return
		}
		user, e := s.store.AuthenticateSession(r.Context(), cookie.Value)
		if e != nil || user.ID != pending.UserID {
			failWith(http.StatusForbidden, "Sign in again to bind your account")
			return
		}
		access, e := s.store.OAuthWorkspaceAccess(r.Context(), pending.WorkspaceKey, user.ID)
		if e == nil {
			pending.Authentication, e = s.store.SessionAuthentication(r.Context(), cookie.Value)
		}
		if e != nil || !allowedAuthenticationMethod(access, access.ViewerRole, pending.Authentication) {
			failWith(http.StatusForbidden, "Your workspace authentication policy no longer permits this binding")
			return
		}
		if access.WorkspaceSettings.RequireTwoFactor && pending.Authentication.MFAVerifiedAt == nil {
			failWith(http.StatusForbidden, "Workspace multi-factor authentication required")
			return
		}
	}
	record, err := s.store.ChatIntegrationByID(r.Context(), pending.Provider, pending.ConnectionID)
	if err != nil || record.WorkspaceKey != pending.WorkspaceKey || record.AppID != pending.AppID {
		fail("Application connection changed; restart authorization")
		return
	}
	if _, err = s.store.GetChatAction(r.Context(), record.WorkspaceKey, record.ConnectionID, state); err != nil {
		fail("Authorization revoked or expired")
		return
	}
	_, err = s.store.ReadConnectorSecret(r.Context(), state, true)
	if err != nil {
		fail("Authorization already used")
		return
	}
	_, _ = s.store.ConsumeChatAction(r.Context(), record.WorkspaceKey, record.ConnectionID, state)
	if r.URL.Query().Get("error") != "" || r.URL.Query().Get("code") == "" {
		fail("Authorization declined")
		return
	}
	credential, err := s.chatCredentials(r.Context(), record)
	if err != nil {
		fail("Application credentials unavailable")
		return
	}
	// The v1 authorization endpoint documents v2 token exchange for PKCE.
	endpoint := chatBaseURL(record.Provider) + "/open-apis/authen/v2/oauth/token"
	tokenBody := map[string]string{"grant_type": "authorization_code", "client_id": record.AppID, "client_secret": credential.AppSecret, "code": r.URL.Query().Get("code"), "redirect_uri": pending.RedirectURI, "code_verifier": pending.Verifier}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	status, err := chatRequestStatus(r.Context(), endpoint, http.MethodPost, "", tokenBody, &token)
	if err != nil || token.AccessToken == "" {
		failWith(http.StatusBadGateway, chatIdentityFailure(record.Provider, "code_exchange", status, err))
		return
	}
	var profile struct {
		Data struct {
			OpenID    string `json:"open_id"`
			TenantKey string `json:"tenant_key"`
			Name      string `json:"name"`
		} `json:"data"`
	}
	status, err = chatRequestStatus(r.Context(), chatBaseURL(record.Provider)+"/open-apis/authen/v1/user_info", http.MethodGet, token.AccessToken, nil, &profile)
	if err != nil || profile.Data.OpenID == "" || profile.Data.TenantKey == "" {
		failWith(http.StatusBadGateway, chatIdentityFailure(record.Provider, "identity_read", status, err))
		return
	}
	if record.TenantKey != "" && record.TenantKey != profile.Data.TenantKey {
		fail("This account belongs to another tenant")
		return
	}
	// Linking needs a healthy connection; it never authorizes the tenant.
	if !chatTenantAuthorized(record) {
		fail(chatTenantRefusal(record))
		return
	}
	// The account is compared with the application's tenant, so it must be
	// known: read from the tenant information, or, while the app lacks that
	// permission, named by the first linked account (a custom application
	// can only be authorized by accounts of its own tenant).
	s.learnChatTenantKey(r.Context(), &record)
	if err = s.adoptChatTenantKey(r.Context(), &record, profile.Data.TenantKey); err != nil {
		fail("Application tenant is already connected to another workspace")
		return
	}
	if record.TenantKey == "" {
		fail(chatTenantInfoUnavailableMessage)
		return
	}
	if record.TenantKey != profile.Data.TenantKey {
		fail("This account belongs to another tenant")
		return
	}
	identity := domain.ChatIdentity{UserID: pending.UserID, OpenID: profile.Data.OpenID, TenantKey: record.TenantKey, Name: profile.Data.Name, AuthProvider: pending.Authentication.Provider, AuthIssuer: pending.Authentication.Issuer, MFAVerifiedAt: pending.Authentication.MFAVerifiedAt, AuthenticatedAt: time.Now().UTC()}
	if err = s.store.PutChatIdentity(r.Context(), record.WorkspaceKey, record.ConnectionID, identity); err != nil {
		fail("This platform identity is already bound to another Flow account")
		return
	}
	http.Redirect(w, r, landing+"?chat_auth=success&chat_provider="+record.Provider, http.StatusSeeOther)
}

func (s *server) deleteChatIdentity(w http.ResponseWriter, r *http.Request) {
	data, ok := s.chatSession(w, r, false)
	if !ok {
		return
	}
	record, err := s.store.ChatIntegration(r.Context(), workspaceKey(r), r.PathValue("provider"))
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(204)
		return
	}
	if err == nil {
		err = s.store.DeleteChatIdentity(r.Context(), record.WorkspaceKey, record.ConnectionID, data.Viewer.ID)
	}
	respondMutation(w, err, 204, nil)
}
