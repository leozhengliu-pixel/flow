package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueUpdateAdmittedNoop(t *testing.T) {
	p := newIssueUpdatePeers(t)
	const id = "issue_noop"
	p.seed(t, "edit-team", [2]string{id})
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.rename", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == "edit-team" {
				data.Teams[i].Name = "Renamed"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db := rtSQL(t, p.config)
	defer db.Close()
	bind := "?"
	if p.config.Driver == "postgres" {
		bind = "$1"
	}
	if _, err := db.Exec("INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES("+bind+",'edit-team-label','removed','removed')", p.workspace); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{}`, `{"labelIds":[]}`} {
		w := p.patch(t, p.peer, p.admin, id, body, nil)
		var issue domain.Issue
		_, event := p.edited.Load(id)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.Team.Name != "Renamed" || len(issue.Labels) != 0 || event {
			t.Errorf("%s status=%d team=%q labels=%d event=%t", body, w.Code, issue.Team.Name, len(issue.Labels), event)
		}
	}
}

func TestIssueUpdateAdmittedRefusalOrder(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.issueOf(t, f.public)
	config := defaultAPIRateLimitConfig()
	config.Budgets[apiRateSession] = apiRateBudget{Requests: 2}
	f.service.apiRateLimiter = newAPIRateLimiter(config, nil)
	for i, want := range []int{400, 400, 429} {
		body := `{"title":"` + strings.Repeat("x", domain.IssueTitleMaxLength+1) + `"}`
		if i == 1 {
			body = `{"title":"New title"}`
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/issue-records/"+id, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", f.key)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		if i == 1 {
			r.Header.Set("X-Flow-Local-Mutation", "invalid")
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if i == 0 && !strings.Contains(w.Body.String(), "title must be") {
			t.Errorf("title check: %s", w.Body)
		}
		if i == 1 && !strings.Contains(w.Body.String(), "Invalid local mutation ID") {
			t.Errorf("local check: %s", w.Body)
		}
		if w.Code != want || w.Header().Get("X-RateLimit-Requests-Limit") != "2" || want == 429 && w.Header().Get("Retry-After") == "" {
			t.Errorf("request %d status=%d want=%d limit=%q", i, w.Code, want, w.Header().Get("X-RateLimit-Requests-Limit"))
		}
	}
}

func TestWriteAdmissionExpiredSession(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	client, user := f.join(t, "Editor", "member", f.public)
	token := sessionTokenOf(t, client, f.host.URL)
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	bind := "?"
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "postgres" {
		bind = "$1"
	}
	if _, err := db.Exec("UPDATE auth_sessions SET created_at='2000-01-01T00:00:00Z' WHERE user_id="+bind, user.ID); err != nil {
		t.Fatal(err)
	}
	read, err := f.repository.BeginIssueReadSnapshot(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx := context.WithValue(read.Context(), issueReadSnapshotKey{}, &issueReadAttempt{IssueReadSnapshot: read})
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/projects/project", nil)
	rule := &routeWriteRule{grant: func(*server, *http.Request, *writeAdmission) (bool, error) { return true, nil }}
	a := &writeAdmission{actor: user.ID, session: token, workspace: f.key, rule: rule}
	w := httptest.NewRecorder()
	if f.service.grantWrite(w, r, a, f.data) || w.Code != 401 || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=") {
		t.Fatalf("expired session status=%d", w.Code)
	}
}

func TestCommentRequestCancelAdmitted(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.issueOf(t, f.public)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := f.serve(afterAdmission(ctx, cancel), f.admin, "", http.MethodPost, "/api/issue-records/"+id+"/comments", `{"body":"Comment"}`)
	if ctx.Err() != context.Canceled || w.Code != 408 {
		t.Fatalf("cancel=%v status=%d", ctx.Err(), w.Code)
	}
}

func TestDocumentUploadUnknownWorkspace(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	f.key = "absent-" + f.key
	w := f.serve(t.Context(), f.admin, "", http.MethodPost, "/api/documents/doc/attachments", "")
	if w.Code != 404 || !strings.Contains(w.Body.String(), "workspace not found") {
		t.Fatalf("unknown workspace: %d %s", w.Code, w.Body)
	}
}

func TestRealtimeRetryChangedAccess(t *testing.T) {
	w := httptest.NewRecorder()
	if !writeRealtimeRetry(w, store.ErrResourceAccessChanged) || w.Body.String() != "retry: 2000\n\n" {
		t.Fatalf("retry %q", w.Body)
	}
}

func TestDocumentBodyHeadInline(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.document(t, map[string]any{"content": "Text", "teamIds": []string{f.public}})
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	inlineCollections(t, f, db, "duplicate", "documents")
	head, err := f.service.documentBodyHead(t.Context(), f.key, id, f.data.Viewer.ID, nil)
	if err != nil || head.collaboration == "" || !canEditDocument(head.role) {
		t.Fatalf("inline head=%+v err=%v", head, err)
	}
}

func TestProjectSummaryMalformedBodyAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	public, private := f.project(t, "Public", f.public), f.project(t, "Private", f.private)
	client, _ := f.join(t, "Editor", "member", f.public)
	for _, body := range []string{"{bad", `{"summary":123}`} {
		for id, want := range map[string]int{public: 400, private: 403, "missing": 403} {
			w := f.serve(t.Context(), client, "", http.MethodPatch, "/api/projects/"+id, body)
			if w.Code != want {
				t.Errorf("project %s body %q: status=%d want=%d", id, body, w.Code, want)
			}
		}
	}
}
