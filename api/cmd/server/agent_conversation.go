package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) agentConversationPolicy(r *http.Request) (domain.Bootstrap, store.IssueRecordQuery, error) {
	data, access, err := s.requestIssueQueryAccess(r)
	if err != nil {
		return data, store.IssueRecordQuery{}, err
	}
	if s.authDisabled && data.Viewer.ID == "" {
		data.Viewer = requestActor(s, r)
	}
	query := store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "all"}
	query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, data, access)
	return data, query, nil
}

func (s *server) readAgentConversation(r *http.Request, ref string, bodies bool) (*store.AgentConversationRead, error) {
	data, _, err := s.agentConversationPolicy(r)
	if err != nil {
		return nil, err
	}
	return s.readAgentConversationFor(r.Context(), data, ref, bodies)
}

func (s *server) readAgentConversationFor(ctx context.Context, data domain.Bootstrap, ref string, bodies bool) (*store.AgentConversationRead, error) {
	read, err := s.store.ReadAgentConversation(ctx, data.Workspace.URLKey, data.Viewer.ID, ref, bodies)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return read, err
}

func (s *server) withCompletedAgentSession(r *http.Request, session domain.AgentSession, use func(domain.AgentSession)) {
	if !store.AgentSessionHasOffloaded(session) {
		use(session)
		return
	}
	if err := s.store.WithAgentSessionBodies(r.Context(), workspaceKey(r), session, use); err != nil {
		log.Printf("load agent session %s: %v", session.ID, err)
	}
}

func (s *server) mutateAgentConversation(r *http.Request, ref, event string, payload any, create bool, edit func(*domain.AgentSession) (*domain.AgentActivity, error)) error {
	return s.mutateAgentConversationFor(r.Context(), workspaceKey(r), requestActor(s, r).ID, ref, event, payload, create, edit)
}

func (s *server) mutateAgentConversationFor(ctx context.Context, workspace, userID, ref, event string, payload any, create bool, edit func(*domain.AgentSession) (*domain.AgentActivity, error)) error {
	err := s.store.MutateAgentConversation(ctx, workspace, userID, ref, event, payload, create, edit)
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	if errors.Is(err, store.ErrAgentConversationSelection) {
		return &agentSelectionError{err}
	}
	return err
}

type agentSelectionError struct{ error }

func (e *agentSelectionError) Error() string {
	return strings.TrimPrefix(e.error.Error(), store.ErrAgentConversationSelection.Error()+": ")
}

func (*agentSelectionError) Unwrap() error { return errInvalid }

func (s *server) loadAgentIssues(r *http.Request, data domain.Bootstrap, query store.IssueRecordQuery, field string, ids []string) ([]domain.Issue, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query.Filter = store.IssueFilter{Field: field, Values: ids}
	query.Limit = len(ids)
	page, err := s.store.QueryIssueRecords(r.Context(), query)
	if err != nil {
		return nil, err
	}
	return s.projectIssueRecordReferences(r, data, query, page.Items)
}

func (s *server) readAgentPromptRecords(r *http.Request, data domain.Bootstrap, query store.IssueRecordQuery, selection store.AgentPromptSelection) (*store.AgentPromptRead, error) {
	selection.Unrestricted, selection.AllowedTeams = s.authDisabled, query.AllowedTeamIDs
	key, hasKey := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if hasKey && key.Actor == "app" && !apiKeyHasScope(key, "initiative:read") && !apiKeyHasScope(key, "initiative:write") {
		selection.Initiatives = nil
	}
	read, err := s.store.ReadAgentPromptRecords(r.Context(), data, selection)
	if err != nil {
		return nil, err
	}
	if !s.authDisabled && query.AllowedTeamIDs != nil {
		// The link scope needs the full team ancestry, including ancestors
		// outside the credential's team list.
		read.Data.Documents = slices.DeleteFunc(read.Data.Documents, func(doc domain.Document) bool {
			return apiKeyDocumentOutsideScope(r, data, doc)
		})
	}
	if hasKey {
		filterApplicationScopeProjection(&read.Data, key)
	}
	return read, nil
}

func agentMessageLinks(message string) (projects, documents []string) {
	for _, match := range agentProjectLinkPattern.FindAllStringSubmatch(message, agentReferencedResourceLimit*4) {
		ref, err := url.PathUnescape(match[1])
		if err == nil && !slices.Contains(projects, ref) {
			projects = append(projects, ref)
		}
	}
	for _, match := range agentDocumentLinkPattern.FindAllStringSubmatch(message, agentReferencedResourceLimit*4) {
		ref, err := url.PathUnescape(match[1])
		if err == nil && !slices.Contains(documents, ref) {
			documents = append(documents, ref)
		}
	}
	return projects, documents
}

func agentConversationRoute(r *http.Request) bool {
	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(path) < 3 || path[0] != "api" || path[1] != "agent" || path[2] != "sessions" {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return len(path) == 3 || len(path) == 4
	case http.MethodPost:
		return len(path) == 3 || len(path) == 4 && path[3] == "stream" ||
			len(path) == 5 && (path[4] == "messages" || path[4] == "stop") ||
			len(path) == 6 && path[4] == "messages" && path[5] == "stream"
	case http.MethodPatch:
		return len(path) >= 6 && path[4] == "messages" && (len(path) == 6 || len(path) == 7 && path[6] == "stream")
	}
	return false
}
