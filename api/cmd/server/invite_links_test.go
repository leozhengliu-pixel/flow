package main

import (
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkspaceInviteLinkJoinAndAlreadyMember(t *testing.T) {
	handler, _ := enterpriseTestServer(t)
	prefs := requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences?workspace=test-workspace", map[string]any{
		"inviteLinksEnabled": true,
	}, http.StatusOK)
	if !prefs.InviteLinksEnabled {
		t.Fatal("expected invite links enabled")
	}
	link := requestJSON[domain.WorkspaceInviteLink](t, handler, http.MethodPost, "/api/workspaces/test-workspace/invite-link", map[string]any{}, http.StatusOK)
	if link.Token == "" || !link.Enabled {
		t.Fatalf("unexpected link %#v", link)
	}
	preview := requestJSON[map[string]any](t, handler, http.MethodGet, "/api/invite-links/preview/"+link.Token, nil, http.StatusOK)
	if preview["alreadyMember"] != true {
		t.Fatalf("viewer should already be a member: %#v", preview)
	}
	membership := requestJSON[domain.WorkspaceMembership](t, handler, http.MethodPost, "/api/invite-links/join", map[string]any{
		"token": link.Token,
	}, http.StatusOK)
	if membership.Workspace.URLKey != "test-workspace" {
		t.Fatalf("unexpected membership %#v", membership)
	}
	requestJSON[map[string]any](t, handler, http.MethodGet, "/api/invite-links/preview/missing-token", nil, http.StatusNotFound)
}

func TestInviteLinkJoinBeforePeerRefresh(t *testing.T) {
	peers := newScalePeerServers(t)
	peers.deafen[1]()
	writer, reader := peers.stores[0], peers.stores[1]
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	ws := f.data.Workspace
	ctx := workspaceFixtureContext(t.Context())
	register := func() (*http.Client, domain.User) {
		return platformDatabaseFixtureScaleRegisteredClient(t, f.resources, peers.first.URL, "Member", idgen.New("join-")+"@example.test")
	}
	suspendedClient, suspended := register()
	erasedClient, erased := register()
	for _, user := range []domain.User{suspended, erased} {
		if err := writer.EnsureWorkspaceMembership(ctx, ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.SuspendMember(ctx, ws.ID, suspended.ID); err != nil {
		t.Fatal(err)
	}
	if err := writer.ErasePersonFromWorkspace(ctx, ws.URLKey, erased.ID); err != nil {
		t.Fatal(err)
	}
	setLink := func(t *testing.T, token string, enabled bool) {
		t.Helper()
		if err := writer.MutateWorkspace(ctx, ws.URLKey, "workspace_invite_link.rotated", "", nil, func(data *domain.Bootstrap) error {
			if len(data.Members) == 0 {
				data.Members = []domain.WorkspaceMember{{User: f.data.Viewer, Role: "owner", Status: "active", JoinedAt: ws.CreatedAt}}
			}
			data.WorkspaceSettings.InviteLinksEnabled = enabled
			data.WorkspaceInviteLink = nil
			if token != "" {
				data.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: token, Enabled: true}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []string{"created", "rotated", "enabled again"} {
		newClient, newcomer := register()
		for _, tc := range []struct {
			name   string
			client *http.Client
			user   domain.User
			want   int
		}{
			{"suspended", suspendedClient, suspended, http.StatusForbidden},
			{"erased", erasedClient, erased, http.StatusConflict},
			{"new", newClient, newcomer, http.StatusOK},
		} {
			t.Run(change+"/"+tc.name, func(t *testing.T) {
				token := idgen.New("invite-")
				previous := ""
				switch change {
				case "rotated":
					previous = idgen.New("old-")
				case "enabled again":
					previous = token
				}
				setLink(t, previous, change != "enabled again")
				if err := reader.ReloadWorkspace(ctx, ws.URLKey); err != nil {
					t.Fatal(err)
				}
				setLink(t, token, true)
				before, ok := reader.BootstrapFor(ws.URLKey)
				if !ok || before.WorkspaceSettings.InviteLinksEnabled != (change != "enabled again") ||
					(previous == "" && before.WorkspaceInviteLink != nil) ||
					(previous != "" && (before.WorkspaceInviteLink == nil || before.WorkspaceInviteLink.Token != previous)) {
					t.Fatal("second store did not retain the previous link and setting")
				}
				status := authRequestStatus(t, tc.client, http.MethodPost, peers.second.URL+"/api/invite-links/join", map[string]string{"token": token}, "")
				if status != tc.want {
					t.Errorf("join returned %d, want %d", status, tc.want)
				}
				after, ok := reader.BootstrapFor(ws.URLKey)
				active := slices.ContainsFunc(after.Members, func(m domain.WorkspaceMember) bool { return m.User.ID == tc.user.ID && m.Status == "active" })
				if !ok || active != (tc.want == http.StatusOK) {
					t.Errorf("active member after join = %t", active)
				}
			})
		}
	}
}

func TestSCIMTokenRotateEndpoint(t *testing.T) {
	handler, _ := enterpriseTestServer(t)
	created := requestJSON[store.SCIMToken](t, handler, http.MethodPost, "/api/scim/tokens?workspace=test-workspace", map[string]any{
		"name": "primary",
	}, http.StatusCreated)
	if created.ID == "" || created.Secret == "" {
		t.Fatalf("missing token %#v", created)
	}
	rotated := requestJSON[store.SCIMToken](t, handler, http.MethodPost, "/api/scim/tokens/"+created.ID+"/rotate?workspace=test-workspace", map[string]any{}, http.StatusCreated)
	if rotated.Secret == "" {
		t.Fatalf("expected rotated secret %#v", rotated)
	}
	if rotated.ID == created.ID {
		t.Fatal("rotated token should have a new id")
	}
}
