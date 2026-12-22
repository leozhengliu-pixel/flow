package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func lifecyclePeer(t *testing.T, config store.DatabaseConfig) (*server, http.Handler) {
	t.Helper()
	redis := miniredis.RunT(t)
	c, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("lifecycle"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: c, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	return peer, handler
}

func lifecycleHTTP(t *testing.T, f scalePlatformFixture, handler http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, f.host.URL+"/api/"+path, bytes.NewBufferString(body))
	req.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	req.Header.Set("X-Request-ID", "lifecycle-compatibility")
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	} else {
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// Keep response differences visible in the test log even for the full
// matrix of denied requests.
func lifecycleCompatibilitySetup(t *testing.T) {
	t.Helper()
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
}

func TestIssueLifecycleSQLLargeFamily(t *testing.T) {
	lifecycleCompatibilitySetup(t)
	// The unregistered server exercises the original bounded batch and
	// scoped restore dispatch. Both fixtures return the same issue body.
	run := func(registered bool) [2]string {
		config := platformDatabaseFixtureScaleDatabaseConfig(t)
		f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
		team := domain.Team{ID: "scope-public", Key: "SCP", Name: "Public"}
		state := domain.WorkflowState{ID: "scope-state", Name: "Todo", Type: "unstarted"}
		issue := domain.Issue{ID: "large-root", Team: team, State: state, Title: "Restore", Number: 9000, Identifier: "SCP-9000", Version: 1}
		raw, err := json.Marshal(deletedIssuePayload{Issue: issue})
		if err != nil {
			t.Fatal(err)
		}
		links := &domain.TrashLinks{}
		for i := range 20001 {
			links.ChildIssueIDs = append(links.ChildIssueIDs, fmt.Sprintf("c%x", i))
		}
		err = f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.family", "", nil, func(data *domain.Bootstrap) error {
			data.Trash = append(data.Trash, domain.TrashEntry{ID: "large-trash", ResourceType: "issue", ResourceID: issue.ID, Payload: raw, Links: links, DeletedBy: data.Viewer})
			// The family query stops at 1001 children regardless of how
			// many more exist. This reaches that limit with real rows.
			parent := "scope-child"
			for i := range 1001 {
				id := fmt.Sprintf("batch-child-%d", i)
				data.Issues = append(data.Issues, domain.Issue{ID: id, Team: team, State: state, ParentID: &parent,
					Identifier: fmt.Sprintf("SCP-%d", 100+i), Number: 100 + i, Version: 1, Title: id})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		handler := f.host.Config.Handler
		if registered {
			_, handler = lifecyclePeer(t, config)
		}
		var responses [2]string
		for i, request := range []struct{ path, body string }{
			{"issue-records/batch", `{"issueIds":["scope-child"],"update":{"stateId":"scope-state"}}`},
			{"trash/large-trash/restore", ""},
		} {
			w := lifecycleHTTP(t, f, handler, "POST", request.path, request.body, "")
			if i == 0 {
				// The HTTP error envelope redacts the internal ErrIssueQuery.
				var failure apiErrorBody
				if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Error != internalErrorMessage {
					t.Errorf("unexpected batch family response: %d %.180s", w.Code, w.Body.String())
				}
			} else {
				var restored domain.Issue
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &restored) != nil || restored.ID != issue.ID {
					t.Errorf("restore did not return the issue: %d %.180s", w.Code, w.Body.String())
				}
			}
			responses[i] = fmt.Sprintf("%d %s", w.Code, w.Body.String())
		}
		return responses
	}
	want, got := run(false), run(true)
	for i := range want {
		if want[i] != got[i] {
			t.Errorf("request %d: registered %.180s, legacy %.180s", i, got[i], want[i])
		}
	}
}

func TestIssueLifecycleSQLTargets(t *testing.T) {
	lifecycleCompatibilitySetup(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	foreign := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	err := foreign.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), foreign.data.Workspace.URLKey, "test.targets", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0]
		data.Issues = append(data.Issues, domain.Issue{ID: "foreign", Team: team, Number: 1, Identifier: team.Key + "-1", Title: "Foreign"})
		data.Projects = append(data.Projects, domain.Project{ID: "foreign", Name: "Foreign", TeamIDs: []string{team.ID}})
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "foreign", TeamID: team.ID})
		data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: "foreign", TeamID: team.ID})
		data.Trash = append(data.Trash, domain.TrashEntry{ID: "foreign", ResourceType: "issue", ResourceID: "foreign-deleted", DeletedBy: data.Viewer})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	key := scaleKey(t, f, []string{"read", "write"}, []string{"scope-public"})
	_, handler := lifecyclePeer(t, config)
	compare := func(method, path, body string) {
		t.Helper()
		want := lifecycleHTTP(t, f, f.host.Config.Handler, method, path, body, key)
		got := lifecycleHTTP(t, f, handler, method, path, body, key)
		if want.Code < 400 || want.Code >= 500 || want.Code != got.Code || want.Body.String() != got.Body.String() {
			t.Errorf("%s %s %s: registered %d %.180s, legacy %d %.180s", method, path, body, got.Code, got.Body.String(), want.Code, want.Body.String())
		}
	}
	for _, id := range []string{"missing", "foreign", "scope-hidden-issue"} {
		project, cycle, assignee := id, id, id
		if id == "scope-hidden-issue" {
			project, cycle = "scope-hidden-project", "scope-hidden-cycle"
		} else if id == "foreign" {
			assignee = foreign.data.Viewer.ID
		}
		for _, target := range []struct{ field, value string }{
			{"parentId", id}, {"projectId", project}, {"cycleId", cycle}, {"assigneeId", assignee}, {"templateId", id},
		} {
			field := fmt.Sprintf(`"%s":"%s"`, target.field, target.value)
			compare("POST", "issue-records", `{"title":"Target","teamId":"scope-public",`+field+`}`)
			if target.field != "templateId" {
				compare("POST", "issue-records/batch", `{"issueIds":["scope-child"],"update":{`+field+`}}`)
			}
		}
		compare("POST", "issue-records/batch", `{"issueIds":["`+id+`"],"update":{"title":"Target"}}`)
		compare("POST", "issue-records/"+id+"/relations", `{"type":"blocks","relatedIssueId":"scope-child"}`)
		compare("POST", "issue-records/scope-child/relations", `{"type":"blocks","relatedIssueId":"`+id+`"}`)
		compare("DELETE", "issue-records/"+id+"/relations/link", "")
		compare("DELETE", "issue-records/scope-child/relations/"+id, "")
		compare("DELETE", "issue-records/"+id, "")
		compare("PUT", "subscriptions/issue/"+id, `{"events":["issue.updated"]}`)
		compare("DELETE", "subscriptions/issue/"+id, "")
		compare("POST", "trash/"+id+"/restore", "")
	}
}

func TestIssueLifecycleSQLDeleteRecheck(t *testing.T) {
	lifecycleCompatibilitySetup(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws := f.data.Workspace.URLKey
	for _, tc := range []struct {
		id     string
		status int
	}{{"scope-child", http.StatusServiceUnavailable}, {"missing", http.StatusForbidden}} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, f.host.URL+"/api/issue-records/"+tc.id, nil)
		r.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		user := f.data.Viewer
		ctx := context.WithValue(r.Context(), authUserContextKey{}, user)
		ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{sessionToken: cookie.Value, userID: user.ID})
		// The prior request decision must not substitute for the new policy.
		ctx = context.WithValue(ctx, issueRequestAccessKey{}, issueRequestAccess{workspace: ws, userID: user.ID, err: store.ErrAuthForbidden})
		w := httptest.NewRecorder()
		f.service.recheckIssueDelete(w, r.WithContext(ctx), ws)
		if w.Code != tc.status || tc.status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s status=%d retry-after=%q", tc.id, w.Code, w.Header().Get("Retry-After"))
		}
	}
	w := lifecycleHTTP(t, f, f.host.Config.Handler, "GET", "issue-records/scope-child", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("recheck changed the issue: %d", w.Code)
	}
}
