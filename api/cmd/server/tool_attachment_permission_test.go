package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// sendFile uploads a file with a person's key.
func (f commentToolFixture) sendFile(t *testing.T, name, path, filename string) (int, string) {
	t.Helper()
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("text")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+path, &form)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Workspace-Key", f.key)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+f.secrets[name])
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// files counts the stored files.
func (f commentToolFixture) files(t *testing.T) int {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(f.service.uploadPath, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			count++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

// attached returns an issue's description and its attachments' titles by ID.
func (f commentToolFixture) attached(t *testing.T, issue string) (string, map[string]string) {
	t.Helper()
	record, err := f.repository.IssueRecord(t.Context(), f.key, issue)
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]string{}
	for _, attachment := range record.Attachments {
		titles[attachment.ID] = attachment.Title
	}
	return record.Description, titles
}

// link adds a link of the administrator to an issue.
func (f commentToolFixture) link(t *testing.T, issue string) (id, address string) {
	t.Helper()
	address = "https://example.test/" + idgen.New("link_")
	return authRequest[domain.Attachment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+issue+"/link-attachments", map[string]any{"url": address, "title": "As written"}, f.key, http.StatusCreated).ID, address
}

var attachmentOperations = []string{"attach a file", "prepare an upload", "attach a link", "change a link", "delete a link"}

// attachmentTool is the call for an operation, that has mark as the new title.
func attachmentTool(operation, issue, mark, id, address string) (string, map[string]any) {
	switch operation {
	case "attach a file":
		return "create_attachment", base64Args(map[string]any{"issue": issue, "title": mark}, mark+".txt", "text/plain", []byte("text"))
	case "prepare an upload":
		return "prepare_attachment_upload", map[string]any{"issue": issue, "filename": mark + ".txt", "contentType": "text/plain", "size": 4}
	case "attach a link":
		return "save_attachment", map[string]any{"issue": issue, "url": "https://example.test/" + mark, "title": mark}
	case "change a link":
		return "save_attachment", map[string]any{"issue": issue, "url": address, "title": mark}
	}
	return "delete_attachment", map[string]any{"id": id}
}

// checkAttachment reports whether the issue has what the operation leaves.
func (f commentToolFixture) checkAttachment(t *testing.T, when, operation, issue, mark, id string, allowed bool) {
	t.Helper()
	description, titles := f.attached(t, issue)
	title, left := titles[id]
	done := false
	switch operation {
	case "attach a file", "attach a link":
		for _, value := range titles {
			done = done || strings.Contains(value, mark)
		}
	case "change a link":
		done = title == mark
	case "delete a link":
		done = !left
	default:
		return
	}
	if done != allowed || !allowed && strings.Contains(description, mark) {
		t.Errorf("%s: done=%t, description %q", when, done, description)
	}
}

// With a key, the attachment tools change an issue for whom the API does. Who
// may only read the issue is refused with the same words, and leaves no file.
func TestAttachmentToolsNeedEditAccess(t *testing.T) {
	f := newCommentToolFixture(t)
	_, private := f.privateIssue(t)
	for _, place := range []struct {
		name, issue string
		editors     []string
	}{
		{"public", f.issue, []string{"colleague", "admin", "guest", "app"}},
		{"private", private, []string{"colleague", "admin"}},
	} {
		path := "/api/issue-records/" + place.issue
		for _, caller := range []string{"colleague", "admin", "guest", "outsider", "app"} {
			for _, operation := range attachmentOperations {
				when, allowed := caller+": "+operation+" on the "+place.name+" issue", slices.Contains(place.editors, caller)
				mark := idgen.New("mark_")
				id, address := f.link(t, place.issue)
				status, body := 0, ""
				switch operation {
				case "attach a file", "prepare an upload":
					status, body = f.sendFile(t, caller, path+"/attachments", mark+".txt")
				case "attach a link":
					status, body = f.send(t, caller, http.MethodPost, path+"/link-attachments", map[string]any{"url": "https://example.test/" + mark, "title": mark})
				case "change a link":
					status, body = f.send(t, caller, http.MethodPost, path+"/link-attachments", map[string]any{"url": address, "title": mark})
				default:
					status, body = f.send(t, caller, http.MethodDelete, path+"/attachments/"+id, nil)
				}
				var answer struct{ Error string }
				if status >= http.StatusBadRequest {
					if err := json.Unmarshal([]byte(body), &answer); err != nil || answer.Error == "" {
						t.Fatalf("%s over the API: %d %s", when, status, body)
					}
				}
				if (answer.Error == "") != allowed {
					t.Errorf("%s over the API: %d %q", when, status, answer.Error)
				}
				f.checkAttachment(t, when+" over the API", operation, place.issue, mark, id, allowed)

				mark = idgen.New("mark_")
				id, address = f.link(t, place.issue)
				files := f.files(t)
				tool, args := attachmentTool(operation, place.issue, mark, id, address)
				_, said := f.tool(t, caller, tool, args)
				// The tool does not find what the caller cannot see.
				if said != answer.Error && (answer.Error == "" || !strings.Contains(said, "not found")) {
					t.Errorf("%s: the tool says %q and the API %q", when, said, answer.Error)
				}
				f.checkAttachment(t, when+" with the tool", operation, place.issue, mark, id, allowed)
				if got := f.files(t); !allowed && got != files {
					t.Errorf("%s: a refused call leaves %d files", when, got-files)
				}
			}
		}
	}

	// Who lost the edit access after the upload cannot attach the file.
	f.share(t, private, map[string]string{"outsider": "editor"})
	answered, refused := f.tool(t, "outsider", "prepare_attachment_upload", map[string]any{"issue": private, "filename": "late.txt", "contentType": "text/plain", "size": 4})
	var prepared map[string]any
	if err := json.Unmarshal([]byte(answered), &prepared); err != nil || refused != "" {
		t.Fatalf("prepare an upload: %q %q", answered, refused)
	}
	if status := putUpload(t, prepared, []byte("text")); status != http.StatusNoContent {
		t.Fatalf("PUT = %d", status)
	}
	finish := map[string]any{"issue": private, "assetUrl": prepared["assetUrl"], "title": "Late file"}
	f.share(t, private, map[string]string{"outsider": "viewer"})
	if _, refused = f.tool(t, "outsider", "create_attachment_from_upload", finish); refused == "" {
		t.Error("a reader attaches a file uploaded earlier")
	}
	f.checkAttachment(t, "a reader finishes an upload", "attach a file", private, "Late file", "", false)
	f.share(t, private, map[string]string{"outsider": "editor"})
	if _, refused = f.tool(t, "outsider", "create_attachment_from_upload", finish); refused != "" {
		t.Errorf("an editor finishes an upload: %q", refused)
	}
	f.checkAttachment(t, "an editor finishes an upload", "attach a file", private, "Late file", "", true)
}

// An application that acts for a person attaches and deletes what the person
// may.
func TestAttachmentToolsOfAnApplicationNeedThePersonsAccess(t *testing.T) {
	f := newCommentToolFixture(t)
	for person, allowed := range map[string]bool{"colleague": true, "admin": true, "guest": true, "outsider": false} {
		for _, operation := range attachmentOperations {
			when, mark := "for the "+person+": "+operation, idgen.New("mark_")
			id, address := f.link(t, f.issue)
			files := f.files(t)
			tool, args := attachmentTool(operation, f.issue, mark, id, address)
			if err := f.toolFor(t, person, tool, args); (err == nil) != allowed {
				t.Errorf("%s: %v", when, err)
			}
			f.checkAttachment(t, when, operation, f.issue, mark, id, allowed)
			if got := f.files(t); !allowed && got != files {
				t.Errorf("%s: a refused call leaves %d files", when, got-files)
			}
		}
	}
}

// The edit access is checked again on the stored issue, in the write.
func TestAttachmentWritesCheckTheStoredIssue(t *testing.T) {
	f := newCommentToolFixture(t)
	_, private := f.privateIssue(t)
	f.share(t, private, map[string]string{"outsider": "editor"})
	actor := mcpActor{WorkspaceKey: f.key, User: f.people["outsider"]}
	ctx, finish := beginMetadataOutputReads(store.ContextWithActor(workspaceFixtureContext(t.Context()), actor.User))
	defer finish()
	data, err := f.service.mcpWorkspaceData(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.repository.IssueRecord(ctx, f.key, private)
	if err != nil {
		t.Fatal(err)
	}
	editable, err := mcpAttachmentTarget{issue: record}.authorizeWrite(ctx, f.service, actor, data, "attachments", nil)
	if err != nil {
		t.Fatal(err)
	}
	title := "Late write"
	for _, role := range []string{"viewer", "editor"} {
		f.share(t, private, map[string]string{"outsider": role})
		_, fileErr := f.service.attachStoredObject(ctx, actor, private, editable, domain.Attachment{ID: idgen.New("attachment_"), Title: title, URL: "/uploads/late.txt"}, true)
		_, _, linkErr := f.service.saveLinkAttachment(ctx, nil, f.key, record, linkAttachmentInput{URL: "https://example.test/late", Title: &title}, editable)
		description, titles := f.attached(t, private)
		if role == "viewer" {
			if !errors.Is(fileErr, store.ErrAuthForbidden) || !errors.Is(linkErr, store.ErrAuthForbidden) || len(titles) != 0 || description != "" {
				t.Errorf("a reader writes: %v %v, %v %q", fileErr, linkErr, titles, description)
			}
		} else if fileErr != nil || linkErr != nil || len(titles) != 2 {
			t.Errorf("an editor writes: %v %v, %v", fileErr, linkErr, titles)
		}
	}
}
