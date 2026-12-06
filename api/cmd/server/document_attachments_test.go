package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/objectstore"

	"flow/api/internal/store"
)

func TestDocumentAttachmentUploadIsServedToDocumentViewersOnly(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "document-media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	server := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer server.Close()
	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, server.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	document := authRequest[domain.Document](t, admin, http.MethodPost, server.URL+"/api/documents", map[string]any{"title": "With media"}, "test-workspace", http.StatusCreated)
	endpoint := server.URL + "/api/documents/" + document.ID + "/attachments"

	status, raw := postProjectCommentMedia(t, admin, endpoint, "shot.png", "image/png", "\x89PNG\r\n\x1a\npasted image")
	if status != http.StatusCreated {
		t.Fatalf("upload status %d: %s", status, raw)
	}
	var attachment domain.Attachment
	if err := json.Unmarshal(raw, &attachment); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(attachment.URL, "/uploads/document_attachment_") || attachment.Title != "shot.png" || attachment.Size == 0 || attachment.Creator.ID == "" {
		t.Fatalf("attachment = %#v", attachment)
	}
	authStatus(t, admin, http.MethodGet, server.URL+attachment.URL, http.StatusOK)

	refreshed := authRequest[[]domain.Document](t, admin, http.MethodGet, server.URL+"/api/documents", nil, "test-workspace", http.StatusOK)
	index := slices.IndexFunc(refreshed, func(item domain.Document) bool { return item.ID == document.ID })
	if index < 0 || !slices.ContainsFunc(refreshed[index].Attachments, func(item domain.Attachment) bool { return item.URL == attachment.URL }) {
		t.Fatalf("document attachments = %#v", refreshed)
	}

	outsider, _ := verifiedAuthClient(t, server.URL, "Outsider", "outsider-document-media@example.com")
	authStatus(t, outsider, http.MethodGet, server.URL+attachment.URL, http.StatusNotFound)

	if status, raw := postProjectCommentMedia(t, admin, endpoint, "", "", ""); status != http.StatusBadRequest {
		t.Fatalf("missing file status %d: %s", status, raw)
	}
	if status, raw := postProjectCommentMedia(t, admin, server.URL+"/api/documents/missing-document/attachments", "a.txt", "text/plain", "x"); status != http.StatusNotFound && status != http.StatusForbidden {
		t.Fatalf("unknown document status %d: %s", status, raw)
	}
}

type cancelAfterAttachmentPut struct {
	objectstore.Store
	cancel       context.CancelFunc
	put, deleted string
	deleteErr    error
}

func (s *cancelAfterAttachmentPut) Put(_ context.Context, key string, data io.Reader, _ string) (int64, error) {
	s.put = key
	n, err := io.Copy(io.Discard, data)
	s.cancel()
	return n, err
}

func (s *cancelAfterAttachmentPut) Delete(ctx context.Context, key string) error {
	s.deleted, s.deleteErr = key, ctx.Err()
	return s.deleteErr
}

func TestDocumentAttachmentCleansUpAfterWriteCancellation(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "document-media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "small.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	storage := &cancelAfterAttachmentPut{cancel: cancel}
	s := &server{store: repository, objectStore: storage}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/documents/test/attachments", &body)
	r.SetPathValue("id", "test")
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("X-Workspace-Key", "test-workspace")
	w := httptest.NewRecorder()
	s.createDocumentAttachment(w, r)
	if w.Code < 400 || storage.put == "" || storage.deleted != storage.put || storage.deleteErr != nil {
		t.Fatalf("status=%d, stored=%t, cleaned up=%t, delete error=%v", w.Code, storage.put != "", storage.put != "" && storage.deleted == storage.put, storage.deleteErr)
	}
}
