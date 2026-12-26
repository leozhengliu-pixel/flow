package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDuplicateTeamIDsIsolateWorkspace(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	st := rtOpenDatabase(t, config, nil)
	run := &workspaceAccountSettingsRun{t: t, st: st}
	// Admission visits this key before the healthy workspace.
	const key = "aaa-repeated-teams"
	if status, _ := run.do("", "POST", "/api/workspaces", map[string]any{"name": "Repeated teams", "urlKey": key, "tutorial": false}); status != 201 {
		t.Fatalf("create workspace: %d", status)
	}
	err := st.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		other := data.Teams[0]
		other.Key, other.Name, other.Private = "SECOND", "Second team", true
		data.Teams = append(data.Teams, other)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st.close()

	db := rtSQL(t, config)
	defer db.Close()
	storedTeams := func() []byte {
		t.Helper()
		var raw []byte
		query := pinnedRequestRebind(config.Driver, "SELECT data FROM workspace_states WHERE workspace_key=?")
		if err := db.QueryRowContext(t.Context(), query, key).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var root struct {
			Teams json.RawMessage `json:"teams"`
		}
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatal(err)
		}
		return root.Teams
	}
	before := storedTeams()
	var teams []domain.Team
	if err := json.Unmarshal(before, &teams); err != nil || len(teams) != 2 || teams[0].ID == "" || teams[0].ID != teams[1].ID || teams[0].Name == teams[1].Name {
		t.Fatal("expected two distinct teams with the same ID in the root", err)
	}

	captured := newWorkspaceCapture(t)
	run.st = rtOpenDatabase(t, config, st.admin)
	defer run.st.close()
	if log := captured.String(); !strings.Contains(log, key) || !strings.Contains(log, "duplicate team ID") {
		t.Error("startup did not log the workspace and duplicate team IDs")
	}
	if err := run.st.repo.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	run.st.repo.SetWorkspaceCoordinator(scaleTeamCreateCoordinator{mu: new(sync.Mutex)})
	if err := run.st.repo.RefreshWorkspaceCatalog(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := run.st.repo.LoadMissingWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	run.st.repo.SetWorkspaceCoordinator(nil)
	if err := run.st.repo.ReloadWorkspace(t.Context(), key); !errors.Is(err, store.ErrBoundedMetadataCoverage) || !strings.Contains(err.Error(), "duplicate team ID") {
		t.Fatalf("reload of repeated teams: %v", err)
	}
	for _, path := range []string{"/api/bootstrap", "/api/issue-records?limit=1"} {
		if status, body := run.do(key, "GET", path, nil); status != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("duplicate team ID")) {
			t.Errorf("%s: expected duplicate team ID response, got %d", path, status)
		}
		if status, _ := run.do(rtWorkspace, "GET", path, nil); status != http.StatusOK {
			t.Errorf("healthy workspace %s: %d", path, status)
		}
	}
	other := rtLogin(t, run.st.host.URL, "member@example.test", "test-password")
	denied := authRequest[apiErrorBody](t, other, "GET", run.st.host.URL+"/api/bootstrap", nil, key, http.StatusForbidden)
	if strings.Contains(denied.Error, "duplicate team ID") {
		t.Error("reported team details to a nonmember")
	}
	if !bytes.Equal(before, storedTeams()) {
		t.Fatal("stored teams changed during startup or reload")
	}
}
