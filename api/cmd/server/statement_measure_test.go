package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Measuring only, not for commit: SQL statements of a request that sees the
// installed copy behind its snapshot, and of the same request afterwards.
func TestMeasureStatementsWhileBehind(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	workspace := f.data.Workspace.URLKey
	peers.stopListening(1)
	second := f
	second.host = &httptest.Server{URL: peers.first.URL, Config: peers.second.Config}
	enabled := false
	for _, path := range []string{"/api/projects", "/api/teams", "/api/issue-records", "/api/labels", "/api/documents", "/api/users"} {
		if err := peers.stores[1].ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		scaleSQLStatements(t, second, path)
		current, _ := scaleSQLStatements(t, second, path)
		enabled = !enabled
		if status := authRequestStatus(t, f.admin, http.MethodPatch, peers.first.URL+"/api/workspace/preferences", map[string]any{"scimEnabled": enabled}, workspace); status != http.StatusOK {
			t.Fatal(status)
		}
		behind, _ := scaleSQLStatements(t, second, path)
		again, _ := scaleSQLStatements(t, second, path)
		time.Sleep(time.Second)
		// Always an error: a passing run prints nothing.
		t.Errorf("F3 %s | copy current %d, behind %d, behind again %d", path, len(current), len(behind), len(again))
	}
}
