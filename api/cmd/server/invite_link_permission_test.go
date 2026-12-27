package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The join link is a credential: reading, rotating and disabling it need the
// invite permission, and no bootstrap carries its token to anyone without it.
func TestWorkspaceInviteLinkNeedsInvitePermission(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	dbPath := filepath.Join(t.TempDir(), "invite-link.db")
	_, host := openSQLiteFixtureHost(t, dbPath)
	const workspace = "test-workspace"
	url := func(path string) string { return host.URL + path }
	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, url("/api/auth/login"), map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"inviteLinksEnabled": true, "invitePermission": "admins"}, workspace, http.StatusOK)
	teamID := authRequest[domain.Bootstrap](t, admin, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK).Teams[0].ID
	join := func(name, email, role string) *http.Client {
		client, user := verifiedAuthClient(t, host.URL, name, email)
		invitation := authRequest[[]domain.Invitation](t, admin, http.MethodPost, url("/api/workspaces/"+workspace+"/invitations"), map[string]any{"emails": []string{user.Email}, "role": role, "teamIds": []string{teamID}}, "", http.StatusCreated)
		authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, url("/api/invitations/accept"), map[string]string{"token": invitation[0].Token}, "", http.StatusOK)
		return client
	}
	member := join("Link member", "link-member@example.com", "member")
	guest := join("Link guest", "link-guest@example.com", "guest")
	linkPath := "/api/workspaces/" + workspace + "/invite-link"
	link := authRequest[domain.WorkspaceInviteLink](t, admin, http.MethodPost, url(linkPath), map[string]any{}, workspace, http.StatusOK)
	if link.Token == "" {
		t.Fatal("admin got no link")
	}
	for _, phase := range []string{"warm", "reopened"} {
		if phase == "reopened" {
			host.Close()
			_, host = openSQLiteFixtureHost(t, dbPath)
		}
		t.Run(phase, func(t *testing.T) {
			if got := authRequest[domain.WorkspaceInviteLink](t, admin, http.MethodGet, url(linkPath), nil, workspace, http.StatusOK); got.Token != link.Token {
				t.Fatal("admin read a different link")
			}
			adminBootstrap := authRequest[domain.Bootstrap](t, admin, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK)
			if adminBootstrap.WorkspaceInviteLink == nil || adminBootstrap.WorkspaceInviteLink.Token != link.Token {
				t.Fatal("admin bootstrap lost the link")
			}
			for name, client := range map[string]*http.Client{"member": member, "guest": guest} {
				for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
					if got := authRequestStatus(t, client, method, url(linkPath), nil, workspace); got != http.StatusForbidden {
						t.Errorf("%s %s invite-link = %d, want 403", name, method, got)
					}
				}
				boot := authRequest[domain.Bootstrap](t, client, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK)
				if boot.WorkspaceInviteLink != nil {
					t.Errorf("%s bootstrap carries the invite link", name)
				}
			}
			if got := authRequest[domain.WorkspaceInviteLink](t, admin, http.MethodGet, url(linkPath), nil, workspace, http.StatusOK); got.Token != link.Token {
				t.Fatal("a refused member rotated the link")
			}

		})
	}
	// A workspace that lets members invite lets them manage the link.
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"invitePermission": "members"}, workspace, http.StatusOK)
	authRequest[domain.WorkspaceInviteLink](t, member, http.MethodGet, url(linkPath), nil, workspace, http.StatusOK)
	rotated := authRequest[domain.WorkspaceInviteLink](t, member, http.MethodPost, url(linkPath), map[string]any{}, workspace, http.StatusOK)
	if rotated.Token == "" || rotated.Token == link.Token {
		t.Fatal("member did not rotate the link")
	}
	if boot := authRequest[domain.Bootstrap](t, member, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK); boot.WorkspaceInviteLink == nil || boot.WorkspaceInviteLink.Token != rotated.Token {
		t.Error("permitted member bootstrap lost the rotated link")
	}
	if got := authRequestStatus(t, guest, http.MethodGet, url(linkPath), nil, workspace); got != http.StatusForbidden {
		t.Errorf("guest invite-link = %d with member invites on", got)
	}
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"invitePermission": "admins"}, workspace, http.StatusOK)
	if got := authRequestStatus(t, member, http.MethodGet, url(linkPath), nil, workspace); got != http.StatusForbidden {
		t.Errorf("revoked member invite-link = %d, want 403", got)
	}
}

func TestWorkspaceInviteLinkDoesNotLeakTokenInEventsOrDisabledBootstrap(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "invite-link-audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	host := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer host.Close()
	const workspace = "test-workspace"
	url := func(path string) string { return host.URL + path }

	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, url("/api/auth/login"), map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"inviteLinksEnabled": true, "invitePermission": "admins"}, workspace, http.StatusOK)

	linkPath := "/api/workspaces/" + workspace + "/invite-link"
	link := authRequest[domain.WorkspaceInviteLink](t, admin, http.MethodPost, url(linkPath), map[string]any{}, workspace, http.StatusOK)
	if link.Token == "" {
		t.Fatal("missing invite link token")
	}

	joiner, _ := verifiedAuthClient(t, host.URL, "Joiner", "joiner@example.com")
	authRequest[domain.WorkspaceMembership](t, joiner, http.MethodPost, url("/api/invite-links/join"), map[string]string{"token": link.Token}, "", http.StatusOK)

	// Workspace events must never persist or broadcast the secret invite link token.
	leaked, err := repository.Events(t.Context(), link.Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaked) != 0 {
		t.Fatalf("workspace events leaked invite token as aggregate ID: %#v", leaked)
	}
	allEvents, err := repository.Events(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range allEvents {
		if ev.AggregateID == link.Token {
			t.Fatalf("workspace event %s leaked invite token in aggregate ID: %q", ev.Type, ev.AggregateID)
		}
	}

	// Revoking/disabling the link invalidates preview and join, and never leaks the revoked token.
	authRequest[any](t, admin, http.MethodDelete, url(linkPath), nil, workspace, http.StatusNoContent)
	if status := authRequestStatus(t, joiner, http.MethodGet, url("/api/invite-links/preview/"+link.Token), nil, ""); status != http.StatusNotFound {
		t.Fatalf("disabled link preview status = %d, want 404", status)
	}
	if status := authRequestStatus(t, joiner, http.MethodPost, url("/api/invite-links/join"), map[string]string{"token": link.Token}, ""); status != http.StatusBadRequest {
		t.Fatalf("disabled link join status = %d, want 400", status)
	}
	disabledResp := authRequest[map[string]any](t, admin, http.MethodGet, url(linkPath), nil, workspace, http.StatusOK)
	if disabledResp["token"] != nil && disabledResp["token"] != "" {
		t.Fatalf("disabled invite-link response disclosed token: %#v", disabledResp)
	}
	adminBoot := authRequest[domain.Bootstrap](t, admin, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK)
	if adminBoot.WorkspaceInviteLink != nil && adminBoot.WorkspaceInviteLink.Token != "" {
		t.Fatalf("bootstrap disclosed revoked invite link token: %#v", adminBoot.WorkspaceInviteLink)
	}

	// Turning inviteLinksEnabled off hides the link from bootstrap and blocks GET /invite-link.
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"inviteLinksEnabled": false}, workspace, http.StatusOK)
	if status := authRequestStatus(t, admin, http.MethodGet, url(linkPath), nil, workspace); status != http.StatusForbidden {
		t.Fatalf("invite-link with inviteLinksEnabled=false status = %d, want 403", status)
	}
	adminBoot = authRequest[domain.Bootstrap](t, admin, http.MethodGet, url("/api/bootstrap"), nil, workspace, http.StatusOK)
	if adminBoot.WorkspaceInviteLink != nil {
		t.Fatalf("bootstrap exposed invite link when inviteLinksEnabled=false: %#v", adminBoot.WorkspaceInviteLink)
	}
}

// Joining is complete only when the new member can use the workspace.
func TestInviteLinkOpensWorkspace(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "invite-link-open.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	host := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer host.Close()
	const workspace = "test-workspace"
	url := func(path string) string { return host.URL + path }

	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, url("/api/auth/login"), map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, url("/api/workspace/preferences"), map[string]any{"inviteLinksEnabled": true}, workspace, http.StatusOK)
	link := authRequest[domain.WorkspaceInviteLink](t, admin, http.MethodPost, url("/api/workspaces/"+workspace+"/invite-link"), map[string]any{}, workspace, http.StatusOK)

	joiner, person := verifiedAuthClient(t, host.URL, "Joiner", "joiner@example.com")
	if status := authRequestStatus(t, joiner, http.MethodGet, url("/api/bootstrap"), nil, workspace); status == http.StatusOK {
		t.Fatal("workspace is open before joining")
	}
	joined := authRequest[domain.WorkspaceMembership](t, joiner, http.MethodPost, url("/api/invite-links/join"), map[string]string{"token": link.Token}, "", http.StatusOK)
	if joined.Role != "member" {
		t.Fatalf("joined with role %q", joined.Role)
	}
	role, status, err := repository.WorkspaceRole(t.Context(), joined.Workspace.ID, person.ID)
	if err != nil || role != "member" || status != "active" {
		t.Errorf("stored membership role=%q status=%q: %v", role, status, err)
	}
	if status := authRequestStatus(t, joiner, http.MethodGet, url("/api/bootstrap"), nil, workspace); status != http.StatusOK {
		t.Errorf("bootstrap after joining = %d, want 200", status)
	}
	authRequest[domain.WorkspaceMembership](t, joiner, http.MethodPost, url("/api/invite-links/join"), map[string]string{"token": link.Token}, "", http.StatusOK)
}
