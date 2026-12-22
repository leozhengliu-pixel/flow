package main

import (
	"net/http"
	"testing"
	"time"

	"flow/api/internal/store"
)

// catchUpPeers is a workspace on two servers. The second one no longer hears
// of the first one's changes.
func catchUpPeers(t *testing.T) (peerServers, scalePlatformFixture) {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	if err := peers.servers[1].ensureCurrentWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	peers.stopListening(1)
	return peers, f
}

// A request admitted from SQL does not wait for the installed copy. When the
// event about a policy change is lost, such a request must still end the old
// answer of the readers that use the copy without a workspace request.
func TestRequestAdmittedFromSQLEndsOldPolicyAnswer(t *testing.T) {
	peers, f := catchUpPeers(t)
	workspace := f.data.Workspace.URLKey
	token := authRequest[store.SCIMToken](t, f.admin, http.MethodPost, peers.first.URL+"/api/scim/tokens", map[string]any{"name": "directory"}, workspace, http.StatusCreated)
	// The token switched provisioning on.
	if err := peers.stores[1].ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	directory := func() int {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, peers.second.URL+"/scim/v2/"+workspace+"/Users", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token.Secret)
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		return response.StatusCode
	}
	if status := directory(); status != http.StatusOK {
		t.Fatalf("directory before the change: %d", status)
	}
	if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": false}, workspace); status != http.StatusOK {
		t.Fatalf("switch provisioning off: %d", status)
	}
	if status := directory(); status != http.StatusOK {
		t.Fatalf("the second server heard of the change without its event: %d", status)
	}
	if status := authRequestStatus(t, f.admin, http.MethodGet, peers.second.URL+"/api/projects", nil, workspace); status != http.StatusOK {
		t.Fatalf("projects: %d", status)
	}
	asked := time.Now()
	for directory() == http.StatusOK {
		if time.Since(asked) > 10*time.Second {
			t.Fatal("the directory still answers after provisioning was switched off")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
