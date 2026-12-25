package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const attachSessionFileTool = "attach_session_file_to_document"

const agentAttachmentUploadFirst = "No stored file in this conversation matches that attachment ID. Ask the user to upload the file to this conversation first."

var agentDocumentAttachmentDefinition = agentProviderTool{
	Name:   attachSessionFileTool,
	Access: "write",
	Description: "Copy a file already uploaded to this conversation to an existing Flow document you can edit. Use the attachment ID from the message's attachment note. " +
		"The server copies the stored file. For a file on the user's device, ask them to upload it to this conversation first. " +
		"Set insert to append for a card at the end of the body or prepend for a card at the start. Omit insert or use none to attach the file alone. " +
		"Returns the document attachment, a Markdown snippet, and whether the card was inserted.",
	Parameters: json.RawMessage(`{"type":"object","required":["file","document"],"properties":{"file":{"type":"string","description":"Attachment ID from a message in this conversation, such as its /uploads/agent_upload_... reference"},"document":{"type":"string","description":"ID or slug of the existing document"},"insert":{"type":"string","enum":["none","append","prepend"],"description":"Use append for the end, prepend for the start, or none (default) to attach without a card"}},"additionalProperties":false}`),
}

func (s *server) canOfferAgentDocumentAttachment(ctx context.Context) bool {
	scope, _ := ctx.Value(agentSessionFilesKey{}).(agentSessionFileScope)
	return s.agent.ToolsEnabled && s.agent.WriteTools && scope.userID != "" && !scope.deleted
}

func (s *server) attachAgentSessionFile(ctx context.Context, actor mcpActor, args map[string]any) (any, error) {
	scope, _ := ctx.Value(agentSessionFilesKey{}).(agentSessionFileScope)
	if !s.canOfferAgentDocumentAttachment(ctx) || scope.userID != actor.User.ID || !mcpAPIKeyHasScope(actor.APIKey, "write") {
		return nil, store.ErrAuthForbidden
	}
	file, found := agentFileByID(ctx, stringArg(args, "file"))
	key, stored := strings.CutPrefix(file.URL, "/uploads/")
	if !found || !stored || !strings.HasPrefix(key, "agent_attachment_") && !agentUploadVisible(scope.userID, file.URL) {
		return nil, errors.New(agentAttachmentUploadFirst)
	}
	ref := stringArg(args, "document")
	if ref == "" {
		return nil, fmt.Errorf("document is required")
	}
	var result map[string]any
	var writeErr error
	// Use the editor's upload authorization before reading or copying the file.
	_, err := s.invokeMCPRoute(ctx, actor, http.MethodPost, "/api/documents/"+pathID(ref)+"/attachments", map[string]string{"id": ref}, nil, func(w http.ResponseWriter, r *http.Request) {
		result, writeErr = s.saveAgentDocumentAttachment(r, key, file, stringArg(args, "insert"), args)
		w.WriteHeader(http.StatusNoContent)
	})
	if err != nil {
		return nil, err
	}
	return result, writeErr
}

func (s *server) saveAgentDocumentAttachment(r *http.Request, key string, file domain.AgentMessageAttachment, position string, args map[string]any) (map[string]any, error) {
	document, err := s.editableAttachmentDocument(r, workspaceKey(r), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	target := mcpAttachmentTarget{document: document}
	attachment, err := s.copyAgentDocumentAttachment(r, document.ID, key, file)
	if err != nil {
		return nil, target.writeError(err)
	}
	result := mcpAttachmentResult(args, attachment, target, false)
	mediaType, _, _ := mime.ParseMediaType(attachment.ContentType)
	card := &documentBodyFileCard{prepend: position == "prepend", attrs: map[string]any{
		"src": attachment.URL, "title": attachment.Title, "size": attachment.Size, "contentType": mediaType,
	}}
	result["markdown"] = renderDocumentBlock(card.node())
	if position == "append" || position == "prepend" {
		if err := s.insertDocumentFileCard(r, document.ID, card); err != nil {
			requestLoggerFrom(r.Context()).WarnContext(r.Context(), "could not insert document file card", "document", document.ID, "cause", requestErrorCode(err))
			result["message"] = "The file is attached. Card insertion could not be completed. To add the card, place the returned Markdown in the document."
		} else {
			result["inserted"] = true
		}
	}
	return result, nil
}

func (s *server) editableAttachmentDocument(r *http.Request, workspace, ref string) (domain.Document, error) {
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	read, err := s.store.BeginDocumentDetailRead(r.Context(), workspace, userID, documentRecordCredential(r), store.DocumentReadRequest{
		Ref: ref, SkipProjects: true, AuthorizationOnly: true,
	})
	if err != nil {
		return domain.Document{}, err
	}
	defer read.Close()
	document, err := documentByID(&read.Data, ref)
	if err != nil {
		return domain.Document{}, err
	}
	if !canEditDocument(s.requestDocumentRole(r.Context(), read.Data, *document)) {
		return domain.Document{}, mcpDocumentNotEditable(*document)
	}
	return domain.Document{ID: strings.Clone(document.ID), Title: strings.Clone(document.Title),
		Version: document.Version, ContentVersion: document.ContentVersion}, nil
}

func (s *server) copyAgentDocumentAttachment(r *http.Request, documentID, key string, file domain.AgentMessageAttachment) (domain.Attachment, error) {
	ctx := r.Context()
	storage, err := s.storage()
	if err != nil {
		return domain.Attachment{}, fmt.Errorf("storage unavailable")
	}
	reader, contentType, storedSize, err := storage.Open(ctx, key)
	if err != nil {
		return domain.Attachment{}, fmt.Errorf("the stored file is unavailable. Ask the user to upload it to this conversation again")
	}
	defer reader.Close()
	limit := uploadLimit()
	tooLarge := func() error { return fmt.Errorf("Flow attachments must be %s or smaller", uploadLimitText(limit)) }
	if storedSize > limit {
		return domain.Attachment{}, tooLarge()
	}
	filename := firstNonEmpty(cleanUploadFilename(file.Name), "file")
	// Composer card labels are editable. Use the original upload's extension for the type policy.
	contentType, err = mcpUploadContentType(key, firstNonEmpty(contentType, file.ContentType))
	if err != nil {
		return domain.Attachment{}, err
	}
	upload, err := s.checkUploadPolicy(workspaceKey(r), key, reader)
	if err != nil {
		return domain.Attachment{}, err
	}
	objectKey, err := assetObjectKey(key)
	if err != nil {
		return domain.Attachment{}, err
	}
	size, err := storeUploadBody(ctx, storage, objectKey, upload, contentType, limit)
	if errors.Is(err, errUploadTooLarge) {
		return domain.Attachment{}, tooLarge()
	}
	if err != nil {
		return domain.Attachment{}, fmt.Errorf("could not copy the stored file: %w", err)
	}
	creator := authUser(r)
	attachment := domain.Attachment{ID: idgen.New("attachment_"), Title: filename, URL: "/uploads/" + objectKey, ContentType: contentType, Size: size, CreatedAt: time.Now().UTC(), Creator: creator, BotActor: creator.Via}
	if storedSize >= 0 && size != storedSize {
		err = fmt.Errorf("the stored file changed during the copy. Ask the user to upload it to this conversation again")
	} else {
		attachment, err = s.recordAttachmentWithRetry(ctx, workspaceKey(r), documentID, attachment, r)
		if !attachmentWriteRefused(err) {
			return attachment, err
		}
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = storage.Delete(cleanup, objectKey)
	}
	return attachment, err
}
