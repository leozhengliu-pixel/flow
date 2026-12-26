package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestUnreadableWriteBodyOrder(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	issue := f.issueOf(t, f.public)
	comment := f.commentOn(t, issue)
	hidden := f.issueOf(t, f.private)
	client, _ := f.join(t, "Outside", "member", f.public)
	s := f.peers.servers[0]
	previous := s.apiRateLimits()
	defer func() { s.apiRateLimiter = previous }()
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
	check := func(method, path string) {
		t.Helper()
		s.apiRateLimiter = newAPIRateLimiter(limits, nil)
		w := f.serve(t.Context(), f.admin, "", method, path, "{}{}")
		if w.Code != http.StatusBadRequest || w.Header().Get("X-RateLimit-Requests-Limit") == "" {
			t.Errorf("%s %s: %d without charged bad request", method, path, w.Code)
		}
		w = f.serve(t.Context(), f.admin, "", method, path, "{")
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s: %d without rate refusal", method, path, w.Code)
		}
	}
	for _, prefix := range []string{"/api/issues/", "/api/issue-records/"} {
		if w := f.serve(t.Context(), client, "", "POST", prefix+hidden+"/comments", "{"); w.Code != 403 {
			t.Errorf("private issue %s: %d", prefix, w.Code)
		}
		root := prefix + issue
		thread := root + "/comments/" + comment
		check("POST", root+"/reactions")
		check("POST", root+"/comments")
		check("PATCH", thread)
		check("POST", thread+"/reactions")
		check("PUT", thread+"/subscription")
	}
	check("POST", "/api/documents")
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "document.feature.test", "", nil, func(data *domain.Bootstrap) error {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["documents"] = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := f.serve(t.Context(), f.admin, "", "POST", "/api/documents", "{"); w.Code != 403 {
		t.Errorf("disabled documents: %d", w.Code)
	}
}
