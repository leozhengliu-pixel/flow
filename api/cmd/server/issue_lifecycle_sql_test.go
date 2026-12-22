package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestIssueLifecycleSQLHTTPDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	key := scaleKey(t, f, []string{"read", "write"}, []string{"scope-public"})
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("issue-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	var refreshes, locks atomic.Int64
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			refreshes.Add(1)
			return errors.New("unexpected workspace refresh")
		},
	}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	reader.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
		locks.Add(1)
		return errors.New("unexpected workspace lock")
	}))
	defer reader.SetWorkspaceCoordinator(nil)
	const project = "scope-allowed-project"
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": "Current SQL project"}, ws, http.StatusOK)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token string, input any, status int, result any) {
		t.Helper()
		var body bytes.Buffer
		if input != nil {
			if err := json.NewEncoder(&body).Encode(input); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequestWithContext(t.Context(), method, f.host.URL+"/api/"+path, &body)
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		} else {
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status || refreshes.Load() != 0 || locks.Load() != 0 {
			t.Fatalf("%s %s status=%d refreshes=%d locks=%d", method, path, w.Code, refreshes.Load(), locks.Load())
		}
		if result != nil && json.Unmarshal(w.Body.Bytes(), result) != nil {
			t.Fatal("invalid response", method, path)
		}
		state, err := reader.WorkspacePeerState(t.Context(), ws)
		if err != nil || state.Current {
			t.Fatalf("request did not leave the installation behind: %v", err)
		}
	}
	var first, second domain.Issue
	request("POST", "issue-records", "", map[string]string{"title": "First", "teamId": "scope-public", "projectId": project}, 201, &first)
	request("POST", "issue-records", key, map[string]string{"title": "Second", "teamId": "scope-public"}, 201, &second)
	if first.Project == nil || first.Project.Name != "Current SQL project" || first.Number >= second.Number {
		t.Fatal("stale creation receipt or duplicate issue number")
	}
	var child domain.Issue
	request("POST", "issue-records", "", map[string]string{"title": "Child", "teamId": "scope-public", "parentId": first.ID}, 201, &child)
	if child.ParentID == nil || *child.ParentID != first.ID || child.Number <= second.Number {
		t.Fatal("creation lost its parent or allocated a stale number")
	}
	request("POST", "issue-records", key, map[string]string{"title": "Forbidden", "teamId": "scope-private"}, 403, nil)
	for _, archived := range []bool{true, false} {
		var result []domain.Issue
		request("POST", "issue-records/batch", "", domain.BatchIssueUpdateInput{
			IssueIDs: []string{first.ID, second.ID}, Update: domain.IssueUpdateInput{Archived: &archived},
		}, 200, &result)
		if len(result) != 2 || (result[0].ArchivedAt != nil) != archived || (result[1].ArchivedAt != nil) != archived {
			t.Fatal("wrong batch archive state")
		}
	}
	var link domain.IssueRelation
	relations := "issue-records/" + first.ID + "/relations"
	request("POST", relations, "", domain.RelationCreateInput{Type: "blocks", RelatedIssueID: second.ID}, 201, &link)
	request("DELETE", relations+"/"+link.ID, "", nil, 204, nil)
	request("PUT", "subscriptions/issue/"+second.ID, "", nil, 200, nil)
	request("DELETE", "subscriptions/issue/"+second.ID, "", nil, 204, nil)
	request("DELETE", "issue-records/"+second.ID, "", nil, 204, nil)
	snapshot, err := reader.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	read, err := reader.IssueLifecycleAccess(snapshot.Context(), f.data.Viewer.ID, nil, store.IssueRecordQuery{Workspace: ws}, store.IssueLifecycleTargets{Trash: true})
	if err != nil {
		t.Fatal(err)
	}
	var trashID string
	for _, entry := range read.Data.Trash {
		if entry.ResourceID == second.ID {
			trashID = entry.ID
		}
	}
	read.Close()
	snapshot.Close()
	if trashID == "" {
		t.Fatal("missing trash entry")
	}
	var restored domain.Issue
	request("POST", "trash/"+trashID+"/restore", "", nil, 200, &restored)
	if restored.ID != second.ID || restored.Number != second.Number {
		t.Fatal("restore changed issue identity")
	}
}
