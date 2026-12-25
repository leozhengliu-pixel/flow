package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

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
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "project.updated")
	scopeInput := input
	scopeInput.Archived = nil // Suggestion cleanup runs after the project commit.
	scope, simple := boundedProjectEditScope(id, scopeInput)
	if !simple {
		var closeOutputs func()
		ctx, closeOutputs = beginMetadataOutputReads(ctx)
		defer closeOutputs()
	}
	s.answerProjectEdit(w, r, id, input, &updated, func(removable func(string) bool, epoch string) error {
		mutate := projectEditWithSuggestionPrune(ctx, postCommit, id, input, removable, &updated)
		if simple { // The links stay as they are.
			return s.store.MutateWorkspaceScoped(store.WithScopedSelectionWrite(ctx), workspace, "project.updated", id, input, scope, mutate)
		}
		return s.store.UpdatePortfolioProject(store.WithExpectedAuthzEpoch(ctx, epoch), workspace, id, input, mutate)
	})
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
		policy := telemetry.Begin(r.Context(), telemetry.DocumentWritePolicy)
		viewer, err = s.requestTemplateAccess(r)
		policy.End()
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
	ctx := r.Context()
	if input.SubscriberIDs != nil {
		if s.authDisabled {
			selection.SubscriberIDs = normalizedStrings(*input.SubscriberIDs)
		} else {
			ctx = store.WithDocumentSubscriberValidation(ctx)
		}
	}
	if s.store.BoundedMetadataEnabled() {
		var closeOutputs func()
		ctx, closeOutputs = beginMetadataOutputReads(ctx)
		defer closeOutputs()
	}
	err := s.store.CreatePortfolioDocument(ctx, workspaceKey(r), selection, input, s.documentCreateCallback(input, viewer, &created))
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
	prepareRecipients := func(ctx context.Context, workspaceID string, ids []string) (err error) {
		directory, err = s.documentTrashRecipients(ctx, workspaceID, authUser(r).ID, ids)
		return err
	}
	ctx, closeOutputs := beginMetadataOutputReads(r.Context())
	defer closeOutputs()
	err := s.store.DeletePortfolioDocument(ctx, workspace, id, prepareRecipients, func(data *domain.Bootstrap, resolvedID string) error {
		return s.documentDeleteCallback(r.Context(), resolvedID, directory, &workspace, &removedID)(data)
	})
	s.finishDocumentDelete(w, r, err, workspace, removedID)
}

func (s *server) documentTrashRecipients(ctx context.Context, workspaceID, actorID string, ids []string) (memberDirectory, error) {
	defer telemetry.Begin(ctx, telemetry.DocumentTrashCleanup).End()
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

type documentTrashRestoreIDKey struct{}

func documentTrashRestoreID(r *http.Request) string {
	id, _ := r.Context().Value(documentTrashRestoreIDKey{}).(string)
	return id
}

func (s *server) trashRestoreAuthorizationRepository(r *http.Request, workspace string) (*store.SQLiteStore, error) {
	if !s.store.BoundedMetadataEnabled() {
		return s.store, nil
	}
	if parts, ok := scaleEscapedRouteParts(r, "/api/trash/{id}/restore"); ok && len(parts) == 4 {
		id := parts[2]
		document, err := s.store.DocumentTrashRestoreCandidate(r.Context(), workspace, id)
		if err != nil {
			return nil, err
		}
		if document {
			*r = *r.WithContext(context.WithValue(r.Context(), documentTrashRestoreIDKey{}, id))
			return nil, nil
		}
	}
	return s.legacyColdAuthorizationRepository(r, false)
}

func (s *server) restoreBoundedTrashDocument(w http.ResponseWriter, r *http.Request, id string) bool {
	if !s.store.BoundedMetadataEnabled() {
		return false
	}
	workspace := workspaceKey(r)
	if documentTrashRestoreID(r) != id || id == "" {
		// Direct calls (including development and agent routes) can bypass the
		// HTTP dispatch probe. The mutation still applies the same policy.
		document, err := s.store.DocumentTrashRestoreCandidate(r.Context(), workspace, id)
		if err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return true
		}
		if !document {
			return false
		}
	}
	defer telemetry.Begin(r.Context(), telemetry.DocumentSave).End()
	ctx, closeOutputs := beginMetadataOutputReads(r.Context())
	defer closeOutputs()
	var restored domain.Document
	err := s.store.RestorePortfolioDocument(ctx, workspace, id, func(data *domain.Bootstrap, document *domain.Document) error {
		entry := data.Trash[0]
		policy := telemetry.Begin(ctx, telemetry.DocumentWritePolicy)
		admin := workspaceAdminRole(data.ViewerRole) && (document == nil || adminMayRestoreDocument(s, r, *data, *document))
		denied := !admin && (entry.DeletedBy.ID != data.Viewer.ID || document != nil && (document.Creator.ID != data.Viewer.ID || s.requestDocumentRole(ctx, *data, *document) != "owner")) || apiKeyTrashOutsideScope(r, *data, entry)
		policy.End()
		if denied {
			return store.ErrAuthForbidden
		}
		if document == nil {
			return errInvalid
		}
		restored = restoreTrashedDocument(data, entry, *document)
		data.Trash = nil
		appendAudit(data, "restored", entry.ResourceType, entry.ResourceID, nil)
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	respondMutation(w, err, http.StatusOK, restored)
	return true
}

func restoreTrashedDocument(data *domain.Bootstrap, entry domain.TrashEntry, document domain.Document) domain.Document {
	document.MarkUpdated(data.Viewer, time.Now().UTC())
	document.Version++
	data.Documents = append([]domain.Document{document}, data.Documents...)
	restoreDocumentLinks(data, document.ID, entry.Links)
	syncDocumentProjectResources(data, document)
	return document
}
