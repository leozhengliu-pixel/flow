package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// attachmentFetchClient downloads user-supplied URLs. Every dial (including
// redirect hops) must resolve to a public address, so the endpoint can't be
// used to reach loopback, private networks or cloud metadata services.
var attachmentFetchClient = func() *http.Client {
	client := secureOutboundClient(30*time.Second, outboundPublicOnly)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.User != nil {
			return errors.New("unsafe redirect")
		}
		return nil
	}
	return client
}

// parseFetchURL is the shared shape check for user-supplied download URLs:
// absolute http or https, a host, no userinfo. The address itself is checked
// by the outbound policy when the connection is made.
func parseFetchURL(raw string) (*url.URL, error) {
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, errors.New("a valid http or https URL is required")
	}
	return parsed, nil
}

func (s *server) createAttachmentFromURL(w http.ResponseWriter, r *http.Request) {
	var input struct {
		URL   string `json:"url"`
		Title string `json:"title,omitempty"`
		Embed *bool  `json:"embed,omitempty"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	raw := strings.TrimSpace(input.URL)
	parsed, err := parseFetchURL(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "a valid http or https URL is required")
		return
	}
	issueID := r.PathValue("id")
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid url")
		return
	}
	req.Header.Set("User-Agent", "FlowAttachmentFetcher/1.0")
	resp, err := attachmentFetchClient().Do(req)
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusBadGateway, "could not fetch url")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusBadGateway, fmt.Sprintf("url returned status %d", resp.StatusCode))
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := strings.TrimSpace(input.Title)
	if filename == "" {
		filename = path.Base(parsed.Path)
	}
	if filename == "" || filename == "/" || filename == "." {
		filename = "upload"
	}
	filename = filepath.Base(filename)
	// The file streams into storage and follows the upload limit; the fetch
	// client's 30 second timeout still bounds how long one fetch may take.
	limit := uploadLimit()
	upload, policyErr := s.checkUploadPolicy(workspaceKey(r), filename, io.LimitReader(resp.Body, limit+1))
	if policyErr != nil {
		writeError(w, http.StatusForbidden, policyErr.Error())
		return
	}
	attachmentID := idgen.New("attachment_")
	safeName := attachmentID + "_" + filename
	storage, err := s.storage()
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	size, copyErr := storage.Put(r.Context(), safeName, upload, contentType)
	if copyErr != nil {
		_ = deleteStoredFile(r.Context(), storage, safeName)
		writeError(w, http.StatusInternalServerError, "upload failed")
		return
	}
	if size > limit {
		_ = deleteStoredFile(r.Context(), storage, safeName)
		writeError(w, http.StatusRequestEntityTooLarge, "attachment exceeds "+uploadLimitText(limit))
		return
	}
	var attachment domain.Attachment
	embed := input.Embed == nil || *input.Embed
	err = s.store.MutateWorkspace(store.WithIssueRecordMutations(s.issueAttachmentContext(r.Context()), issueID), workspaceKey(r), "attachment.created", issueID, map[string]string{"name": filename, "sourceUrl": raw}, func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, issueID)
		if err != nil {
			return err
		}
		attachment = domain.Attachment{ID: attachmentID, IssueID: issueID, Title: filename, URL: "/uploads/" + safeName, ContentType: contentType, Size: size, CreatedAt: time.Now().UTC(), Creator: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), ProviderURL: raw}
		issue.Attachments = append(issue.Attachments, attachment)
		appendActivity(data, issueID, "attachment.created", data.Viewer, issueLinkActivityMetadata(attachment))
		if embed {
			return applyIssueAttachmentEmbed(data, issue, attachment)
		}
		return nil
	})
	if err != nil {
		discardFailedUpload(r.Context(), storage, workspaceKey(r), safeName, err)
	}
	respondMutation(w, err, http.StatusCreated, attachment)
}
