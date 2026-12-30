package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type internalRequesterAuthorizationKey struct{}

type internalRequesterAuthorization struct {
	service *server
	actor   mcpActor
}

func internalJSONRequest(ctx context.Context, method, path string, values map[string]string, input any) (*http.Request, error) {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	// The synthetic request has its own body, even when its caller was a
	// request with a decoded body.
	if ctx.Value(documentRequestBodyKey{}) != nil {
		ctx = context.WithValue(ctx, documentRequestBodyKey{}, (*documentRequestBody)(nil))
	}
	request := withAuthorizationBody(httptest.NewRequest(method, "http://flow.internal"+path, body).WithContext(ctx))
	request.Header.Set("Content-Type", "application/json")
	for name, value := range values {
		request.SetPathValue(name, value)
	}
	return request, nil
}

func (s *server) mutateInternalConversation(r *http.Request, input any, mutate func(*domain.Bootstrap) error) error {
	ctx := r.Context()
	id := r.PathValue("id")
	const event = "ai.conversation_updated"
	if id != "" && len(id) <= 191 && !strings.ContainsRune(id, '\x00') {
		selected := store.WithMetadataRecords(ctx, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "aiConversations", ID: id}}})
		err := s.store.MutateWorkspace(selected, workspaceKey(r), event, id, input, mutate)
		if !errors.Is(err, store.ErrMetadataPageBudget) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// Inline and oversized conversations use the cold write admission and
	// the conversation collection. The point transaction has rolled back.
	ctx = store.WithMetadataFields(store.WithColdWork(ctx, "edit AI conversation"), "aiConversations")
	return s.store.MutateWorkspace(ctx, workspaceKey(r), event, id, input, mutate)
}

// The older in-process JSON adapter has no URL. Register its actual HTTP
// routes explicitly so delegated calls still check both principals before
// the handler mutates anything.
func authorizeInternalJSONHandler(r *http.Request, values map[string]string, handler http.HandlerFunc) error {
	auth, enabled := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization)
	if !enabled || auth.actor.AuthorizationUserID == "" {
		return nil
	}
	s := auth.service
	routes := []struct {
		handler http.HandlerFunc
		path    string
	}{
		{s.createIssueRecord, "/api/issue-records"}, {s.updateIssueRecord, "/api/issue-records/{id}"},
		{s.createProject, "/api/projects"}, {s.updateProject, "/api/projects/{id}"},
		{s.createInitiative, "/api/initiatives"}, {s.updateInitiative, "/api/initiatives/{id}"},
		{s.createProjectMilestone, "/api/projects/{id}/milestones"}, {s.updateProjectMilestone, "/api/projects/{id}/milestones/{milestoneId}"},
		{s.createProjectResource, "/api/projects/{id}/resources"},
		{s.createProjectUpdate, "/api/projects/{id}/updates"}, {s.updateProjectUpdate, "/api/projects/{id}/updates/{updateId}"},
		{s.createInitiativeUpdate, "/api/initiatives/{id}/updates"}, {s.updateInitiativeUpdate, "/api/initiatives/{id}/updates/{updateId}"},
		{s.createRelease, "/api/releases"}, {s.updateRelease, "/api/releases/{id}"},
		{s.createDraft, "/api/drafts"}, {s.updateDraft, "/api/drafts/{id}"},
		{s.createWorkspaceLabel, "/api/labels"}, {s.createLabelGroup, "/api/label-groups"},
		{s.createTeamLabel, "/api/teams/{id}/labels"},
		{s.createIssueLink, "/api/issue-records/{id}/links"}, {s.createRelation, "/api/issue-records/{id}/relations"},
		{s.deleteRelation, "/api/issue-records/{id}/relations/{relationId}"}, {s.deleteAttachment, "/api/issue-records/{id}/attachments/{attachmentId}"},
		{s.setIssueReleases, "/api/issue-records/{id}/releases"},
		{s.updateReview, "/api/reviews/{id}"}, {s.submitReview, "/api/reviews/{id}/submit"},
	}
	for _, route := range routes {
		if reflect.ValueOf(route.handler).Pointer() != reflect.ValueOf(handler).Pointer() {
			continue
		}
		path := route.path
		for name, value := range values {
			path = strings.ReplaceAll(path, "{"+name+"}", value)
		}
		prepareAuthorizationBody(r)
		request := r.Clone(r.Context())
		request.URL.Path = path
		err := s.internalAuthorizeRequester(request, auth.actor)
		if err == nil {
			passKeptAccess(r, request, auth.actor.AuthorizationUserID)
		}
		return err
	}
	return fmt.Errorf("internal route requirements are not registered")
}

func (s *server) internalAuthorizeRequester(r *http.Request, actor mcpActor) error {
	if _, enabled := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); !enabled || actor.AuthorizationUserID == "" {
		return nil
	}
	user, err := s.store.UserByID(r.Context(), actor.AuthorizationUserID)
	if err != nil || !user.Active {
		return toolAccessError(err, errors.New("requester access was revoked"))
	}
	// Both principals and the handler use the same bounded decode.
	prepareAuthorizationBody(r)
	request := r.Clone(context.WithValue(r.Context(), authUserContextKey{}, user))
	response := newToolRecorder(request)
	if !s.authorizeWorkspaceRequest(response, request, user) {
		if _, err := response.result(); err != nil {
			return err
		}
		return fmt.Errorf("requester cannot perform this action")
	}
	passKeptAccess(r, request, user.ID)
	return nil
}

func mcpAgentSessionTool(name string) bool {
	switch name {
	case "list_agent_sessions", "get_agent_session", "archive_agent_session":
		return true
	}
	return false
}

func mcpIssueQueryTool(name string) bool {
	switch name {
	case "get_issue", "list_issues", "count_issues", "search_issues":
		return true
	}
	return false
}

func (s *server) internalToolActor(ctx context.Context, actor mcpActor) (mcpActor, error) {
	if actor.AuthorizationUserID == "" {
		return actor, nil
	}
	// The application and the person must both have current access. Do not
	// replace the application's attribution with the requesting person.
	application, access, err := s.store.IssueQueryAccess(ctx, actor.WorkspaceKey, actor.User.ID)
	if err != nil || !application.Viewer.Active {
		return actor, toolAccessError(err, errors.New("application access was revoked"))
	}
	requester, _, err := s.store.IssueQueryAccess(ctx, actor.WorkspaceKey, actor.AuthorizationUserID)
	if err != nil || !requester.Viewer.Active {
		return actor, toolAccessError(err, errors.New("requester access was revoked"))
	}
	actor.requester = &requester
	teams := slices.Clone(access.VisibleTeamIDs)
	teams = slices.DeleteFunc(teams, func(id string) bool {
		return apiKeyTeamRestrictionSelected(actor.APIKey) && !slices.Contains(actor.APIKey.TeamIDs, id)
	})
	actor.APIKey.TeamRestriction, actor.APIKey.TeamIDs = "selected", teams
	return actor, nil
}

func mcpProjectReadTool(name string) bool {
	switch name {
	case "list_projects", "get_project", "list_milestones":
		return true
	}
	return false
}

func (s *server) internalProjectTool(ctx context.Context, actor mcpActor, name string, args map[string]any) (any, bool, error) {
	if !mcpProjectReadTool(name) {
		return nil, false, nil
	}
	access, err := s.store.ResolveAccess(ctx, actor.WorkspaceKey, firstNonEmpty(actor.AuthorizationUserID, actor.User.ID), &actor.APIKey)
	if err != nil {
		return nil, true, err
	}
	// Resolve names and aliases in MCP order before reading the selected ID.
	if name != "list_projects" {
		ref := stringArg(args, "query")
		if name == "list_milestones" {
			ref = stringArg(args, "project")
		}
		var project domain.Project
		projectID, choices, err := s.store.InternalProjectLookup(ctx, access, ref, mcpSlugRef(ref, "project"), nil)
		if err != nil {
			return nil, true, err
		}
		if choices != nil {
			if err := s.store.ValidateAccess(ctx, access); err != nil {
				return nil, true, err
			}
			return nil, true, fmt.Errorf("project %q not found; use a project ID, slug, or name%s", strings.TrimSpace(ref), mcpChoiceHint(choices))
		}
		if projectID != "" {
			project, err = s.store.AuthorizedProjectRecord(ctx, access, projectID)
			if errors.Is(err, store.ErrAuthForbidden) {
				return nil, true, err
			}
		}
		if err != nil || project.ID == "" || project.ID != projectID {
			data, err := s.mcpWorkspaceDataFrom(ctx, actor, s.store.ProjectDirectoryMetadata)
			if err != nil {
				return nil, true, err
			}
			project, err = mcpFindProject(data, ref)
			if err != nil {
				return nil, true, err
			}
		}
		if err := s.store.ValidateAccess(ctx, access); err != nil {
			return nil, true, err
		}
		if name == "list_milestones" {
			return store.ChildrenOf(&project).Milestones(), true, nil
		}
		return project, true, nil
	}
	start, err := strconv.Atoi(stringArg(args, "cursor"))
	if err != nil && stringArg(args, "cursor") != "" {
		start = -1
	}
	filter := store.InternalProjectPageFilter{
		Query: stringArg(args, "query") != "", State: stringArg(args, "state") != "",
		Team: stringArg(args, "team") != "", Member: stringArg(args, "member") != "",
		Initiative: stringArg(args, "initiative") != "",
	}
	if filter.Query || filter.State || filter.Team || filter.Member || filter.Initiative {
		filter.Match = func(data domain.Bootstrap) func(domain.Project) bool {
			return func(project domain.Project) bool {
				return len(filterProjects(data, []domain.Project{project}, args)) != 0
			}
		}
	}
	items, next, err := s.store.InternalProjectPage(ctx, access, start, listPageSize(nil, intArg(args, "limit", 50)), filter)
	if err != nil {
		return nil, true, err
	}
	return map[string]any{"items": items, "nextCursor": next}, true, err
}

func internalIssueToolFields(name string, args map[string]any, fields []string) []string {
	if name == "get_issue" && stringArg(args, "project") == "" {
		// The detail adds cycle dates. People and labels come from the authorized record.
		return []string{"cycles"}
	}
	if name == "list_issues" {
		fields = nil
		for _, key := range []string{"assignee", "delegate"} {
			if value := stringArg(args, key); value != "" && value != "null" && !equalFoldAny(strings.TrimPrefix(value, "@"), "me") {
				fields = append(fields, "users")
				break
			}
		}
		for _, key := range []string{"label", "cycle", "project", "release"} {
			if stringArg(args, key) != "" {
				fields = append(fields, key+"s")
			}
		}
		if slices.Contains(stringsArg(args, "fields"), "triageIntel") {
			fields = append(fields, "issueSuggestions")
		}
		return fields
	}
	if mcpIssueQueryTool(name) {
		if stringArg(args, "project") == "" {
			fields = slices.DeleteFunc(fields, func(field string) bool { return field == "projects" })
		}
		if stringArg(args, "release") == "" {
			fields = slices.DeleteFunc(fields, func(field string) bool { return field == "releases" })
		}
	}
	return fields
}
