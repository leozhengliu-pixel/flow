package main

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// A journaled write reads the policy epoch just before COMMIT, with a time limit
// of its own. When a busy database exceeds it, the write is rolled back and the
// client is told to retry. A client that left is not told that.
func TestCommitPolicyReadStalled(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	send := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w
	}
	for _, test := range []struct {
		name, method, path, body string
		status                   int
	}{
		{"comment", http.MethodPost, "/api/issue-records/scope-issue/comments", `{"body":"Stalled"}`, http.StatusCreated},
		{"label", http.MethodDelete, "/api/labels/scope-label", "", http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "comment" && config.Driver == "sqlite" {
				t.Skip("SQLite journals a small write in one statement, without this read")
			}
			// interrupt runs at the epoch read that follows the event insert.
			try := func(ctx context.Context, interrupt func()) *httptest.ResponseRecorder {
				inserted, stalled := false, false
				w := send(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, _ []any) {
					if strings.Contains(q, "INSERT INTO domain_events(") {
						inserted = true
					} else if inserted && !stalled && strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
						stalled = true
						interrupt()
					}
				}), test.method, test.path, test.body)
				if !stalled {
					t.Fatalf("the commit did not read the epoch: status=%d body=%s", w.Code, w.Body)
				}
				return w
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if w := try(ctx, cancel); w.Code < 400 || w.Code == http.StatusServiceUnavailable {
				t.Fatalf("canceled: status=%d body=%s", w.Code, w.Body)
			}
			// The limit is two seconds.
			w := try(t.Context(), func() { time.Sleep(2100 * time.Millisecond) })
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Fatalf("stalled: status=%d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body)
			}
			if w := send(t.Context(), test.method, test.path, test.body); w.Code != test.status {
				t.Fatalf("retry: status=%d want=%d body=%s", w.Code, test.status, w.Body)
			}
			if test.name == "comment" {
				stored := authRequest[struct {
					Comments map[string][]domain.Comment `json:"comments"`
				}](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.data.Workspace.URLKey, http.StatusOK).Comments["scope-issue"]
				if len(stored) != 1 {
					t.Fatalf("%d comments are stored, want 1", len(stored))
				}
			}
		})
	}
}

// The team is already committed when the creator's membership is written.
func TestCommitPolicyReadAfterTeamCreation(t *testing.T) {
	if httpAllocationDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("the single-statement journal has no separate membership epoch read")
	}
	db := newScaleDatabase(t)
	handler := db.handler(t, true)
	inserted, stalled := false, false
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "INSERT INTO team_memberships(") {
			inserted = true
		} else if inserted && !stalled && strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
			stalled = true
			time.Sleep(2100 * time.Millisecond)
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workspaces/"+db.key+"/teams", strings.NewReader(`{"name":"Commit check","key":"CMT"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if !stalled || w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
		t.Fatalf("membership stalled=%v status=%d retry=%q body=%s", stalled, w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	data, ok := db.repo.WorkspaceMetadata(db.key)
	if !ok || !domain.TeamKeyTaken(&data, "CMT", "") {
		t.Fatal("the first transaction did not store the team")
	}
}

// After COMMIT was sent, an expired limit does not say whether the write is
// stored. The client must not be told that it was not.
func TestAmbiguousDeadlineIsNotRetryable(t *testing.T) {
	w := httptest.NewRecorder()
	respondMutation(w, context.DeadlineExceeded, http.StatusCreated, nil)
	if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
		t.Fatalf("status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
}

// Each writer reads the policy epoch inside its transaction, with a time limit
// of its own. When a busy database exceeds it, the transaction is rolled back,
// the server does not run it again, and the client is told to retry. The retry
// stores one record.
func TestWritePolicyReadStalled(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	workspace := f.data.Workspace.URLKey
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: idgen.New("policy-read"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	// Discussion writes use the database alone only with several servers.
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	peers := newTestHandler(t, peer)
	send := func(ctx context.Context, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", workspace)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	stored := func(name string) (count int) {
		// Only this server also loads what the other one wrote.
		var data domain.Bootstrap
		if w := send(t.Context(), peers, http.MethodGet, "/api/bootstrap", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatalf("bootstrap: status=%d", w.Code)
		}
		for _, issue := range data.Issues {
			if issue.Title == name {
				count++
			}
		}
		for _, project := range data.Projects {
			if project.Name == name {
				count++
			}
		}
		for _, view := range data.SavedViews {
			if view.Name == name {
				count++
			}
		}
		for _, comment := range data.Comments["scope-issue"] {
			if comment.Body == name {
				count++
			}
		}
		return count
	}
	const comments, issues, projects = "/api/issue-records/scope-issue/comments", "/api/issue-records", "/api/projects"
	for _, test := range []struct {
		// The method is POST without one. For DELETE, body first creates the
		// issue.
		name, reader, method, path, body string
		peer, sqlite                     bool
	}{
		{name: "installed comment", reader: ".checkCommentEpoch", path: comments, body: `{"body":"installed comment"}`},
		{name: "create issue", reader: ".issueCreateSession.lock", path: issues, body: `{"title":"create issue","teamId":"scope-public"}`},
		{name: "delete issue", reader: ".issueDeleteSession.verifySession", method: http.MethodDelete, path: issues, body: `{"title":"delete issue","teamId":"scope-public"}`},
		{name: "delete sub-issue", reader: ".issueDeleteSession.lockDelete", method: http.MethodDelete, path: issues, body: `{"title":"delete sub-issue","teamId":"scope-public","parentId":"scope-child"}`},
		{name: "edit issue", reader: ".validateIssuePointWrite", method: http.MethodPatch, path: issues + "/scope-child", body: `{"title":"edit issue"}`},
		{name: "create view", reader: ".(*savedViewWrite).validateAccess", path: "/api/views", body: `{"name":"create view","resource":"issues","scope":"workspace"}`},
		{name: "create project", reader: ".CreateProjectRecord", path: projects, body: `{"name":"create project","teamIds":["scope-public"],"leadId":"` + f.data.Viewer.ID + `"}`, sqlite: true},
		// The first server does not load what the second one writes.
		{name: "comment", reader: ".tryDiscussionWrite", path: comments, body: `{"body":"comment"}`, peer: true},
		{name: "admission", reader: ".lockWriteAuthority", path: comments, body: `{"body":"admission"}`, peer: true, sqlite: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.sqlite && config.Driver != "sqlite" {
				t.Skip("only SQLite reads the epoch here without a row lock")
			}
			handler := f.host.Config.Handler
			if test.peer {
				handler = peers
			}
			method, path, body, before, after := cmp.Or(test.method, http.MethodPost), test.path, test.body, 0, 1
			if method == http.MethodDelete {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+test.path, json.RawMessage(body), workspace, http.StatusCreated)
				path, body, before, after = test.path+"/"+issue.ID, "", 1, 0
			}
			reads := 0
			w := send(store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, _ []any) {
				if strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") && calledFrom(test.reader) {
					if reads++; reads == 1 {
						time.Sleep(2100 * time.Millisecond) // The limit is two seconds.
					}
				}
			}), handler, method, path, body)
			if reads != 1 || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Errorf("reads=%d status=%d retry=%q body=%s", reads, w.Code, w.Header().Get("Retry-After"), w.Body)
			}
			if count := stored(test.name); count != before {
				t.Fatalf("%d records after the refusal, want %d", count, before)
			}
			if w := send(t.Context(), handler, method, path, body); w.Code >= 300 {
				t.Fatalf("retry: status=%d body=%s", w.Code, w.Body)
			}
			if count := stored(test.name); count != after {
				t.Fatalf("%d records after the retry, want %d", count, after)
			}
		})
	}
}

// calledFrom reports that a store function whose name ends in function, or a
// closure of it, is running.
func calledFrom(function string) bool {
	var callers [64]uintptr
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers[:])])
	for {
		frame, more := frames.Next()
		if strings.HasPrefix(frame.Function, "flow/api/internal/store.") && strings.Contains(frame.Function+".", function+".") {
			return true
		}
		if !more {
			return false
		}
	}
}
