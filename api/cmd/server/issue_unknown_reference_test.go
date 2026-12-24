package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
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
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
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
