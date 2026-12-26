package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Why an edit is refused is for a caller who is still signed in.
func TestRefusalReasonAfterTheSessionEnded(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	path := "/api/issue-records/" + f.issueOf(t, f.public)
	for name, body := range map[string]string{
		"title":   `{"title":"` + strings.Repeat("x", domain.IssueTitleMaxLength+1) + `"}`,
		"state":   `{"stateId":"nothing"}`,
		"version": `{"title":"Late","expectedVersion":99}`,
	} {
		t.Run(name, func(t *testing.T) {
			member, _ := f.join(t, "Member "+name, "member", f.public)
			reason := f.serve(t.Context(), member, "", http.MethodPatch, path, body)
			if reason.Code < 400 || reason.Code >= 500 || name == "title" && reason.Code != http.StatusBadRequest {
				t.Fatalf("not refused: %d %s", reason.Code, reason.Body)
			}
			var token string
			origin, _ := url.Parse(f.host.URL)
			for _, cookie := range member.Jar.Cookies(origin) {
				if cookie.Name == sessionCookieName {
					token = cookie.Value
				}
			}
			ended := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				// End the session after the snapshot has opened.
				if !ended && strings.HasPrefix(query, "SELECT created_at,expires_at,user_id FROM auth_sessions") {
					ended = true
					if err := f.peers.stores[1].Logout(t.Context(), token); err != nil {
						t.Error(err)
					}
				}
			})
			w := f.serve(ctx, member, "", http.MethodPatch, path, body)
			signedOut := w.Code == http.StatusUnauthorized && strings.Contains(w.Body.String(), "Your session has expired") ||
				w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "This resource is outside your teams")
			if !ended || !signedOut {
				t.Errorf("ended %t, answered %d %s; signed in %d %s", ended, w.Code, w.Body, reason.Code, reason.Body)
			}
		})
	}
}
