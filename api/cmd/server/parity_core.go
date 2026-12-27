package main

import (
	"context"
	"database/sql"
	"errors"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func pageRequest(r *http.Request) (int, int) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	if start < 0 {
		start = 0
	}
	return start, limit
}
func pageBounds(r *http.Request, total int) (int, int) {
	start, limit := pageRequest(r)
	start = min(start, total)
	return start, start + min(limit, total-start)
}
func writePage[T any](w http.ResponseWriter, r *http.Request, items []T) {
	start, end := pageBounds(r, len(items))
	writeSelectedPage(w, items[start:end], end, len(items))
}

func writeSelectedPage[T any](w http.ResponseWriter, nodes []T, end, total int) {
	next := ""
	if end < total {
		next = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes, "nextCursor": next, "total": total})
}
func parityID(kind string) string { return idgen.New(kind + "_") }

func (s *server) listProjectRelations(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		ctx, userID := r.Context(), authUser(r).ID
		var credential *domain.APIKey
		if s.authDisabled {
			ctx, userID = context.WithoutCancel(ctx), ""
		} else if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			credential = &key
		}
		if !s.authDisabled && userID == "" {
			writePage(w, r, []domain.ProjectRelation(nil))
			return
		}
		read, err := s.store.BeginResourceRelationRead(ctx, workspaceKey(r), userID, credential, "projects")
		if err != nil {
			if errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, context.Canceled) {
				writePage(w, r, []domain.ProjectRelation(nil))
			} else {
				issueRecordsError(w, err)
			}
			return
		}
		defer read.Close()
		if !s.authDisabled {
			filterBootstrapForAPIKey(&read.Data, r)
		}
		if err := read.Select(ctx, r.PathValue("id")); err != nil {
			issueRecordsError(w, err)
			return
		}
		items := read.ProjectRelations
		sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
		writePage(w, r, items)
		return
	}
	data := s.workspaceData(r)
	id := r.PathValue("id")
	items := slices.DeleteFunc(slices.Clone(data.ProjectRelations), func(item domain.ProjectRelation) bool { return item.ProjectID != id && item.RelatedProjectID != id })
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	writePage(w, r, items)
}
func (s *server) createProjectRelation(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectRelation
	if !decodeJSON(w, r, &input) {
		return
	}
	input.ProjectID = r.PathValue("id")
	if input.RelatedProjectID == "" || input.RelatedProjectID == input.ProjectID || !slices.Contains([]string{"related", "blocks", "blocked_by", "dependency"}, input.Type) {
		writeError(w, http.StatusBadRequest, "invalid project relation")
		return
	}
	var created domain.ProjectRelation
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "relation", input.ProjectID, input), workspaceKey(r), "project.relation_created", input.ProjectID, input, func(data *domain.Bootstrap) error {
		if _, err := fullProjectByID(data, input.ProjectID); err != nil {
			return err
		}
		if _, err := fullProjectByID(data, input.RelatedProjectID); err != nil {
			return err
		}
		if slices.ContainsFunc(data.ProjectRelations, func(item domain.ProjectRelation) bool {
			return item.ProjectID == input.ProjectID && item.RelatedProjectID == input.RelatedProjectID && item.Type == input.Type
		}) {
			return errConflict
		}
		now := time.Now().UTC()
		input.ID = parityID("project_relation")
		input.CreatedAt = now
		input.UpdatedAt = now
		data.ProjectRelations = append(data.ProjectRelations, input)
		created = input
		appendAudit(data, "relation_created", "project", input.ProjectID, map[string]any{"relationId": input.ID, "relatedProjectId": input.RelatedProjectID, "type": input.Type})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}
func (s *server) updateProjectRelation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Type string `json:"type"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if !slices.Contains([]string{"related", "blocks", "blocked_by", "dependency"}, input.Type) {
		writeError(w, http.StatusBadRequest, "invalid project relation type")
		return
	}
	var updated domain.ProjectRelation
	err := s.store.MutateWorkspaceScoped(projectRecordScope(r.Context(), "project", "relation", r.PathValue("id"), input), workspaceKey(r), "project.relation_updated", r.PathValue("relationId"), input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "projectRelations", ID: r.PathValue("relationId")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ProjectRelations, func(item domain.ProjectRelation) bool {
			return item.ID == r.PathValue("relationId") && item.ProjectID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		if data.ProjectRelations[index].Type == input.Type {
			updated = data.ProjectRelations[index]
			return store.ErrNoMutation
		}
		data.ProjectRelations[index].Type = input.Type
		data.ProjectRelations[index].UpdatedAt = time.Now().UTC()
		updated = data.ProjectRelations[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}
func (s *server) deleteProjectRelation(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspaceScoped(projectRecordScope(r.Context(), "project", "relation", r.PathValue("id"), nil), workspaceKey(r), "project.relation_deleted", r.PathValue("relationId"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "projectRelations", ID: r.PathValue("relationId")}}}, func(data *domain.Bootstrap) error {
		before := len(data.ProjectRelations)
		data.ProjectRelations = slices.DeleteFunc(data.ProjectRelations, func(item domain.ProjectRelation) bool {
			return item.ID == r.PathValue("relationId") && item.ProjectID == r.PathValue("id")
		})
		if before == len(data.ProjectRelations) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *server) projectHistory(w http.ResponseWriter, r *http.Request) {
	s.resourceHistory(w, r, "project")
}

// resourceHistory serves a project's or initiative's audit history. The audit
// log is admin-only, so the handler needs the workspace and the viewer's role,
// and reuses the authority resolved for this request when available. A stale
// project handoff is refused before the audit entries reach the response.
func (s *server) resourceHistory(w http.ResponseWriter, r *http.Request, kind string) {
	id := r.PathValue("id")
	if read := projectPointReadFor(r); kind == "project" && read != nil {
		entries := s.resourceAuditHistory(r, read.authority.Workspace.ID, read.authority.Role, kind, id)
		if !s.validateIssueRead(w, r, read.authority.Close) {
			return
		}
		if err := s.validatePointAuthorization(r, read.authority); err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		writePage(w, r, entries)
		return
	}
	access, ok := s.beginResourceSubview(w, r, kind+"s", id)
	if !ok {
		return
	}
	if access.WorkspaceID != "" {
		if authority, ok := r.Context().Value(pointResourceAuthorityKey{}).(*pointResourceAuthority); kind == "initiative" && ok && authority != nil && authority.id != "" && authority.access == access {
			id = authority.id
		}
		entries := s.resourceAuditHistory(r, access.WorkspaceID, access.ViewerRole(), kind, id)
		if !s.validateIssueRead(w, r, nil) {
			return
		}
		if r.Context().Value(issueReadSnapshotKey{}) != nil || s.finishResourceSubview(w, r, access) {
			writePage(w, r, entries)
		}
		return
	}
	data, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{})
	if !ok {
		return
	}
	writePage(w, r, s.resourceAuditHistory(r, data.Workspace.ID, data.ViewerRole, kind, id))
}

func (s *server) listInitiativeRelations(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		ctx, userID := r.Context(), authUser(r).ID
		var credential *domain.APIKey
		if s.authDisabled {
			ctx, userID = context.WithoutCancel(ctx), ""
		} else if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			credential = &key
		}
		if !s.authDisabled && userID == "" {
			writePage(w, r, []domain.InitiativeRelation(nil))
			return
		}
		read, err := s.store.BeginResourceRelationRead(ctx, workspaceKey(r), userID, credential, "initiatives")
		if err != nil {
			if errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, context.Canceled) {
				writePage(w, r, []domain.InitiativeRelation(nil))
			} else {
				issueRecordsError(w, err)
			}
			return
		}
		defer read.Close()
		if !s.authDisabled {
			filterBootstrapForAPIKey(&read.Data, r)
		}
		if err := read.Select(ctx, r.PathValue("id")); err != nil {
			issueRecordsError(w, err)
			return
		}
		items := read.InitiativeRelations
		sort.Slice(items, func(i, j int) bool { return items[i].SortOrder < items[j].SortOrder })
		writePage(w, r, items)
		return
	}
	data := s.workspaceData(r)
	id := r.PathValue("id")
	items := slices.DeleteFunc(slices.Clone(data.InitiativeRelations), func(item domain.InitiativeRelation) bool {
		return item.InitiativeID != id && item.RelatedInitiativeID != id
	})
	sort.Slice(items, func(i, j int) bool { return items[i].SortOrder < items[j].SortOrder })
	writePage(w, r, items)
}
func (s *server) createInitiativeRelation(w http.ResponseWriter, r *http.Request) {
	var input domain.InitiativeRelation
	if !decodeJSON(w, r, &input) {
		return
	}
	input.InitiativeID = r.PathValue("id")
	if input.RelatedInitiativeID == "" || input.RelatedInitiativeID == input.InitiativeID || !slices.Contains([]string{"related", "parent", "blocks", "blocked_by"}, input.Type) {
		writeError(w, http.StatusBadRequest, "invalid initiative relation")
		return
	}
	var created domain.InitiativeRelation
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "relation", input.InitiativeID, input), workspaceKey(r), "initiative.relation_created", input.InitiativeID, input, func(data *domain.Bootstrap) error {
		if _, err := initiativeByID(data, input.InitiativeID); err != nil {
			return err
		}
		if _, err := initiativeByID(data, input.RelatedInitiativeID); err != nil {
			return err
		}
		if slices.ContainsFunc(data.InitiativeRelations, func(item domain.InitiativeRelation) bool {
			return item.InitiativeID == input.InitiativeID && item.RelatedInitiativeID == input.RelatedInitiativeID && item.Type == input.Type
		}) {
			return errConflict
		}
		now := time.Now().UTC()
		input.ID = parityID("initiative_relation")
		if input.Type == "parent" {
			if err := changeInitiativeParent(data, input.InitiativeID, input.RelatedInitiativeID, true); err != nil {
				return err
			}
		}
		input.CreatedAt = now
		input.UpdatedAt = now
		input.SortOrder = float64(len(data.InitiativeRelations))
		data.InitiativeRelations = append(data.InitiativeRelations, input)
		created = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}
func (s *server) updateInitiativeRelation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Type      *string  `json:"type"`
		SortOrder *float64 `json:"sortOrder"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var updated domain.InitiativeRelation
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "relation", r.PathValue("id"), input), workspaceKey(r), "initiative.relation_updated", r.PathValue("relationId"), input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.InitiativeRelations, func(item domain.InitiativeRelation) bool {
			return item.ID == r.PathValue("relationId") && item.InitiativeID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		before := data.InitiativeRelations[index]
		if input.Type != nil {
			if !slices.Contains([]string{"related", "parent", "blocks", "blocked_by"}, *input.Type) {
				return errInvalid
			}
			previous := data.InitiativeRelations[index]
			if previous.Type != *input.Type && (previous.Type == "parent" || *input.Type == "parent") {
				if err := changeInitiativeParent(data, previous.InitiativeID, previous.RelatedInitiativeID, *input.Type == "parent"); err != nil {
					return err
				}
			}
			data.InitiativeRelations[index].Type = *input.Type
		}
		if input.SortOrder != nil {
			data.InitiativeRelations[index].SortOrder = *input.SortOrder
		}
		if unchangedEdit(before, data.InitiativeRelations[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.InitiativeRelations[index].UpdatedAt = time.Now().UTC()
		updated = data.InitiativeRelations[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}
func (s *server) deleteInitiativeRelation(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "relation", r.PathValue("id"), nil), workspaceKey(r), "initiative.relation_deleted", r.PathValue("relationId"), nil, func(data *domain.Bootstrap) error {
		for _, relation := range data.InitiativeRelations {
			if relation.ID == r.PathValue("relationId") && relation.InitiativeID == r.PathValue("id") && relation.Type == "parent" {
				if err := changeInitiativeParent(data, relation.InitiativeID, relation.RelatedInitiativeID, false); err != nil {
					return err
				}
			}
		}
		before := len(data.InitiativeRelations)
		data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(item domain.InitiativeRelation) bool {
			return item.ID == r.PathValue("relationId") && item.InitiativeID == r.PathValue("id")
		})
		if before == len(data.InitiativeRelations) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *server) initiativeHistory(w http.ResponseWriter, r *http.Request) {
	s.resourceHistory(w, r, "initiative")
}

func (s *server) listDocumentDrafts(w http.ResponseWriter, r *http.Request) {
	var data domain.Bootstrap
	if s.store.BoundedMetadataEnabled() {
		ctx, userID, credential := r.Context(), authUser(r).ID, documentRecordCredential(r)
		if s.authDisabled {
			ctx, userID, credential = context.WithoutCancel(ctx), "", nil
		}
		read, err := s.store.BeginDocumentAuxiliaryRead(ctx, workspaceKey(r), userID, credential, store.DocumentAuxiliaryReadRequest{Ref: r.PathValue("id"), Drafts: true})
		if err != nil {
			if errors.Is(err, store.ErrAuthForbidden) {
				writeError(w, http.StatusNotFound, "document not found")
			} else {
				writeError(w, http.StatusServiceUnavailable, "document drafts are temporarily unavailable")
			}
			return
		}
		if err := read.TransferOutput(r.Context()); err != nil {
			writeError(w, http.StatusServiceUnavailable, "document drafts are temporarily unavailable")
			return
		}
		data = read.Data
		if !s.authDisabled {
			filterBootstrapForAPIKey(&data, r)
		}
	} else {
		data = s.workspaceData(r)
	}
	id := r.PathValue("id")
	document, err := documentByID(&data, id)
	if err != nil || !s.projectedDocumentVisible(data, *document) {
		writeError(w, http.StatusNotFound, "document not found")
		return
	}
	items := slices.DeleteFunc(slices.Clone(data.DocumentContentDrafts), func(item domain.DocumentContentDraft) bool {
		return item.DocumentID != id || (!s.authDisabled && item.UserID != data.Viewer.ID)
	})
	writePage(w, r, items)
}
func (s *server) createDocumentDraft(w http.ResponseWriter, r *http.Request) {
	var input domain.DocumentContentDraft
	if !decodeJSON(w, r, &input) {
		return
	}
	var result domain.DocumentContentDraft
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "document.draft_created", r.PathValue("id"), nil, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, r.PathValue("id"))
		if err != nil {
			return err
		}
		if !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		index := slices.IndexFunc(data.DocumentContentDrafts, func(item domain.DocumentContentDraft) bool {
			return item.DocumentID == r.PathValue("id") && item.UserID == data.Viewer.ID
		})
		now := time.Now().UTC()
		if index >= 0 {
			draft := &data.DocumentContentDrafts[index]
			draft.Content = input.Content
			draft.ContentState = input.ContentState
			draft.ContentData = input.ContentData
			draft.Version++
			draft.UpdatedAt = now
			result = *draft
			return nil
		}
		input.ID = parityID("document_draft")
		input.DocumentID = r.PathValue("id")
		input.UserID = data.Viewer.ID
		input.Version = 1
		input.CreatedAt = now
		input.UpdatedAt = now
		data.DocumentContentDrafts = append(data.DocumentContentDrafts, input)
		result = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, result)
}
func (s *server) updateDocumentDraft(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Content         *string        `json:"content"`
		ContentState    *string        `json:"contentState"`
		ContentData     map[string]any `json:"contentData"`
		ExpectedVersion *int64         `json:"expectedVersion"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var result domain.DocumentContentDraft
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "document.draft_updated", r.PathValue("draftId"), input, func(data *domain.Bootstrap) error {
		document, docErr := documentByID(data, r.PathValue("id"))
		if docErr != nil {
			return docErr
		}
		if !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		index := slices.IndexFunc(data.DocumentContentDrafts, func(item domain.DocumentContentDraft) bool {
			return item.ID == r.PathValue("draftId") && item.DocumentID == r.PathValue("id") && item.UserID == data.Viewer.ID
		})
		if index < 0 {
			return errNotFound
		}
		draft := &data.DocumentContentDrafts[index]
		if input.ExpectedVersion != nil && *input.ExpectedVersion != draft.Version {
			return errConflict
		}
		before := *draft
		if input.Content != nil {
			draft.Content = *input.Content
		}
		if input.ContentState != nil {
			draft.ContentState = *input.ContentState
		}
		if input.ContentData != nil {
			draft.ContentData = input.ContentData
		}
		if unchangedEdit(before, *draft) {
			result = before
			return store.ErrNoMutation
		}
		draft.Version++
		draft.UpdatedAt = time.Now().UTC()
		result = *draft
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}
func (s *server) publishDocumentDraft(w http.ResponseWriter, r *http.Request) {
	var result domain.Document
	var replacedCollaborationID string
	workspace := workspaceKey(r)
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "document.draft_published")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "document.draft_published", r.PathValue("draftId"), map[string]string{"documentId": r.PathValue("id")}, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		document, docErr := documentByID(data, r.PathValue("id"))
		if docErr != nil {
			return docErr
		}
		if !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		index := slices.IndexFunc(data.DocumentContentDrafts, func(item domain.DocumentContentDraft) bool {
			return item.ID == r.PathValue("draftId") && item.DocumentID == r.PathValue("id") && item.UserID == data.Viewer.ID
		})
		if index < 0 {
			return errNotFound
		}
		document, err := documentByID(data, r.PathValue("id"))
		if err != nil {
			return err
		}
		draft := data.DocumentContentDrafts[index]
		if err := refuseFormerMemberStateMentions(data, document.ContentData, document.ContentState, draft.ContentState, firstNonEmpty(document.CollaborationID, document.ID)); err != nil {
			return err
		}
		// A draft written while the person was a member publishes no new mention of them.
		if err := refuseFormerMemberRichMentions(data, document.ContentData, document.ContentState, draft.ContentData, firstNonEmpty(document.CollaborationID, document.ID)); err != nil {
			return err
		}
		now := time.Now().UTC()
		workspace = data.Workspace.URLKey
		keepDocumentBaseline(document, *document)
		// Publishing replaces the body like restoring a version: editors on
		// the previous collaboration generation reload.
		replacedCollaborationID = startCollaborationGeneration(document)
		document.Content = draft.Content
		document.ContentState = draft.ContentState
		document.ContentData = draft.ContentData
		document.Version++
		document.MarkUpdated(data.Viewer, now)
		recordDocumentRevision(document, data.Viewer, now, true)
		data.DocumentContentDrafts = slices.Delete(data.DocumentContentDrafts, index, index+1)
		result = *document
		stageCollaborationWork(postCommit, workspace, document.ID, replacedCollaborationID, "", nil)
		return nil
	})
	if err == nil {
		s.realtime.broadcastDocumentConflict(workspace, replacedCollaborationID)
	}
	respondMutation(w, err, http.StatusOK, result)
}
func (s *server) deleteDocumentDraft(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "document.draft_deleted", r.PathValue("draftId"), nil, func(data *domain.Bootstrap) error {
		document, docErr := documentByID(data, r.PathValue("id"))
		if docErr != nil {
			return docErr
		}
		if !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		before := len(data.DocumentContentDrafts)
		data.DocumentContentDrafts = slices.DeleteFunc(data.DocumentContentDrafts, func(item domain.DocumentContentDraft) bool {
			return item.ID == r.PathValue("draftId") && item.DocumentID == document.ID && item.UserID == data.Viewer.ID
		})
		if before == len(data.DocumentContentDrafts) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *server) documentContentHistory(w http.ResponseWriter, r *http.Request) {
	if s.scaleHistory(w, r) || s.serveAuthorizedDocumentHistory(w, r) || s.retryBrowserRead(w, r, store.ErrPeerSnapshotRequired, nil) {
		return
	}
	var data domain.Bootstrap
	var auxiliary *store.DocumentAuxiliaryRead
	var detail *store.DocumentRead
	if s.store.BoundedMetadataEnabled() {
		ctx, userID, credential := r.Context(), authUser(r).ID, documentRecordCredential(r)
		if s.authDisabled {
			ctx, userID, credential = context.WithoutCancel(ctx), "", nil
		}
		var err error
		auxiliary, err = s.store.BeginDocumentAuxiliaryRead(ctx, workspaceKey(r), userID, credential, store.DocumentAuxiliaryReadRequest{Ref: r.PathValue("id"), History: true, PageHistory: true})
		if err != nil {
			if authorizationDenied(err) {
				writeError(w, http.StatusNotFound, "document not found")
			} else {
				writeDocumentHistoryFailure(w, r, "history_selection", err)
			}
			return
		}
		if err := auxiliary.TransferOutput(r.Context()); err != nil {
			writeDocumentHistoryFailure(w, r, "history_selection", err)
			return
		}
		data = auxiliary.Data
	} else {
		var err error
		detail, err = s.beginDocumentDetailRead(r, store.DocumentReadRequest{Ref: r.PathValue("id"), ReadOnly: true, Trash: true})
		if err != nil {
			if authorizationDenied(err) {
				writeError(w, http.StatusNotFound, "document not found")
			} else {
				writeDocumentHistoryFailure(w, r, "history_selection", err)
			}
			return
		}
		defer detail.Close()
		data = detail.Data
	}
	if !s.authDisabled {
		filterBootstrapForAPIKey(&data, r)
	}
	document, err := documentByID(&data, r.PathValue("id"))
	live := err == nil
	if !live {
		if deleted, _, ok := trashedDocument(&data, r.PathValue("id")); ok {
			document = &deleted
		}
	}
	if document == nil || live && !s.projectedDocumentVisible(data, *document) || !live && s.requestDocumentRole(r.Context(), data, deletedDocumentPolicy(data, *document)) == "none" {
		writeError(w, http.StatusNotFound, "document not found")
		return
	}
	start, limit := pageRequest(r)
	var page []domain.DocumentRevision
	total := len(document.Revisions)
	if auxiliary != nil && live {
		page, total, err = auxiliary.LoadRevisionPage(r.Context(), *document, start, limit)
		if err != nil {
			writeDocumentHistoryFailure(w, r, "history_page", err)
			return
		}
	} else {
		start = min(start, total)
		page = slices.Clone(document.Revisions[start : start+min(limit, total-start)])
	}
	var bodyErr error
	if auxiliary != nil {
		bodyErr = auxiliary.LoadRevisionBodies(r.Context(), page)
	} else {
		bodyErr = s.store.LoadDocumentRevisionBodies(r.Context(), data.Workspace.URLKey, page)
	}
	if bodyErr != nil {
		if errors.Is(bodyErr, store.ErrAuthForbidden) {
			writeSyncError(w, bodyErr)
		} else {
			writeDocumentHistoryFailure(w, r, "history_page", bodyErr)
		}
		return
	}
	var accessErr error
	if detail != nil {
		accessErr = s.validateDocumentDetailDelivery(r, detail)
	} else {
		accessErr = s.validateReadCredential(r)
	}
	if accessErr != nil {
		writeSyncError(w, accessErr)
		return
	}
	writeSelectedPage(w, page, min(start, total)+len(page), total)
}

func (s *server) archiveCustomerNeed(w http.ResponseWriter, r *http.Request) {
	archived := r.Method == http.MethodPost
	var result domain.CustomerRequest
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "customer_need.archive_toggled", r.PathValue("id"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "customerRequests", ID: r.PathValue("id")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == r.PathValue("id") })
		if index < 0 {
			return errNotFound
		}
		if archived {
			now := time.Now().UTC()
			data.CustomerRequests[index].ArchivedAt = &now
		} else {
			data.CustomerRequests[index].ArchivedAt = nil
		}
		data.CustomerRequests[index].UpdatedAt = time.Now().UTC()
		result = data.CustomerRequests[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) listReleaseNotes(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	items := slices.DeleteFunc(slices.Clone(data.ReleaseNotes), func(item domain.ReleaseNote) bool { return item.ReleaseID != r.PathValue("id") })
	writePage(w, r, items)
}
func (s *server) createReleaseNote(w http.ResponseWriter, r *http.Request) {
	var input domain.ReleaseNote
	if !decodeJSON(w, r, &input) {
		return
	}
	var result domain.ReleaseNote
	if s.store.BoundedMetadataEnabled() && (len(r.PathValue("id")) > 191 || strings.ContainsRune(r.PathValue("id"), '\x00')) {
		respondMutation(w, errNotFound, http.StatusCreated, result)
		return
	}
	err := s.store.MutateWorkspaceAppending(r.Context(), workspaceKey(r), "release.note_created", r.PathValue("id"), input, store.MetadataAppendScope{
		MetadataRecordScope: store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "releases", ID: r.PathValue("id")}}},
		AppendKinds:         []string{"releaseNotes", "releaseHistory"},
	}, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == r.PathValue("id") }) {
			return errNotFound
		}
		now := time.Now().UTC()
		input.ID = parityID("release_note")
		input.ReleaseID = r.PathValue("id")
		input.Creator = data.Viewer
		input.CreatedAt = now
		input.UpdatedAt = now
		data.ReleaseNotes = append(data.ReleaseNotes, input)
		data.ReleaseHistory = append(data.ReleaseHistory, domain.ReleaseHistory{ID: parityID("release_history"), ReleaseID: input.ReleaseID, Actor: data.Viewer, Action: "note_created", Metadata: map[string]any{"noteId": input.ID}, CreatedAt: now})
		result = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, result)
}
func (s *server) updateReleaseNote(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Title     *string        `json:"title"`
		Body      *string        `json:"body"`
		BodyData  map[string]any `json:"bodyData"`
		Published *bool          `json:"published"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var result domain.ReleaseNote
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "release.note_updated", r.PathValue("noteId"), input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "releaseNotes", ID: r.PathValue("noteId")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ReleaseNotes, func(item domain.ReleaseNote) bool {
			return item.ID == r.PathValue("noteId") && item.ReleaseID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		item := &data.ReleaseNotes[index]
		before := *item
		if input.Title != nil {
			item.Title = *input.Title
		}
		if input.Body != nil {
			item.Body = *input.Body
		}
		if input.BodyData != nil {
			if err := refuseNewFormerMemberMentions(data, before.BodyData, input.BodyData); err != nil {
				return err
			}
			item.BodyData = input.BodyData
		}
		now := time.Now().UTC()
		// Publishing a published note keeps its original date.
		if input.Published != nil && *input.Published != (item.PublishedAt != nil) {
			if *input.Published {
				item.PublishedAt = &now
			} else {
				item.PublishedAt = nil
			}
		}
		if unchangedEdit(before, *item) {
			result = before
			return store.ErrNoMutation
		}
		item.UpdatedAt = now
		result = *item
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}
func (s *server) deleteReleaseNote(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "release.note_deleted", r.PathValue("noteId"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "releaseNotes", ID: r.PathValue("noteId")}}}, func(data *domain.Bootstrap) error {
		before := len(data.ReleaseNotes)
		data.ReleaseNotes = slices.DeleteFunc(data.ReleaseNotes, func(item domain.ReleaseNote) bool {
			return item.ID == r.PathValue("noteId") && item.ReleaseID == r.PathValue("id")
		})
		if before == len(data.ReleaseNotes) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *server) releaseHistory(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	items := slices.DeleteFunc(slices.Clone(data.ReleaseHistory), func(item domain.ReleaseHistory) bool { return item.ReleaseID != r.PathValue("id") })
	writePage(w, r, items)
}

// teamResourceScope names the workspace metadata a team overview resource
// write reads and changes (teams, sections, pins and the collection a pin is
// validated against), so the store copies and compares only those
// collections instead of the whole workspace snapshot. Pins validated against
// other collections keep the full metadata snapshot.
func teamResourceScope(ctx context.Context, resourceType string) context.Context {
	fields := []string{"teams", "teamResourceSections", "teamPinnedResources"}
	switch resourceType {
	case "", "link":
	case "document":
		fields = append(fields, "documents")
	case "project":
		fields = append(fields, "projects")
	case "initiative":
		fields = append(fields, "initiatives")
	default:
		return ctx
	}
	return store.WithMetadataFields(ctx, fields...)
}

func (s *server) createTeamResourceSection(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var item domain.TeamResourceSection
	err := s.store.MutateWorkspace(teamResourceScope(r.Context(), ""), workspaceKey(r), "team.resource_section_created", r.PathValue("id"), input, func(data *domain.Bootstrap) error {
		if !validateResourceIDs(data, "team", []string{r.PathValue("id")}) {
			return errNotFound
		}
		now := time.Now().UTC()
		position := 0.0
		for _, section := range data.TeamResourceSections {
			if section.TeamID == r.PathValue("id") {
				position = max(position, section.Position+1)
			}
		}
		item = domain.TeamResourceSection{ID: parityID("team_resource_section"), TeamID: r.PathValue("id"), Name: strings.TrimSpace(input.Name), Position: position, CreatedAt: now, UpdatedAt: now}
		data.TeamResourceSections = append(data.TeamResourceSections, item)
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}
func (s *server) updateTeamResourceSection(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name     *string  `json:"name"`
		Position *float64 `json:"position"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.TeamResourceSection
	err := s.store.MutateWorkspaceScoped(teamResourceScope(r.Context(), ""), workspaceKey(r), "team.resource_section_updated", r.PathValue("sectionId"), input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "teamResourceSections", ID: r.PathValue("sectionId")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.TeamResourceSections, func(value domain.TeamResourceSection) bool {
			return value.ID == r.PathValue("sectionId") && value.TeamID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		current := &data.TeamResourceSections[index]
		before := *current
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" {
				return errInvalid
			}
			current.Name = name
		}
		if input.Position != nil {
			current.Position = *input.Position
		}
		if unchangedEdit(before, *current) {
			item = before
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		item = *current
		return nil
	})
	respondMutation(w, err, http.StatusOK, item)
}
func (s *server) deleteTeamResourceSection(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspace(teamResourceScope(r.Context(), ""), workspaceKey(r), "team.resource_section_deleted", r.PathValue("sectionId"), nil, func(data *domain.Bootstrap) error {
		before := len(data.TeamResourceSections)
		data.TeamResourceSections = slices.DeleteFunc(data.TeamResourceSections, func(item domain.TeamResourceSection) bool {
			return item.ID == r.PathValue("sectionId") && item.TeamID == r.PathValue("id")
		})
		if len(data.TeamResourceSections) == before {
			return errNotFound
		}
		for index := range data.TeamPinnedResources {
			if data.TeamPinnedResources[index].TeamID == r.PathValue("id") && data.TeamPinnedResources[index].SectionID == r.PathValue("sectionId") {
				data.TeamPinnedResources[index].SectionID = ""
				data.TeamPinnedResources[index].UpdatedAt = time.Now().UTC()
			}
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *server) createTeamPinnedResource(w http.ResponseWriter, r *http.Request) {
	var input domain.TeamPinnedResource
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.TeamPinnedResource
	if input.ResourceType == "link" && input.URL != "" && (strings.TrimSpace(input.Title) == "" || strings.TrimSpace(input.Title) == strings.TrimSpace(input.URL)) {
		input.Title = resourceLinkName(input.URL)
	}
	ctx := teamResourceScope(r.Context(), input.ResourceType)
	if input.ResourceType == "issue" {
		// Validating an issue pin needs that issue record only.
		ctx = withIssueScope(r.Context(), &input.ResourceID)
	}
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "team.resource_pinned", r.PathValue("id"), input, func(data *domain.Bootstrap) error {
		input.Title = strings.TrimSpace(input.Title)
		if input.Title == "" && input.ResourceType == "document" && input.ResourceID != "" {
			// Untitled documents pin under their live title or the placeholder.
			if document, err := documentByID(data, input.ResourceID); err == nil {
				input.Title = documentDisplayTitle(document.Title)
			}
		}
		if input.Title == "" || input.ResourceType == "" {
			return errInvalid
		}
		if input.SectionID != "" && !slices.ContainsFunc(data.TeamResourceSections, func(section domain.TeamResourceSection) bool {
			return section.ID == input.SectionID && section.TeamID == r.PathValue("id")
		}) {
			return errInvalid
		}
		if input.ResourceID != "" && !validateResourceIDs(data, input.ResourceType, []string{input.ResourceID}) {
			return errInvalid
		}
		now := time.Now().UTC()
		input.ID = parityID("team_resource")
		input.TeamID = r.PathValue("id")
		// New pins go to the end of the team's list.
		input.Position = 0
		for _, resource := range data.TeamPinnedResources {
			if resource.TeamID == input.TeamID {
				input.Position = max(input.Position, resource.Position+1)
			}
		}
		input.CreatedAt = now
		input.UpdatedAt = now
		data.TeamPinnedResources = append(data.TeamPinnedResources, input)
		item = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}
func (s *server) updateTeamResource(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Title     *string  `json:"title"`
		URL       *string  `json:"url"`
		SectionID *string  `json:"sectionId"`
		Position  *float64 `json:"position"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.URL != nil {
		link := strings.TrimSpace(*input.URL)
		if lower := strings.ToLower(link); !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			writeError(w, http.StatusBadRequest, "url must be an http(s) link")
			return
		}
		input.URL = &link
	}
	var item domain.TeamPinnedResource
	err := s.store.MutateWorkspaceScoped(teamResourceScope(r.Context(), ""), workspaceKey(r), "team.resource_updated", r.PathValue("resourceId"), input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "teamPinnedResources", ID: r.PathValue("resourceId")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.TeamPinnedResources, func(value domain.TeamPinnedResource) bool {
			return value.ID == r.PathValue("resourceId") && value.TeamID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		current := &data.TeamPinnedResources[index]
		before := *current
		if input.Title != nil {
			current.Title = *input.Title
		}
		if input.URL != nil {
			if current.ResourceType != "link" {
				return errInvalid
			}
			current.URL = *input.URL
		}
		if input.SectionID != nil {
			current.SectionID = *input.SectionID
		}
		if input.Position != nil {
			current.Position = *input.Position
		}
		if unchangedEdit(before, *current) {
			item = before
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		item = *current
		return nil
	})
	respondMutation(w, err, http.StatusOK, item)
}
func (s *server) deleteTeamResource(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspaceScoped(teamResourceScope(r.Context(), ""), workspaceKey(r), "team.resource_deleted", r.PathValue("resourceId"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "teamPinnedResources", ID: r.PathValue("resourceId")}}}, func(data *domain.Bootstrap) error {
		before := len(data.TeamPinnedResources)
		data.TeamPinnedResources = slices.DeleteFunc(data.TeamPinnedResources, func(item domain.TeamPinnedResource) bool {
			return item.ID == r.PathValue("resourceId") && item.TeamID == r.PathValue("id")
		})
		if before == len(data.TeamPinnedResources) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) listAgentActivities(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	items := slices.Clone(data.AgentActivities)
	if session := r.URL.Query().Get("sessionId"); session != "" {
		items = slices.DeleteFunc(items, func(item domain.AgentActivity) bool { return item.SessionID != session })
	}
	writePage(w, r, items)
}
func (s *server) createAgentActivity(w http.ResponseWriter, r *http.Request) {
	var input domain.AgentActivity
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.AgentActivity
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "agent.activity_created", input.SessionID, input, func(data *domain.Bootstrap) error {
		if input.SessionID == "" || input.Type == "" {
			return errInvalid
		}
		if !s.authDisabled {
			session, err := ownedAgentSession(data, input.SessionID)
			if err != nil {
				return err
			}
			input.SessionID = session.ID
		}
		now := time.Now().UTC()
		input.ID = parityID("agent_activity")
		input.Status = "running"
		input.CreatedAt = now
		input.UpdatedAt = now
		data.AgentActivities = append(data.AgentActivities, input)
		item = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}

// agentActivityOwned refuses an activity of another person's chat like a
// missing one. An activity never changes its chat and a chat never changes its
// owner, so the check may precede the write.
func (s *server) agentActivityOwned(r *http.Request, id string) error {
	if s.authDisabled {
		return nil
	}
	workspace := workspaceKey(r)
	data, _, err := s.store.WorkspaceMetadataFieldsScoped(r.Context(), workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "agentActivities", ID: id}}}, "agentActivities")
	if err != nil {
		return err
	}
	index := slices.IndexFunc(data.AgentActivities, func(item domain.AgentActivity) bool { return item.ID == id })
	if index < 0 {
		return errNotFound
	}
	read, err := s.store.ReadAgentConversation(r.Context(), workspace, authUser(r).ID, data.AgentActivities[index].SessionID, false)
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	read.Close()
	return nil
}

func (s *server) updateAgentActivity(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Status   *string        `json:"status"`
		Body     *string        `json:"body"`
		Metadata map[string]any `json:"metadata"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := s.agentActivityOwned(r, r.PathValue("id")); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	var item domain.AgentActivity
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "agent.activity_updated", r.PathValue("id"), input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "agentActivities", ID: r.PathValue("id")}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.AgentActivities, func(value domain.AgentActivity) bool { return value.ID == r.PathValue("id") })
		if index < 0 {
			return errNotFound
		}
		current := &data.AgentActivities[index]
		before := *current
		if input.Status != nil {
			current.Status = *input.Status
		}
		if input.Body != nil {
			current.Body = *input.Body
		}
		if input.Metadata != nil {
			current.Metadata = input.Metadata
		}
		if unchangedEdit(before, *current) {
			item = before
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		item = *current
		return nil
	})
	respondMutation(w, err, http.StatusOK, item)
}
func (s *server) listAIConversations(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	items := slices.DeleteFunc(slices.Clone(data.AIConversations), func(item domain.AIConversation) bool { return !s.authDisabled && item.UserID != data.Viewer.ID })
	writePage(w, r, items)
}
func (s *server) createAIConversation(w http.ResponseWriter, r *http.Request) {
	var input domain.AIConversation
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.AIConversation
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "ai.conversation_created", "ai", input, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		input.ID = parityID("ai_conversation")
		input.UserID = data.Viewer.ID
		input.Status = "active"
		input.CreatedAt = now
		input.UpdatedAt = now
		data.AIConversations = append(data.AIConversations, input)
		item = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}
func (s *server) updateAIConversation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Title   *string        `json:"title"`
		Status  *string        `json:"status"`
		Context map[string]any `json:"context"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.AIConversation
	err := s.mutateInternalConversation(r, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.AIConversations, func(value domain.AIConversation) bool {
			return value.ID == r.PathValue("id") && value.UserID == data.Viewer.ID
		})
		if index < 0 {
			return errNotFound
		}
		current := &data.AIConversations[index]
		before := *current
		if input.Title != nil {
			current.Title = *input.Title
		}
		if input.Status != nil {
			current.Status = *input.Status
		}
		if input.Context != nil {
			current.Context = input.Context
		}
		if unchangedEdit(before, *current) {
			item = before
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		item = *current
		return nil
	})
	respondMutation(w, err, http.StatusOK, item)
}
func (s *server) createAIPromptProgress(w http.ResponseWriter, r *http.Request) {
	var input domain.AIPromptProgress
	if !decodeJSON(w, r, &input) {
		return
	}
	var item domain.AIPromptProgress
	if s.store.BoundedMetadataEnabled() && (len(input.ConversationID) > 191 || strings.ContainsRune(input.ConversationID, '\x00')) {
		respondMutation(w, errNotFound, http.StatusCreated, item)
		return
	}
	err := s.store.MutateWorkspaceAppending(r.Context(), workspaceKey(r), "ai.prompt_progress_created", input.ConversationID, input, store.MetadataAppendScope{
		MetadataRecordScope: store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "aiConversations", ID: input.ConversationID}}},
		AppendKinds:         []string{"aiPromptProgress"},
	}, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.AIConversations, func(value domain.AIConversation) bool {
			return value.ID == input.ConversationID && value.UserID == data.Viewer.ID
		}) {
			return errNotFound
		}
		now := time.Now().UTC()
		input.ID = parityID("ai_progress")
		input.Progress = max(0, min(100, input.Progress))
		input.CreatedAt = now
		input.UpdatedAt = now
		data.AIPromptProgress = append(data.AIPromptProgress, input)
		item = input
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}
