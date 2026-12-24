package main

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestMCPDocumentAttachmentCredentialChange(t *testing.T) {
	// A network test shares one isolated database across subtests. Install
	// the credential once, and use a different document for each upload.
	f := newDocumentAttachmentFixture(t)
	for _, mode := range []string{"current", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			created := f.must(t, f.secret, "save_document", map[string]any{"title": "Upload permissions " + mode})
			id := created["id"].(string)
			var changeErr error
			storage := &cancelAfterAttachmentPut{cancel: func() {
				if mode == "current" {
					return
				}
				changeErr = f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "api_key.revoked", "contract-key", nil, func(data *domain.Bootstrap) error {
					for i := range data.APIKeys {
						if data.APIKeys[i].ID == "contract-key" {
							now := time.Now().UTC()
							data.APIKeys[i].RevokedAt = &now
							return nil
						}
					}
					return errors.New("fixture credential missing")
				})
			}}
			f.service.objectStore = storage
			_, message := f.tool(t, f.secret, "create_attachment", base64Args(map[string]any{"document": id, "insert": "none"}, "note.txt", "text/plain", []byte("test")))
			if changeErr != nil || storage.put == "" {
				t.Fatalf("upload callback not completed: %v, %q", changeErr, message)
			}
			// Bootstrap reads the installed image. Apply the same freshness
			// check as a request when another write won publication.
			if err := f.service.ensureCurrentWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			count := -1
			for _, d := range f.repository.Bootstrap().Documents {
				if d.ID == id {
					count = len(d.Attachments)
				}
			}
			if mode == "current" {
				if message != "" || count != 1 || storage.deleted != "" {
					t.Fatalf("current credential: message=%q count=%d deleted=%q", message, count, storage.deleted)
				}
			} else if message == "" || count != 0 || storage.deleted != storage.put || storage.deleteErr != nil {
				t.Fatalf("credential changed during upload: message=%q count=%d cleaned=%v deleteErr=%v", message, count, storage.deleted == storage.put, storage.deleteErr)
			}
		})
	}
}
