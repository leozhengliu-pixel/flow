package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// createDocumentAttachment stores media and files pasted or dropped into a
// document body. The upload is recorded on the document, so the served
// /uploads URL passes the attachment visibility check for everyone who can see
// the document, and the returned URL is embedded directly into the content.
func (s *server) createDocumentAttachment(w http.ResponseWriter, r *http.Request) {
	limit := uploadLimit()
	form, err := openUploadForm(w, r, limit)
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	file, err := form.File()
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	defer file.Close()
	filename, contentType := file.FileName(), file.Header.Get("Content-Type")
	documentID := r.PathValue("id")
	attachmentID := "document_attachment_" + newCollaborationID()
	objectKey := attachmentID + "_" + filepath.Base(filename)
	storage, err := s.storage()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	upload, policyErr := s.checkUploadPolicy(workspaceKey(r), filename, file)
	if policyErr != nil {
		writeError(w, http.StatusForbidden, policyErr.Error())
		return
	}
	transfer := telemetry.Begin(r.Context(), telemetry.DocumentAttachmentTransfer)
	size, err := form.Store(r.Context(), storage, objectKey, upload, contentType, limit)
	transfer.End()
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	attachment := domain.Attachment{ID: attachmentID, Title: filename, URL: "/uploads/" + objectKey, ContentType: contentType, Size: size, CreatedAt: time.Now().UTC()}
	if cred, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential); cred.apiKey == nil {
		err = s.validateReadCredential(r)
	}
	if err == nil {
		attachment, err = s.recordAttachmentWithRetry(r.Context(), workspaceKey(r), documentID, attachment, r)
	}
	if attachmentWriteRefused(err) {
		_ = storage.Delete(context.WithoutCancel(r.Context()), objectKey)
	}
	respondMutation(w, err, http.StatusCreated, attachment)
}

// canAttachDocument checks the current document for each principal. The
// application and the person can have different team and user grants.
func (s *server) canAttachDocument(ctx context.Context, data domain.Bootstrap, document domain.Document) bool {
	return workspaceFeatureEnabled(data.WorkspaceSettings, "documents") && canEditDocument(s.requestDocumentRole(ctx, data, document))
}

// recordDocumentAttachment records a stored upload on a document the actor
// can edit (store.ErrAuthForbidden otherwise). The REST upload above and the
// MCP attachment tools share it, so both apply the same document roles,
// including the scope a document inherits from a private team. A creator left
// empty is the actor.
func (s *server) recordDocumentAttachment(ctx context.Context, workspace, documentID string, attachment domain.Attachment) (domain.Attachment, error) {
	return s.recordAttachmentWithRetry(ctx, workspace, documentID, attachment, nil)
}

// A missing commit reply or a failed local installation can leave a stored
// attachment. Discard its file only on a definite refusal.
func attachmentWriteRefused(err error) bool {
	if err == nil || errors.Is(err, store.ErrCommitOutcomeUnknown) {
		return false
	}
	return errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, errNotFound) ||
		errors.Is(err, store.ErrDatabaseWriteBusy) || errors.Is(err, store.ErrDatabaseUnavailable) ||
		errors.Is(err, store.ErrMetadataWorkBudget) || errors.Is(err, store.ErrResourceAccessChanged) ||
		errors.Is(err, store.ErrWriteLockBusy) || errors.Is(err, store.ErrColdMetadataBusy) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// A transfer may outlast admission. Only retries spend the remaining write
// budget. Keys are checked on each attempt, sessions need the original request.
func (s *server) recordAttachmentWithRetry(ctx context.Context, workspace, documentID string, attachment domain.Attachment, r *http.Request) (domain.Attachment, error) {
	defer telemetry.Begin(ctx, telemetry.DocumentSave).End()
	deadline := store.WriteAdmissionFrom(ctx).Deadline()
	if deadline.IsZero() {
		deadline = time.Now().Add(store.InteractiveWriteAdmissionBudget())
	}
	cred, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	saved, err := s.recordDocumentAttachmentOnce(ctx, workspace, documentID, attachment)
	if !errors.Is(err, store.ErrAttachmentPolicyChanged) || cred.apiKey == nil && r == nil {
		return saved, err
	}
	retry, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for errors.Is(err, store.ErrAttachmentPolicyChanged) && !errors.Is(err, store.ErrCommitOutcomeUnknown) {
		select {
		case <-retry.Done():
		case <-time.After(25 * time.Millisecond):
		}
		if err = retry.Err(); err != nil {
			break
		}
		attempt := retry
		if cred.apiKey == nil {
			attempt, err = s.readmitAttachmentSession(r.WithContext(retry))
			if err != nil {
				break
			}
		}
		saved, err = s.recordDocumentAttachmentOnce(attempt, workspace, documentID, attachment)
	}
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, store.ErrCommitOutcomeUnknown) {
		err = store.ErrDatabaseWriteBusy
	}
	return saved, err
}

// readmitAttachmentSession repeats the workspace checks of an admitted browser
// upload after a policy change. The writer checks the document grant itself.
func (s *server) readmitAttachmentSession(r *http.Request) (context.Context, error) {
	ctx, workspace := r.Context(), workspaceKey(r)
	credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if credential.apiKey != nil || credential.sessionToken == "" {
		return nil, store.ErrAuthForbidden
	}
	// Read the stamp first, so that a change during the checks is noticed.
	epoch, err := s.store.DocumentBodySocketEpoch(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if err := s.validateReadCredential(r); err != nil {
		return nil, err
	}
	created, err := s.store.SessionCreatedAt(ctx, credential.sessionToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrAuthForbidden
	}
	if err != nil {
		return nil, err
	}
	data, err := s.committedWorkspacePolicy(ctx, workspace)
	if err != nil {
		return nil, err
	}
	role, status, err := s.store.WorkspaceRole(ctx, data.Workspace.ID, credential.userID)
	if err != nil {
		return nil, err
	}
	permission, feature := permissionForRequest(r), featureForPath(r.URL.Path)
	if status != "active" || role == "guest" && guestRestrictedPath(r.URL.Path) ||
		permission != "" && !workspacePermissionAllows(data.WorkspaceSettings, permission, role) ||
		feature != "" && !workspaceFeatureEnabled(data.WorkspaceSettings, feature) {
		return nil, store.ErrAuthForbidden
	}
	principal := s.policyPrincipalFor(ctx, r)
	if !principal.found && principal.err == nil {
		// An in-process tool carries the verified session without a cookie.
		principal.auth, principal.err = s.store.SessionAuthentication(ctx, credential.sessionToken)
		principal.found = principal.err == nil
	}
	if failure := s.workspaceAuthenticationFailure(ctx, workspace, data, role, principal, false); failure != nil {
		if failure.cause != nil {
			return nil, failure.cause
		}
		return nil, store.ErrAuthForbidden
	}
	return store.WithAttachmentSessionPolicy(ctx, epoch, created.Add(workspaceSessionDuration(data.WorkspaceSettings)))
}

// committedWorkspacePolicy reads workspace settings at the database's current
// revision. The installed copy can be behind another server's change.
func (s *server) committedWorkspacePolicy(ctx context.Context, workspace string) (domain.Bootstrap, error) {
	read, err := s.store.BeginIssueReadSnapshot(ctx, workspace)
	if errors.Is(err, store.ErrBoundedMetadataCoverage) {
		// Without the record journal one server owns the workspace.
		data, ok := s.store.WorkspaceSettingsMetadata(workspace)
		if !ok {
			return data, store.ErrAuthForbidden
		}
		return data, nil
	}
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer read.Close()
	data, ok := s.store.IssueAccessMetadata(read.Context(), workspace)
	if !ok {
		return data, store.ErrAuthForbidden
	}
	return data, nil
}

func (s *server) recordDocumentAttachmentOnce(ctx context.Context, workspace, documentID string, attachment domain.Attachment) (domain.Attachment, error) {
	if cred, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential); cred.apiKey != nil {
		// Capture before the live check so that revocation during or after it
		// also invalidates the transaction. Never open a second connection in it.
		epoch, err := s.store.DocumentBodySocketEpoch(ctx, workspace)
		if err != nil {
			return attachment, err
		}
		current, err := s.recheckAdmittedAPIKey(ctx, workspace, cred)
		if errors.Is(err, store.ErrAuthInvalid) || errors.Is(err, store.ErrAuthExpired) || errors.Is(err, sql.ErrNoRows) {
			return attachment, store.ErrAuthForbidden
		}
		if err != nil {
			return attachment, err
		}
		if !sameAdmittedKeyScope(current.Key, *cred.apiKey) {
			return attachment, store.ErrAuthForbidden
		}
		ctx, err = store.WithAttachmentKeyEpoch(ctx, epoch, current.Key.ExpiresAt, current.Key.Actor == "app" && apiKeyTeamRestrictionSelected(current.Key))
		if err != nil {
			return attachment, err
		}
	}
	err := s.store.AppendDocumentAttachment(ctx, workspace, documentID, attachment.ID, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, documentID)
		if err != nil {
			return err
		}
		policy := telemetry.Begin(ctx, telemetry.DocumentWritePolicy)
		editable := !documentOutsideCredentialScope(ctx, *data, *document) && s.canAttachDocument(ctx, *data, *document)
		policy.End()
		if !editable {
			return store.ErrAuthForbidden
		}
		if attachment.Creator.ID == "" {
			attachment.Creator = data.Viewer
		}
		document.Attachments = append(document.Attachments, attachment)
		document.MarkUpdated(data.Viewer, time.Now().UTC())
		return nil
	})
	return attachment, err
}

// saveDocumentLinkAttachment creates or updates (same URL on the same
// document) a link attachment on a document the actor can edit: the MCP
// save_attachment tool with a document target.
func (s *server) saveDocumentLinkAttachment(ctx context.Context, workspace, documentID string, input linkAttachmentInput, creator domain.User) (domain.Attachment, error) {
	var saved domain.Attachment
	err := s.store.MutateWorkspace(ctx, workspace, "document.attachment_saved", documentID, input, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, documentID)
		if err != nil {
			return err
		}
		if !s.canAttachDocument(ctx, *data, *document) {
			return store.ErrAuthForbidden
		}
		now := time.Now().UTC()
		if index := slices.IndexFunc(document.Attachments, func(item domain.Attachment) bool { return item.URL == input.URL }); index >= 0 {
			before := document.Attachments[index]
			applyLinkAttachmentInput(&document.Attachments[index], input)
			if unchangedEdit(before, document.Attachments[index]) {
				saved = before
				return store.ErrNoMutation
			}
			document.Attachments[index].UpdatedAt = &now
			document.MarkUpdated(data.Viewer, now)
			saved = document.Attachments[index]
			return nil
		}
		parsed, _ := url.Parse(input.URL)
		attachment := domain.Attachment{ID: idgen.New("attachment_"), Title: parsed.Host, URL: input.URL, ContentType: "text/uri-list", CreatedAt: now, UpdatedAt: &now, Creator: creator, BotActor: creator.Via}
		applyLinkAttachmentInput(&attachment, input)
		if attachment.Title == "" {
			attachment.Title = parsed.Host
		}
		document.Attachments = append(document.Attachments, attachment)
		document.MarkUpdated(data.Viewer, now)
		saved = attachment
		return nil
	})
	return saved, err
}

// deleteDocumentAttachment removes an attachment from a document the actor can edit.
func (s *server) deleteDocumentAttachment(ctx context.Context, workspace, documentID, attachmentID string) error {
	ctx, postCommit := store.WithPostCommitPlan(ctx, "document.attachment_deleted")
	return s.store.MutateWorkspace(ctx, workspace, "document.attachment_deleted", documentID, map[string]string{"attachmentId": attachmentID}, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		document, err := documentByID(data, documentID)
		if err != nil {
			return err
		}
		if !s.canAttachDocument(ctx, *data, *document) {
			return store.ErrAuthForbidden
		}
		index := slices.IndexFunc(document.Attachments, func(item domain.Attachment) bool { return item.ID == attachmentID })
		if index < 0 {
			return errNotFound
		}
		stageFileCleanup(postCommit, workspace, attachmentUploadNames(document.Attachments[index:index+1]))
		document.Attachments = slices.Delete(document.Attachments, index, index+1)
		document.MarkUpdated(data.Viewer, time.Now().UTC())
		return nil
	})
}

// documentAttachmentVisible reports whether an upload belongs to a document the viewer can see.
func documentAttachmentVisible(s *server, data domain.Bootstrap, url string) bool {
	visible := s.projectedDocumentVisibility(data)
	return slices.ContainsFunc(data.Documents, func(document domain.Document) bool {
		return slices.ContainsFunc(document.Attachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) && visible(document)
	})
}
