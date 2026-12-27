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
	admitted := writeAdmissionFrom(r.Context())
	pinned := admitted != nil
	if pinned && (!simple || admitted.target != id) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	if !simple {
		ctx, closeOutputs := beginMetadataOutputReads(ctx)
		defer closeOutputs()
		s.answerProjectEdit(w, r, id, input, &updated, func(may func(string) bool, epoch string) error {
			mutate := projectEditWithSuggestionPrune(ctx, postCommit, id, input, may, &updated)
			return s.store.UpdatePortfolioProject(store.WithExpectedAuthzEpoch(ctx, epoch), workspace, id, input, mutate)
		})
		return
	}
	// A simple edit does not name links, so they stay as they are.
	ctx = store.WithScopedSelectionWrite(ctx)
	viewer := requestedProjectBarrier(r)
	if viewer != "" {
		postCommit.RequestProjectBarrier(id, viewer)
	}
	// Keep HTTP authorization intact. The summary writer also checks the
	// original credential in its transaction on every attempt.
	if credential, ok := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential); ok {
		if credential.apiKey != nil {
			ctx = store.WithProjectResourceCredential(ctx, *credential.apiKey, applicationApproved)
		} else if credential.sessionToken != "" && credential.userID == authUser(r).ID {
			ctx = store.WithProjectResourceSession(ctx, credential.sessionToken, allowedAuthenticationMethodPolicy)
		}
	}
	mutate := projectEditWithSuggestionPrune(ctx, postCommit, id, input, nil, &updated)
	if pinned {
		if handled, writeErr := s.store.TryProjectSummary(ctx, workspace, admitted.workspaceID, id, input, scope, mutate); handled {
			if writeErr == nil && viewer != "" {
				s.writeProjectBarrier(w, r, postCommit)
			}
			if errors.Is(writeErr, store.ErrResourceAccessChanged) {
				if !s.restartWrite(r, writeErr) {
					issueRecordsErrorFor(w, r, writeErr)
				}
				return
			}
			if writeErr != nil {
				respondMutation(w, writeErr, http.StatusOK, nil)
				return
			}
			// The write committed at the epoch of the admission's access.
			links := linkChanges{bound: true, views: []store.AccessContext{admitted.projectAccess}}
			respondMutation(w, nil, http.StatusOK, s.shownProject(r, links, updated))
			return
		}
		// Inline records still need the ordinary path. The existing
		// admission prevents this recheck from pinning another snapshot.
		*r = *r.WithContext(store.WithWriteAuthority(ctx, nil))
		if !s.authorizeInstalledWrite(w, r) {
			return
		}
		ctx = r.Context()
		// The key can be reused between authorization and a retry.
		edit := projectEditWithSuggestionPrune(ctx, postCommit, id, input, nil, &updated)
		mutate = func(data *domain.Bootstrap) error {
			if data.Workspace.ID != admitted.workspaceID {
				return store.ErrResourceAccessChanged
			}
			return edit(data)
		}
	}
	s.answerProjectEdit(w, r, id, input, &updated, func(_ func(string) bool, epoch string) error {
		err := s.store.MutateWorkspaceScoped(ctx, workspace, "project.updated", id, input, scope, mutate)
		if len(input.MemberIDs) != 0 && errors.Is(err, store.ErrMetadataPageBudget) && !store.MayHaveCommitted(err) {
			// The selected users fit by count. Let the portfolio writer own their full records.
			fallback, closeOutputs := beginMetadataOutputReads(ctx)
			defer closeOutputs()
			err = s.store.UpdatePortfolioProject(store.WithExpectedAuthzEpoch(fallback, epoch), workspace, id, input, mutate)
		}
		if err == nil {
			if viewer != "" {
				s.writeProjectBarrier(w, r, postCommit)
			}
			s.applySummaryDisplay(r, input, postCommit, &updated)
		}
		return err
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
			markCreateReceiptRefused(w)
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
	ordinary := ctx
	sqlWrite := s.documentSQLWrite(r, input)
	if sqlWrite {
		ctx = store.WithDocumentUpdateWrite(ctx, s.documentSQLRequest(r, input, "", nil))
	}
	create := s.documentCreateCallback(input, viewer, &created)
	err := s.store.CreatePortfolioDocument(ctx, workspaceKey(r), selection, input, create)
	if sqlWrite && errors.Is(err, store.ErrDocumentSaveInline) {
		requestDocumentBody(r).installedSave = true
		if !s.authorizeInstalledWrite(w, r) {
			return
		}
		sqlWrite = false
		err = s.store.CreatePortfolioDocument(ordinary, workspaceKey(r), selection, input, create)
	}
	if sqlWrite && s.restartWrite(r, err) {
		return
	}
	if sqlWrite && errors.Is(err, store.ErrDatabaseWriteBusy) {
		writeStoreBusy(w, err)
		return
	}
	if sqlWrite && errors.Is(err, store.ErrConcurrentWrite) {
		writeVersionConflict(w, nil)
		return
	}
	if sqlWrite && (errors.Is(err, store.ErrAuthExpired) || errors.Is(err, store.ErrAuthInvalid)) {
		clearSessionCookie(w, r)
		writeError(w, http.StatusUnauthorized, "Your workspace session has expired")
		return
	}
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
	workspace := firstNonEmpty(workspaceKey(r), s.store.DefaultWorkspaceKey())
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
	s.respondRestore(w, r, err, restored)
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
