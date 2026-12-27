package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestAccountRoutesDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	peers.stopListening(1)
	writer, peer := peers.stores[0], peers.servers[1]
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	workspace := f.data.Workspace
	key := workspace.URLKey
	member, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
	invite, err := writer.Invite(t.Context(), workspace.ID, f.data.Viewer.ID, user.Email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	accept := map[string]string{"token": invite.Token}
	authRequest[domain.WorkspaceMembership](t, member, http.MethodPost, f.host.URL+"/api/invitations/accept", accept, key, http.StatusOK)
	if err := peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if err := writer.RemoveMember(t.Context(), workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	const name = "Committed workspace name"
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.rename", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name = name
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(key)); err != nil {
		t.Fatal(err)
	}
	checkBehind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), key); err != nil || state.Current {
			t.Fatalf("expected a stale peer, current=%t, err=%v", state.Current, err)
		}
	}
	checkBehind()
	blocked := make(chan struct{})
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{key: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	defer func() {
		peer.workspaceVersions.mu.Lock()
		delete(peer.workspaceVersions.loading, key)
		close(blocked)
		peer.workspaceVersions.mu.Unlock()
	}()

	base := peers.second.URL
	bootstrap := base + "/api/account/bootstrap"
	for _, header := range []string{"", key} {
		t.Run("bootstrap/"+header, func(t *testing.T) {
			account := authRequest[domain.AccountBootstrap](t, f.admin, http.MethodGet, bootstrap, nil, header, http.StatusOK)
			if len(account.Workspaces) != 1 || account.Workspaces[0].Workspace.Name != name || account.LastWorkspaceKey != key {
				t.Fatal("bootstrap did not return the committed workspace")
			}
		})
	}
	t.Run("withdrawn membership", func(t *testing.T) {
		account := authRequest[domain.AccountBootstrap](t, member, http.MethodGet, bootstrap, nil, key, http.StatusOK)
		if len(account.Workspaces) != 0 || account.LastWorkspaceKey != "" {
			t.Fatal("expected no active workspace")
		}
	})
	t.Run("unknown workspace", func(t *testing.T) {
		unknown := idgen.New("unknown-")
		for _, path := range []string{bootstrap, base + "/api/workspaces/" + unknown + "/access-status"} {
			got := authRequest[map[string]string](t, f.admin, http.MethodGet, path, nil, unknown, http.StatusNotFound)
			if got["error"] != "workspace not found" {
				t.Fatalf("unexpected error %q", got["error"])
			}
		}
		authRequest[any](t, f.admin, http.MethodPost, base+"/api/workspaces", nil, unknown, http.StatusNotFound)
	})
	t.Run("used invitation", func(t *testing.T) {
		got := authRequest[map[string]string](t, member, http.MethodPost, base+"/api/invitations/accept", accept, "", http.StatusBadRequest)
		if got["error"] != store.ErrAuthExpired.Error() {
			t.Fatalf("unexpected invitation error %q", got["error"])
		}
	})
	t.Run("installed metadata required", func(t *testing.T) {
		authRequest[any](t, member, http.MethodPost, base+"/api/invitations/accept", accept, key, http.StatusServiceUnavailable)
	})
	t.Run("workspace policy without installation", func(t *testing.T) {
		status := authRequest[struct {
			Reason        string
			Workspace     domain.Workspace
			HasMembership bool
		}](t, member, http.MethodGet, base+"/api/workspaces/"+key+"/access-status", nil, "", http.StatusOK)
		if status.HasMembership || status.Reason != "no_access" || status.Workspace.Name != name {
			t.Fatal("expected the committed name and withdrawn membership")
		}
		// A workspace route without a header still resolves the viewer's last workspace.
		viewer := authRequest[viewerResponse](t, f.admin, http.MethodGet, base+"/api/viewer", nil, "", http.StatusOK)
		if viewer.Workspace == nil || viewer.Workspace.Name != name || viewer.User.ID != f.data.Viewer.ID {
			t.Fatal("expected the inferred workspace and current viewer")
		}
	})
	t.Run("ended session", func(t *testing.T) {
		if err := writer.Logout(t.Context(), sessionTokenOf(t, member, base)); err != nil {
			t.Fatal(err)
		}
		got := authRequest[map[string]string](t, member, http.MethodGet, bootstrap, nil, key, http.StatusUnauthorized)
		if got["error"] != "Your session has expired" {
			t.Fatalf("unexpected session error %q", got["error"])
		}
	})
	checkBehind()
	t.Run("create workspace", func(t *testing.T) {
		// Creation refreshes its own catalog under the catalog lock.
		next := normalizeWorkspaceKey(idgen.New("next-"))
		created := authRequest[domain.Bootstrap](t, f.admin, http.MethodPost, base+"/api/workspaces", map[string]string{"name": "Next", "urlKey": next}, key, http.StatusCreated)
		f.resources.workspaces = append(f.resources.workspaces, created.Workspace.URLKey)
		if created.Workspace.URLKey != next || created.Viewer.ID != f.data.Viewer.ID {
			t.Fatal("unexpected workspace or creator")
		}
	})
}
