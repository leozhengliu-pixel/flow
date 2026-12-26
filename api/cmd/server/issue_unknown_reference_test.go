package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueUnknownReferences(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	// Exercise the creation callback after admission, including a replay
	// whose original targets no longer appear in the directory.
	create := func(input map[string]string, key string, status, targets int) domain.Issue {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		ctx := store.WithIssueRecordMutations(store.ContextWithActor(t.Context(), f.data.Viewer))
		ctx = store.WithIssueCreationKey(ctx, key)
		locks := 0
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			// Count requested targets only. The creation writer now locks
			// the state by (field, record_key), including implicit defaults.
			if state := input["stateId"]; state != "" && strings.HasPrefix(q, "SELECT field,record_key FROM workspace_metadata_records") &&
				strings.HasSuffix(q, " FOR SHARE NOWAIT") && len(args) == 3 && args[1] == "states" && args[2] == state {
				locks++
			}
			if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.Contains(q, "record_key IN (?) ORDER BY") {
				locks++
			}
		})
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/issue-records", bytes.NewReader(raw))
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		r, closeReads := beginRequestResourceReads(r)
		defer closeReads()
		w := httptest.NewRecorder()
		f.service.createIssue(w, r)
		if config.Driver == "sqlite" {
			targets = 0
		}
		if w.Code != status || locks != targets || repo.WorkspaceNeedsRefresh(ws) {
			t.Fatalf("status=%d locks=%d refresh=%t, want %d/%d/false", w.Code, locks, repo.WorkspaceNeedsRefresh(ws), status, targets)
		}
		var issue domain.Issue
		if status == 201 {
			if err := json.Unmarshal(w.Body.Bytes(), &issue); err != nil {
				t.Fatal(err)
			}
		}
		return issue
	}
	t.Run("unknown", func(t *testing.T) {
		create(map[string]string{"teamId": team, "title": "Unknown targets", "cycleId": "unknown-cycle", "projectId": "unknown-project", "stateId": "unknown-state"}, "", 400, 3)
	})
	t.Run("replay", func(t *testing.T) {
		project := authRequest[domain.Project](t, f.admin, "POST", f.host.URL+"/api/projects", map[string]any{"name": "Replay project", "teamIds": []string{team}}, ws, 201)
		input := map[string]string{"title": "Replay", "teamId": team, "projectId": project.ID}
		const key = "issue_replayed"
		first := create(input, key, 201, 1)
		authRequest[any](t, f.admin, "DELETE", f.host.URL+"/api/projects/"+project.ID, nil, ws, 204)
		replay := create(input, key, 201, 1)
		if first.ID != key || first.Project == nil || first.Project.ID != project.ID || replay.ID != first.ID || replay.Number != first.Number || replay.Title != first.Title || !replay.CreatedAt.Equal(first.CreatedAt) {
			t.Fatal("creation key did not return the original issue")
		}
	})
}

func TestIssueCreationReplayAfterStateDeletion(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	base := f.host.URL + "/api/teams/" + team + "/states"
	state := func(name string) string {
		return authRequest[domain.WorkflowState](t, f.admin, "POST", base, map[string]string{"name": name, "type": "started"}, ws, 201).ID
	}
	first, replacement := state("Original"), state("Replacement")
	raw, err := json.Marshal(map[string]string{"teamId": team, "title": "Replay", "stateId": first})
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	create := func(key string, status int) domain.Issue {
		t.Helper()
		ctx := store.WithIssueCreationKey(t.Context(), key)
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/issue-records", bytes.NewReader(raw))
		for _, cookie := range f.admin.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("creation status=%d want %d: %s", w.Code, status, w.Body)
		}
		var issue domain.Issue
		if status == 201 {
			if err := json.Unmarshal(w.Body.Bytes(), &issue); err != nil {
				t.Fatal(err)
			}
		}
		return issue
	}
	const key = "issue_state_replay"
	original := create(key, 201)
	authRequest[any](t, f.admin, "DELETE", base+"/"+first, map[string]string{"replacementStateId": replacement}, ws, 204)
	create("issue_new_key", 400)
	replay := create(key, 201)
	if original.ID != key || replay.ID != original.ID || replay.Number != original.Number || replay.State.ID != replacement {
		t.Fatal("expected the original issue in its replacement state")
	}
}
