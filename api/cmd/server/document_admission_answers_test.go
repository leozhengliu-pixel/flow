package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentAdmissionAnswers(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := authRequest[domain.Project](t, f.admin, "POST", f.host.URL+"/api/projects", map[string]any{"name": "Linked", "teamIds": []string{f.public}}, f.key, 201)
	if project.SlugID == "" || project.SlugID == project.ID {
		t.Fatal("missing project slug")
	}
	id := f.document(t, map[string]any{"projectIds": []string{project.ID}})
	path := "/api/documents/" + id
	before := f.storedDocument(t, id)
	body := fmt.Sprintf(`{"projectIds":[%q],"title":"Different"}`, project.SlugID)
	for method, url := range map[string]string{"POST": "/api/documents", "PATCH": path} {
		if w := f.serve(t.Context(), f.admin, "", method, url, body); w.Code != 400 {
			t.Errorf("project slug %s: %d %s", method, w.Code, w.Body)
		}
	}
	if after := f.storedDocument(t, id); after.Version != before.Version || after.Title != before.Title {
		t.Error("changed document with project slug")
	}
	client, user := f.join(t, "Reader", "member", f.public)
	s := f.peers.servers[0]
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 2}
	previous := s.apiRateLimits()
	s.apiRateLimiter = newAPIRateLimiter(limits, nil)
	defer func() { s.apiRateLimiter = previous }()
	for _, role := range []string{"viewer", "commenter"} {
		authRequest[[]domain.DocumentPermission](t, f.admin, "PUT", f.host.URL+path+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": role}}}, f.key, 200)
		w := f.serve(t.Context(), client, "", "PATCH", path, `{"title":"Rejected"}`)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "permission to perform this action") {
			t.Errorf("%s: %d %s", role, w.Code, w.Body)
		}
	}
	if w := f.serve(t.Context(), client, "", "PATCH", path, `{"title":"Rejected"}`); w.Code != 429 {
		t.Errorf("reader budget: %d", w.Code)
	}
}

func TestDocumentAdmissionExpiredSession(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	token := sessionTokenOf(t, f.admin, f.host.URL)
	if err := s.store.BackdateSessionForTesting(t.Context(), token, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	data := f.data
	data.WorkspaceSettings.SessionDurationDays = 1
	w := httptest.NewRecorder()
	r := withDocumentRequestBody(s, w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+"/api/documents", strings.NewReader(`{}`)))
	read, err := s.store.BeginIssueReadSnapshot(r.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	r = r.WithContext(context.WithValue(read.Context(), issueReadSnapshotKey{}, &issueReadAttempt{IssueReadSnapshot: read}))
	admitted := &writeAdmission{workspace: f.key, actor: data.Viewer.ID, session: token, target: "create", rule: routeWriteModes["POST /api/documents"]}
	if s.grantWrite(w, r, admitted, data) || w.Code != 401 {
		t.Fatalf("expired at admission: %d %s", w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge < 0 {
			return
		}
	}
	t.Error("session cookie not cleared")
}
