package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/objectstore"
)

type attachmentPolicyStore struct {
	objectstore.Store
	change func() error
}

func (s attachmentPolicyStore) Put(ctx context.Context, key string, body io.Reader, contentType string) (int64, error) {
	n, err := s.Store.Put(ctx, key, body, contentType)
	if err == nil {
		err = s.change()
	}
	return n, err
}

func TestAgentSessionAttachmentPolicyRetry(t *testing.T) {
	f := newAgentDocumentAttachmentFixture(t)
	doc := f.document(t, "Before")
	status, raw := postProjectCommentMedia(t, f.owner.client, f.url+"/api/agent/uploads", "notes.txt", "text/plain", "Meeting notes")
	var file domain.AgentMessageAttachment
	if status != http.StatusCreated || json.Unmarshal(raw, &file) != nil || file.URL == "" {
		t.Fatalf("upload status=%d", status)
	}
	f.objectStore = attachmentPolicyStore{f.objectStore, func() error {
		return f.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "project.created", "project_unrelated", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: "project_unrelated", Name: "Unrelated", TeamIDs: []string{data.Teams[0].ID}})
			return nil
		})
	}}
	_, call := f.call(t, f.owner.client, fileCard(file)+"\n\nAttach this file.", file.URL, doc.ID, "none")
	if call.Status != "completed" {
		t.Fatalf("tool status=%s error=%s", call.Status, call.Error)
	}
	stored := authRequest[domain.Document](t, f.owner.client, http.MethodGet, f.url+"/api/documents/"+doc.ID, nil, f.workspace, http.StatusOK)
	if len(stored.Attachments) != 1 || stored.Attachments[0].URL == file.URL {
		t.Fatalf("copied attachments=%d", len(stored.Attachments))
	}
	authStatus(t, f.owner.client, http.MethodGet, f.url+stored.Attachments[0].URL, http.StatusOK)
}
