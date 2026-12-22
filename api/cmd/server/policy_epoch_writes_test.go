package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Every admitted write checks the policy epoch under a shared lock and starts
// again when it moved. An ordinary edit must therefore neither move it nor
// hold it exclusively. A change of access always moves it.
func TestWritesMovePolicyEpochOnlyForAccess(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "" {
		// The probe opens the same file next to the servers.
		t.Setenv("FLOW_TEST_DATABASE_DRIVER", "sqlite")
		t.Setenv("FLOW_TEST_DATABASE_URL", filepath.Join(t.TempDir(), "epoch.db"))
	}
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	workspace, workspaceID, team, base := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Teams[0].ID, peers.first.URL
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	reader := (&scaleDatabase{config: config}).sqlDB(t)
	t.Cleanup(func() { _ = reader.Close() })
	// Joining writes the member's directory record.
	member, user := resourceAccessScaleJoin(t, f, "Editor", idgen.New("epoch-editor-")+"@example.test", "member", team)
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, base+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, base+"/api/issue-records", map[string]any{"title": "Issue", "teamId": team}, workspace, http.StatusCreated)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, base+"/api/projects", map[string]any{"name": "Project", "teamIds": []string{team}}, workspace, http.StatusCreated)
	document := authRequest[domain.Document](t, f.admin, http.MethodPost, base+"/api/documents", map[string]any{"title": "Document", "content": "Text", "teamIds": []string{team}}, workspace, http.StatusCreated)
	issuePath, documentPath := "/api/issue-records/"+issue.ID, "/api/documents/"+document.ID

	epoch := func() string {
		t.Helper()
		value, err := peers.stores[0].AuthzEpoch(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	send := func(name, host string, client *http.Client, method, path string, input any) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequestWithContext(t.Context(), method, host+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode/100 != 2 {
			body, _ := io.ReadAll(io.LimitReader(response.Body, 300))
			t.Fatalf("%s: %d %s", name, response.StatusCode, body)
		}
	}

	for _, w := range []struct{ name, method, path, field string }{
		{"project summary", http.MethodPatch, "/api/projects/" + project.ID, "summary"},
		{"document title", http.MethodPatch, documentPath, "title"},
		{"document text", http.MethodPatch, documentPath, "content"},
		{"issue title", http.MethodPatch, issuePath, "title"},
		{"comment", http.MethodPost, issuePath + "/comments", "body"},
	} {
		before := epoch()
		held := watchExclusivePolicyEpoch(t, reader, config.Driver, workspaceID)
		for i := range 4 {
			send(w.name, []string{peers.first.URL, peers.second.URL}[i%2], member, w.method, w.path, map[string]any{w.field: fmt.Sprintf("Value %d", i)})
		}
		if hold := held(); hold != 0 {
			t.Errorf("%s held the policy epoch exclusively for %s", w.name, hold)
		}
		if after := epoch(); after != before {
			t.Errorf("%s moved the policy epoch: %s -> %s", w.name, before, after)
		}
	}

	grants := []domain.DocumentPermission{{SubjectType: "user", SubjectID: f.data.Viewer.ID, Role: "owner"}, {SubjectType: "team", SubjectID: team, Role: "viewer"}}
	membership := "/api/workspaces/" + workspace + "/teams/" + second.ID + "/members/" + user.ID
	other := authClient(t)
	for _, w := range []struct {
		name, method, path string
		client             *http.Client
		input              any
	}{
		{"team grant", http.MethodPut, membership, f.admin, map[string]bool{"member": true}},
		{"team revocation", http.MethodPut, membership, f.admin, map[string]bool{"member": false}},
		{"document grants", http.MethodPut, documentPath + "/permissions", f.admin, map[string]any{"permissions": grants}},
		{"issue team move", http.MethodPatch, issuePath, f.admin, map[string]any{"teamId": second.ID}},
		{"login", http.MethodPost, "/api/auth/login", other, map[string]string{"email": user.Email, "password": "p03-fixture-password"}},
		{"logout", http.MethodPost, "/api/auth/logout", other, nil},
	} {
		before := epoch()
		send(w.name, base, w.client, w.method, w.path, w.input)
		if epoch() == before {
			t.Errorf("%s left the policy epoch at %s", w.name, before)
		}
	}
}

// watchExclusivePolicyEpoch tries the epoch row's shared lock without waiting
// until the returned function is called, and reports how long another
// transaction held the row exclusively. It can miss a hold shorter than one
// attempt. SQLite has no row locks.
func watchExclusivePolicyEpoch(t *testing.T, db *sql.DB, driver, workspaceID string) func() time.Duration {
	t.Helper()
	if driver == "sqlite" {
		return func() time.Duration { return 0 }
	}
	query := `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE NOWAIT`
	if driver != "mysql" {
		query = strings.Replace(query, "?", "$1", 1)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	var held time.Duration
	go func() {
		defer close(done)
		var since time.Time
		for {
			var epoch int64
			err := db.QueryRowContext(t.Context(), query, workspaceID).Scan(&epoch)
			if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lock") {
				t.Errorf("epoch probe: %v", err)
				return
			}
			if err != nil && since.IsZero() {
				since = time.Now()
			} else if err == nil && !since.IsZero() {
				held += time.Since(since)
				since = time.Time{}
			}
			select {
			case <-stop:
				if !since.IsZero() {
					held += time.Since(since)
				}
				return
			case <-time.After(500 * time.Microsecond):
			}
		}
	}()
	return func() time.Duration {
		close(stop)
		<-done
		return held
	}
}
