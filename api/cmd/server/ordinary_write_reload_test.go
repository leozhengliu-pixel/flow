package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A request reloads a copy its server marked as behind. Ordinary writes on a
// single server must install their own result, or every request after them
// would pay for a reload.
func TestOrdinaryWritesLeaveNoReload(t *testing.T) {
	repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	f.host.Close()
	service := &server{store: repo, uploadPath: t.TempDir()}
	host := httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(host.Close)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, host.URL+"/api/issue-records", map[string]any{"title": "Ordinary", "teamId": team}, workspace, http.StatusCreated)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, host.URL+"/api/projects", map[string]any{"name": "Ordinary", "teamIds": []string{team}}, workspace, http.StatusCreated)
	document := authRequest[domain.Document](t, f.admin, http.MethodPost, host.URL+"/api/documents", map[string]any{"title": "Ordinary"}, workspace, http.StatusCreated)
	if err := repo.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	writes := []struct {
		name, method, path string
		body               func(int) any
	}{
		{"issue create", http.MethodPost, "/api/issue-records", func(i int) any {
			return map[string]any{"title": fmt.Sprintf("Ordinary %d", i), "teamId": team}
		}},
		{"issue edit", http.MethodPatch, "/api/issue-records/" + issue.ID, func(i int) any { return map[string]any{"title": fmt.Sprintf("Edited %d", i)} }},
		{"comment", http.MethodPost, "/api/issues/" + issue.ID + "/comments", func(i int) any { return map[string]any{"body": fmt.Sprintf("Comment %d", i)} }},
		{"document create", http.MethodPost, "/api/documents", func(i int) any { return map[string]any{"title": fmt.Sprintf("Document %d", i)} }},
		{"document edit", http.MethodPatch, "/api/documents/" + document.ID, func(i int) any { return map[string]any{"title": fmt.Sprintf("Edited %d", i)} }},
		{"project create", http.MethodPost, "/api/projects", func(i int) any {
			return map[string]any{"name": fmt.Sprintf("Project %d", i), "teamIds": []string{team}}
		}},
		{"project edit", http.MethodPatch, "/api/projects/" + project.ID, func(i int) any { return map[string]any{"summary": fmt.Sprintf("Edited %d", i)} }},
	}
	reloads := workspaceReloadCount
	get := func() {
		if status := authRequestStatus(t, f.admin, http.MethodGet, host.URL+"/api/projects", nil, workspace); status != http.StatusOK {
			t.Errorf("read after a write: %d", status)
		}
	}
	for _, write := range writes {
		left, extra := 0, int64(0)
		for i := range 5 {
			status := authRequestStatus(t, f.admin, write.method, host.URL+write.path, write.body(i), workspace)
			if status/100 != 2 {
				t.Fatalf("%s: %d", write.name, status)
			}
			if repo.WorkspaceUnpublished(workspace) {
				left++
			}
			before := reloads()
			get()
			extra += reloads() - before
		}
		if left != 0 || extra != 0 {
			t.Errorf("%s: %d of 5 writes left the copy behind, and reads after them ran %d reloads", write.name, left, extra)
		}
	}
	before := reloads()
	var wg sync.WaitGroup
	var mu sync.Mutex
	left, refused := map[string]int{}, map[string]int{}
	for _, write := range writes {
		wg.Go(func() {
			for i := range 10 {
				status, retry := authRequestStatusAndRetryAfter(t, f.admin, write.method, host.URL+write.path, write.body(100+i), workspace)
				if status/100 != 2 && status != http.StatusConflict && !(status == http.StatusServiceUnavailable && retry != "") {
					t.Errorf("%s: status=%d retry=%q", write.name, status, retry)
				}
				mu.Lock()
				if status/100 != 2 {
					refused[fmt.Sprintf("%s %d", write.name, status)]++
				}
				if repo.WorkspaceUnpublished(workspace) {
					left[write.name]++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	get()
	if repo.WorkspaceUnpublished(workspace) {
		t.Error("a read left the copy without a committed write")
	}
	t.Logf("70 concurrent writes: %d reloads, copy seen behind after %v, refused %v", reloads()-before, left, refused)
}

// The browser's original request URI survives the rewrite to issue-records.
func TestOrdinaryCommentPolicyRetry(t *testing.T) {
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	workspace := f.data.Workspace.URLKey
	_, other := resourceAccessScaleJoin(t, f, "Other", workspace+"-other@example.test", "member", "scope-public")
	for _, moves := range []int{1, 2} {
		changes, checks := 0, 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			// SQLite follows a moved epoch with a read of its session part.
			if calledFrom(".checkCommentEpoch") && !calledFrom(".readSQLiteSessionPolicyEpoch") {
				checks++
			}
			if changes < moves && changes == checks && strings.Contains(q, "FROM workspace_memberships") && calledFrom(".mutateBoundedIssueDiscussion") {
				role := "admin"
				if moves == 2 && changes == 0 {
					role = "member"
				}
				if err := f.repository.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, role); err != nil {
					t.Fatal(err)
				}
				changes++
			}
		})
		path := "/api/issues/scope-issue/comments"
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+path, strings.NewReader(`{"body":"Ordinary"}`))
		r.RequestURI = path
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if changes != moves || checks < moves || moves == 1 && w.Code != http.StatusCreated || moves == 2 && (w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "") {
			t.Errorf("changes=%d want=%d epoch reads=%d status=%d retry=%q body=%s", changes, moves, checks, w.Code, w.Header().Get("Retry-After"), w.Body)
		}
	}
}
