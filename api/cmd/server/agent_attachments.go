package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/objectstore"
)

// Files sent with an agent chat message (Agent page, floating chat). The composer sends each file's content inline,
// as loop replies do; images and text files are kept in object storage and read from there on every turn, so a
// follow-up or a retry still sees them. The message itself keeps only what the user wrote.

const (
	agentAttachmentMax      = 8
	agentAttachmentMaxBytes = 2 << 20
	// Images given to the model per request, newest first; older ones are named only, to bound each turn's cost.
	agentAttachmentImages = 8
)

// saveAgentAttachments stores the readable files of a message and returns what the message records. Content is
// cleared from inputs so the request logged with the mutation does not carry it.
func (s *server) saveAgentAttachments(r *http.Request, inputs []loopRunReplyAttachmentInput) ([]domain.AgentMessageAttachment, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if len(inputs) > agentAttachmentMax {
		return nil, fmt.Errorf("%w: attach up to %d files", errInvalid, agentAttachmentMax)
	}
	type pending struct {
		attachment domain.AgentMessageAttachment
		content    []byte
	}
	files := make([]pending, 0, len(inputs))
	for index := range inputs {
		input := &inputs[index]
		name := strings.TrimSpace(filepath.Base(strings.TrimSpace(input.Name)))
		if name == "" || name == "." || name == "/" {
			return nil, fmt.Errorf("%w: attachments need a file name", errInvalid)
		}
		contentType := strings.TrimSpace(input.ContentType)
		if contentType == "" {
			contentType = firstNonEmpty(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), "application/octet-stream")
		}
		content, err := agentAttachmentContent(name, contentType, input.Content)
		if err != nil {
			return nil, err
		}
		size := input.Size
		if content != nil {
			size = int64(len(content))
		}
		if size < 0 || size > agentAttachmentMaxBytes {
			return nil, fmt.Errorf("%w: %s is larger than 2 MB", errInvalid, name)
		}
		files = append(files, pending{attachment: domain.AgentMessageAttachment{Name: name, ContentType: contentType, Size: size}, content: content})
		input.Content = ""
	}
	var storage objectstore.Store
	saved := make([]domain.AgentMessageAttachment, 0, len(files))
	stamp := idgen.Stamp()
	for index, file := range files {
		if file.content != nil {
			if storage == nil {
				var err error
				if storage, err = s.storage(); err != nil {
					s.deleteAgentAttachments(r.Context(), saved)
					return nil, fmt.Errorf("storage unavailable")
				}
			}
			upload, err := s.checkUploadPolicy(workspaceKey(r), file.attachment.Name, bytes.NewReader(file.content))
			if err != nil {
				s.deleteAgentAttachments(r.Context(), saved)
				return nil, fmt.Errorf("%w: %s", errInvalid, err.Error())
			}
			key := fmt.Sprintf("agent_attachment_%s_%d_%s", stamp, index, file.attachment.Name)
			if _, err := storage.Put(r.Context(), key, upload, file.attachment.ContentType); err != nil {
				s.deleteAgentAttachments(r.Context(), saved)
				return nil, fmt.Errorf("could not save %s", file.attachment.Name)
			}
			file.attachment.URL = "/uploads/" + key
		}
		saved = append(saved, file.attachment)
	}
	return saved, nil
}

// agentAttachmentContent decodes what is worth keeping: an image's data URL, or a text file's text. Other files are
// recorded by name, type and size only (nil content).
func agentAttachmentContent(name, contentType, content string) ([]byte, error) {
	if content == "" {
		return nil, nil
	}
	if header, data, ok := strings.Cut(content, ","); ok && strings.HasPrefix(header, "data:") && strings.HasSuffix(header, ";base64") {
		if loopAttachmentImageType(contentType) == "" || loopAttachmentImageType(strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")) == "" {
			return nil, nil
		}
		if base64.StdEncoding.DecodedLen(len(data)) > agentAttachmentMaxBytes+3 {
			return nil, fmt.Errorf("%w: %s is larger than 2 MB", errInvalid, name)
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %s is not a valid image", errInvalid, name)
		}
		return raw, nil
	}
	if loopAttachmentIsText(domain.LoopAttachment{Name: name, ContentType: contentType}) {
		if len(content) > agentAttachmentMaxBytes {
			return nil, fmt.Errorf("%w: %s is larger than 2 MB", errInvalid, name)
		}
		return []byte(content), nil
	}
	return nil, nil
}

func (s *server) discardAgentUploads(r *http.Request, attachments []domain.AgentMessageAttachment, err error) {
	for _, a := range attachments {
		if key, ok := strings.CutPrefix(a.URL, "/uploads/"); ok && uploadCleanupAllowed(r.Context(), workspaceKey(r), key, err) {
			_ = s.deleteAgentAttachments(r.Context(), []domain.AgentMessageAttachment{a})
		}
	}
}

// deleteAgentAttachments removes stored files of messages that no longer exist (best effort).
func (s *server) deleteAgentAttachments(ctx context.Context, attachments []domain.AgentMessageAttachment) error {
	var storage objectstore.Store
	var first error
	for _, attachment := range attachments {
		for _, prefix := range []string{"agent_attachment_", "agent_upload_"} {
			if key, ok := strings.CutPrefix(attachment.URL, "/uploads/"+prefix); ok {
				if storage == nil {
					var err error
					storage, err = s.storage()
					if err != nil {
						return err
					}
				}
				if err := deleteStoredFile(ctx, storage, prefix+key); err != nil && !errors.Is(err, os.ErrNotExist) && first == nil {
					first = err
				}
			}
		}
	}
	return first
}

// agentUploads keeps the attachments that are composer uploads (inline images) or, with keep false, the others.
func agentUploads(attachments []domain.AgentMessageAttachment, keep bool) []domain.AgentMessageAttachment {
	var result []domain.AgentMessageAttachment
	for _, attachment := range attachments {
		if strings.HasPrefix(attachment.URL, "/uploads/agent_upload_") == keep {
			result = append(result, attachment)
		}
	}
	return result
}

// messageAttachments lists the stored files of messages.
func messageAttachments(messages []domain.AgentMessage) []domain.AgentMessageAttachment {
	var attachments []domain.AgentMessageAttachment
	for _, message := range messages {
		attachments = append(attachments, message.Attachments...)
	}
	return attachments
}

// addAgentAttachmentInputs gives the model the files sent with user messages: the newest images as image inputs and,
// for every other file, a reference in the message text (name, type, size, id). Contents are not inlined: the model
// reads a document with read_file and audio or video with transcribe_media (see agent_file_tools.go).
func (s *server) addAgentAttachmentInputs(ctx context.Context, messages []agentProviderMessage) {
	storage, err := s.storage()
	if err != nil {
		storage = nil
	}
	// size is the stored size, for files whose message did not say.
	size := func(attachment domain.AgentMessageAttachment) int64 {
		if attachment.Size > 0 || storage == nil || attachment.URL == "" {
			return attachment.Size
		}
		reader, _, stored, err := storage.Open(ctx, strings.TrimPrefix(attachment.URL, "/uploads/"))
		if err != nil {
			return attachment.Size
		}
		reader.Close()
		return max(stored, 0)
	}
	read := func(url string, limit int64) ([]byte, bool) {
		if storage == nil || url == "" {
			return nil, false
		}
		reader, _, _, err := storage.Open(ctx, strings.TrimPrefix(url, "/uploads/"))
		if err != nil {
			return nil, false
		}
		defer reader.Close()
		content, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil {
			return nil, false
		}
		return content, int64(len(content)) <= limit
	}
	tools := s.agent.ToolsEnabled
	images := 0
	for index := len(messages) - 1; index >= 0; index-- {
		message := &messages[index]
		if len(message.attachments) == 0 {
			continue
		}
		var notes strings.Builder
		for _, attachment := range message.attachments {
			if imageType := loopAttachmentImageType(attachment.ContentType); imageType != "" && attachment.URL != "" {
				if images >= agentAttachmentImages {
					fmt.Fprintf(&notes, "\n\nAttached image %s (sent earlier; no longer shown). Attachment id: %s.", attachment.Name, attachment.URL)
					continue
				}
				// The token's type is client-supplied: only send bytes that really are that image.
				if content, complete := read(attachment.URL, agentAttachmentMaxBytes); complete && loopAttachmentImageType(http.DetectContentType(content)) == imageType {
					message.Images = append(message.Images, agentProviderImage{MediaType: imageType, Data: base64.StdEncoding.EncodeToString(content), Name: attachment.Name, Source: attachment.URL, MaxBytes: agentAttachmentMaxBytes, Sniffed: true})
					images++
					fmt.Fprintf(&notes, "\n\nAttached image %s (shown below). Attachment id: %s.", attachment.Name, attachment.URL)
					continue
				}
			}
			fmt.Fprintf(&notes, "\n\n%s", agentAttachmentReference(attachment, size(attachment), tools))
		}
		message.Content += notes.String()
	}
}

// agentAttachmentReference is the note a non-image attachment leaves in the user message.
func agentAttachmentReference(attachment domain.AgentMessageAttachment, size int64, tools bool) string {
	contentType := firstNonEmpty(attachment.ContentType, "application/octet-stream")
	note := fmt.Sprintf("Attached file %s (%s, %d bytes)", attachment.Name, contentType, size)
	media := agentMediaFile(attachment)
	if media {
		note = strings.Replace(note, "Attached file", "Attached "+map[bool]string{true: "video", false: "audio"}[agentVideoFile(attachment)], 1)
	}
	if attachment.URL == "" {
		return note + "; its contents were not kept."
	}
	note += " \u2014 id: " + attachment.URL + "."
	switch {
	case !tools:
		return note
	case media:
		return note + " Use transcribe_media to get its content."
	}
	return note + " Use read_file to read it."
}

// Files pasted or dropped into the composer are uploaded at once (as the reference app does) and the message carries
// them as Markdown: ![name](url) for images, ::video[name](url) and ::file[name](url){size="" type=""} for the rest.
// An upload's key names its uploader, so only they can open it or send it; on send the message's own uploads become
// its attachments and reach the model (images as image inputs, text files inline, others by name).

var (
	agentUploadToken    = regexp.MustCompile(`(!|::video|::file)\[([^\]\n]*)\]\((/uploads/(agent_upload_[0-9a-f]{16}_[^)\s]+))\)(\{[^}\n]*\})?`)
	agentUploadSize     = regexp.MustCompile(`size="(\d{1,12})"`)
	agentUploadType     = regexp.MustCompile(`type="([A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*/[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*)"`)
	agentUploadNameChar = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	extraBlankLines     = regexp.MustCompile(`\n{3,}`)
)

// agentUploadOwner keys a user's composer uploads without putting their id in a URL.
func agentUploadOwner(userID string) string {
	sum := sha256.Sum256([]byte("agent-upload:" + userID))
	return hex.EncodeToString(sum[:8])
}

// agentAudioFile reports whether a file is audio by its type or, without a usable type, its extension.
func agentAudioFile(contentType, name string) bool {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(strings.ToLower(mediaType), "audio/") {
		return true
	}
	if mediaType != "" && mediaType != "application/octet-stream" {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp3", ".wav", ".m4a", ".aac", ".ogg", ".flac":
		return true
	}
	return false
}

func (s *server) uploadAgentFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		markCreateReceiptRefused(w)
		return
	}
	// Composer files follow the deployment's upload limit (server.storage.uploadMaxBytes in the config file) like every other upload; images
	// stay at 2 MB, since the composer shrinks them first and each one goes to the model.
	formLimit := uploadLimit()
	form, err := openUploadForm(w, r, formLimit)
	var file *multipart.Part
	if err == nil {
		file, err = form.File()
	}
	if errors.Is(err, errUploadFileMissing) {
		writeError(w, http.StatusBadRequest, "file is required")
		return
	}
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "files must be "+uploadLimitText(formLimit)+" or smaller")
		return
	}
	defer file.Close()
	name := strings.TrimSpace(filepath.Base(strings.TrimSpace(file.FileName())))
	if name == "" || name == "." || name == "/" {
		name = "file"
	}
	declared, _, _ := mime.ParseMediaType(file.Header.Get("Content-Type"))
	// Like the reference app, only the declared MIME type decides: a typeless .wav is an ordinary file.
	if strings.HasPrefix(strings.ToLower(declared), "audio/") {
		writeError(w, http.StatusBadRequest, "audio files cannot be attached")
		return
	}
	var body io.Reader = file
	contentType := strings.ToLower(declared)
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = firstNonEmpty(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), "application/octet-stream")
		if contentType == "application/octet-stream" {
			preview := make([]byte, 512)
			n, err := io.ReadFull(file, preview)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				writeError(w, http.StatusBadRequest, "could not read file")
				return
			}
			body = io.MultiReader(bytes.NewReader(preview[:n]), file)
			if sniffed, _, _ := mime.ParseMediaType(http.DetectContentType(preview[:n])); sniffed != "" && sniffed != "text/plain" {
				contentType = sniffed
			}
		}
	}
	limit := formLimit
	if loopAttachmentImageType(contentType) != "" {
		limit = min(limit, agentAttachmentMaxBytes)
	}
	storage, err := s.storage()
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	upload, err := s.checkUploadPolicy(workspaceKey(r), name, body)
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	// Keys keep to characters a Markdown link and a URL path carry as they are.
	safe := strings.Trim(agentUploadNameChar.ReplaceAllString(name, "-"), "-")
	if safe == "" {
		safe = "file"
	}
	key := fmt.Sprintf("agent_upload_%s_%s_%s", agentUploadOwner(authUser(r).ID), idgen.Stamp(), safe)
	size, err := form.Store(r.Context(), storage, key, upload, contentType, limit)
	if errors.Is(err, errUploadForm) || errors.Is(err, errUploadRequest) {
		writeError(w, http.StatusRequestEntityTooLarge, "files must be "+uploadLimitText(formLimit)+" or smaller")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "this file must be "+uploadLimitText(limit)+" or smaller")
		return
	}
	writeJSON(w, http.StatusCreated, domain.AgentMessageAttachment{Name: name, ContentType: contentType, Size: size, URL: "/uploads/" + key})
}

// agentUploadVisible reports whether a composer upload belongs to the user.
func agentUploadVisible(userID, url string) bool {
	rest, ok := strings.CutPrefix(url, "/uploads/agent_upload_")
	return ok && strings.HasPrefix(rest, agentUploadOwner(userID)+"_")
}

// agentMessageUploads lists the user's own uploads a message embeds as images, videos or file cards.
func agentMessageUploads(r *http.Request, message string) []domain.AgentMessageAttachment {
	owner := agentUploadOwner(authUser(r).ID)
	var uploads []domain.AgentMessageAttachment
	for _, match := range agentUploadToken.FindAllStringSubmatch(message, -1) {
		kind, url, key, attrs := match[1], match[3], match[4], match[5]
		if !strings.HasPrefix(strings.TrimPrefix(key, "agent_upload_"), owner+"_") || slices.ContainsFunc(uploads, func(item domain.AgentMessageAttachment) bool { return item.URL == url }) {
			continue
		}
		byExtension := mime.TypeByExtension(strings.ToLower(filepath.Ext(key)))
		if kind == "::video" || byExtension == "" {
			byExtension = map[string]string{".webm": "video/webm", ".mp4": "video/mp4", ".mov": "video/quicktime", ".m4v": "video/x-m4v", ".ogv": "video/ogg"}[strings.ToLower(filepath.Ext(key))]
		}
		upload := domain.AgentMessageAttachment{Name: strings.TrimSpace(match[2]), URL: url}
		switch kind {
		case "!":
			upload.ContentType = "image/png"
			if strings.HasPrefix(byExtension, "image/") {
				upload.ContentType = byExtension
			}
			upload.Name = firstNonEmpty(upload.Name, "image")
		case "::video":
			upload.ContentType = "video/mp4"
			if strings.HasPrefix(byExtension, "video/") {
				upload.ContentType = byExtension
			}
			upload.Name = firstNonEmpty(upload.Name, "video")
		default:
			upload.ContentType = firstNonEmpty(byExtension, "application/octet-stream")
			if found := agentUploadType.FindStringSubmatch(attrs); found != nil {
				upload.ContentType = found[1]
			}
			if found := agentUploadSize.FindStringSubmatch(attrs); found != nil {
				upload.Size, _ = strconv.ParseInt(found[1], 10, 64)
			}
			upload.Name = firstNonEmpty(upload.Name, "file")
		}
		uploads = append(uploads, upload)
		if len(uploads) == agentAttachmentMax {
			break
		}
	}
	return uploads
}

// withStoredSizes records each upload's real size: the size in a ::file token is only the client's word.
func (s *server) withStoredSizes(ctx context.Context, uploads []domain.AgentMessageAttachment) []domain.AgentMessageAttachment {
	storage, err := s.storage()
	if err != nil {
		return uploads
	}
	for index := range uploads {
		if reader, _, size, err := storage.Open(ctx, strings.TrimPrefix(uploads[index].URL, "/uploads/")); err == nil {
			reader.Close()
			uploads[index].Size = size
		}
	}
	return uploads
}

// withoutAgentUploads drops a message's embedded uploads from its text: the model gets them as inputs or notes instead.
func withoutAgentUploads(content string, attachments []domain.AgentMessageAttachment) string {
	if !strings.Contains(content, "](/uploads/agent_upload_") {
		return content
	}
	stripped := agentUploadToken.ReplaceAllStringFunc(content, func(match string) string {
		parts := agentUploadToken.FindStringSubmatch(match)
		if !slices.ContainsFunc(attachments, func(item domain.AgentMessageAttachment) bool { return item.URL == parts[3] }) {
			return match
		}
		// Only a file card owns its trailing attributes.
		if parts[1] != "::file" {
			return parts[5]
		}
		return ""
	})
	return strings.TrimSpace(extraBlankLines.ReplaceAllString(stripped, "\n\n"))
}

// agentUploadsTitle names a chat that opened with uploads alone.
func agentUploadsTitle(uploads []domain.AgentMessageAttachment) string {
	title := ""
	for _, upload := range uploads {
		kind := "File"
		switch {
		case strings.HasPrefix(upload.ContentType, "image/"):
			kind = "Image"
		case strings.HasPrefix(upload.ContentType, "video/"):
			kind = "Video"
		}
		if title != "" && title != kind {
			return "File"
		}
		title = kind
	}
	return firstNonEmpty(title, "File")
}
