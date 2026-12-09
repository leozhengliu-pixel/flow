package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

// A team member (not an owner, not a workspace admin) can add a link and a document to Team resources. The team's
// pinned-resource permission shows as "allMembers" in its settings when it was never stored, and the write gate
// must read the unset value the same way; it refused every member with "Team membership required" before. A
// workspace member outside the team stays refused.
func TestTeamMemberPinsResourcesWhenThePermissionWasNeverStored(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "team-resources.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	server := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer server.Close()
	const workspace = "test-workspace"
	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, server.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)

	// New teams store the permission.
	fresh := authRequest[domain.Team](t, admin, http.MethodPost, server.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Pinning", "key": "PIN"}, "", http.StatusCreated)
	if stored, _ := repository.TeamSettingsFor(workspace, fresh.ID); stored.PinnedViewPermission != "allMembers" {
		t.Fatalf("new team stored pinned-resource permission = %q, want allMembers", stored.PinnedViewPermission)
	}
	// A team stored before the setting existed (the fixture's team) has no value for it, and its settings show the
	// "allMembers" default.
	created := repository.Bootstrap().Teams[0]
	if stored, _ := repository.TeamSettingsFor(workspace, created.ID); stored.PinnedViewPermission != "" {
		t.Fatalf("fixture team stored permission = %q, want unset for this test", stored.PinnedViewPermission)
	}
	settings := authRequest[domain.TeamSettings](t, admin, http.MethodGet, server.URL+"/api/teams/"+created.ID+"/settings", nil, workspace, http.StatusOK)
	if settings.PinnedViewPermission != "allMembers" {
		t.Fatalf("team settings show pinned-resource permission %q, want allMembers", settings.PinnedViewPermission)
	}

	join := func(name, email string, teamIDs []string) *http.Client {
		client, user := verifiedAuthClient(t, server.URL, name, email)
		invitations := authRequest[[]domain.Invitation](t, admin, http.MethodPost, server.URL+"/api/workspaces/"+workspace+"/invitations", map[string]any{"emails": []string{user.Email}, "role": "member", "teamIds": teamIDs}, "", http.StatusCreated)
		authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, server.URL+"/api/invitations/accept", map[string]string{"token": invitations[0].Token}, "", http.StatusOK)
		return client
	}
	member := join("Team Member", "team-member@example.com", []string{created.ID})
	outsider := join("Outside Member", "outside-member@example.com", nil)

	resources := server.URL + "/api/teams/" + created.ID + "/resources"
	link := authRequest[domain.TeamPinnedResource](t, member, http.MethodPost, resources, map[string]any{"resourceType": "link", "title": "Runbook", "url": "https://example.com/runbook"}, workspace, http.StatusCreated)
	if link.ID == "" || link.TeamID != created.ID {
		t.Fatalf("pinned link = %#v", link)
	}
	document := authRequest[domain.Document](t, member, http.MethodPost, server.URL+"/api/documents", map[string]any{"title": "", "teamIds": []string{created.ID}}, workspace, http.StatusCreated)
	authRequest[domain.TeamPinnedResource](t, member, http.MethodPost, resources, map[string]any{"resourceType": "document", "resourceId": document.ID, "title": "Untitled"}, workspace, http.StatusCreated)
	authRequest[any](t, outsider, http.MethodPost, resources, map[string]any{"resourceType": "link", "title": "Outside", "url": "https://example.com/outside"}, workspace, http.StatusForbidden)

	// An explicit owners-only setting still refuses members.
	authRequest[domain.TeamSettings](t, admin, http.MethodPatch, server.URL+"/api/teams/"+created.ID+"/settings", map[string]any{"pinnedViewPermission": "owners"}, workspace, http.StatusOK)
	authRequest[any](t, member, http.MethodPost, resources, map[string]any{"resourceType": "link", "title": "Blocked", "url": "https://example.com/blocked"}, workspace, http.StatusForbidden)
}

func TestTeamOperationReadsAnUnsetPermissionAsAllMembers(t *testing.T) {
	settings := domain.TeamSettings{}
	if !teamOperationAllowed(settings, "", "member", "member") {
		t.Fatal("an unset team permission must allow team members (the allMembers default)")
	}
	if teamOperationAllowed(settings, "", "", "member") || teamOperationAllowed(settings, "", "member", "guest") {
		t.Fatal("an unset team permission must not admit non-members or guests")
	}
	if teamOperationAllowed(settings, "owners", "member", "member") {
		t.Fatal("owners-only must still refuse members")
	}
}
