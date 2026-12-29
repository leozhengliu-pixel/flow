package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Lightweight public REST reads (the reference app's teams, users, workflowStates,
// issueLabels, cycles, projects, projectMilestones, initiatives, documents,
// comments, attachments, customers, customerNeeds, releases, webhooks, viewer
// and organization queries). Lists return connections (public_api_pagination.go)
// and accept `filter` objects (public_api_filter.go). Visibility comes from
// the same per-user metadata projection as the web client, narrowed by API
// key team restrictions and application scopes.

// publicMetadata loads the caller's projected workspace metadata.
func (s *server) publicMetadata(w http.ResponseWriter, r *http.Request) (domain.Bootstrap, bool) {
	return s.publicMetadataFrom(w, r, s.store.PagedWorkspaceMetadata)
}

func (s *server) publicMetadataFrom(w http.ResponseWriter, r *http.Request, read func(context.Context, string, string) (domain.Bootstrap, error)) (domain.Bootstrap, bool) {
	key := workspaceKey(r)
	if key == "" && !s.authDisabled {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
		return domain.Bootstrap{}, false
	}
	if s.authDisabled {
		data, ok := s.store.WorkspaceMetadata(key)
		if !ok {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
			return data, false
		}
		data.ViewerRole = "admin"
		return data, true
	}
	data, handedOff := takePagedMetadata(r, key, authUser(r).ID)
	var err error
	if !handedOff {
		if !acquireProjection(r) {
			if retryAfter, refused := projectionRefused(r); refused {
				if isPublicDirectoryRequest(r) {
					logDirectoryProjectionRefusal(r)
				}
				writeProjectionBusy(w, retryAfter)
			}
			return data, false
		}
		data, err = read(r.Context(), key, authUser(r).ID)
	}
	if err != nil {
		if writeStoreReadUnavailable(w, err) || s.writePolicyMoved(w, r, &err) {
			return data, false
		}
		if errors.Is(err, store.ErrAuthForbidden) {
			writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
		} else {
			writeAPIStoreFailure(w, err, "Could not load workspace data")
		}
		return data, false
	}
	if r.URL.Path == "/api/teams" || r.URL.Path == "/api/workflow-states" {
		store.OmitAdminPrivateTeamsFromDirectory(&data)
	}
	filterBootstrapForAPIKey(&data, r)
	if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
		issueRecordsError(w, err)
		return domain.Bootstrap{}, false
	}
	return data, true
}

func visibleTeamSet(data domain.Bootstrap) map[string]domain.Team {
	teams := make(map[string]domain.Team, len(data.Teams))
	for _, team := range data.Teams {
		teams[team.ID] = team
	}
	return teams
}

func teamRelation(teams map[string]domain.Team, id string) any {
	team, ok := teams[id]
	if !ok {
		return filterRelation(id, nil)
	}
	return filterRelation(team.ID, map[string]any{"key": team.Key, "name": team.Name})
}

func userRelation(user *domain.User) any {
	if user == nil || user.ID == "" {
		return nil
	}
	return filterRelation(user.ID, map[string]any{"name": user.Name, "displayName": user.DisplayName, "email": user.Email})
}

// writeConnection applies filter + pagination and writes the connection.
func writeConnection[T any](w http.ResponseWriter, r *http.Request, items []T, fields map[string]func(T) any, key func(T, string) pageKey, orderings ...string) {
	writeCheckedConnection(w, r, items, fields, key, nil, orderings...)
}

func writeCheckedConnection[T any](w http.ResponseWriter, r *http.Request, items []T, fields map[string]func(T) any, key func(T, string) pageKey, check func([]T) error, orderings ...string) {
	args, err := parsePageArgs(r, orderings...)
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	filtered, err := applyResourceFilter(items, r.URL.Query().Get("filter"), typedFields(fields))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, err.Error())
		return
	}
	page := paginateConnection(filtered, func(item T) pageKey { return key(item, args.OrderBy) }, args)
	if check != nil {
		if err := check(page.Nodes); err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, page)
}

func includeArchived(r *http.Request) bool {
	value := strings.TrimSpace(r.URL.Query().Get("includeArchived"))
	return value == "true" || value == "1"
}

func queryValues(r *http.Request, name string) []string {
	return splitQueryValues(r.URL.Query().Get(name))
}

// GET /api/viewer

type viewerApplication = publicapi.ViewerApplication

type viewerResponse = publicapi.Viewer

func (s *server) getViewer(w http.ResponseWriter, r *http.Request) {
	user := requestActor(s, r)
	response := viewerResponse{User: user, Actor: "user", Authentication: "session"}
	if user.App {
		response.Actor = "app"
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		if apiKeyTeamRestrictionSelected(key) {
			store.RedactUserTeams(&response.User, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
		}
		response.Authentication = "apiKey"
		if key.OAuthClientID != "" || key.AuthorizationID != "" || key.GrantType != "" || key.Actor == "app" {
			response.Authentication = "oauth"
			response.Application = &viewerApplication{ClientID: key.OAuthClientID}
		}
		if key.Actor == "app" {
			response.Actor = "app"
		}
		response.Scopes = key.Scopes
		if response.Scopes == nil {
			response.Scopes = []string{"read", "write"}
		}
		if apiKeyTeamRestrictionSelected(key) {
			response.TeamIDs = slices.Clone(key.TeamIDs)
		}
		response.ExpiresAt = key.ExpiresAt
	}
	if workspaceKey(r) != "" {
		if data, ok := s.workspaceReadMetadata(r); ok {
			workspace := data.Workspace
			response.Workspace = &workspace
			if s.authDisabled {
				response.Role = "admin"
			} else if role, status, err := s.store.WorkspaceRole(r.Context(), workspace.ID, user.ID); err == nil && status == "active" {
				response.Role = role
			}
			if response.Application != nil {
				for _, application := range data.OAuthApplications {
					if application.ClientID == response.Application.ClientID {
						response.Application.Name = application.Name
					}
				}
			}
		}
	}
	s.writeIssueRead(w, r, response)
}

// GET /api/organization

type organizationResponse = publicapi.Organization

func (s *server) getOrganization(w http.ResponseWriter, r *http.Request) {
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	active := 0
	for _, user := range data.Users {
		if user.Active && !user.App {
			active++
		}
	}
	writeJSON(w, http.StatusOK, organizationResponse{Workspace: data.Workspace, UserCount: active, TeamCount: len(data.Teams)})
}

// Bounded directories use a matching handoff or project the installed
// generation with the viewer's live role and grants. Development reads use
// the original unprojected fields.
const (
	publicDirectoryTeams  = "teams"
	publicDirectoryUsers  = "users"
	publicDirectoryStates = "states"
)

// publicDirectoryFields are the installed fields each development directory
// reads; the workspace and viewer are always selected.
var publicDirectoryFields = map[string][]string{
	publicDirectoryTeams:  {"teams", "teamParents"},
	publicDirectoryUsers:  {"users", "members"},
	publicDirectoryStates: {"teams", "teamSettings", "states"},
}

// logDirectoryRefusal logs a refused directory read with the stage that
// refused it (phase) and, for a budget refusal, the budget (budget_scope).
func logDirectoryRefusal(r *http.Request, phase, cause string, attrs ...any) {
	slog.WarnContext(r.Context(), "directory read refused", append([]any{"route", r.URL.Path, "request_id", serverRequestIDFrom(r.Context()),
		"phase", phase, "cause", cause}, attrs...)...)
}

func isPublicDirectoryRequest(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/teams", "/api/users", "/api/workflow-states", "/api/issue-labels":
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	default:
		return false
	}
}

func directoryRefusalCause(err error) string {
	if errors.Is(err, store.ErrResourceAccessChanged) {
		return "resource_access_changed"
	}
	if code := authorizationErrorCode(err); code != "unknown" {
		return code
	}
	if store.IsDatabaseConnectionError(err) {
		return "database_connection"
	}
	if errors.Is(err, store.ErrDatabaseWriteBusy) {
		return "database_busy"
	}
	return "database_unavailable"
}

func logDirectoryProjectionRefusal(r *http.Request) {
	cause, attrs := "projection_admission", projectionGateLogAttrs
	if hold, ok := r.Context().Value(projectionHoldKey{}).(*projectionHold); ok {
		hold.mu.Lock()
		if err := hold.authorizationErr; authorizationRetryAfter(err) > 0 {
			cause, attrs = authorizationErrorCode(err), workBudgetLogAttrs(err)
		}
		hold.mu.Unlock()
	}
	logDirectoryRefusal(r, telemetry.Authorization.String(), cause, attrs...)
}

func publicDirectoryError(w http.ResponseWriter, r *http.Request, err error) {
	if deferAuthorizationRetry(r, err) {
		return
	}
	if storeReadRetryAfter(err) > 0 {
		if apiErrorRequest(w) == nil {
			logDirectoryRefusal(r, "handler", directoryRefusalCause(err), workBudgetLogAttrs(err)...)
		}
		writeStoreReadUnavailable(w, err)
		return
	}
	switch {
	case errors.Is(err, store.ErrBoundedMetadataCoverage) || authorizationRetryAfter(err) > 0:
		logDirectoryRefusal(r, "handler", directoryRefusalCause(err), workBudgetLogAttrs(err)...)
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeAPIError(w, http.StatusServiceUnavailable, apiErrorUnavailable, "Workspace snapshot is busy; retry later")
	case errors.Is(err, store.ErrAuthForbidden):
		writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
	default:
		writeAPIStoreFailure(w, err, "Could not load workspace data")
	}
}

// boundedPublicDirectory is publicMetadata for one bounded directory. The
// returned release must be called after the response is written.
func (s *server) boundedPublicDirectory(w http.ResponseWriter, r *http.Request, kind string) (domain.Bootstrap, *store.PublicDirectoryRead, func(), bool) {
	workspace := workspaceKey(r)
	if workspace == "" && !s.authDisabled {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
		return domain.Bootstrap{}, nil, nil, false
	}
	ctx := r.Context()
	if _, pinned := ctx.Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
		projected, err := s.store.BeginPinnedPublicDirectory(ctx, workspace, authUser(r).ID, kind)
		if err != nil {
			publicDirectoryError(w, r, err)
			return domain.Bootstrap{}, nil, nil, false
		}
		if kind != publicDirectoryUsers {
			filterBootstrapForAPIKey(&projected.Data, r)
		}
		return projected.Data, projected, projected.Close, true
	}
	if s.authDisabled {
		// Like the legacy accessor, the development read ignores cancellation.
		ctx = context.WithoutCancel(ctx)
	} else if data, handed := takePagedMetadata(r, workspace, authUser(r).ID); handed {
		if kind != publicDirectoryUsers {
			store.OmitAdminPrivateTeamsFromDirectory(&data)
		}
		filterBootstrapForAPIKey(&data, r)
		if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
			publicDirectoryError(w, r, err)
			return domain.Bootstrap{}, nil, nil, false
		}
		return data, nil, func() {}, true
	} else if retryAfter, refused := projectionRefused(r); refused {
		logDirectoryProjectionRefusal(r)
		writeProjectionBusy(w, retryAfter)
		return domain.Bootstrap{}, nil, nil, false
	}
	installed, found, err := s.store.BeginInstalledMetadataRead(ctx, workspace)
	if err == nil && !found {
		if s.authDisabled {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
			return domain.Bootstrap{}, nil, nil, false
		}
		// PagedWorkspaceMetadata reports a missing workspace as forbidden.
		err = store.ErrAuthForbidden
	}
	if err != nil {
		publicDirectoryError(w, r, err)
		return domain.Bootstrap{}, nil, nil, false
	}
	if s.authDisabled {
		// A directory is a whole collection: installed.Select serves record
		// batches and refuses more than store.MetadataRecordBatchMaxKeys
		// records, which a workspace's states or users soon exceed.
		trusted, err := installed.TrustedWorkspace(ctx, publicDirectoryFields[kind]...)
		if err != nil {
			installed.Close()
			publicDirectoryError(w, r, err)
			return domain.Bootstrap{}, nil, nil, false
		}
		data := trusted.Data
		data.ViewerRole = "admin"
		return data, nil, func() {
			trusted.Close()
			installed.Close()
		}, true
	}
	projected, err := installed.ProjectedDirectory(ctx, authUser(r).ID, kind)
	if err != nil {
		installed.Close()
		publicDirectoryError(w, r, err)
		return domain.Bootstrap{}, nil, nil, false
	}
	release := func() {
		projected.Close()
		installed.Close()
	}
	if kind != publicDirectoryUsers {
		filterBootstrapForAPIKey(&projected.Data, r)
	}
	return projected.Data, projected, release, true
}

// GET /api/teams

func (s *server) listTeamsConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		data, read, release, ok := s.boundedPublicDirectory(w, r, publicDirectoryTeams)
		if !ok {
			return
		}
		defer release()
		if read != nil {
			s.writeBoundedTeamsConnection(w, r, read)
			return
		}
		writeTeamsConnection(w, r, data)
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	writeTeamsConnection(w, r, data)
}

func writeTeamsConnection(w http.ResponseWriter, r *http.Request, data domain.Bootstrap) {
	archived := includeArchived(r)
	items := slices.DeleteFunc(slices.Clone(data.Teams), func(team domain.Team) bool {
		return !archived && (team.ArchivedAt != nil || team.RetiredAt != nil)
	})
	writeDirectoryConnection(w, r, items, typedFields(teamDirectoryFields(data.TeamParents)), teamDirectoryKey)
}

func teamDirectoryFields(parents map[string]string) map[string]func(domain.Team) any {
	return map[string]func(domain.Team) any{
		"id":         func(t domain.Team) any { return t.ID },
		"name":       func(t domain.Team) any { return t.Name },
		"key":        func(t domain.Team) any { return t.Key },
		"private":    func(t domain.Team) any { return t.Private },
		"parent":     func(t domain.Team) any { return filterRelation(parents[t.ID], nil) },
		"createdAt":  func(t domain.Team) any { return filterTime(t.CreatedAt) },
		"updatedAt":  func(t domain.Team) any { return filterTime(t.UpdatedAt) },
		"archivedAt": func(t domain.Team) any { return filterTime(t.ArchivedAt) },
	}
}

func teamDirectoryKey(t domain.Team, orderBy string) pageKey {
	return orderedKey(orderBy, t.ID, timeValue(t.CreatedAt), timeValue(t.UpdatedAt))
}

// GET /api/users

func (s *server) listUsersConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		data, read, release, ok := s.boundedPublicDirectory(w, r, publicDirectoryUsers)
		if !ok {
			return
		}
		defer release()
		if read != nil {
			s.writeBoundedUsersConnection(w, r, read)
			return
		}
		writeUsersConnection(w, r, data)
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	writeUsersConnection(w, r, data)
}

func writeUsersConnection(w http.ResponseWriter, r *http.Request, data domain.Bootstrap) {
	joined := map[string]time.Time{}
	roles := map[string]string{}
	for _, member := range data.Members {
		joined[member.User.ID] = member.JoinedAt
		roles[member.User.ID] = member.Role
	}
	disabled := includeArchived(r) || r.URL.Query().Get("includeDisabled") == "true"
	items := slices.DeleteFunc(slices.Clone(data.Users), func(user domain.User) bool { return !disabled && !user.Active })
	for index := range items {
		items[index].AppScopes = nil
	}
	writeConnection(w, r, items, userDirectoryFields(data.Viewer.ID, func(id string) string { return roles[id] }, func(id string) time.Time { return joined[id] }),
		func(u domain.User, _ string) pageKey { return pageKey{At: joined[u.ID], ID: u.ID} })
}

func userDirectoryFields(viewer string, role func(string) string, joined func(string) time.Time) map[string]func(domain.User) any {
	return map[string]func(domain.User) any{
		"id":          func(u domain.User) any { return u.ID },
		"name":        func(u domain.User) any { return u.Name },
		"displayName": func(u domain.User) any { return u.DisplayName },
		"username":    func(u domain.User) any { return u.Username },
		"email":       func(u domain.User) any { return u.Email },
		"active":      func(u domain.User) any { return u.Active },
		"app":         func(u domain.User) any { return u.App },
		"admin":       func(u domain.User) any { return workspaceAdminRole(role(u.ID)) },
		"isMe":        func(u domain.User) any { return u.ID == viewer },
		"createdAt":   func(u domain.User) any { return joined(u.ID) },
	}
}

// GET /api/workflow-states

func (s *server) listWorkflowStatesConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		data, read, release, ok := s.boundedPublicDirectory(w, r, publicDirectoryStates)
		if !ok {
			return
		}
		defer release()
		if read != nil {
			s.writeBoundedWorkflowStatesConnection(w, r, read)
			return
		}
		s.writeWorkflowStatesConnection(w, r, data)
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	s.writeWorkflowStatesConnection(w, r, data)
}

func (s *server) writeWorkflowStatesConnection(w http.ResponseWriter, r *http.Request, data domain.Bootstrap) {
	catalog, release, ok := s.workflowDirectoryCatalog(w, r, data)
	if !ok {
		return
	}
	defer release()
	teams := visibleTeamSet(data)
	filterTeams := queryValues(r, "teamId")
	items := []domain.WorkflowState{}
	for _, team := range data.Teams {
		if len(filterTeams) > 0 && !slices.Contains(filterTeams, team.ID) && !slices.Contains(filterTeams, team.Key) {
			continue
		}
		items = append(items, statesForTeam(&catalog, team.ID)...)
	}
	writeDirectoryConnection(w, r, items, typedFields(workflowDirectoryFields(teams)), func(s domain.WorkflowState, _ string) pageKey { return pageKey{ID: s.ID} }, "createdAt")
}

func (s *server) workflowDirectoryCatalog(w http.ResponseWriter, r *http.Request, data domain.Bootstrap) (domain.Bootstrap, func(), bool) {
	if s.authDisabled || len(data.Teams) == 0 {
		return data, func() {}, true
	}
	if !s.store.BoundedMetadataEnabled() {
		catalog, err := s.issueWorkflowCatalog(r.Context(), data.Workspace.URLKey)
		if err != nil {
			publicDirectoryError(w, r, err)
			return domain.Bootstrap{}, nil, false
		}
		return catalog, func() {}, true
	}
	ctx := r.Context()
	installed, found, err := s.store.BeginInstalledMetadataRead(ctx, data.Workspace.URLKey)
	if err == nil && !found {
		err = store.ErrAuthForbidden
	}
	if err != nil {
		publicDirectoryError(w, r, err)
		return domain.Bootstrap{}, nil, false
	}
	read, err := installed.TrustedWorkspace(ctx, "states", "teamSettings")
	if err != nil {
		installed.Close()
		publicDirectoryError(w, r, err)
		return domain.Bootstrap{}, nil, false
	}
	return read.Data, func() {
		read.Close()
		installed.Close()
	}, true
}

func workflowDirectoryFields(teams map[string]domain.Team) map[string]func(domain.WorkflowState) any {
	return map[string]func(domain.WorkflowState) any{
		"id":       func(s domain.WorkflowState) any { return s.ID },
		"name":     func(s domain.WorkflowState) any { return s.Name },
		"type":     func(s domain.WorkflowState) any { return s.Type },
		"position": func(s domain.WorkflowState) any { return s.Position },
		"team":     func(s domain.WorkflowState) any { return teamRelation(teams, s.TeamID) },
	}
}

// GET /api/issue-labels

func (s *server) listIssueLabelsConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedResourceConnection(w, r, "labels")
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	teams := visibleTeamSet(data)
	archived := includeArchived(r)
	resourceType := r.URL.Query().Get("resourceType")
	if resourceType == "" {
		resourceType = "issue"
	}
	filterTeams := queryValues(r, "teamId")
	items := slices.DeleteFunc(slices.Clone(data.Labels), func(label domain.IssueLabel) bool {
		if !archived && label.ArchivedAt != nil || resourceType != "all" && labelResourceType(label) != resourceType {
			return true
		}
		if !labelScopeIsWorkspace(label.Scope) {
			if _, visible := teams[label.Scope]; !visible {
				return true
			}
		}
		return len(filterTeams) > 0 && !slices.Contains(filterTeams, label.Scope) && !(labelScopeIsWorkspace(label.Scope) && r.URL.Query().Get("includeWorkspace") != "false")
	})
	writeDirectoryConnection(w, r, items, typedFields(map[string]func(domain.IssueLabel) any{
		"id":    func(l domain.IssueLabel) any { return l.ID },
		"name":  func(l domain.IssueLabel) any { return l.Name },
		"color": func(l domain.IssueLabel) any { return l.Color },
		"team": func(l domain.IssueLabel) any {
			if labelScopeIsWorkspace(l.Scope) {
				return nil
			}
			return teamRelation(teams, l.Scope)
		},
		"parent":     func(l domain.IssueLabel) any { return filterRelation(l.GroupID, nil) },
		"createdAt":  func(l domain.IssueLabel) any { return l.CreatedAt },
		"archivedAt": func(l domain.IssueLabel) any { return filterTime(l.ArchivedAt) },
	}), func(l domain.IssueLabel, _ string) pageKey { return pageKey{At: l.CreatedAt, ID: l.ID} }, "createdAt")
}

// GET /api/cycles

func (s *server) listCyclesConnection(w http.ResponseWriter, r *http.Request) {
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	if err := s.decorateCycleCapacity(r.Context(), &data); err != nil {
		writeAPIStoreFailure(w, err, "Could not load cycles")
		return
	}
	teams := visibleTeamSet(data)
	filterTeams := queryValues(r, "teamId")
	items := slices.DeleteFunc(slices.Clone(data.Cycles), func(cycle domain.Cycle) bool {
		_, visible := teams[cycle.TeamID]
		return !visible || len(filterTeams) > 0 && !slices.Contains(filterTeams, cycle.TeamID)
	})
	for index := range items {
		items[index] = s.cycleForViewer(r, &data, items[index])
		items[index].CalendarToken = ""
	}
	now := time.Now()
	writeConnection(w, r, items, map[string]func(domain.Cycle) any{
		"id":        func(c domain.Cycle) any { return c.ID },
		"name":      func(c domain.Cycle) any { return c.Name },
		"number":    func(c domain.Cycle) any { return c.Number },
		"status":    func(c domain.Cycle) any { return c.Status },
		"team":      func(c domain.Cycle) any { return teamRelation(teams, c.TeamID) },
		"startsAt":  func(c domain.Cycle) any { return c.StartsAt },
		"endsAt":    func(c domain.Cycle) any { return c.EndsAt },
		"isActive":  func(c domain.Cycle) any { return !c.StartsAt.After(now) && c.EndsAt.After(now) },
		"createdAt": func(c domain.Cycle) any { return c.CreatedAt },
		"updatedAt": func(c domain.Cycle) any { return c.UpdatedAt },
	}, func(c domain.Cycle, orderBy string) pageKey {
		return orderedKey(orderBy, c.ID, c.CreatedAt, c.UpdatedAt)
	})
}

// lightweightProject drops history arrays that list endpoints don't need.
func lightweightProject(project domain.Project) domain.Project {
	store.ChildrenOf(&project).OmitHistory()
	store.OmitProjectProgress(&project)
	return project
}

func (s *server) legacyProjectConnectionMetadata(w http.ResponseWriter, r *http.Request) (domain.Bootstrap, store.AccessContext, bool) {
	var access store.AccessContext
	if !s.authDisabled && workspaceKey(r) != "" {
		var err error
		access, err = s.projectDirectoryAccess(r, workspaceKey(r))
		if err != nil {
			issueRequestAccessError(w, r, err)
			return domain.Bootstrap{}, access, false
		}
	}
	data, ok := s.publicMetadataFrom(w, r, s.store.ProjectDirectoryMetadata)
	return data, access, ok
}

// GET /api/projects?first=… (connection form of the project directory)

func (s *server) listProjectsConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedResourceConnection(w, r, "projects")
		return
	}
	data, access, ok := s.legacyProjectConnectionMetadata(w, r)
	if !ok {
		return
	}
	teams := visibleTeamSet(data)
	archived := includeArchived(r)
	filterTeams := queryValues(r, "teamId")
	items := []domain.Project{}
	for _, project := range data.Projects {
		if !archived && project.ArchivedAt != nil || len(filterTeams) > 0 && !slices.ContainsFunc(project.TeamIDs, func(id string) bool { return slices.Contains(filterTeams, id) }) {
			continue
		}
		items = append(items, lightweightProject(project))
	}
	writeCheckedConnection(w, r, items, map[string]func(domain.Project) any{
		"id":       func(p domain.Project) any { return p.ID },
		"name":     func(p domain.Project) any { return p.Name },
		"slugId":   func(p domain.Project) any { return p.SlugID },
		"health":   func(p domain.Project) any { return p.Health },
		"priority": func(p domain.Project) any { return p.Priority },
		"status": func(p domain.Project) any {
			return filterRelation(p.Status.ID, map[string]any{"name": p.Status.Name, "type": p.Status.Type})
		},
		"lead": func(p domain.Project) any { return userRelation(p.Lead) },
		"teams": func(p domain.Project) any {
			return relationList(p.TeamIDs, func(id string) any { return teamRelation(teams, id) })
		},
		"labels": func(p domain.Project) any {
			return relationList(p.LabelIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"members": func(p domain.Project) any {
			return relationList(p.MemberIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"initiatives": func(p domain.Project) any {
			return relationList(p.Initiatives, func(id string) any { return filterRelation(id, nil) })
		},
		"startDate":  func(p domain.Project) any { return filterDate(p.StartDate) },
		"targetDate": func(p domain.Project) any { return filterDate(p.TargetDate) },
		"createdAt":  func(p domain.Project) any { return p.CreatedAt },
		"updatedAt":  func(p domain.Project) any { return p.UpdatedAt },
		"archivedAt": func(p domain.Project) any { return filterTime(p.ArchivedAt) },
	}, func(p domain.Project, orderBy string) pageKey {
		return orderedKey(orderBy, p.ID, p.CreatedAt, p.UpdatedAt)
	}, func(projects []domain.Project) error {
		if !s.authDisabled {
			if err := s.store.CountProjectPage(r.Context(), access, projects); err != nil {
				return err
			}
		}
		return s.validateProjectDirectoryAccess(r, access)
	})
}

func relationList(ids []string, relation func(string) any) any {
	list := make([]any, 0, len(ids))
	for _, id := range ids {
		list = append(list, relation(id))
	}
	return list
}

// GET /api/project-milestones

func (s *server) listProjectMilestonesConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedResourceConnection(w, r, "projectMilestones")
		return
	}
	data, access, ok := s.legacyProjectConnectionMetadata(w, r)
	if !ok {
		return
	}
	projectFilter := queryValues(r, "projectId")
	names := map[string]string{}
	items := []domain.ProjectMilestone{}
	for _, project := range data.Projects {
		if len(projectFilter) > 0 && !slices.Contains(projectFilter, project.ID) && !slices.Contains(projectFilter, project.SlugID) {
			continue
		}
		if project.ArchivedAt != nil && !includeArchived(r) {
			continue
		}
		names[project.ID] = project.Name
		for _, milestone := range store.ChildrenOf(&project).Milestones() {
			milestone.DescriptionRevisions = nil
			items = append(items, milestone)
		}
	}
	writeCheckedConnection(w, r, items, map[string]func(domain.ProjectMilestone) any{
		"id":   func(m domain.ProjectMilestone) any { return m.ID },
		"name": func(m domain.ProjectMilestone) any { return m.Name },
		"project": func(m domain.ProjectMilestone) any {
			return filterRelation(m.ProjectID, map[string]any{"name": names[m.ProjectID]})
		},
		"targetDate": func(m domain.ProjectMilestone) any { return filterDate(m.TargetDate) },
		"createdAt":  func(m domain.ProjectMilestone) any { return m.CreatedAt },
		"updatedAt":  func(m domain.ProjectMilestone) any { return m.UpdatedAt },
	}, func(m domain.ProjectMilestone, orderBy string) pageKey {
		return orderedKey(orderBy, m.ID, m.CreatedAt, m.UpdatedAt)
	}, func([]domain.ProjectMilestone) error {
		return s.validateProjectDirectoryAccess(r, access)
	})
}

// GET /api/initiatives

func (s *server) listInitiativesConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedResourceConnection(w, r, "initiatives")
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	items := slices.Clone(data.Initiatives)
	for index := range items {
		items[index].Comments = nil
		items[index].DescriptionHistory = nil
	}
	writeConnection(w, r, items, map[string]func(domain.Initiative) any{
		"id":         func(i domain.Initiative) any { return i.ID },
		"name":       func(i domain.Initiative) any { return i.Name },
		"slugId":     func(i domain.Initiative) any { return i.SlugID },
		"status":     func(i domain.Initiative) any { return i.Status },
		"health":     func(i domain.Initiative) any { return i.Health },
		"owner":      func(i domain.Initiative) any { return userRelation(i.Owner) },
		"creator":    func(i domain.Initiative) any { return userRelation(&i.Creator) },
		"targetDate": func(i domain.Initiative) any { return filterDate(i.TargetDate) },
		"projects": func(i domain.Initiative) any {
			return relationList(i.ProjectIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"parentInitiatives": func(i domain.Initiative) any {
			return relationList(i.ParentInitiativeIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"createdAt": func(i domain.Initiative) any { return i.CreatedAt },
		"updatedAt": func(i domain.Initiative) any { return i.UpdatedAt },
	}, func(i domain.Initiative, orderBy string) pageKey {
		return orderedKey(orderBy, i.ID, i.CreatedAt, i.UpdatedAt)
	})
}

type documentPageFilter struct{ CreatorID, Icon, Title string }

func documentPageFilters(q url.Values) documentPageFilter {
	return documentPageFilter{strings.TrimSpace(q.Get("creatorId")), strings.TrimSpace(q.Get("icon")), strings.ToLower(strings.TrimSpace(q.Get("q")))}
}

func (f documentPageFilter) matches(d domain.Document) bool {
	return (f.CreatorID == "" || d.Creator.ID == f.CreatorID) &&
		(f.Icon == "" || d.Icon == f.Icon) &&
		(f.Title == "" || strings.Contains(strings.ToLower(d.Title), f.Title))
}

// GET /api/documents?first=…

func (s *server) listDocumentsConnection(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedResourceConnection(w, r, "documents")
		return
	}
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	teams := visibleTeamSet(data)
	archived := includeArchived(r)
	filterTeams := queryValues(r, "teamId")
	items := []domain.Document{}
	visible := s.projectedDocumentVisibility(data)
	documentFilter := documentPageFilters(r.URL.Query())
	for _, document := range data.Documents {
		if !visible(document) || !archived && document.ArchivedAt != nil || !documentFilter.matches(document) {
			continue
		}
		if len(filterTeams) > 0 && !slices.ContainsFunc(document.TeamIDs, func(id string) bool { return slices.Contains(filterTeams, id) }) {
			continue
		}
		document.ContentState, document.ContentData, document.Revisions, document.Permissions = "", nil, nil, nil
		items = append(items, document)
	}
	if query := strings.TrimSpace(r.URL.Query().Get("query")); query != "" {
		matches, err := s.rankDocumentMatches(r.Context(), data.Workspace.URLKey, items, query, false)
		if err != nil {
			writeAPIStoreFailure(w, err, "Could not search documents")
			return
		}
		items = []domain.Document{}
		for _, match := range matches {
			document := match.document
			document.SearchSnippet, document.MatchedTerms = match.snippet, match.terms
			items = append(items, document)
		}
	}
	writeConnection(w, r, items, map[string]func(domain.Document) any{
		"id":            func(d domain.Document) any { return d.ID },
		"title":         func(d domain.Document) any { return d.Title },
		"searchSnippet": func(d domain.Document) any { return d.SearchSnippet },
		"matchedTerms":  func(d domain.Document) any { return d.MatchedTerms },
		"slugId":        func(d domain.Document) any { return d.SlugID },
		"creator":       func(d domain.Document) any { return userRelation(&d.Creator) },
		"teams": func(d domain.Document) any {
			return relationList(d.TeamIDs, func(id string) any { return teamRelation(teams, id) })
		},
		"projects": func(d domain.Document) any {
			return relationList(d.ProjectIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"issue":      func(d domain.Document) any { return filterRelation(d.IssueID, nil) },
		"createdAt":  func(d domain.Document) any { return d.CreatedAt },
		"updatedAt":  func(d domain.Document) any { return d.UpdatedAt },
		"archivedAt": func(d domain.Document) any { return filterTime(d.ArchivedAt) },
	}, func(d domain.Document, orderBy string) pageKey {
		return orderedKey(orderBy, d.ID, d.CreatedAt, d.UpdatedAt)
	})
}

type resourceConnectionSelection struct {
	token    store.ResourceDirectoryToken
	key      pageKey
	sequence int
	snippet  string
	terms    []string
	release  func()
}

type resourceConnectionMatch struct {
	token   store.ResourceDirectoryToken
	score   int
	updated time.Time
	snippet string
	terms   []string
}

func publicResourceDirectoryError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrAuthForbidden) {
		writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
		return
	}
	if errors.Is(err, store.ErrMetadataWorkBudget) {
		writeAPIError(w, http.StatusServiceUnavailable, apiErrorInternal, "Workspace snapshot is busy; retry later")
		return
	}
	writeAPIStoreFailure(w, err, "Could not load workspace data")
}

// listBoundedResourceConnection retains the policy graph and at most one page
// of sort keys. Filter headers, search bodies and encoded output each have
// independent owners; no collection of full output bodies is materialized.
func (s *server) listBoundedResourceConnection(w http.ResponseWriter, r *http.Request, kind string) {
	workspace := workspaceKey(r)
	if workspace == "" && !s.authDisabled {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
		return
	}
	for attempt := 0; ; attempt++ {
		err := s.tryBoundedResourceConnection(w, r, workspace, kind)
		if err == nil || r.Context().Err() != nil {
			return
		}
		if deferAuthorizationRetry(r, err) {
			return
		}
		projectPolicyMoved := kind == "projects" && errors.Is(err, store.ErrAccessPolicyMoved)
		if attempt == 2 || !projectPolicyMoved && !errors.Is(err, store.ErrResourceAccessChanged) {
			if kind == "labels" {
				publicDirectoryError(w, r, err)
				return
			}
			if s.writePolicyMoved(w, r, &err) {
				return
			}
			publicResourceDirectoryError(w, err)
			return
		}
		if projectPolicyMoved {
			// Resolve access again for the next directory snapshot. The
			// middleware's cached policy predates this read.
			r = r.WithContext(context.WithValue(r.Context(), projectDirectoryAccessKey{}, nil))
		}
		// A usage timestamp can advance the workspace revision during
		// authentication or encoding. Retry from a fresh projection, but
		// first check that the key and its effective scope still allow the read.
		if prior, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			user, key, currentWorkspace, err := s.apiKeyForRequest(r)
			if err != nil {
				if !writeAuthCheckFailure(w, err) {
					publicResourceDirectoryError(w, store.ErrAuthForbidden)
				}
				return
			}
			if key == nil || key.ID != prior.ID || user.ID != authUser(r).ID || currentWorkspace != workspace {
				publicResourceDirectoryError(w, store.ErrAuthForbidden)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, *key))
		}
	}
}

// An error from this attempt means no response has been sent and its read
// and spool have been released. A consumed projection handoff is single-use.
func (s *server) tryBoundedResourceConnection(w http.ResponseWriter, r *http.Request, workspace, kind string) error {
	ctx := r.Context()
	if s.authDisabled {
		ctx = context.WithoutCancel(ctx)
	}
	userID := ""
	var key *domain.APIKey
	var handed *domain.Bootstrap
	if !s.authDisabled {
		userID = authUser(r).ID
		if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			key = &credential
		}
		_, pinned := ctx.Value(issueReadSnapshotKey{}).(*issueReadAttempt)
		if !pinned {
			if data, ok := takePagedMetadata(r, workspace, userID); ok {
				handed = &data
			} else if retryAfter, refused := projectionRefused(r); kind == "labels" && refused {
				logDirectoryProjectionRefusal(r)
				writeProjectionBusy(w, retryAfter)
				return nil
			} else if (kind != "labels" || !s.pointRoute(r)) && !acquireProjection(r) {
				if retryAfter, refused := projectionRefused(r); refused {
					if kind == "labels" {
						logDirectoryProjectionRefusal(r)
					}
					writeProjectionBusy(w, retryAfter)
				}
				return nil
			}
		}
	}
	var read *store.ResourceDirectoryRead
	var err error
	if kind == "labels" {
		read, err = s.store.BeginIssueLabelDirectoryRead(ctx, workspace, userID, key, handed)
	} else {
		projection := telemetry.Begin(ctx, telemetry.DirectoryProjection)
		credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
		cached, ok := ctx.Value(projectDirectoryAccessKey{}).(projectDirectoryRequestAccess)
		if kind == "projects" && userID != "" && handed == nil && key == nil && ctx.Value(issueReadSnapshotKey{}) == nil &&
			r.Method == http.MethodGet && r.URL.Path == "/api/projects" && connectionRequested(r) &&
			credential.sessionToken != "" && credential.apiKey == nil && credential.userID == userID &&
			ok && cached.workspace == workspace && workspaceKey(r) == workspace && cached.access.PrincipalID == userID && cached.access.MatchesCredential(nil) {
			read, err = s.store.BeginAuthorizedProjectConnectionRead(ctx, workspace, userID, cached.access)
		} else if kind == "projects" && userID != "" && handed == nil && ctx.Value(projectDirectoryAccessKey{}) == nil {
			read, err = s.store.BeginProjectConnectionRead(ctx, workspace, userID, key)
		} else {
			read, err = s.store.BeginResourceDirectoryRead(ctx, workspace, userID, key, kind, handed)
		}
		projection.End()
	}
	if err != nil {
		if s.authDisabled && errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrResourceAccessChanged) {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
			return nil
		}
		return err
	}
	defer read.Close()
	if !s.authDisabled {
		filterBootstrapForAPIKey(&read.Data, r)
		if err := s.filterPreferenceIssueTeams(r, &read.Data); err != nil {
			if kind == "labels" {
				return err
			}
			issueRecordsError(w, err)
			return nil
		}
	}
	teams := visibleTeamSet(read.Data)
	names := map[string]string{}
	visibleDocument := s.projectedDocumentVisibility(read.Data)
	var documentFilter documentPageFilter
	if kind == "documents" {
		documentFilter = documentPageFilters(r.URL.Query())
	}
	coarse := func(value *store.ResourceDirectoryValue) bool {
		archived, filterTeams := includeArchived(r), queryValues(r, "teamId")
		switch kind {
		case "projects":
			p := value.Project
			return (archived || p.ArchivedAt == nil) && (len(filterTeams) == 0 || slices.ContainsFunc(p.TeamIDs, func(id string) bool { return slices.Contains(filterTeams, id) }))
		case "projectMilestones":
			p, ids := value.Project, queryValues(r, "projectId")
			return (archived || p.ArchivedAt == nil) && (len(ids) == 0 || slices.Contains(ids, p.ID) || slices.Contains(ids, p.SlugID))
		case "labels":
			label, resourceType := value.Label, r.URL.Query().Get("resourceType")
			if resourceType == "" {
				resourceType = "issue"
			}
			if !archived && label.ArchivedAt != nil || resourceType != "all" && labelResourceType(label) != resourceType {
				return false
			}
			if !labelScopeIsWorkspace(label.Scope) {
				if _, visible := teams[label.Scope]; !visible {
					return false
				}
			}
			return len(filterTeams) == 0 || slices.Contains(filterTeams, label.Scope) || labelScopeIsWorkspace(label.Scope) && r.URL.Query().Get("includeWorkspace") != "false"
		case "documents":
			d := value.Document
			return visibleDocument(d) && (archived || d.ArchivedAt == nil) && documentFilter.matches(d) &&
				(len(filterTeams) == 0 || slices.ContainsFunc(d.TeamIDs, func(id string) bool { return slices.Contains(filterTeams, id) }))
		}
		return true
	}
	if kind == "projectMilestones" {
		if err := read.Visit(ctx, func(value *store.ResourceDirectoryValue) error {
			if value.Token.Child != -1 || !coarse(value) {
				return nil
			}
			if err := read.Reserve(ctx, uint64(len(value.Project.ID)+len(value.Project.Name))*8+256); err != nil {
				return err
			}
			names[strings.Clone(value.Project.ID)] = strings.Clone(value.Project.Name)
			return nil
		}); err != nil {
			return err
		}
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	var search []resourceConnectionMatch
	if kind == "documents" && query != "" {
		// SQL's global cap precedes the authorized candidate intersection.
		terms := documentSearchTerms(query)
		var ids []string
		if len(terms) > 0 {
			ids, err = s.store.SearchDocumentIDs(r.Context(), read.Data.Workspace.URLKey, terms, true, documentSearchCandidates)
		}
		if err == nil && len(ids) > 0 {
			byID := make(map[string]store.ResourceDirectoryToken, len(ids))
			err = read.VisitSearchDocuments(ctx, ids, func(value *store.ResourceDirectoryValue) error {
				if !coarse(value) {
					return nil
				}
				if err := read.Reserve(ctx, uint64(len(value.Document.ID))*8+256); err != nil {
					return err
				}
				byID[strings.Clone(value.Document.ID)] = value.Token
				return nil
			})
			for _, id := range ids {
				token, found := byID[id]
				if !found || err != nil {
					continue
				}
				value, loadErr := read.SearchDocument(ctx, token)
				if loadErr != nil {
					err = loadErr
					break
				}
				match := scoreDocumentMatch(value.Document, terms)
				if len(match.terms) > 0 {
					size := uint64(len(match.snippet))*8 + 4096
					if reserveErr := read.Reserve(ctx, size); reserveErr != nil {
						err = reserveErr
					} else {
						search = append(search, resourceConnectionMatch{token: token, score: match.score, updated: value.Document.UpdatedAt, snippet: strings.Clone(match.snippet), terms: slices.Clone(match.terms)})
					}
				}
				match.document = domain.Document{}
				value.Close()
			}
			slices.SortStableFunc(search, func(a, b resourceConnectionMatch) int {
				if a.score != b.score {
					if a.score > b.score {
						return -1
					}
					return 1
				}
				return b.updated.Compare(a.updated)
			})
		}
		if err != nil {
			writeAPIStoreFailure(w, err, "Could not search documents")
			return nil
		}
	}
	orderings := []string{"createdAt", "updatedAt"}
	if kind == "labels" {
		orderings = []string{"createdAt"}
	}
	args, err := parsePageArgs(r, orderings...)
	if err != nil {
		writePageArgsError(w, err)
		return nil
	}
	fields := resourceConnectionFields(kind, teams, names)
	filter, err := parseResourceFilter(r.URL.Query().Get("filter"))
	if err == nil && filter != nil {
		err = validateFilter(filter, fields, 0)
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, err.Error())
		return nil
	}
	if err := read.Reserve(ctx, uint64(args.Size)*512+128<<10); err != nil {
		return err
	}
	winners := make([]resourceConnectionSelection, 0, args.Size+1)
	defer func() {
		for index := range winners {
			if winners[index].release != nil {
				winners[index].release()
			}
			winners[index] = resourceConnectionSelection{}
		}
	}()
	total, start, eligible, sequence := 0, 0, 0, 0
	var labelOccurrences *pageOccurrences
	if kind == "labels" {
		labelOccurrences = newPageOccurrences(args)
	}
	selectValue := func(value *store.ResourceDirectoryValue, snippet string, terms []string) error {
		if kind == "projectMilestones" && value.Token.Child < 0 || !coarse(value) {
			return nil
		}
		if kind == "documents" && query != "" {
			value.Document.SearchSnippet, value.Document.MatchedTerms = snippet, terms
		}
		item, sortKey := resourceConnectionItem(kind, value, args.OrderBy)
		if !matchesFilter(item, filter, fields) {
			return nil
		}
		if labelOccurrences != nil {
			sortKey = labelOccurrences.atBoundary(sortKey)
		}
		total++
		if args.After != nil && comparePageKeys(sortKey, args.After.afterKey()) <= 0 {
			start++
			return nil
		}
		if args.Before != nil && comparePageKeys(sortKey, args.Before.key()) >= 0 {
			return nil
		}
		eligible++
		sequence++
		candidate := resourceConnectionSelection{token: value.Token, key: sortKey, sequence: sequence, snippet: snippet, terms: terms}
		compare := func(a, b resourceConnectionSelection) int {
			if order := comparePageKeyValues(a.key, b.key); order != 0 {
				return order
			}
			if a.sequence < b.sequence {
				return -1
			}
			if a.sequence > b.sequence {
				return 1
			}
			return 0
		}
		index, _ := slices.BinarySearchFunc(winners, candidate, compare)
		if len(winners) == args.Size && (!args.Backward && index == len(winners) || args.Backward && index == 0) {
			return nil
		}
		if labelOccurrences != nil {
			var previous pageKey
			if index > 0 {
				previous = winners[index-1].key
			}
			candidate.key = candidate.key.afterOccurrence(previous)
		}
		release, err := read.RetainSelection(ctx, uint64(len(sortKey.ID))*8+1024)
		if err != nil {
			return err
		}
		candidate.release, candidate.key.ID = release, strings.Clone(sortKey.ID)
		winners = slices.Insert(winners, index, candidate)
		if len(winners) > args.Size {
			drop := len(winners) - 1
			if args.Backward {
				drop = 0
			}
			winners[drop].release()
			winners = slices.Delete(winners, drop, drop+1)
		}
		return nil
	}
	selection := telemetry.Begin(ctx, telemetry.DirectorySelect)
	if kind == "documents" && query != "" {
		for _, match := range search {
			value, loadErr := read.LoadHeader(ctx, match.token)
			if loadErr != nil {
				err = loadErr
				break
			}
			err = selectValue(value, match.snippet, match.terms)
			value.Close()
			if err != nil {
				break
			}
		}
	} else if kind == "labels" {
		// Labels select from the keys their policy pass already read. Only a
		// filter, which may name a label's name or color, reads the header of
		// a candidate that passed the coarse filter.
		err = read.VisitLabelKeys(ctx, func(value *store.ResourceDirectoryValue) error {
			if filter == nil || !coarse(value) {
				return selectValue(value, "", nil)
			}
			header, err := read.LoadHeader(ctx, value.Token)
			if err != nil {
				return err
			}
			defer header.Close()
			return selectValue(header, "", nil)
		})
	} else {
		err = read.Visit(ctx, func(value *store.ResourceDirectoryValue) error { return selectValue(value, "", nil) })
	}
	selection.End()
	if err != nil {
		return err
	}
	from := start
	if args.Backward {
		from += eligible - len(winners)
	}
	info := pageInfo{HasPreviousPage: from > 0, HasNextPage: from+len(winners) < total}
	if len(winners) > 0 {
		first, last := args.cursor(winners[0].key), args.cursor(winners[len(winners)-1].key)
		info.StartCursor, info.EndCursor = &first, &last
	}
	if kind == "labels" || kind == "projects" && !s.authDisabled && len(winners) > 0 {
		tokens := make([]store.ResourceDirectoryToken, 0, len(winners))
		for _, winner := range winners {
			tokens = append(tokens, winner.token)
		}
		if kind == "projects" {
			access, confirmed, err := read.ConfirmProjectAccess(ctx)
			if err == nil && !confirmed {
				access, err = s.projectDirectoryAccess(r, workspace)
			}
			if err != nil {
				return err
			}
			if err := read.CountProjectIssues(ctx, access, tokens); err != nil {
				return err
			}
		} else {
			initiatives := key == nil || key.Actor != "app" || apiKeyHasScope(*key, "initiative:read") || apiKeyHasScope(*key, "initiative:write")
			if err := read.CountLabelPage(ctx, tokens, initiatives); err != nil {
				return err
			}
		}
	}
	return s.writeResourceConnection(w, r.WithContext(ctx), read, kind, winners, info)
}

func resourceConnectionItem(kind string, value *store.ResourceDirectoryValue, order string) (any, pageKey) {
	switch kind {
	case "projects":
		p := value.Project
		return p, orderedKey(order, p.ID, p.CreatedAt, p.UpdatedAt)
	case "projectMilestones":
		m := value.Milestone
		return m, orderedKey(order, m.ID, m.CreatedAt, m.UpdatedAt)
	case "initiatives":
		i := value.Initiative
		return i, orderedKey(order, i.ID, i.CreatedAt, i.UpdatedAt)
	case "labels":
		l := value.Label
		return l, pageKey{ID: l.ID, At: l.CreatedAt}
	default:
		d := value.Document
		return d, orderedKey(order, d.ID, d.CreatedAt, d.UpdatedAt)
	}
}

type resourceConnectionSpool struct {
	file     *store.RecordSpool
	reserve  func(uint64) error
	overflow [][]byte
}

func (s *resourceConnectionSpool) Write(p []byte) (int, error) {
	written := 0
	if s.file != nil && len(s.overflow) == 0 {
		var err error
		written, err = s.file.Write(p)
		if err == nil {
			return written, nil
		}
	}
	// Keep the tail under the page's work budget if the spool fills or the
	// filesystem fails. No bytes can reach the client before validation.
	if err := s.reserve(uint64(len(p)-written) + 64); err != nil {
		return written, err
	}
	s.overflow = append(s.overflow, bytes.Clone(p[written:]))
	return len(p), nil
}

func (s *server) writeResourceConnection(w http.ResponseWriter, r *http.Request, read *store.ResourceDirectoryRead, kind string, winners []resourceConnectionSelection, info pageInfo) error {
	defer telemetry.Begin(r.Context(), telemetry.DirectoryEncode).End()
	// A label page checks live authority once before its first item and once
	// after its last instead of before every item: its items all come from
	// the read's one pinned source, so the page is still bound to the
	// authority the read began with, at a cost independent of its size.
	pageAuthority := kind == "labels"
	release, err := legacyStreamLease(r.Context(), 256<<10)
	if err != nil {
		return err
	}
	defer release()
	file, _ := newLegacySpool()
	defer removeLegacySpool(file)
	spool := &resourceConnectionSpool{file: file, reserve: func(size uint64) error { return read.Reserve(r.Context(), size) }}
	encodingContext := hydratedSigningContext(r.Context(), w)
	buffer := bufio.NewWriterSize(spool, 32<<10)
	err = func() error {
		if pageAuthority && len(winners) > 0 {
			if err := read.Validate(r.Context()); err != nil {
				return err
			}
		}
		if _, err := buffer.WriteString(`{"nodes":[`); err != nil {
			return err
		}
		for index, winner := range winners {
			if err := func() error {
				load := read.Load
				if pageAuthority {
					load = read.LoadPageItem
				}
				value, err := load(r.Context(), winner.token)
				if err != nil {
					return err
				}
				defer value.Close()
				if kind == "documents" && strings.TrimSpace(r.URL.Query().Get("query")) != "" {
					value.Document.SearchSnippet, value.Document.MatchedTerms = winner.snippet, winner.terms
				}
				if index > 0 {
					if err := buffer.WriteByte(','); err != nil {
						return err
					}
				}
				item, _ := resourceConnectionItem(kind, value, "")
				return encodeHydratedJSON(encodingContext, buffer, reflect.ValueOf(item), 0)
			}(); err != nil {
				return err
			}
		}
		if _, err := buffer.WriteString(`],"pageInfo":`); err != nil {
			return err
		}
		if err := encodeHydratedJSON(encodingContext, buffer, reflect.ValueOf(info), 0); err != nil {
			return err
		}
		if _, err := buffer.WriteString("}\n"); err != nil {
			return err
		}
		return buffer.Flush()
	}()
	if err != nil {
		return err
	}
	pinned := kind == "documents" && pinnedDocumentList(r)
	if pinned {
		if err := read.Validate(r.Context()); err != nil {
			return err
		}
	} else if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
		// No bytes have left the spool. On a policy retry discard both
		// the selected tokens and the rejected page's work first.
		if !s.validateIssueRead(w, r, func() {
			for index := range winners {
				winners[index].release()
				winners[index] = resourceConnectionSelection{}
			}
			spool.overflow = nil
			removeLegacySpool(file)
			release()
			read.Close()
		}) {
			return nil
		}
	} else {
		if err := s.validateReadCredential(r); err != nil {
			return err
		}
		if err := read.Validate(r.Context()); err != nil {
			return err
		}
	}
	if !pinned && len(spool.overflow) == 0 {
		read.Close()
	}
	for index := range winners {
		winners[index].release()
		winners[index] = resourceConnectionSelection{}
	}
	if pinned {
		s.writePinnedDocumentSpool(w, r, spool, read.Close, release)
		return nil
	}
	if read.ProjectViewerOnly {
		markLoadRigProjectViewer(w)
	}
	spool.send(w, r)
	return nil
}

func (spool *resourceConnectionSpool) send(w http.ResponseWriter, r *http.Request) {
	file := spool.file
	releaseHydratedProducer(r.Context())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if file != nil {
		if err := copyLegacySpool(r.Context(), w, file); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	for _, part := range spool.overflow {
		if _, err := io.Copy(w, legacyContextReader{r.Context(), bytes.NewReader(part)}); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func resourceConnectionFields(kind string, teams map[string]domain.Team, names map[string]string) filterFields {
	switch kind {
	case "projects":
		return typedFields(map[string]func(domain.Project) any{
			"id": func(p domain.Project) any { return p.ID }, "name": func(p domain.Project) any { return p.Name },
			"slugId": func(p domain.Project) any { return p.SlugID }, "health": func(p domain.Project) any { return p.Health },
			"priority": func(p domain.Project) any { return p.Priority },
			"status": func(p domain.Project) any {
				return filterRelation(p.Status.ID, map[string]any{"name": p.Status.Name, "type": p.Status.Type})
			},
			"lead": func(p domain.Project) any { return userRelation(p.Lead) },
			"teams": func(p domain.Project) any {
				return relationList(p.TeamIDs, func(id string) any { return teamRelation(teams, id) })
			},
			"labels": func(p domain.Project) any {
				return relationList(p.LabelIDs, func(id string) any { return filterRelation(id, nil) })
			},
			"members": func(p domain.Project) any {
				return relationList(p.MemberIDs, func(id string) any { return filterRelation(id, nil) })
			},
			"initiatives": func(p domain.Project) any {
				return relationList(p.Initiatives, func(id string) any { return filterRelation(id, nil) })
			},
			"startDate": func(p domain.Project) any { return filterDate(p.StartDate) }, "targetDate": func(p domain.Project) any { return filterDate(p.TargetDate) },
			"createdAt": func(p domain.Project) any { return p.CreatedAt }, "updatedAt": func(p domain.Project) any { return p.UpdatedAt },
			"archivedAt": func(p domain.Project) any { return filterTime(p.ArchivedAt) },
		})
	case "projectMilestones":
		return typedFields(map[string]func(domain.ProjectMilestone) any{
			"id": func(m domain.ProjectMilestone) any { return m.ID }, "name": func(m domain.ProjectMilestone) any { return m.Name },
			"project": func(m domain.ProjectMilestone) any {
				return filterRelation(m.ProjectID, map[string]any{"name": names[m.ProjectID]})
			},
			"targetDate": func(m domain.ProjectMilestone) any { return filterDate(m.TargetDate) },
			"createdAt":  func(m domain.ProjectMilestone) any { return m.CreatedAt }, "updatedAt": func(m domain.ProjectMilestone) any { return m.UpdatedAt },
		})
	case "initiatives":
		return typedFields(map[string]func(domain.Initiative) any{
			"id": func(i domain.Initiative) any { return i.ID }, "name": func(i domain.Initiative) any { return i.Name },
			"slugId": func(i domain.Initiative) any { return i.SlugID }, "status": func(i domain.Initiative) any { return i.Status },
			"health": func(i domain.Initiative) any { return i.Health }, "owner": func(i domain.Initiative) any { return userRelation(i.Owner) },
			"creator": func(i domain.Initiative) any { return userRelation(&i.Creator) }, "targetDate": func(i domain.Initiative) any { return filterDate(i.TargetDate) },
			"projects": func(i domain.Initiative) any {
				return relationList(i.ProjectIDs, func(id string) any { return filterRelation(id, nil) })
			},
			"parentInitiatives": func(i domain.Initiative) any {
				return relationList(i.ParentInitiativeIDs, func(id string) any { return filterRelation(id, nil) })
			},
			"createdAt": func(i domain.Initiative) any { return i.CreatedAt }, "updatedAt": func(i domain.Initiative) any { return i.UpdatedAt },
		})
	case "labels":
		return typedFields(map[string]func(domain.IssueLabel) any{
			"id": func(l domain.IssueLabel) any { return l.ID }, "name": func(l domain.IssueLabel) any { return l.Name },
			"color": func(l domain.IssueLabel) any { return l.Color },
			"team": func(l domain.IssueLabel) any {
				if labelScopeIsWorkspace(l.Scope) {
					return nil
				}
				return teamRelation(teams, l.Scope)
			},
			"parent": func(l domain.IssueLabel) any { return filterRelation(l.GroupID, nil) }, "createdAt": func(l domain.IssueLabel) any { return l.CreatedAt },
			"archivedAt": func(l domain.IssueLabel) any { return filterTime(l.ArchivedAt) },
		})
	default:
		return typedFields(map[string]func(domain.Document) any{
			"id": func(d domain.Document) any { return d.ID }, "title": func(d domain.Document) any { return d.Title },
			"searchSnippet": func(d domain.Document) any { return d.SearchSnippet }, "matchedTerms": func(d domain.Document) any { return d.MatchedTerms },
			"slugId": func(d domain.Document) any { return d.SlugID }, "creator": func(d domain.Document) any { return userRelation(&d.Creator) },
			"teams": func(d domain.Document) any {
				return relationList(d.TeamIDs, func(id string) any { return teamRelation(teams, id) })
			},
			"projects": func(d domain.Document) any {
				return relationList(d.ProjectIDs, func(id string) any { return filterRelation(id, nil) })
			},
			"issue": func(d domain.Document) any { return filterRelation(d.IssueID, nil) }, "createdAt": func(d domain.Document) any { return d.CreatedAt },
			"updatedAt": func(d domain.Document) any { return d.UpdatedAt }, "archivedAt": func(d domain.Document) any { return filterTime(d.ArchivedAt) },
		})
	}
}

// GET /api/customers

func (s *server) listCustomersConnection(w http.ResponseWriter, r *http.Request) {
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	tiers := map[string]string{}
	for _, tier := range data.CustomerTiers {
		tiers[tier.ID] = tier.Name
	}
	statuses := map[string]string{}
	for _, status := range data.CustomerStatuses {
		statuses[status.ID] = status.Name
	}
	writeConnection(w, r, slices.Clone(data.Customers), map[string]func(domain.Customer) any{
		"id":          func(c domain.Customer) any { return c.ID },
		"name":        func(c domain.Customer) any { return c.Name },
		"domains":     func(c domain.Customer) any { return filterList(c.Domains) },
		"externalIds": func(c domain.Customer) any { return filterList(c.ExternalIDs) },
		"status": func(c domain.Customer) any {
			return filterRelation(c.Status, map[string]any{"name": firstNonEmpty(statuses[c.Status], c.Status)})
		},
		"tier":      func(c domain.Customer) any { return filterRelation(c.Tier, map[string]any{"name": tiers[c.Tier]}) },
		"owner":     func(c domain.Customer) any { return filterRelation(c.OwnerID, nil) },
		"revenue":   func(c domain.Customer) any { return c.AnnualRevenue },
		"size":      func(c domain.Customer) any { return c.Size },
		"createdAt": func(c domain.Customer) any { return c.CreatedAt },
		"updatedAt": func(c domain.Customer) any { return c.UpdatedAt },
	}, func(c domain.Customer, orderBy string) pageKey {
		return orderedKey(orderBy, c.ID, c.CreatedAt, c.UpdatedAt)
	})
}

// GET /api/customer-requests (the reference app: customerNeeds)

func (s *server) listCustomerNeedsConnection(w http.ResponseWriter, r *http.Request) {
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	archived := includeArchived(r)
	customerFilter, issueFilter, projectFilter := queryValues(r, "customerId"), queryValues(r, "issueId"), queryValues(r, "projectId")
	items := slices.DeleteFunc(slices.Clone(data.CustomerRequests), func(item domain.CustomerRequest) bool {
		return !archived && item.ArchivedAt != nil ||
			len(customerFilter) > 0 && !slices.Contains(customerFilter, item.CustomerID) ||
			len(issueFilter) > 0 && !slices.Contains(issueFilter, item.IssueID) ||
			len(projectFilter) > 0 && !slices.Contains(projectFilter, item.ProjectID)
	})
	writeConnection(w, r, items, map[string]func(domain.CustomerRequest) any{
		"id":         func(c domain.CustomerRequest) any { return c.ID },
		"body":       func(c domain.CustomerRequest) any { return c.Body },
		"customer":   func(c domain.CustomerRequest) any { return filterRelation(c.CustomerID, nil) },
		"issue":      func(c domain.CustomerRequest) any { return filterRelation(c.IssueID, nil) },
		"project":    func(c domain.CustomerRequest) any { return filterRelation(c.ProjectID, nil) },
		"priority":   func(c domain.CustomerRequest) any { return c.Priority },
		"source":     func(c domain.CustomerRequest) any { return c.Source },
		"creator":    func(c domain.CustomerRequest) any { return userRelation(&c.Creator) },
		"createdAt":  func(c domain.CustomerRequest) any { return c.CreatedAt },
		"updatedAt":  func(c domain.CustomerRequest) any { return c.UpdatedAt },
		"archivedAt": func(c domain.CustomerRequest) any { return filterTime(c.ArchivedAt) },
	}, func(c domain.CustomerRequest, orderBy string) pageKey {
		return orderedKey(orderBy, c.ID, c.CreatedAt, c.UpdatedAt)
	})
}

// GET /api/releases?first=…

func (s *server) listReleasesConnection(w http.ResponseWriter, r *http.Request) {
	data, ok := s.publicMetadata(w, r)
	if !ok {
		return
	}
	archived := includeArchived(r)
	pipelines := queryValues(r, "pipelineId")
	items := slices.DeleteFunc(slices.Clone(data.Releases), func(release domain.Release) bool {
		return !archived && release.ArchivedAt != nil || len(pipelines) > 0 && !slices.Contains(pipelines, release.PipelineID)
	})
	args, err := parsePageArgs(r)
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	fields := map[string]func(domain.Release) any{
		"id":         func(x domain.Release) any { return x.ID },
		"name":       func(x domain.Release) any { return x.Name },
		"slugId":     func(x domain.Release) any { return x.SlugID },
		"status":     func(x domain.Release) any { return x.Status },
		"pipeline":   func(x domain.Release) any { return filterRelation(x.PipelineID, nil) },
		"createdAt":  func(x domain.Release) any { return x.CreatedAt },
		"updatedAt":  func(x domain.Release) any { return x.UpdatedAt },
		"archivedAt": func(x domain.Release) any { return filterTime(x.ArchivedAt) },
	}
	filtered, err := applyResourceFilter(items, r.URL.Query().Get("filter"), typedFields(fields))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, err.Error())
		return
	}
	page := paginateConnection(filtered, func(x domain.Release) pageKey { return orderedKey(args.OrderBy, x.ID, x.CreatedAt, x.UpdatedAt) }, args)
	// Progress is computed for the returned page only.
	data.Releases = page.Nodes
	if err := s.store.PopulateReleaseProgress(r.Context(), &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	page.Nodes = data.Releases
	writeJSON(w, http.StatusOK, page)
}

// GET /api/webhooks?first=… (admin only, like the array form)
func (s *server) listWebhooksConnection(w http.ResponseWriter, r *http.Request) {
	read := s.readWebhookSettings(w, r, "", false)
	if read == nil {
		return
	}
	defer read.Close()
	writeConnection(w, r, webhookResponses(read.Data.Webhooks), map[string]func(publicapi.Webhook) any{
		"id":            func(x publicapi.Webhook) any { return x.ID },
		"name":          func(x publicapi.Webhook) any { return x.Name },
		"url":           func(x publicapi.Webhook) any { return x.URL },
		"enabled":       func(x publicapi.Webhook) any { return x.Enabled },
		"resourceTypes": func(x publicapi.Webhook) any { return filterList(x.ResourceTypes) },
		"teams": func(x publicapi.Webhook) any {
			return relationList(x.TeamIDs, func(id string) any { return filterRelation(id, nil) })
		},
		"createdAt": func(x publicapi.Webhook) any { return x.CreatedAt },
		"updatedAt": func(x publicapi.Webhook) any { return x.UpdatedAt },
	}, func(x publicapi.Webhook, orderBy string) pageKey {
		return orderedKey(orderBy, x.ID, x.CreatedAt, x.UpdatedAt)
	})
}

// publicIssueQuery is the caller's issue access without reading list query
// parameters (the public endpoints use their own filter syntax).
func (s *server) publicIssueQuery(r *http.Request) (domain.Bootstrap, store.IssueRecordQuery, error) {
	data, access, err := s.requestIssueQueryAccess(r)
	query := store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "all"}
	if err != nil {
		return data, query, err
	}
	if s.authDisabled {
		if archived := store.ArchivedTeamIDs(data); len(archived) > 0 {
			query.Access = &store.IssueRecordAccess{Admin: true, ArchivedTeamIDs: archived}
		}
		return data, query, nil
	}
	query.Access = &access
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		query.AllowedTeamIDs = slices.Clone(key.TeamIDs)
		if query.AllowedTeamIDs == nil {
			query.AllowedTeamIDs = []string{}
		}
	}
	return data, query, nil
}

func (s *server) authorizedPublicIssue(w http.ResponseWriter, r *http.Request, id string) (domain.Issue, store.IssueRecordQuery, bool) {
	_, query, err := s.publicIssueQuery(r)
	if err != nil {
		issueRecordsError(w, err)
		return domain.Issue{}, query, false
	}
	issue, err := s.store.AuthorizedIssueRecord(r.Context(), query, id)
	if err != nil {
		if errors.Is(err, store.ErrIssueQuery) || isNoRows(err) {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "issue not found")
		} else {
			issueRecordsError(w, err)
		}
		return issue, query, false
	}
	return issue, query, true
}

// GET /api/comments?issueId=|documentId=|projectId=|initiativeId=

func (s *server) listCommentsConnection(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	parents := map[string]string{}
	for _, name := range []string{"issueId", "documentId", "projectId", "initiativeId"} {
		if value := strings.TrimSpace(values.Get(name)); value != "" {
			parents[name] = value
		}
	}
	if len(parents) != 1 {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Provide exactly one of issueId, documentId, projectId or initiativeId")
		return
	}
	fields := map[string]func(domain.Comment) any{
		"id":        func(c domain.Comment) any { return c.ID },
		"body":      func(c domain.Comment) any { return c.Body },
		"user":      func(c domain.Comment) any { return userRelation(&c.User) },
		"parent":    func(c domain.Comment) any { return filterRelation(stringValue(c.ParentID), nil) },
		"resolved":  func(c domain.Comment) any { return c.Resolved },
		"createdAt": func(c domain.Comment) any { return c.CreatedAt },
		"updatedAt": func(c domain.Comment) any { return commentUpdatedAt(c) },
	}
	key := func(c domain.Comment, orderBy string) pageKey {
		return orderedKey(orderBy, c.ID, c.CreatedAt, commentUpdatedAt(c))
	}
	// The selected installed record owns nested comment values through encoding.
	pointMetadata := func(kind, ref string) (domain.Bootstrap, func(), bool) {
		if s.authDisabled {
			read, found, err := s.store.BeginInstalledResourcePointRead(context.WithoutCancel(r.Context()), workspaceKey(r), kind, ref)
			if err != nil {
				writeAPIStoreFailure(w, err, "Could not load workspace data")
				return domain.Bootstrap{}, nil, false
			}
			if !found {
				writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
				return domain.Bootstrap{}, nil, false
			}
			return read.Data, read.Close, true
		}
		if workspaceKey(r) == "" {
			writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
			return domain.Bootstrap{}, nil, false
		}
		if data, handed := takePagedMetadata(r, workspaceKey(r), authUser(r).ID); handed {
			filterBootstrapForAPIKey(&data, r)
			if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
				issueRecordsError(w, err)
				return domain.Bootstrap{}, nil, false
			}
			return data, func() {}, true
		}
		if !acquireProjection(r) {
			if retryAfter, refused := projectionRefused(r); refused {
				writeProjectionBusy(w, retryAfter)
			}
			return domain.Bootstrap{}, nil, false
		}
		var credential *domain.APIKey
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			credential = &key
		}
		access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, credential)
		var read *store.ResourceRead
		if err == nil {
			read, err = s.store.BeginProjectedInstalledResourcePointRead(r.Context(), access, kind, ref)
		}
		if err != nil {
			if s.writePolicyMoved(w, r, &err) {
				return domain.Bootstrap{}, nil, false
			}
			if errors.Is(err, store.ErrAuthForbidden) || isNoRows(err) {
				writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
			} else {
				writeAPIStoreFailure(w, err, "Could not load workspace data")
			}
			return domain.Bootstrap{}, nil, false
		}
		// The point reader owns credential team closure for this partial view.
		if credential != nil {
			filterApplicationScopeProjection(&read.Data, *credential)
		}
		if err := s.filterPreferenceIssueTeams(r, &read.Data); err != nil {
			read.Close()
			issueRecordsError(w, err)
			return domain.Bootstrap{}, nil, false
		}
		return read.Data, read.Close, true
	}
	if id, ok := parents["projectId"]; ok {
		if s.store.BoundedMetadataEnabled() {
			data, closeRead, ok := pointMetadata("projects", id)
			if !ok {
				return
			}
			defer closeRead()
			index := domain.ProjectIndexBySlugRef(data.Projects, id)
			if index < 0 {
				writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "project not found")
				return
			}
			writeConnection(w, r, store.ChildrenOf(&data.Projects[index]).Comments(), fields, key)
			return
		}
		data, ok := s.publicMetadata(w, r)
		if !ok {
			return
		}
		index := domain.ProjectIndexBySlugRef(data.Projects, id)
		if index < 0 {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "project not found")
			return
		}
		writeConnection(w, r, store.ChildrenOf(&data.Projects[index]).Comments(), fields, key)
		return
	}
	if id, ok := parents["initiativeId"]; ok {
		if s.store.BoundedMetadataEnabled() {
			data, closeRead, ok := pointMetadata("initiatives", id)
			if !ok {
				return
			}
			defer closeRead()
			index := domain.InitiativeIndexBySlugRef(data.Initiatives, id)
			if index < 0 {
				writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "initiative not found")
				return
			}
			writeConnection(w, r, data.Initiatives[index].Comments, fields, key)
			return
		}
		data, ok := s.publicMetadata(w, r)
		if !ok {
			return
		}
		index := domain.InitiativeIndexBySlugRef(data.Initiatives, id)
		if index < 0 {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "initiative not found")
			return
		}
		writeConnection(w, r, data.Initiatives[index].Comments, fields, key)
		return
	}
	// Issue and document discussions live in indexed content records.
	args, err := parsePageArgs(r, "createdAt")
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	if r.URL.Query().Get("filter") != "" {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "filter is not supported for issue and document comments; page with first/after")
		return
	}
	resource, workspace := "", ""
	if id, ok := parents["issueId"]; ok {
		issue, query, ok := s.authorizedPublicIssue(w, r, id)
		if !ok {
			return
		}
		resource, workspace = issue.ID, query.Workspace
	} else if s.store.BoundedMetadataEnabled() {
		ctx := r.Context()
		if s.authDisabled {
			ctx = context.WithoutCancel(ctx)
		} else if workspaceKey(r) == "" {
			writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
			return
		}
		userID := ""
		var credential *domain.APIKey
		var handed *domain.Bootstrap
		if !s.authDisabled {
			userID = authUser(r).ID
			if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
				credential = &key
			}
			if data, ok := takePagedMetadata(r, workspaceKey(r), userID); ok {
				handed = &data
			} else if !acquireProjection(r) {
				if retryAfter, refused := projectionRefused(r); refused {
					writeProjectionBusy(w, retryAfter)
				}
				return
			}
		}
		read, err := s.store.BeginResourceDirectoryRead(ctx, workspaceKey(r), userID, credential, "documents", handed)
		if err != nil {
			if s.writePolicyMoved(w, r, &err) {
				return
			}
			if s.authDisabled && errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrResourceAccessChanged) {
				writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
			} else if errors.Is(err, store.ErrAuthForbidden) || isNoRows(err) {
				writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
			} else {
				writeAPIStoreFailure(w, err, "Could not load workspace data")
			}
			return
		}
		defer read.Close()
		if !s.authDisabled {
			filterBootstrapForAPIKey(&read.Data, r)
			if err := s.filterPreferenceIssueTeams(r, &read.Data); err != nil {
				issueRecordsError(w, err)
				return
			}
		}
		// Current references take precedence over earlier historical aliases.
		var selected store.ResourceDirectoryToken
		found, exact := false, false
		if err := read.Reserve(ctx, 256); err != nil {
			writeAPIStoreFailure(w, err, "Could not load workspace data")
			return
		}
		err = read.Visit(ctx, func(value *store.ResourceDirectoryValue) error {
			document := value.Document
			match := document.ID == parents["documentId"] || document.SlugID == parents["documentId"]
			if match && !exact {
				selected, found, exact = value.Token, true, true
			} else if !found && parents["documentId"] != "" && slices.Contains(document.PreviousSlugIDs, parents["documentId"]) {
				selected, found = value.Token, true
			}
			return nil
		})
		if err == nil {
			err = read.Validate(ctx)
		}
		if err != nil {
			read.Close()
			if s.writePolicyMoved(w, r, &err) {
				return
			}
			if errors.Is(err, store.ErrAuthForbidden) || isNoRows(err) {
				writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
			} else {
				writeAPIStoreFailure(w, err, "Could not load workspace data")
			}
			return
		}
		if !found {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "document not found")
			return
		}
		document, err := read.LoadHeader(ctx, selected)
		if err != nil {
			writeAPIStoreFailure(w, err, "Could not load workspace data")
			return
		}
		defer document.Close()
		if !s.projectedDocumentVisible(read.Data, document.Document) {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "document not found")
			return
		}
		resource, workspace = document.Document.ID, read.Data.Workspace.URLKey
	} else {
		data, ok := s.publicMetadata(w, r)
		if !ok {
			return
		}
		document, err := documentByID(&data, parents["documentId"])
		if err != nil || !s.projectedDocumentVisible(data, *document) {
			writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "document not found")
			return
		}
		resource, workspace = document.ID, data.Workspace.URLKey
	}
	toContent := func(cursor *pageCursor) *store.ContentCursor {
		if cursor == nil {
			return nil
		}
		return &store.ContentCursor{CreatedAt: cursor.At, ID: cursor.ID}
	}
	page, err := s.store.ResourceCommentConnection(r.Context(), workspace, resource, toContent(args.After), toContent(args.Before), args.Size, args.Backward)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	result := connection[domain.Comment]{Nodes: page.Comments, PageInfo: pageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	if len(page.Keys) > 0 {
		encode := func(key store.ContentCursor) *string {
			raw, _ := json.Marshal(pageCursor{OrderBy: "createdAt", At: key.CreatedAt, ID: key.ID})
			value := encodeCursorBytes(raw)
			return &value
		}
		result.PageInfo.StartCursor = encode(page.Keys[0])
		result.PageInfo.EndCursor = encode(page.Keys[len(page.Keys)-1])
	}
	writeJSON(w, http.StatusOK, result)
}

func commentUpdatedAt(c domain.Comment) time.Time {
	if c.EditedAt != nil {
		return *c.EditedAt
	}
	return c.CreatedAt
}
