package main

import (
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/store"
)

// A write that the server starts again is one request of the caller's budget.
func TestRestartedWriteSpendsOneRequest(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	move := f.policyMoves(t)
	issue := f.issueOf(t, f.public)
	document := f.document(t, map[string]any{"teamIds": []string{f.public}})
	project := f.project(t, "Project", f.public)
	for _, request := range []struct{ name, key, method, path, body string }{
		// The key gives the comment a statement before its write transaction.
		{"comment", "comment-restarted-once", http.MethodPost, "/api/issue-records/" + issue + "/comments", `{"body":"Once"}`},
		{"document", "", http.MethodPatch, "/api/documents/" + document, `{"icon":"Document"}`},
		{"project", "", http.MethodPatch, "/api/projects/" + project, `{"summary":"Once"}`},
	} {
		t.Run(request.name, func(t *testing.T) {
			limits := defaultAPIRateLimitConfig()
			limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
			s := f.peers.servers[0]
			previous := s.apiRateLimits()
			s.apiRateLimiter = newAPIRateLimiter(limits, nil)
			defer func() { s.apiRateLimiter = previous }()
			moved := false
			change := func() {
				if !moved {
					moved = true
					move()
				}
			}
			ctx := afterAdmission(t.Context(), change)
			if request.name == "project" {
				// Move policy before live validation, while the write lock is still free.
				ctx = store.WithSQLStatementObserver(t.Context(), func(query string) {
					if strings.Contains(query, "LEFT JOIN auth_sessions s") && strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") {
						change()
					}
				})
			}
			w := f.serve(ctx, f.admin, request.key, request.method, request.path, request.body)
			if !moved || w.Code >= 300 {
				t.Errorf("moved %t, answered %d %s", moved, w.Code, w.Body)
			}
			if w := f.serve(t.Context(), f.admin, request.key, request.method, request.path, request.body); w.Code != http.StatusTooManyRequests {
				t.Errorf("the next request: %d %s", w.Code, w.Body)
			}
		})
	}
}
