package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (f commentToolFixture) change(t *testing.T, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.tool", "", nil, func(data *domain.Bootstrap) error { edit(data); return nil }); err != nil {
		t.Fatal(err)
	}
}

func (f commentToolFixture) feature(t *testing.T, name string, enabled bool) {
	t.Helper()
	f.change(t, func(data *domain.Bootstrap) {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags[name] = enabled
	})
}

func TestDocumentAttachmentToolEditors(t *testing.T) {
	f := newCommentToolFixture(t)
	grant := func(appRole string) {
		f.change(t, func(data *domain.Bootstrap) {
			d, err := documentByID(data, f.document)
			if err != nil {
				t.Fatal(err)
			}
			d.Permissions = nil
			for id, role := range map[string]string{f.app.ID: appRole, f.people["author"].ID: "editor", f.people["colleague"].ID: "commenter", f.people["guest"].ID: "viewer"} {
				d.Permissions = append(d.Permissions, domain.DocumentPermission{ID: idgen.New("grant_"), DocumentID: d.ID, SubjectType: "user", SubjectID: id, Role: role})
			}
		})
	}
	grant("editor")
	link := func() (string, string) {
		url := "https://example.test/" + idgen.New("link_")
		answer, refused := f.tool(t, "admin", "save_attachment", map[string]any{"document": f.document, "url": url})
		var a domain.Attachment
		if json.Unmarshal([]byte(answer), &a) != nil || a.ID == "" {
			t.Fatalf("link: %s", refused)
		}
		return a.ID, url
	}
	for _, caller := range []string{"app", "author", "admin"} {
		if _, err := f.tool(t, caller, "save_attachment", map[string]any{"document": f.document, "url": "https://example.test/" + caller}); err != "" {
			t.Errorf("%s: %s", caller, err)
		}
	}
	for _, operation := range attachmentOperations {
		id, address := link()
		tool, args := attachmentTool(operation, "", idgen.New("mark_"), id, address)
		if operation != "delete a link" {
			delete(args, "issue")
			args["document"] = f.document
		}
		before := f.files(t)
		for _, person := range []string{"guest", "colleague"} {
			if err := f.toolFor(t, person, tool, args); err == nil {
				t.Errorf("%s: allowed %s", person, operation)
			}
		}
		if f.files(t) != before {
			t.Error("unexpected file")
		}
		if err := f.toolFor(t, "author", tool, args); err != nil {
			t.Errorf("editor %s: %v", operation, err)
		}
	}
	a, _ := link()
	b, _ := link()
	bulk := map[string]any{"ids": []string{a, b}}
	if f.toolFor(t, "colleague", "delete_attachment", bulk) == nil {
		t.Error("commenter bulk delete")
	}
	if err := f.toolFor(t, "admin", "delete_attachment", bulk); err != nil {
		t.Errorf("admin bulk delete: %v", err)
	}
	answer, refused := f.tool(t, "app", "prepare_attachment_upload", map[string]any{"document": f.document, "filename": "file.txt", "contentType": "text/plain", "size": 4})
	var prepared map[string]any
	if refused != "" || json.Unmarshal([]byte(answer), &prepared) != nil || putUpload(t, prepared, []byte("text")) != http.StatusNoContent {
		t.Fatalf("prepare: %s", refused)
	}
	finish := map[string]any{"document": f.document, "assetUrl": prepared["assetUrl"]}
	if f.toolFor(t, "colleague", "create_attachment_from_upload", finish) == nil {
		t.Error("commenter finished upload")
	}
	if err := f.toolFor(t, "author", "create_attachment_from_upload", finish); err != nil {
		t.Errorf("editor finish: %v", err)
	}
	// The document can change after the tool admits the upload.
	ctx, finishRead := beginMetadataOutputReads(workspaceFixtureContext(t.Context()))
	defer finishRead()
	actor, err := f.service.internalToolActor(ctx, mcpActor{WorkspaceKey: f.key, User: f.app, APIKey: f.appKey, AuthorizationUserID: f.people["author"].ID})
	if err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(mcpRouteContext(ctx, actor), internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})
	late := func() {
		t.Helper()
		_, err := f.service.recordDocumentAttachment(ctx, f.key, f.document, domain.Attachment{ID: idgen.New("file_"), URL: "/uploads/late.txt"})
		if !errors.Is(err, store.ErrAuthForbidden) {
			t.Errorf("late attachment: %v", err)
		}
	}
	f.change(t, func(data *domain.Bootstrap) {
		d, _ := documentByID(data, f.document)
		for i := range d.Permissions {
			if d.Permissions[i].SubjectID == actor.AuthorizationUserID {
				d.Permissions[i].Role = "viewer"
			}
		}
	})
	late()
	grant("viewer")
	late()
	args := map[string]any{"document": f.document, "url": "https://example.test/new"}
	if f.toolFor(t, "admin", "save_attachment", args) == nil {
		t.Error("application needs edit access too")
	}
	grant("editor")
	id, _ := link()
	f.feature(t, "documents", false)
	late()
	if _, err := f.tool(t, "admin", "save_attachment", args); err == "" {
		t.Error("documents off: added a link")
	}
	if f.toolFor(t, "author", "delete_attachment", map[string]any{"id": id}) == nil {
		t.Error("documents off: deleted a link")
	}
}
