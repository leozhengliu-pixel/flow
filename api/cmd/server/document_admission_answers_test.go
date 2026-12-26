package main

import (
	"context"
	"encoding/json"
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
	stale := fmt.Sprintf(`{"expectedVersion":%d,"projectIds":[%q]}`, before.Version+1, project.SlugID)
	if w := f.serve(t.Context(), f.admin, "", "PATCH", path, stale); w.Code != 409 || !strings.Contains(w.Body.String(), "VERSION_CONFLICT") || !strings.Contains(w.Body.String(), id) {
		t.Errorf("stale edit with project slug: %d %s", w.Code, w.Body)
	}
	outside, admin := f.join(t, "Admin outside", "admin", f.public)
	private := "/api/documents/" + f.document(t, map[string]any{"title": "Private", "teamIds": []string{f.private}})
	for _, role := range []string{"viewer", "commenter"} {
		authRequest[[]domain.DocumentPermission](t, f.admin, "PUT", f.host.URL+private+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": admin.ID, "role": role}}}, f.key, 200)
		if w := f.serve(t.Context(), outside, "", "PATCH", private, body); w.Code != 403 {
			t.Errorf("admin with %s grant and project slug: %d %s", role, w.Code, w.Body)
		}
	}
	if after := f.storedDocument(t, id); after.Version != before.Version || after.Title != before.Title {
		t.Error("changed document with project slug")
	}
	client, user := f.join(t, "Reader", "member", f.public)
	s := f.peers.servers[0]
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 4}
	previous := s.apiRateLimits()
	s.apiRateLimiter = newAPIRateLimiter(limits, nil)
	defer func() { s.apiRateLimiter = previous }()
	for _, role := range []string{"viewer", "commenter"} {
		authRequest[[]domain.DocumentPermission](t, f.admin, "PUT", f.host.URL+path+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": role}}}, f.key, 200)
		for _, edit := range []string{`{"title":"Rejected"}`, body} {
			w := f.serve(t.Context(), client, "", "PATCH", path, edit)
			if w.Code != 403 || !strings.Contains(w.Body.String(), "permission to perform this action") {
				t.Errorf("%s %s: %d %s", role, edit, w.Code, w.Body)
			}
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

func TestDocumentEditAnswerGolden(t *testing.T) {
	checkDocumentEditAnswers(t, "")
}

func TestDocumentInlineEditAnswers(t *testing.T) {
	for _, field := range []string{"documents", "projects"} {
		t.Run(field, func(t *testing.T) { checkDocumentEditAnswers(t, field) })
	}
}

func checkDocumentEditAnswers(t *testing.T, inline string) {
	f := newInitiativeLinkFixture(t)
	d := newDocumentSaves(t, f.admin, f.host, f.key, f.private)
	member, _ := f.join(t, "Outside", "member", f.public)
	session, _ := d.session(member)
	key := withTestBearer(scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public}))
	if inline != "" {
		db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
		defer db.Close()
		inlineCollections(t, f, db, "repeated", inline)
	}
	s := f.peers.servers[0]
	previous := s.apiRateLimits()
	defer func() { s.apiRateLimiter = previous }()
	for caller, sign := range map[string]func(*http.Request){"session": session, "key": key} {
		for ref, path := range map[string]string{"hidden": d.path, "missing": "/api/documents/missing"} {
			target := d
			target.path = path
			for _, field := range []string{"title", "icon", "content"} {
				t.Run(caller+"/"+ref+"/"+field, func(t *testing.T) {
					limits := defaultAPIRateLimitConfig()
					limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
					limits.Budgets[apiRateAPIKey] = apiRateBudget{Requests: 1}
					s.apiRateLimiter = newAPIRateLimiter(limits, nil)
					body := fmt.Sprintf(`{%q:"Changed"}`, field)
					code, message, repeat := 403, "You don't have permission to perform this action", 429
					if field == "icon" {
						message, repeat = "This resource is outside your teams", 403
					} else if ref == "missing" {
						code, message = 404, "resource not found"
					}
					w := target.save(t.Context(), sign, body)
					var answer struct{ Error string }
					if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != code || answer.Error != message {
						t.Errorf("first answer %d %s", w.Code, w.Body)
					}
					if again := target.save(t.Context(), sign, body); again.Code != repeat {
						t.Errorf("repeat %d, want %d", again.Code, repeat)
					}
				})
			}
		}
	}
}
