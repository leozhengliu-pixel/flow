package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type realtimeSessionKey struct{}
type realtimeSession struct {
	workspaceID string
	read        *store.IssueReadSnapshot
	metadata    domain.Bootstrap
	access      store.IssueRecordAccess
}

func (s *server) realtimeSessionRead(r *http.Request, workspace string) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/api/realtime/events" ||
		r.Header.Get("X-Flow-Sync") != "" ||
		r.Header.Get("Authorization") != "" || workspace == "" || r.Header.Get("X-Workspace-Key") != workspace ||
		s.authDisabled || s.coordinator == nil || !s.store.BoundedMetadataEnabled() || !s.store.RecordJournalReady() {
		return false
	}
	if r.URL.RawQuery != "" {
		for key, values := range r.URL.Query() {
			if key == "since" {
				continue
			}
			if key == "workspace" && len(values) == 1 && values[0] == workspace {
				continue
			}
			return false
		}
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return false
	}
	_, pattern := mux.Handler(r)
	if pattern != "GET /api/realtime/events" {
		return false
	}
	user := authUser(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, err := r.Cookie(sessionCookieName)
	_, chat := chatIdentityFromRequest(r)
	return err == nil && !chat && user.ID != "" && user.Active && !user.App && user.Via == nil && user.OAuthClientID == "" &&
		credential.apiKey == nil && credential.userID == user.ID && credential.sessionToken != "" && credential.sessionToken == cookie.Value
}

// End the SQL snapshot before Redis, registration or any network write.
// Retain the policy reservation only until the initial roster is checked.
func (s *server) endRealtimeSessionRead(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, access store.IssueRecordAccess) bool {
	attempt := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	live, err := attempt.End()
	if err != nil {
		attempt.Close()
		issueRecordsErrorFor(w, r, err)
		return false
	}
	session := &realtimeSession{workspaceID: data.Workspace.ID, read: attempt.IssueReadSnapshot, metadata: data, access: access}
	*r = *r.WithContext(context.WithValue(live, realtimeSessionKey{}, session))
	return true
}

func (session *realtimeSession) release() {
	if session.read != nil {
		session.read.Close()
		session.read = nil
		session.metadata = domain.Bootstrap{}
		session.access = store.IssueRecordAccess{}
	}
}

func (s *server) initialRealtimePresence(r *http.Request, session *realtimeSession, values []domain.Presence) ([]domain.Presence, error) {
	if session == nil {
		return s.pagedPresence(r, values)
	}
	query := store.IssueRecordQuery{Workspace: workspaceKey(r)}
	query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, session.metadata, session.access)
	return s.pagedPresenceFor(r, session.metadata, query, values)
}

// Keep the original subscription and cursor. A policy change while we
// registered can invalidate the roster, but registering again could drop
// events queued since the first head read. No response has started yet.
func (s *server) admitRealtimePresence(w http.ResponseWriter, r *http.Request, session *realtimeSession, values []domain.Presence) ([]domain.Presence, bool) {
	for attempt := 0; ; attempt++ {
		visible, err := s.initialRealtimePresence(r, session, values)
		if err != nil {
			if !writeStoreReadUnavailable(w, err) {
				issueRecordsError(w, err)
			}
			return nil, false
		}
		if session == nil {
			return visible, true
		}
		if !s.authorizeAuthenticationPolicy(w, r, session.metadata, session.metadata.ViewerRole) {
			return nil, false
		}
		err = s.checkRealtimeCredential(r, session)
		if err == nil {
			session.release()
			return visible, true
		}
		if attempt == 0 && err == store.ErrResourceAccessChanged && r.Context().Err() == nil &&
			!strings.HasPrefix(authUser(r).ID, "app_") && s.realtimeSessionRead(r, workspaceKey(r)) {
			// End returned the live context. Release the old policy before
			// admission, then filter the original roster using the new one.
			_, previous := session.read.Authority()
			session.release()
			if !s.authorizeWorkspaceRequest(w, r, authUser(r)) {
				return nil, false
			}
			fresh, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
			if fresh != nil && fresh != session {
				defer fresh.release()
				_, current := fresh.read.Authority()
				if fresh.workspaceID == session.workspaceID && realtimeEpochAdvanced(previous, current) {
					session = fresh
					continue
				}
			}
		}
		if !writeAuthorizationReadFailure(w, r, err) {
			writeError(w, http.StatusForbidden, "You don't have access to this workspace")
		}
		return nil, false
	}
}

// A different journal generation cannot validate the original cursor.
func realtimeEpochAdvanced(previous, current string) bool {
	generation, value, ok := strings.Cut(previous, ":")
	next, number, found := strings.Cut(current, ":")
	if !ok || !found || generation == "" || generation != next {
		return false
	}
	before, err := strconv.ParseInt(value, 10, 64)
	after, nextErr := strconv.ParseInt(number, 10, 64)
	return err == nil && nextErr == nil && before >= 0 && after > before
}

func (s *server) checkRealtimeCredential(r *http.Request, session *realtimeSession) error {
	credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, cookieErr := r.Cookie(sessionCookieName)
	userID := authUser(r).ID
	var err error
	switch {
	case !ok || cookieErr != nil || credential.apiKey != nil || credential.userID != userID ||
		credential.sessionToken == "" || cookie.Value != credential.sessionToken:
		err = store.ErrAuthForbidden
	case strings.HasPrefix(userID, "app_"):
		// Application sessions additionally validate the installation.
		if err = s.issueReadCredentialValid(r.Context(), r); err == nil {
			err = session.read.ValidateMember(workspaceKey(r), userID)
		}
	default:
		err = session.read.ValidateRealtimeSession(r.Context(), workspaceKey(r), credential.sessionToken, userID)
	}
	return err
}

// Each roster uses a single source, including when a lagging replica must
// recover documents from SQL. Keep the original team policy for visibility.
func (s *server) sessionDocumentPresence(r *http.Request, session *realtimeSession, data domain.Bootstrap, values []domain.Presence) ([]domain.Presence, error) {
	ctx := r.Context()
	point, err := s.store.BeginPointAuthorization(ctx, workspaceKey(r), authUser(r).ID, nil, "documents")
	if err != nil {
		return nil, err
	}
	defer point.Close()
	if point.Workspace.ID != session.workspaceID || data.Workspace.ID != session.workspaceID {
		return nil, store.ErrAuthForbidden
	}
	visible := make(map[string]bool)
	filtered := make([]domain.Presence, 0, len(values))
	for _, value := range values {
		if ref := value.DocumentID; ref != "" {
			allowed, ok := visible[ref]
			if !ok {
				doc, found, err := point.PresenceDocument(ctx, ref)
				if err != nil {
					return nil, err
				}
				allowed = found && s.rosterDocumentVisible(r, data, doc)
				visible[ref] = allowed
			}
			if !allowed {
				continue
			}
		}
		filtered = append(filtered, value)
	}
	return filtered, point.Validate(ctx)
}

// writeSharedEventFrame already tried the common projection. Session
// streams never negotiate summaries, so use the dedicated projections once.
func (s *server) sessionEventFallback(r *http.Request, session *realtimeSession, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	if event.Type == "presence.updated" {
		access, err := s.resolveSyncAccess(r)
		if err != nil {
			return event, false, err
		}
		if access.WorkspaceID != session.workspaceID {
			return event, false, store.ErrAuthForbidden
		}
		data, query, err := access.RealtimePolicy()
		if err != nil {
			return event, false, err
		}
		projected, visible, err := s.projectPresenceRoster(r, event, data, query)
		if err != nil {
			return event, false, err
		}
		if err = s.issueReadCredentialValid(r.Context(), r); err != nil {
			return event, false, err
		}
		if err = access.Validate(r.Context()); err != nil {
			return event, false, err
		}
		return projected, visible, nil
	}
	check := func() (store.EventSourceVersion, string, error) {
		return s.store.InstalledEventVersion(r.Context(), workspaceKey(r), session.workspaceID)
	}
	before, epoch, err := check()
	if err != nil {
		return event, false, err
	}
	projected, visible, err := s.legacyPagedRealtimeEvent(r, event)
	if err != nil {
		return event, false, err
	}
	after, current, err := check()
	if err != nil {
		return event, false, err
	}
	if before != after || epoch != current {
		return event, false, store.ErrEventAccessStale
	}
	return projected, visible, nil
}

// liveDedicatedEvent authorizes and projects non-shared live SSE events
// (presence, notifications, personal events, agent tasks, coding sessions,
// loop runs, workspace preferences) purely from SQL snapshots and authzEpoch,
// completely independent of the installed workspace image.
func (s *server) liveDedicatedEvent(r *http.Request, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, bool, error) {
	if domain.RoutineCredentialEvent(event.Type) {
		return event, false, false, nil
	}
	forceRefresh := false
	for range 4 {
		projected, visible, err := s.liveDedicatedEventOnce(r, event, forceRefresh)
		if err == nil {
			return projected, visible, false, nil
		}
		if r.Context().Err() != nil {
			return event, false, false, r.Context().Err()
		}
		if databaseReadUnavailable(err) || isLostAuthorizationError(err) {
			return event, false, false, err
		}
		if errors.Is(err, store.ErrEventSourceBudget) || errors.Is(err, store.ErrMetadataWorkBudget) || errors.Is(err, store.ErrRecordJournalCoverage) || errors.Is(err, errRealtimeUnknownEvent) {
			return s.liveDedicatedResync(r, event)
		}
		if errors.Is(err, store.ErrEventAccessStale) || errors.Is(err, errRealtimeProjectionStale) {
			forceRefresh = true
			continue
		}
		return event, false, false, err
	}
	return s.liveDedicatedResync(r, event)
}

func (s *server) liveDedicatedResync(r *http.Request, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, bool, error) {
	for range 3 {
		access, _, workspaceID, epoch, err := s.resolveLiveViewerAccess(r, nil, true)
		if err != nil {
			if errors.Is(err, store.ErrEventAccessStale) && r.Context().Err() == nil {
				continue
			}
			return event, false, false, err
		}
		if err := s.validateLiveEpochAccess(r.Context(), access, workspaceID, epoch); err != nil {
			if errors.Is(err, errRealtimeProjectionStale) && r.Context().Err() == nil {
				continue
			}
			return event, false, false, err
		}
		created := event.CreatedAt
		if created.IsZero() {
			created = time.Now().UTC()
		}
		return domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: created}, true, true, nil
	}
	return event, false, false, errRealtimeProjectionStale
}

func (s *server) liveDedicatedEventOnce(r *http.Request, event domain.RealtimeEvent, forceRefresh bool) (domain.RealtimeEvent, bool, error) {
	access, policy, workspaceID, epoch, err := s.resolveLiveViewerAccess(r, nil, forceRefresh)
	if err != nil {
		return event, false, err
	}
	workspace := workspaceKey(r)
	validate := func() error {
		return s.validateLiveEpochAccess(r.Context(), access, workspaceID, epoch)
	}
	switch {
	case event.Type == "presence.updated":
		projected, err := s.livePresenceEvent(r, workspace, event, access, policy)
		if err != nil {
			return event, false, err
		}
		return projected, true, validate()

	case event.Type == "connected":
		return event, true, validate()

	case event.Type == "workspace_preferences.updated":
		event.Payload = json.RawMessage(`{"settingsChanged":true}`)
		return event, true, validate()

	case strings.HasPrefix(event.Type, "loop_run."):
		return event, true, validate()

	case event.Type == "notification.desktop_acknowledged":
		visible := (event.AggregateID != "" && event.AggregateID == access.PrincipalID) || (event.ActorID != "" && event.ActorID == access.PrincipalID)
		if visible {
			event = bareRealtimeEvent(event, nil)
		}
		return event, visible, validate()

	case event.Type == "notification.delivery_retried":
		visible := event.ActorID != "" && event.ActorID == access.PrincipalID
		if visible {
			event = bareRealtimeEvent(event, nil)
		}
		return event, visible, validate()

	case strings.HasPrefix(event.Type, "notification."):
		notification, err := s.store.NotificationRecord(r.Context(), workspace, access.PrincipalID, event.AggregateID)
		if errors.Is(err, sql.ErrNoRows) {
			return event, false, validate()
		}
		if err != nil {
			return event, false, err
		}
		event.Payload = enrichNotificationEvent(event.Payload, notification)
		return event, true, validate()

	case strings.HasPrefix(event.Type, "favorite."),
		strings.HasPrefix(event.Type, "favorite_folder."),
		strings.HasPrefix(event.Type, "subscription."),
		strings.HasPrefix(event.Type, "notifications."),
		strings.HasPrefix(event.Type, "draft."),
		strings.HasPrefix(event.Type, "drafts."),
		strings.HasPrefix(event.Type, "ai."),
		strings.HasPrefix(event.Type, "document.draft_") && event.Type != "document.draft_published":
		visible := event.ActorID != "" && event.ActorID == access.PrincipalID
		return event, visible, validate()

	case event.Type == "agent_task.updated":
		var payload struct {
			TaskID string `json:"taskId"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.TaskID == "" {
			return event, false, validate()
		}
		visible, err := s.liveAgentTaskVisible(r, workspace, workspaceID, payload.TaskID, access, policy)
		if err != nil {
			return event, false, err
		}
		return event, visible, validate()

	case strings.HasPrefix(event.Type, "coding_session."), event.Type == "coding.approval_requested":
		if event.AggregateID == "" {
			return event, false, validate()
		}
		visible, err := s.liveCodingSessionVisible(r, workspace, workspaceID, event.AggregateID, access, policy)
		if err != nil {
			return event, false, err
		}
		if visible && event.Type == "coding.approval_requested" {
			event = bareRealtimeEvent(event, nil)
		}
		return event, visible, validate()
	}
	return event, false, errRealtimeUnknownEvent
}

func (s *server) livePresenceEvent(r *http.Request, workspace string, event domain.RealtimeEvent, access store.EventAccess, policy *store.EventPolicySource) (domain.RealtimeEvent, error) {
	roster, err := s.realtime.presenceRoster(event)
	if err != nil {
		return event, err
	}
	var issueIDs, docRefs []string
	for _, item := range roster {
		if item.IssueID != "" {
			issueIDs = append(issueIDs, item.IssueID)
		}
		if item.DocumentID != "" {
			docRefs = append(docRefs, item.DocumentID)
		}
	}
	filtered := roster
	if len(issueIDs) > 0 || len(docRefs) > 0 {
		data, query, err := access.RealtimePolicy()
		if err != nil {
			return event, err
		}
		visibleIssues, docs, err := s.store.ReadLivePresenceVisibility(r.Context(), workspace, issueIDs, docRefs, query, policy)
		if err != nil {
			return event, err
		}
		filtered = make([]domain.Presence, 0, len(roster))
		for _, item := range roster {
			if item.IssueID != "" && !visibleIssues[item.IssueID] {
				continue
			}
			if item.DocumentID != "" {
				doc, ok := docs[item.DocumentID]
				if !ok || !s.rosterDocumentVisible(r, data, doc) {
					continue
				}
			}
			filtered = append(filtered, item)
		}
	}
	var key strings.Builder
	key.WriteString(event.ID + "|presence")
	for _, item := range filtered {
		key.WriteByte('|')
		key.WriteString(item.ClientID)
	}
	event.Payload = s.realtime.cachedPayload(key.String(), func() json.RawMessage {
		encoded, _ := json.Marshal(map[string]any{"presence": filtered})
		return encoded
	})
	return event, nil
}

func (s *server) liveAgentTaskVisible(r *http.Request, workspace, workspaceID, taskID string, access store.EventAccess, policy *store.EventPolicySource) (bool, error) {
	task, err := s.store.AgentTask(r.Context(), workspace, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	data, query, err := access.RealtimePolicy()
	if err != nil {
		return false, err
	}
	if !agentTaskVisibleToViewer(task, data.Viewer, data.ViewerRole) {
		return false, nil
	}
	switch task.ResourceType {
	case "", "issue":
		if task.IssueID == "" {
			return false, nil
		}
		src, err := s.store.ReadLiveRealtimeIssueSource(r.Context(), workspace, workspaceID, []string{task.IssueID}, false)
		if err != nil {
			return false, err
		}
		return src.Visible(query, task.IssueID), nil
	case "document":
		doc, _, _, missing, err := s.store.ReadLiveRealtimeDocument(r.Context(), workspace, task.ResourceID, false, false, policy)
		if err != nil || missing || doc == nil {
			return false, err
		}
		return realtimeDocumentRole(s, data, *doc) != "none" && !apiKeyDocumentOutsideScope(r, data, *doc), nil
	case "project":
		teams, _, err := s.store.ReadRealtimeProjectTeams(r.Context(), workspace, []string{task.ResourceID})
		if err != nil {
			return false, err
		}
		projectTeams, ok := teams[task.ResourceID]
		if !ok {
			return false, nil
		}
		if query.AllowedTeamIDs != nil && !slices.ContainsFunc(projectTeams, func(id string) bool { return slices.Contains(query.AllowedTeamIDs, id) }) {
			return false, nil
		}
		return query.Access == nil || query.Access.Admin || len(projectTeams) == 0 ||
			slices.ContainsFunc(projectTeams, func(id string) bool { return slices.Contains(query.Access.VisibleTeamIDs, id) }), nil
	case codingEnvironmentAnchorResource:
		return workspaceAdminRole(data.ViewerRole) || data.Viewer.App, nil
	}
	if codingAnchorResource(task) {
		return codingAnchorAccess(data.Viewer, data.ViewerRole, task) == nil, nil
	}
	return false, nil
}

func (s *server) liveCodingSessionVisible(r *http.Request, workspace, workspaceID, sessionID string, access store.EventAccess, policy *store.EventPolicySource) (bool, error) {
	session, err := s.store.CodingSession(r.Context(), workspace, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	data, _, err := access.RealtimePolicy()
	if err != nil {
		return false, err
	}
	creator := data.Viewer.ID != "" && data.Viewer.ID == session.CreatorID
	if !creator && (data.ViewerRole == "guest" || session.AgentSessionID == "" && !workspaceAdminRole(data.ViewerRole)) {
		return false, nil
	}
	if session.AgentSessionID == "" {
		return true, nil
	}
	return s.liveAgentTaskVisible(r, workspace, workspaceID, session.AgentSessionID, access, policy)
}
