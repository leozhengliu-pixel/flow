package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// On SQLite an API key written between a cookie session's comment
// authorization and its write moves only the credential part of the epoch.
// The comment is still created.
func TestSessionCommentAfterAPIKeyWriteOnSQLite(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			if driver != "sqlite" {
				t.Skip("only SQLite keeps credential changes apart from the policy epoch")
			}
			f := resourceAccessScaleFixture(t, repo)
			ws, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
			team := ""
			for _, candidate := range f.data.Teams {
				if !candidate.Private && candidate.ArchivedAt == nil && candidate.RetiredAt == nil {
					team = candidate.ID
					break
				}
			}
			if team == "" {
				t.Fatal("missing public team")
			}
			member, _ := resourceAccessScaleJoin(t, f, "Commenter", idgen.New("commenter-")+"@example.test", "member", team)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]any{"title": "Discussed", "teamId": team}, ws, http.StatusCreated)
			before, err := repo.AuthzEpoch(t.Context(), workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			// The live epoch read after the policy snapshot closed.
			written := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
				if !written && calledFrom(".loadPolicy") && calledFrom(".AuthzEpoch") {
					written = true
					scaleKey(t, f, []string{"read"}, nil)
				}
			})
			path := "/api/issue-records/" + issue.ID + "/comments"
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"body":"After a key"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", ws)
			r.Header.Set("Idempotency-Key", idgen.New("comment-key-"))
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			for _, cookie := range member.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			after, err := repo.AuthzEpoch(t.Context(), workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			if !written || after == before || repo.SessionPolicyEpoch(t.Context(), workspaceID, before) != after {
				t.Fatalf("expected a credential-only epoch move: written=%t before=%s after=%s", written, before, after)
			}
			if w.Code != http.StatusCreated {
				t.Fatalf("comment after an API key write: status %d %s", w.Code, w.Body)
			}
		})
	}
}
