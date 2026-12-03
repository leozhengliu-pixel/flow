package main

import (
	"context"
	"errors"
	"net/http"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func (s *server) updatePortfolioProject(w http.ResponseWriter, r *http.Request) {
	if !s.store.BoundedMetadataEnabled() {
		s.updateProject(w, r)
		return
	}
	var input domain.ProjectMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id, workspace := r.PathValue("id"), workspaceKey(r)
	var updated domain.Project
	mutate := projectEditCallback(id, input, &updated)
	scopeInput := input
	scopeInput.Archived = nil // Suggestion cleanup runs after the project commit.
	scope, simple := boundedProjectEditScope(id, scopeInput)
	var err error
	if simple {
		ctx := store.WithScopedSelectionWrite(r.Context())
		err = s.store.MutateWorkspaceScoped(ctx, workspace, "project.updated", id, input, scope, mutate)
	} else {
		ctx, closeOutputs := beginMetadataOutputReads(r.Context())
		defer closeOutputs()
		err = s.store.UpdatePortfolioProject(ctx, workspace, id, input, mutate)
	}
	if err == nil && input.Archived != nil && *input.Archived && updated.ArchivedAt != nil {
		s.queueProjectSuggestionPrune(workspace, id, *updated.ArchivedAt)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createPortfolioDocument(w http.ResponseWriter, r *http.Request) {
	defer telemetry.Begin(r.Context(), telemetry.DocumentSave).End()
	var input documentInput
	if !s.decodeDocumentBody(w, r, &input) {
		return
	}
	telemetry.RecordDocumentBody(r.Context())
	var created domain.Document
	var viewer templateAccess
	var selection store.PortfolioDocumentCreate
	if input.TemplateID != nil && *input.TemplateID != "" {
		var err error
		viewer, err = s.requestTemplateAccess(r)
		if err != nil {
			respondMutation(w, err, http.StatusCreated, nil)
			return
		}
		selection.TemplateID = *input.TemplateID
	}
	selection.IssueIDs = scopeIDs(input.IssueID)
	if input.ProjectIDs != nil {
		selection.ProjectIDs = normalizedStrings(*input.ProjectIDs)
	}
	if input.SubscriberIDs != nil {
		selection.SubscriberIDs = *input.SubscriberIDs
	}
	ctx := r.Context()
	if s.store.BoundedMetadataEnabled() {
		var closeOutputs func()
		ctx, closeOutputs = beginMetadataOutputReads(ctx)
		defer closeOutputs()
	}
	err := s.store.CreatePortfolioDocument(ctx, workspaceKey(r), selection, input, documentCreateCallback(input, viewer, &created))
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) deletePortfolioDocument(w http.ResponseWriter, r *http.Request) {
	if !s.store.BoundedMetadataEnabled() {
		s.deleteLegacyDocument(w, r)
		return
	}
	id := r.PathValue("id")
	workspace, removedID := workspaceKey(r), id
	var directory memberDirectory
	var prepareRecipients func(context.Context, string, []string) error
	if s.pointRoute(r) {
		prepareRecipients = func(ctx context.Context, workspaceID string, ids []string) (err error) {
			directory, err = s.documentTrashRecipients(ctx, workspaceID, authUser(r).ID, ids)
			return err
		}
	} else {
		directory = s.documentMemberDirectory(r)
	}
	ctx, closeOutputs := beginMetadataOutputReads(r.Context())
	defer closeOutputs()
	err := s.store.DeletePortfolioDocument(ctx, workspace, id, prepareRecipients, func(data *domain.Bootstrap, resolvedID string) error {
		return s.documentDeleteCallback(r.Context(), resolvedID, directory, &workspace, &removedID)(data)
	})
	s.finishDocumentDelete(w, r, err, workspace, removedID)
}

func (s *server) documentTrashRecipients(ctx context.Context, workspaceID, actorID string, ids []string) (memberDirectory, error) {
	defer telemetry.Begin(ctx, telemetry.Authorization).End()
	directory := memberDirectory{loaded: true, activeOnly: true, users: map[string]domain.User{}, roles: map[string]string{}, teams: map[string][]string{}}
	// Deletion removes explicit subscriptions before building its notices.
	// Only the document's stored subscribers are candidates for those notices.
	for _, id := range ids {
		if _, checked := directory.roles[id]; checked || id == "" || id == actorID {
			continue
		}
		user, role, teams, err := s.store.DocumentTrashRecipient(ctx, workspaceID, id)
		if errors.Is(err, store.ErrAuthForbidden) {
			directory.roles[id] = ""
			continue
		}
		if err != nil {
			return memberDirectory{}, err
		}
		directory.users[id], directory.roles[id], directory.teams[id] = user, role, teams
	}
	return directory, nil
}
