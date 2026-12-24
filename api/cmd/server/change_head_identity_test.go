package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"flow/api/internal/store"
)

func TestIssueCheckpointFollowsWorkspaceRename(t *testing.T) {
	db := newScaleDatabase(t)
	service := &server{store: db.repo}
	request := httptest.NewRequest(http.MethodGet, "/api/sync/manifest", nil)
	request.Header.Set("X-Workspace-Key", db.key)
	var access store.EventAccess
	access.WorkspaceID = db.workspaceID
	data := db.bootstrap(t)
	workspace := data.Workspace
	workspace.URLKey = db.key + "-renamed"
	ctx, scope := store.WithColdScope(t.Context(), "PATCH /api/workspaces/{workspaceKey}")
	defer scope.Close()
	if _, err := db.repo.UpdateWorkspace(ctx, db.key, workspace); err != nil {
		t.Fatal(err)
	}
	db.workspaces[0] = workspace.URLKey
	head := issueGoldenHead(t, db.repo, workspace.URLKey)
	if head == 0 {
		t.Fatal("no events after rename")
	}
	check := func(stage string) {
		t.Helper()
		if got, err := db.repo.RealtimeSubscriptionHead(t.Context(), db.workspaceID); err != nil || got != head {
			t.Errorf("subscription head %d, want %d after %s: %v", got, head, stage, err)
		}
		checkpoint, err := service.localStoreIssueCheckpoint(request, access)
		if err != nil || checkpoint.EventCursor != strconv.FormatInt(head, 10) {
			t.Errorf("cursor %q, want %d after %s: %v", checkpoint.EventCursor, head, stage, err)
		}
	}
	check("rename")
	_, err := db.repo.CreateWorkspace(store.ContextWithActor(t.Context(), data.Viewer), "Replacement", db.key, "us")
	if err != nil {
		t.Fatal(err)
	}
	db.workspaces = append(db.workspaces, db.key)
	if issueGoldenHead(t, db.repo, db.key) == head {
		t.Fatal("replacement should have a distinct event head")
	}
	check("key reuse")
}
