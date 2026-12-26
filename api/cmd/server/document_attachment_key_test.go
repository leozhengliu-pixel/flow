package main

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestMCPDocumentAttachmentCredentialChange(t *testing.T) {
	// A network test shares one isolated database across subtests. Install
	// the credential once, and use a different document for each upload.
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	base := resourceAccessScaleFixture(t, repo)
	workspace := base.data.Workspace.URLKey
	keyID := idgen.New("mcp-attach-key-")
	secret := idgen.New("mcp-attach-secret-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "api_key.created", keyID, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: keyID, SecretHash: secretHash(secret), CreatorID: data.Viewer.ID, Scopes: []string{"read", "write"}, CreatedAt: time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := &documentAttachmentFixture{
		mcpContractFixture: &mcpContractFixture{repository: repo, service: base.service, host: base.host, data: base.data, secret: secret},
		workspaceID:        base.data.Workspace.ID,
	}
	for _, mode := range []string{"current", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			created := f.must(t, f.secret, "save_document", map[string]any{"title": "Upload permissions " + mode})
			id := created["id"].(string)
			var changeErr error
			storage := &cancelAfterAttachmentPut{cancel: func() {
				if mode == "current" {
					return
				}
				changeErr = f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "api_key.revoked", keyID, nil, func(data *domain.Bootstrap) error {
					for i := range data.APIKeys {
						if data.APIKeys[i].ID == keyID {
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
			if err := f.service.ensureCurrentWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			current, ok := f.repository.BootstrapFor(workspace)
			if !ok {
				t.Fatal("missing workspace bootstrap")
			}
			count := -1
			for _, d := range current.Documents {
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
