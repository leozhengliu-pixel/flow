package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

// Loop prompt uploads with authentication on: only the uploader can see or use a
// pending upload; once it is on a loop, workspace members can open it and
// people outside the workspace still cannot.
func TestLoopAttachmentAccessWithAuthentication(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	api := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer api.Close()

	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, api.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, api.URL+"/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"loops": true}}, "test-workspace", http.StatusOK)
	bootstrap := authRequest[domain.Bootstrap](t, admin, http.MethodGet, api.URL+"/api/bootstrap", nil, "test-workspace", http.StatusOK)

	register := func(name, email string) *http.Client {
		client := authClient(t)
		registered := authRequest[struct {
			VerificationToken string `json:"verificationToken"`
		}](t, client, http.MethodPost, api.URL+"/api/auth/register", map[string]string{"name": name, "email": email, "password": "initial-pass"}, "", http.StatusCreated)
		authRequest[any](t, client, http.MethodPost, api.URL+"/api/auth/verify-email", map[string]string{"token": registered.VerificationToken}, "", http.StatusOK)
		authRequest[domain.AuthSession](t, client, http.MethodPost, api.URL+"/api/auth/login", map[string]string{"email": email, "password": "initial-pass"}, "", http.StatusOK)
		return client
	}
	member := register("Member", "member@example.com")
	invites := authRequest[[]domain.Invitation](t, admin, http.MethodPost, api.URL+"/api/workspaces/test-workspace/invitations", map[string]any{"emails": []string{"member@example.com"}, "role": "member", "teamIds": []string{bootstrap.Teams[0].ID}}, "", http.StatusCreated)
	authRequest[domain.WorkspaceMembership](t, member, http.MethodPost, api.URL+"/api/invitations/accept", map[string]string{"token": invites[0].Token}, "", http.StatusOK)
	outsider := register("Outsider", "outsider@example.com")

	upload := func(client *http.Client) domain.LoopAttachment {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, _ := form.CreateFormFile("file", "notes.txt")
		_, _ = part.Write([]byte("Weekly report format: themes first, then counts."))
		_ = form.Close()
		request, _ := http.NewRequest(http.MethodPost, api.URL+"/api/loops/attachments", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		request.Header.Set("X-Workspace-Key", "test-workspace")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
			t.Fatalf("upload status %d: %s", response.StatusCode, raw)
		}
		var attachment domain.LoopAttachment
		if err := json.Unmarshal(raw, &attachment); err != nil || attachment.ID == "" || attachment.URL == "" {
			t.Fatalf("upload response %s", raw)
		}
		return attachment
	}
	status := func(client *http.Client, url string) int {
		t.Helper()
		response, err := client.Get(api.URL + url)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}

	attachment := upload(admin)
	if got := status(admin, attachment.URL); got != http.StatusOK {
		t.Fatalf("uploader cannot open pending upload: %d", got)
	}
	if got := status(member, attachment.URL); got == http.StatusOK {
		t.Fatal("another member opened someone else's pending upload")
	}
	if got := status(outsider, attachment.URL); got == http.StatusOK {
		t.Fatal("outsider opened a pending upload")
	}
	// Someone else's upload cannot be attached to your loop.
	authRequest[any](t, member, http.MethodPost, api.URL+"/api/loops", map[string]any{"prompt": "Weekly report", "attachmentIds": []string{attachment.ID}}, "test-workspace", http.StatusBadRequest)

	loop := authRequest[domain.Loop](t, admin, http.MethodPost, api.URL+"/api/loops", map[string]any{"prompt": "Weekly report", "attachmentIds": []string{attachment.ID}}, "test-workspace", http.StatusCreated)
	if len(loop.Attachments) != 1 || loop.Attachments[0].ID != attachment.ID {
		t.Fatalf("loop attachments = %#v", loop.Attachments)
	}
	if got := status(member, attachment.URL); got != http.StatusOK {
		t.Fatalf("workspace member cannot open a loop's attachment: %d", got)
	}
	if got := status(outsider, attachment.URL); got == http.StatusOK {
		t.Fatal("outsider opened a loop's attachment")
	}
	// An upload is used once.
	authRequest[any](t, admin, http.MethodPost, api.URL+"/api/loops", map[string]any{"prompt": "Again", "attachmentIds": []string{attachment.ID}}, "test-workspace", http.StatusBadRequest)
}

// Deleting a loop revokes both direct /uploads/ downloads and previously issued
// signed file URLs immediately (even for the uploader); private team loop
// attachments are also revoked as soon as a member leaves the private team.
func TestLoopAttachmentRevokedAfterDeleteAndTeamRemoval(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	t.Setenv("FLOW_FILE_URL_SIGNING_KEY", "test-signing-key-20504")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	api := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer api.Close()

	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, api.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, api.URL+"/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"loops": true}}, "test-workspace", http.StatusOK)

	join := func(name, email string) (*http.Client, domain.User) {
		client, user := verifiedAuthClient(t, api.URL, name, email)
		invites := authRequest[[]domain.Invitation](t, admin, http.MethodPost, api.URL+"/api/workspaces/test-workspace/invitations", map[string]any{"emails": []string{email}, "role": "member"}, "", http.StatusCreated)
		authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, api.URL+"/api/invitations/accept", map[string]string{"token": invites[0].Token}, "", http.StatusOK)
		return client, user
	}
	insider, insiderUser := join("Insider", "att-insider@example.com")
	outsider, _ := join("Outsider", "att-outsider@example.com")

	upload := func(client *http.Client) domain.LoopAttachment {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, _ := form.CreateFormFile("file", "secret.txt")
		_, _ = part.Write([]byte("LOOP_ATTACHMENT_SECRET_20504"))
		_ = form.Close()
		req, _ := http.NewRequest(http.MethodPost, api.URL+"/api/loops/attachments", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("X-Workspace-Key", "test-workspace")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %d: %s", resp.StatusCode, raw)
		}
		var att domain.LoopAttachment
		if err := json.Unmarshal(raw, &att); err != nil {
			t.Fatal(err)
		}
		return att
	}
	sign := func(client *http.Client, fileURL string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, api.URL+"/api/files/sign?url="+url.QueryEscape(fileURL), nil)
		req.Header.Set("X-Workspace-Key", "test-workspace")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, ""
		}
		var out struct {
			Files []struct {
				SignedURL string `json:"signedUrl"`
			} `json:"files"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || len(out.Files) == 0 {
			return resp.StatusCode, ""
		}
		return resp.StatusCode, out.Files[0].SignedURL
	}
	getStatus := func(client *http.Client, target string) int {
		t.Helper()
		resp, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Delete a workspace loop: both direct download and already-issued signed URL become 404.
	att := upload(admin)
	loop := authRequest[domain.Loop](t, admin, http.MethodPost, api.URL+"/api/loops", map[string]any{"name": "Delete me", "instructions": "Run.", "attachmentIds": []string{att.ID}}, "test-workspace", http.StatusCreated)
	code, signedURL := sign(admin, att.URL)
	if code != http.StatusOK || signedURL == "" {
		t.Fatalf("sign before delete: %d %q", code, signedURL)
	}
	if got := getStatus(admin, api.URL+att.URL); got != http.StatusOK {
		t.Fatalf("direct download before delete = %d", got)
	}
	if got := getStatus(http.DefaultClient, signedURL); got != http.StatusOK {
		t.Fatalf("signed download before delete = %d", got)
	}
	authRequest[any](t, admin, http.MethodDelete, api.URL+"/api/loops/"+loop.ID, nil, "test-workspace", http.StatusNoContent)
	if got := getStatus(admin, api.URL+att.URL); got != http.StatusNotFound {
		t.Fatalf("direct download after delete = %d, want 404", got)
	}
	if got := getStatus(http.DefaultClient, signedURL); got != http.StatusNotFound {
		t.Fatalf("signed download after delete = %d, want 404", got)
	}

	// 2. Private team loop attachment: hidden from outsider, revoked when insider is removed from team.
	private := authRequest[domain.Team](t, admin, http.MethodPost, api.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "PrivAtt", "key": "PAT", "private": true}, "", http.StatusCreated)
	authRequest[any](t, admin, http.MethodPut, api.URL+"/api/workspaces/test-workspace/teams/"+private.ID+"/members/"+insiderUser.ID, map[string]any{"member": true}, "", http.StatusNoContent)
	privAtt := upload(insider)
	authRequest[domain.Loop](t, insider, http.MethodPost, api.URL+"/api/loops", map[string]any{"name": "Private att loop", "level": "team", "teamId": private.ID, "instructions": "Run.", "attachmentIds": []string{privAtt.ID}}, "test-workspace", http.StatusCreated)

	if got := getStatus(outsider, api.URL+privAtt.URL); got != http.StatusNotFound {
		t.Fatalf("outsider direct download of private loop attachment = %d, want 404", got)
	}
	if _, outsiderSigned := sign(outsider, privAtt.URL); outsiderSigned != "" {
		t.Fatalf("outsider signed private loop attachment: %q", outsiderSigned)
	}
	code, insiderSigned := sign(insider, privAtt.URL)
	if code != http.StatusOK || insiderSigned == "" {
		t.Fatalf("insider sign private loop attachment = %d %q", code, insiderSigned)
	}
	if got := getStatus(http.DefaultClient, insiderSigned); got != http.StatusOK {
		t.Fatalf("insider signed download before removal = %d", got)
	}
	authRequest[any](t, admin, http.MethodPut, api.URL+"/api/workspaces/test-workspace/teams/"+private.ID+"/members/"+insiderUser.ID, map[string]any{"member": false}, "", http.StatusNoContent)
	if got := getStatus(insider, api.URL+privAtt.URL); got != http.StatusNotFound {
		t.Fatalf("removed member direct download = %d, want 404", got)
	}
	if got := getStatus(http.DefaultClient, insiderSigned); got != http.StatusNotFound {
		t.Fatalf("removed member signed download = %d, want 404", got)
	}
}
