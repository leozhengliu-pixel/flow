package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func pagedRealtimeRequest(r *http.Request) bool {
	// Realtime payloads have the same wire contract for both clients. Never
	// retain a full workspace for an SSE connection or hydrate it on heartbeats.
	return strings.HasPrefix(r.URL.Path, "/api/realtime/")
}

func (s *server) pagedRealtimeMetadata(r *http.Request) (domain.Bootstrap, store.IssueRecordQuery, error) {
	return s.issueRecordsQuery(r)
}

func (s *server) pagedPresence(r *http.Request, values []domain.Presence) ([]domain.Presence, error) {
	data, query, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		return nil, err
	}
	return s.pagedPresenceFor(r, data, query, values)
}

// pagedPresenceFor filters a roster with the viewer's metadata already read.
// It never changes values (a roster decoded once is shared by every stream).
func (s *server) pagedPresenceFor(r *http.Request, data domain.Bootstrap, query store.IssueRecordQuery, values []domain.Presence) ([]domain.Presence, error) {
	ids := []string{}
	documents := 0
	for _, presence := range values {
		if presence.IssueID != "" {
			ids = append(ids, presence.IssueID)
		}
		if presence.DocumentID != "" {
			documents++
		}
	}
	if len(ids) == 0 && documents == 0 {
		// Nobody is on an issue or a document: everyone may see the whole roster (shared, unchanged).
		return values, nil
	}
	if len(ids) > 0 {
		visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, ids)
		if err != nil {
			return nil, err
		}
		data.Issues = slices.Clip(data.Issues)
		for id := range visible {
			data.Issues = append(data.Issues, domain.Issue{ID: id})
		}
	}
	// Every header has its own read lifetime, but the roster shares a
	// single viewer policy. Keep only that policy between headers.
	var batch documentRoleBatch
	visibleDocument := func(doc domain.Document) bool {
		if documents == 1 {
			return s.rosterDocumentVisible(r, data, doc)
		}
		if batch.viewer == nil {
			key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
			batch.viewer = store.NewDocumentRoleEvaluator(data, &key)
		}
		return batch.viewer.WithinKeyTeams(doc) && s.resolveDocumentRole(r.Context(), data, doc, &batch) != "none"
	}
	if session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession); session != nil && documents > 0 {
		var err error
		values, err = s.sessionDocumentPresence(r, session, data, values)
		if err != nil {
			return nil, err
		}
	} else if s.store.BoundedMetadataEnabled() {
		var readErr error
		values = slices.DeleteFunc(slices.Clone(values), func(item domain.Presence) bool {
			if item.DocumentID == "" || readErr != nil {
				return false
			}
			read, found, err := s.store.BeginPresenceDocumentRead(r.Context(), workspaceKey(r), item.DocumentID)
			if err != nil {
				readErr = err
				return true
			}
			if !found {
				return true
			}
			defer read.Close()
			return !read.Found || !visibleDocument(read.Document)
		})
		if readErr != nil {
			return nil, readErr
		}
	} else {
		values = slices.DeleteFunc(slices.Clone(values), func(item domain.Presence) bool {
			if item.DocumentID == "" {
				return false
			}
			document, ok := s.store.DocumentByID(workspaceKey(r), item.DocumentID)
			return !ok || !visibleDocument(document)
		})
	}
	return filterPresenceForViewer(data, values), nil
}

func (s *server) rosterDocumentVisible(r *http.Request, data domain.Bootstrap, document domain.Document) bool {
	// A stored role and the development viewer bypass the normal key check.
	if (s.authDisabled || data.DocumentRolesProjected) && apiKeyDocumentOutsideScope(r, data, document) {
		return false
	}
	return s.requestDocumentRole(r.Context(), data, document) != "none"
}

func (s *server) pagedRealtimeEvent(r *http.Request, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	frame, handled, err := s.sharedEventFrame(r, event)
	if handled {
		defer frame.Close()
		if err != nil || !frame.Visible() {
			return event, false, err
		}
		projected, err := frame.Event()
		return projected, err == nil, err
	}
	projected, visible, err := s.legacyPagedRealtimeEvent(r, event)
	if err != nil || !visible || !s.negotiatedSummaryRequest(r) || ephemeralRealtimeEvent(event.Type) {
		return projected, visible, err
	}
	access, err := s.resolveSyncAccess(r)
	if err != nil {
		return event, false, err
	}
	encoding := &realtimeJSONEncoding{ctx: r.Context(), budget: s.realtime.budget}
	defer encoding.close()
	raw, err := encoding.marshal(projected)
	if err != nil {
		return event, false, err
	}
	frame, err = summarizeEventFrame(r.Context(), s.realtime.budget, EventFrame{encoded: raw, id: event.ID, visible: true}, access.AuthzEpoch)
	if err != nil {
		return event, false, err
	}
	defer frame.Close()
	if err = access.Validate(r.Context()); err != nil {
		return event, false, err
	}
	projected, err = frame.Event()
	return projected, err == nil, err
}

func (s *server) legacyPagedRealtimeEvent(r *http.Request, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	// Older nodes or replay buffers may still send credential telemetry. Reject
	// it before any workspace permission/directory projection is attempted.
	if domain.RoutineCredentialEvent(event.Type) {
		return event, false, nil
	}
	if event.Type == "agent_task.replied" {
		// An agent replied in an issue thread; viewers of the issue refresh their Inbox.
		return event, s.pagedIssueVisible(r, event.AggregateID), nil
	}
	if event.Type == "agent_task.updated" {
		var payload struct {
			TaskID string `json:"taskId"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.TaskID == "" {
			return event, false, nil
		}
		if s.store.BoundedMetadataEnabled() {
			visible, err := s.boundedAgentTaskRealtimeVisible(r, payload.TaskID)
			return event, visible, err
		}
		return event, s.agentTaskRealtimeVisible(r, payload.TaskID), nil
	}
	if strings.HasPrefix(event.Type, "coding_session.") {
		// The payload names the session's issue, phase and state: only viewers
		// who may open the session (GET /api/coding/sessions/{id}) get it.
		visible, err := s.readCodingSessionVisibility(r, event.AggregateID)
		return event, visible, err
	}
	if event.Type == "workspace_preferences.updated" {
		metadata, ok := s.store.WorkspaceSettingsMetadata(workspaceKey(r))
		if !ok {
			return event, false, nil
		}
		if !s.authDisabled {
			_, status, err := s.store.WorkspaceRole(r.Context(), metadata.Workspace.ID, authUser(r).ID)
			if err != nil || status != "active" {
				return event, false, err
			}
		}
		// Clients refresh the small settings endpoint. Do not project unrelated
		// entity collections or include arbitrary preference payloads in SSE.
		event.Payload = json.RawMessage(`{"settingsChanged":true}`)
		return event, true, nil
	}
	if strings.HasPrefix(event.Type, "loop_run.") {
		// Run progress is a small signal ({loopId, runId, status}); members
		// refetch the run. Skip the workspace projection for it.
		if s.authDisabled {
			return event, true, nil
		}
		visible, err := s.loopRunRealtimeVisible(r, event)
		return event, visible, err
	}
	data, query, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		return event, false, err
	}
	if strings.HasPrefix(event.Type, "integration.") {
		event.Payload = redactIntegrationEvent(event.Payload)
	}
	// The viewer's own records: favorites, subscriptions, notification batches, drafts and AI
	// conversations (a draft's or a conversation's payload carries its content).
	if strings.HasPrefix(event.Type, "favorite.") || strings.HasPrefix(event.Type, "favorite_folder.") || strings.HasPrefix(event.Type, "subscription.") || strings.HasPrefix(event.Type, "notifications.") ||
		strings.HasPrefix(event.Type, "draft.") || strings.HasPrefix(event.Type, "drafts.") || strings.HasPrefix(event.Type, "ai.") {
		return event, event.ActorID == data.Viewer.ID || s.authDisabled && event.ActorID == "", nil
	}
	if strings.HasPrefix(event.Type, "notification.") && event.Type != "notification.desktop_acknowledged" && event.Type != "notification.delivery_retried" {
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
			payload, err := s.keyNotificationEventPayload(r, key, query.Workspace, data.Viewer.ID, event)
			event.Payload = payload
			return event, payload != nil, err
		}
		notification, err := s.store.NotificationRecord(r.Context(), query.Workspace, data.Viewer.ID, event.AggregateID)
		if errors.Is(err, sql.ErrNoRows) {
			return event, false, nil
		}
		if err != nil {
			return event, false, err
		}
		if readable, err := s.notificationReadable(r.Context(), query.Workspace, data.Viewer.ID, event.AggregateID); err != nil || !readable {
			return event, false, err
		}
		event.Payload = enrichNotificationEvent(event.Payload, notification)
		return event, true, nil
	}
	if event.Type == "presence.updated" {
		return s.projectPresenceRoster(r, event, data, query)
	}
	if event.Type == "issue.deleted" {
		// The rows are gone, so visibility is decided from the team and grants the
		// delete recorded in the payload. No entry, or no match, sends nothing.
		ids := visibleDeletedIssueIDs(event, query)
		if len(ids) == 0 {
			return event, false, nil
		}
		event.AggregateID = readableAggregate(event.AggregateID, ids)
		return pagedIssueIDsEvent(event, ids, nil, map[string]any{"deleted": true}), true, nil
	}
	if event.Type == "issue.batch_updated" {
		return s.pagedBatchEvent(r, data, query, event)
	}
	if pagedIssuePermissionEvent(event.Type) {
		visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, []string{event.AggregateID})
		if err != nil {
			return event, false, err
		}
		if !visible[event.AggregateID] {
			// The viewer lost access: tell the client to drop the row.
			access, recorded := recordedIssueAccess(event.Payload)
			withdrawn, unknown := withdrawnIssueIDs(access, recorded, query, []string{event.AggregateID})
			if unknown {
				return unnamedWithdrawalEvent(event), true, nil
			}
			if len(withdrawn) == 0 {
				return event, false, nil
			}
			return pagedIssueIDsEvent(event, nil, withdrawn, nil), true, nil
		}
	} else if strings.Contains(event.Type, "permission") && !strings.HasPrefix(event.Type, "issue.") {
		// Document and other permission changes carry subject lists the viewer may
		// not see: send the bare signal, clients reload the affected metadata. A
		// viewer who cannot open the document (any more) is not told which one.
		if s.store.BoundedMetadataEnabled() && strings.HasPrefix(event.Type, "document.") {
			allowed, err := s.boundedLegacyDocumentPresenceAllowed(r, event.AggregateID)
			if err != nil {
				return event, false, err
			}
			if !allowed {
				return anonymousRealtimeEvent(event), true, nil
			}
		} else if strings.HasPrefix(event.Type, "document.") && !s.documentPresenceAllowed(r, event.AggregateID) {
			return anonymousRealtimeEvent(event), true, nil
		}
		return bareRealtimeEvent(event, nil), true, nil
	}
	if strings.HasPrefix(event.Type, "document.") && event.AggregateID != "" {
		if s.store.BoundedMetadataEnabled() {
			return s.boundedPagedDocumentEvent(r, data, event)
		}
		projected, visible := s.pagedDocumentEvent(r, data, event)
		return projected, visible, nil
	}
	if strings.HasPrefix(event.Type, "issue.") || strings.HasPrefix(event.Type, "comment.") || strings.HasPrefix(event.Type, "attachment.") {
		if strings.HasPrefix(event.Type, "comment.") && slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == event.AggregateID }) {
			return event, realtimeEventVisible(data, event), nil
		}
		visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, []string{event.AggregateID})
		if err != nil || !visible[event.AggregateID] {
			return event, false, err
		}
		// Replace the entity envelope with the current authorized projection.
		issue, err := s.store.IssueRecord(r.Context(), query.Workspace, event.AggregateID)
		if err != nil {
			return event, false, err
		}
		projected, err := s.projectIssueRecordReferences(r, data, query, []domain.Issue{issue})
		if err != nil {
			return event, false, err
		}
		event.Payload, _ = json.Marshal(projectedIssuePayload(event, projected[0]))
		return event, true, nil
	}
	if projected, visible, decided, err := s.pagedPulseSourceEvent(r, data, event); decided {
		return projected, visible, err
	}
	if strings.HasPrefix(event.Type, "project.") || strings.HasPrefix(event.Type, "project_update.") || strings.HasPrefix(event.Type, "initiative.") || strings.HasPrefix(event.Type, "initiative_update.") {
		// A relation or update the Pulse sources do not index: as before, the
		// stream's metadata holds no projects or initiatives to check it against.
		return event, false, nil
	}
	// Every other kind follows the read rule of the record it names
	// (realtime_event_policy.go); its payload is never forwarded as it is.
	if s.store.BoundedMetadataEnabled() {
		return s.boundedPagedPolicyEvent(r, data, query, event)
	}
	projected, visible := s.pagedPolicyEvent(r, data, query, event)
	return projected, visible, nil
}

func (s *server) pagedIssueVisible(r *http.Request, id string) bool {
	visible, _ := s.readPagedIssueVisibility(r, id)
	return visible
}

func (s *server) readPagedIssueVisibility(r *http.Request, id string) (bool, error) {
	_, query, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		return false, err
	}
	visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, []string{id})
	return err == nil && visible[id], err
}

func (s *server) writePresenceResponse(w http.ResponseWriter, r *http.Request, presence []domain.Presence) {
	if pagedRealtimeRequest(r) {
		var err error
		presence, err = s.pagedPresence(r, presence)
		if err != nil {
			if s.store.BoundedMetadataEnabled() && (r.Context().Err() != nil || errors.Is(err, store.ErrMetadataWorkBudget) ||
				errors.Is(err, store.ErrMetadataPageBudget) || errors.Is(err, store.ErrBoundedMetadataCoverage)) {
				writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
				return
			}
			issueRecordsError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, presence)
}

// keyNotificationEventPayload is the payload for a key limited to selected
// teams: the notification as the same key's Inbox lists it, or nil.
func (s *server) keyNotificationEventPayload(r *http.Request, key domain.APIKey, workspace, userID string, event domain.RealtimeEvent) (json.RawMessage, error) {
	if s.store.BoundedMetadataEnabled() {
		access, err := s.store.ResolveAccess(r.Context(), workspace, userID, &key)
		if err != nil {
			return nil, err
		}
		read, err := s.store.BeginNotificationVisibilityRead(r.Context(), access)
		if err != nil {
			return nil, err
		}
		defer read.Close()
		notification, visible, err := read.Notification(event.AggregateID)
		if err != nil || !visible {
			return nil, err
		}
		return enrichNotificationEvent(event.Payload, notification), nil
	}
	notification, err := s.store.NotificationRecord(r.Context(), workspace, userID, event.AggregateID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	view, err := s.store.PagedWorkspaceMetadata(r.Context(), workspace, userID)
	if err != nil {
		return nil, err
	}
	filterBootstrapForAPIKey(&view, r)
	view.Notifications = []domain.Notification{notification}
	if err := s.filterPreferenceIssueTeams(r, &view); err != nil || len(view.Notifications) == 0 {
		return nil, err
	}
	store.RedactUserTeams(&notification.Actor, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
	return enrichNotificationEvent(event.Payload, notification), nil
}

// loopRunRealtimeVisible reports whether the viewer may open the loop that a
// run event names. The streams share the read of the loop.
func (s *server) loopRunRealtimeVisible(r *http.Request, event domain.RealtimeEvent) (bool, error) {
	data, err := s.loopAccessData(r)
	if err != nil {
		return false, err
	}
	rule := realtimeRule{fields: []string{"loops"}}
	var loop realtimeRecord
	found := false
	if s.store.BoundedMetadataEnabled() {
		loop, found, err = s.boundedRealtimeRecordFor(r, data, rule, event)
	} else {
		loop, found = s.realtimeRecordFor(r, data, rule, event)
	}
	if err != nil || !found {
		return false, err
	}
	return s.loopReadable(&data, domain.Loop{ID: event.AggregateID, TeamID: loop.TeamID}), nil
}

func enrichNotificationEvent(raw json.RawMessage, notification domain.Notification) json.RawMessage {
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	if payload == nil {
		payload = map[string]any{}
	}
	payload["entity"] = notification
	encoded, _ := json.Marshal(payload)
	return encoded
}

// agentTaskRealtimeVisible reports whether the stream's viewer may see a push
// for an agent session. The stream's projection carries issue access only, so
// a document or project session is checked against its resource directly
// (cheaply: chunks of a streamed reply each push one event).
func (s *server) agentTaskRealtimeVisible(r *http.Request, taskID string) bool {
	workspace := workspaceKey(r)
	if workspace == "" {
		if metadata, ok := s.store.WorkspaceSettingsMetadata(""); ok {
			workspace = metadata.Workspace.URLKey
		}
	}
	task, err := s.store.AgentTask(r.Context(), workspace, taskID)
	if err != nil {
		return false
	}
	switch task.ResourceType {
	case "document":
		if viewer := authUser(r); viewer.App && task.AppUserID != viewer.ID {
			return false
		}
		return s.documentPresenceAllowed(r, task.ResourceID)
	case "project":
		if viewer := authUser(r); viewer.App && task.AppUserID != viewer.ID {
			return false
		}
		project, ok := s.store.ProjectByID(workspace, task.ResourceID)
		if !ok {
			return false
		}
		_, query, err := s.pagedRealtimeMetadata(r)
		if err != nil {
			return false
		}
		access := query.Access
		return access == nil || access.Admin || len(project.TeamIDs) == 0 || slices.ContainsFunc(project.TeamIDs, func(id string) bool { return slices.Contains(access.VisibleTeamIDs, id) })
	}
	_, _, err = s.authorizedAgentTask(r, taskID, false)
	return err == nil
}

// codingSessionRealtimeVisible applies the read rule of a coding session
// (codingSessionAccess) to a coding_session.* push: a guest sees only their
// own sessions, everyone else the sessions whose anchor task they can see.
func (s *server) codingSessionRealtimeVisible(r *http.Request, sessionID string) bool {
	visible, _ := s.readCodingSessionVisibility(r, sessionID)
	return visible
}

func (s *server) readCodingSessionVisibility(r *http.Request, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	workspace := workspaceKey(r)
	if workspace == "" {
		if metadata, ok := s.store.WorkspaceSettingsMetadata(""); ok {
			workspace = metadata.Workspace.URLKey
		}
	}
	session, err := s.store.CodingSession(r.Context(), workspace, sessionID)
	if err == nil {
		err = s.lookupCodingSessionAnchor(r, session, false)
	}
	if err != store.ErrCodingNotFound && accessReadFailed(err) {
		return false, err
	}
	return err == nil, nil
}

// maxBatchProjection caps how many projected issues a batch event carries;
// larger batches send ids and clients refetch just those issues.
const maxBatchProjection = 50

func pagedIssuePermissionEvent(eventType string) bool {
	switch eventType {
	case "issue.permissions_updated", "issue.permission_updated", "issue.permission_deleted", "issue.shared", "issue.unshared":
		return true
	}
	return false
}

// deletedIssueAccess is what an issue.deleted event keeps of a trashed issue's
// visibility rules: its team plus its own and inherited issue grants.
type deletedIssueAccess struct {
	ID     string                `json:"id"`
	TeamID string                `json:"teamId"`
	Grants []deletedIssueSubject `json:"grants,omitempty"`
	// Unlisted says that there were more grants than an event records.
	Unlisted bool `json:"unlisted,omitempty"`
}

type deletedIssueSubject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func deletedIssueAccessEntries(data *domain.Bootstrap, ids []string) []deletedIssueAccess {
	entries := make([]deletedIssueAccess, 0, len(ids))
	for _, id := range ids {
		entry := deletedIssueAccess{ID: id}
		seen := map[string]bool{}
		// Grants are inherited by sub-issues, so walk up through every ancestor.
		for current := id; current != "" && !seen[current]; {
			seen[current] = true
			index := issueIndexByID(data, current)
			if index < 0 {
				break
			}
			issue := data.Issues[index]
			if current == id {
				entry.TeamID = issue.Team.ID
			}
			for _, grant := range issue.Permissions {
				entry.Grants = append(entry.Grants, deletedIssueSubject{Type: grant.SubjectType, ID: grant.SubjectID})
			}
			current = ""
			if issue.ParentID != nil {
				current = *issue.ParentID
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// visibleDeletedIssueIDs keeps the deleted ids this viewer could read, applying
// the same team/grant rules as the issue record queries.
func visibleDeletedIssueIDs(event domain.RealtimeEvent, query store.IssueRecordQuery) []string {
	entries, _ := recordedIssueAccess(event.Payload)
	return issueIDsReadableUnder(entries, query)
}

// readableAggregate names an event after its issue, or after the first
// readable one when the viewer may not know that issue.
func readableAggregate(aggregateID string, readable []string) string {
	if slices.Contains(readable, aggregateID) {
		return aggregateID
	}
	return readable[0]
}

// issueIDsReadableUnder keeps the issues that the viewer can read under the
// team and grants of their entries.
func issueIDsReadableUnder(entries []deletedIssueAccess, query store.IssueRecordQuery) []string {
	access := query.Access
	ids := []string{}
	for _, entry := range entries {
		if access != nil {
			if slices.Contains(access.ArchivedTeamIDs, entry.TeamID) {
				continue
			}
			if !access.Admin && !slices.Contains(access.VisibleTeamIDs, entry.TeamID) && !slices.ContainsFunc(entry.Grants, func(grant deletedIssueSubject) bool {
				switch grant.Type {
				case "user":
					return grant.ID == access.UserID
				case "workspace":
					return grant.ID == "" || grant.ID == access.WorkspaceID || grant.ID == query.Workspace
				case "team":
					return slices.Contains(access.VisibleTeamIDs, grant.ID)
				}
				return false
			}) {
				continue
			}
		}
		if query.AllowedTeamIDs != nil && !slices.Contains(query.AllowedTeamIDs, entry.TeamID) {
			continue
		}
		ids = append(ids, entry.ID)
	}
	return ids
}

// pagedIssueIDsEvent rebuilds an event with an ids-only payload: issueIds are
// the issues it affects, removedIssueIds the ones the viewer must drop.
func pagedIssueIDsEvent(event domain.RealtimeEvent, issueIDs, removed []string, extra map[string]any) domain.RealtimeEvent {
	event.Payload, _ = json.Marshal(pagedIssueIDsPayload(issueIDs, removed, extra))
	return event
}

func pagedIssueIDsPayload(issueIDs, removed []string, extra map[string]any) map[string]any {
	payload := map[string]any{}
	for key, value := range extra {
		payload[key] = value
	}
	if len(issueIDs) > 0 {
		payload["issueIds"] = issueIDs
	}
	if len(removed) > 0 {
		payload["removedIssueIds"] = removed
		if _, ok := payload["issueIds"]; !ok {
			payload["issueIds"] = removed
		}
	}
	return payload
}

// pagedBatchEvent narrows a bulk update to the issues this viewer can see.
// Hidden ids become removedIssueIds (the batch may have moved them out of view)
// and visible ones are projected inline up to maxBatchProjection, else listed
// for a targeted refetch.
func (s *server) pagedBatchEvent(r *http.Request, data domain.Bootstrap, query store.IssueRecordQuery, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	var input struct {
		IssueIDs     []string `json:"issueIds"`
		LabelCascade bool     `json:"labelCascade"`
	}
	_ = json.Unmarshal(event.Payload, &input)
	visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, input.IssueIDs)
	if err != nil {
		return event, false, err
	}
	shown, hidden := []string{}, []string{}
	for _, id := range input.IssueIDs {
		if visible[id] {
			shown = append(shown, id)
		} else if !input.LabelCascade {
			hidden = append(hidden, id)
		}
	}
	access, recorded := recordedIssueAccess(event.Payload)
	hidden, unknown := withdrawnIssueIDs(access, recorded, query, hidden)
	if unknown {
		return unnamedWithdrawalEvent(event), true, nil
	}
	if (recorded || input.LabelCascade) && len(shown)+len(hidden) == 0 {
		return event, false, nil
	}
	extra := map[string]any{}
	if !input.LabelCascade && len(shown) > 0 && len(shown) <= maxBatchProjection {
		issues := make([]domain.Issue, 0, len(shown))
		for _, id := range shown {
			issue, err := s.store.IssueRecord(r.Context(), query.Workspace, id)
			if err != nil {
				issues = nil
				break
			}
			issues = append(issues, issue)
		}
		if issues != nil {
			if projected, err := s.projectIssueRecordReferences(r, data, query, issues); err == nil {
				extra["issues"] = projected
			}
		}
	}
	return pagedIssueIDsEvent(event, shown, hidden, extra), true, nil
}

func (s *server) projectPresenceRoster(r *http.Request, event domain.RealtimeEvent, data domain.Bootstrap, query store.IssueRecordQuery) (domain.RealtimeEvent, bool, error) {
	// The roster is decoded once per event, and each distinct filtered roster encoded once.
	roster, err := s.realtime.presenceRoster(event)
	if err != nil {
		return event, false, err
	}
	filtered, err := s.pagedPresenceFor(r, data, query, roster)
	if err != nil {
		return event, false, err
	}
	// Keyed by exactly the entries kept: viewers who see the same ones share the encoding.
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
	return event, true, nil
}
