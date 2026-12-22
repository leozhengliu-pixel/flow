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
		attachment, err = s.recordDocumentAttachment(r.Context(), workspaceKey(r), documentID, attachment)
	}
	if err != nil {
		_ = storage.Delete(context.WithoutCancel(r.Context()), objectKey)
	}
	respondMutation(w, err, http.StatusCreated, attachment)
}

// recordDocumentAttachment records a stored upload on a document the actor
// can edit (store.ErrAuthForbidden otherwise). The REST upload above and the
// MCP attachment tools share it, so both apply the same document roles,
// including the scope a document inherits from a private team. A creator left
// empty is the actor.
func (s *server) recordDocumentAttachment(ctx context.Context, workspace, documentID string, attachment domain.Attachment) (domain.Attachment, error) {
	defer telemetry.Begin(ctx, telemetry.DocumentSave).End()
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
		editable := !documentOutsideCredentialScope(ctx, *data, *document) && canEditDocument(documentRole(s, *data, *document))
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
		if !canEditDocument(documentRole(s, *data, *document)) {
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
		if !canEditDocument(documentRole(s, *data, *document)) {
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
	return slices.ContainsFunc(data.Documents, func(document domain.Document) bool {
		return slices.ContainsFunc(document.Attachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) && documentVisibleToViewer(s, data, document)
	})
}
