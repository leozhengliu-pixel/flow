package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// join adds a person with an own browser to the workspace.
func (f initiativeLinkFixture) join(t *testing.T, name, role string, teams ...string) (*http.Client, domain.User) {
	t.Helper()
	return resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("person-")+"@example.test", role, teams...)
}

// serve answers one browser request of client's session under ctx.
func (f initiativeLinkFixture) serve(ctx context.Context, client *http.Client, key, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.key)
	r.Header.Set("Origin", f.host.URL)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	for _, cookie := range client.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w
}

// policyMoves changes the role of a person nobody asks about, on the other
// server. Each change moves the workspace's policy.
func (f initiativeLinkFixture) policyMoves(t *testing.T) func() {
	t.Helper()
	_, other := f.join(t, "Other", "member", f.public)
	moves := 0
	return func() {
		role := "admin"
		if moves%2 == 1 {
			role = "member"
		}
		moves++
		if err := f.peers.stores[1].UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, role); err != nil {
			t.Error(err)
		}
	}
}

// afterAdmission runs change after each admission of a session's write, before
// the write's next statement.
func afterAdmission(ctx context.Context, change func()) context.Context {
	admitted := false
	return store.WithSQLStatementObserver(ctx, func(query string) {
		if admitted {
			admitted = false
			change()
		}
		// The live check that ends an admission.
		admitted = strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s")
	})
}

func (f initiativeLinkFixture) document(t *testing.T, input map[string]any) string {
	t.Helper()
	if input["title"] == nil {
		input["title"] = "Document"
	}
	return authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", input, f.key, http.StatusCreated).ID
}

func (f initiativeLinkFixture) storedDocument(t *testing.T, id string) domain.Document {
	t.Helper()
	return authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusOK)
}

func (f initiativeLinkFixture) issueOf(t *testing.T, team string) string {
	t.Helper()
	return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", map[string]any{"title": "Issue", "teamId": team}, f.key, http.StatusCreated).ID
}

func (f initiativeLinkFixture) commentOn(t *testing.T, issue string) string {
	t.Helper()
	return authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+"/api/issues/"+issue+"/comments", map[string]any{"body": "First"}, f.key, http.StatusCreated).ID
}

func (f initiativeLinkFixture) newTeam(t *testing.T, input map[string]any) string {
	t.Helper()
	stamp := idgen.New("")
	input["name"], input["key"] = "Team "+stamp, "T"+strings.ToUpper(stamp[len(stamp)-4:])
	return authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", input, "", http.StatusCreated).ID
}
