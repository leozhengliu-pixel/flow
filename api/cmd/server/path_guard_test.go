package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	appconfig "flow/api/internal/config"
)

func checkInvalidPath(t *testing.T, handler http.Handler, method, target string) {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	var body apiErrorBody
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body.Code != "invalid_path" || body.Error == "" || body.Type != apiErrorInvalidInput ||
		body.RequestID == "" || body.RequestID != w.Header().Get("X-Request-ID") || w.Header().Get("Location") != "" {
		t.Errorf("%s %s: want invalid_path JSON with request ID, got %d %.200s", method, target, w.Code, w.Body.String())
	}
}

func TestPathGuardListeners(t *testing.T) {
	policy := appconfig.DefaultSecurityHeaders()
	s := &server{store: scaleTestStore(t), securityHeaders: &policy, staticPath: webBuild(t, "app.js"), uploadPath: t.TempDir()}
	handler := newTestHandler(t, s)
	for _, target := range []string{"/api/./live", "/api/projects/a%252Fb", "/uploads/..%2Fname", "/assets/app.js;v", "/space/a'b"} {
		checkInvalidPath(t, handler, "GET", target)
	}
	s.coding = &codingServices{config: appconfig.CodingConfig{RuntimeAddr: "127.0.0.1:0"}}
	runtime, _, err := s.serveCodingRuntime(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected runtime dispatch")
	}))
	if err != nil || runtime == nil {
		t.Fatalf("runtime listener: %v", err)
	}
	defer s.drainHTTP(runtime)
	for _, h := range []http.Handler{handler, runtime.Handler} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/internal/coding-runtime/./bootstrap", nil))
		if w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Error("missing security headers on invalid path")
		}
	}
	for _, target := range []string{"/internal/coding-runtime/./bootstrap", "/internal/llm-proxy/%5c", "/api/health;v"} {
		checkInvalidPath(t, runtime.Handler, "GET", target)
	}
}

func TestPathGuardRejectsBeforeDispatch(t *testing.T) {
	handler := pathGuard{next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected dispatch of %s", r.URL.EscapedPath())
	})}
	for _, prefix := range []string{
		"/api/live/", "/api/projects/", "/scim/v2/space/Schemas/", "/oauth/", "/mcp/",
		"/api/auth/saml/", "/api/integrations/", "/api/mcp/uploads/", "/api/files/uploads/",
		"/uploads/", "/api/files/signed/", "/internal/coding-runtime/", "/internal/llm-proxy/",
		"/internal/agent-runtime/", "/assets/",
	} {
		for _, value := range []string{
			".", "../x", "x/..", "%2E", ".%2e", "%2e%2E/x", "a%2f..%2Fb", "a%2F.%2fb",
			"%252e%252E", "%25252e%25252E", "%25252525252e", "%252525252541",
			"%252e/x", "%25252e/x", "x%252fy", "x%25252Fy", "x%255cy", "x%25255Cy",
			"%2527", "%252527", "%2522", "%252522", "a%25253Bb", "%2500", "%252500",
			"%25%252F", "%25zz%25255c", "%25C2%2585", "%25ab%2500",
			"a;b=1", "a%3Bb", "a%253bb", `a\b`, "a%5cb", "a'b", `a"b`, "%27", "%22",
			"a%00b", "%09", "%0A", "%0d", "%1F", "%7f", "%C2%85",
		} {
			checkInvalidPath(t, handler, "GET", prefix+value+"?x=1")
		}
	}
	for _, target := range []string{
		"/scim/v2/a%27b/Users/x", "/scim/v2/a/Users/x/y%22", "/scim/v2/a/Groups/id%2f..",
		"/uploads/attachment_1_a%5cb", "/uploads%2Fattachment_1_x%27", "/uploads/attachment_1_x%2Fy%27", "/api/files/signed/attachment_1_x%0A",
		"/api/teams/a%27b/members/u%22", "/api/teams/id/settings%3b", "/api/issue-records/A-2/comments/a%27b",
		"/api/application-policies/a%27b/connect%3B", "/internal/coding-runtime/mcp/a%252Fb",
		"/api/issue-label/a'b", "/space/issue-label/abc%2F.%2Fdef", "/space/team/key/overview%27",
		"/space/settings/teams/x%00", "/space/issue/A-2/a%27b", "/space/profiles/a'b",
		"/space/initiative-label/R%26D%5CQA", "/space/issue-label/Design%09Review", "/space/issue-label/O'Brien%3B%20UX/",
		"/scim/v2/a/Users/HQ%5Cstaff", "/scim/v2/a/Groups/staff%2F.%2Fwest", "/api/teams/IT%5CQA",
		"/space/project/O'Brien-123456789abc/overview", "/api/projects/O'Brien-123456789abc",
		"/space/issue-label/a%2527b", "/uploads/attachment_1_a%252522b", "/api/teams/a%253Bb",
		"/api/teams/O'Brien%2541", "/scim/v2/a/Users/a%3Bb%2520",
	} {
		checkInvalidPath(t, handler, "GET", target)
	}
}

func TestPathGuardRouting(t *testing.T) {
	for _, tc := range []struct{ pattern, target string }{
		{"GET /api/live", "/api/live"},
		{"GET /api/live", "/api//live?x=1"},
		{"GET /api/documents/{id}", "/%61pi/documents/a%2Fb"},
		{"GET /api/documents/{id}", "/api/documents/%2541"},
		{"GET /api/documents/{id}", "/api/documents/%25%2541"},
		{"GET /api/documents/{id}", "/api/documents/%2525252541"},
		{"GET /api/documents/{id}", "/api/documents/a%2Fb%252Ec%25zz%2525"},
		{"GET /api/documents/{id}", "/api/documents/%2525zz%252541"},
		{"POST /api/documents/{id}/attachments", "/api/documents/%2F/attachments"},
		{"GET /api/issue-records/{id}/similar", "/api/issue-records/a%2fb/similar"},
		{"POST /api/issue-records/{id}/comments", "/api/issue-records/x%2Fy/comments"},
		{"GET /api/teams/{id}/default-favorites", "/api/teams/a%2Fb/default-favorites"},
		{"GET /api/issue-labels/{id}", "/api/issue-labels/%2F"},
		{"PATCH /api/projects/{id}", "/api/projects/a%2F%2Fb"},
		{"POST /api/agent/sessions/{id}/messages/stream", "/api/agent/sessions/a%2Fb/messages/stream"},
		{"POST /api/workflow-runs/{runId}/retry", "/api/workflow-runs/run%2F1/retry"},
		{"POST /api/trash/{id}/restore", "/api/trash/item%2F1/restore"},
		{"PATCH /api/documents/{id}/checkpoint", "/api/documents/doc%2F1/checkpoint"},
		{"GET /api/teams/{id}/resources", "/api/teams/team%2F1/resources"},
		{"GET /api/teams/{id}/members", "/api/teams/team%2F1/members"},
		{"GET /api/teams/{id}/settings", "/api/teams/team%2F1/settings"},
		{"GET /api/initiatives/{id}/updates/diff-preview", "/api/initiatives/a%2Frelations%2Fx/updates/diff-preview"},
		{"GET /api/projects/{id}/updates", "/%61pi/%70rojects/a%2Fb/%75pdates"},
		{"GET /api/projects/{id}/history", "/api/projects/a%2Fb/history"},
		{"GET /api/initiatives/{id}/history", "/api/initiatives/a%2Fb/history"},
		{"GET /api/issues/{id}/permissions", "/api/issues/a%2Fb/permissions"},
		{"GET /uploads/{name}", "/uploads/a%2Fb"},
		{"POST /api/workspaces/{workspaceKey}/teams", "/api/workspaces/a%2Fb/teams"},
		{"GET /api/exports/{id}/download", "/api/exports/export_1/download"},
		{"GET /api/coding/environments/{id}", "/api/coding/environments/env_1"},
		{"GET /internal/coding-runtime/git/{path...}", "/internal/coding-runtime/git/host/org/repo.git/info/refs?service=git-upload-pack"},
		{"POST /internal/agent-runtime/claim", "/internal/agent-runtime/claim"},
		{"GET /api/auth/{provider}/callback", "/api/auth/provider/callback?code=%252F&state=..%3B%22"},
		{"POST /api/auth/saml/acs", "/api/auth/saml/acs?RelayState=..%2F%27"},
		{"POST /oauth/token", "/oauth/token?state=%00"},
		{"POST /mcp", "/mcp"},
		{"POST /api/integrations/{provider}/webhook", "/api/integrations/provider/webhook"},
		{"PUT /api/mcp/uploads/{token}", "/api/mcp/uploads/t_1"},
		{"PUT /api/files/uploads/{token}", "/api/files/uploads/t_2"},
		{"GET /assets/{name}", "/assets/bundle..v2.js"},
		{"GET /uploads/{name}", "/uploads/attachment_1_O'Brien%3B100%25.pdf"},
		{"GET /uploads/{name}", "/uploads/mcp_1_a%22b"},
		{"GET /uploads/{name}", "/uploads/agent_attachment_1_0_a%3Bb"},
		{"GET /uploads/{name}", "/uploads/customer_request_attachment_1_a%27b"},
		{"GET /uploads/{name}", "/uploads/initiative_comment_attachment_collab_1_a%22b"},
		{"GET /uploads/{name}", "/uploads/project_comment_attachment_collab_1_a%22b"},
		{"GET /uploads/{name}", "/uploads/loop_attachment_1_a%22b"},
		{"GET /uploads/{name}", "/uploads/update_attachment_collab_1_a%22b"},
		{"GET /api/files/signed/{name}", "/api/files/signed/document_attachment_collab_1_a%22b?expires=1&signature=x%252Fy"},
		{"GET /scim/v2/{workspace}/Users/{id}", "/scim/v2/acme/Users/O%27Brien%2F100%25"},
		{"PATCH /scim/v2/{workspace}/Groups/{id}", "/scim/v2/acme/Groups/a%3Bb%22"},
		{"GET /api/teams/{id}", "/api/teams/D'EV"},
		{"PATCH /api/teams/{id}/settings", "/api/teams/D%3BEV/settings"},
		{"GET /api/teams/{id}/members", "/api/teams/D%22EV/members"},
		{"PUT /api/teams/{id}/members/{userId}", "/api/teams/D'EV/members/usr_1"},
		{"GET /api/issue-records/{id}", "/api/issue-records/D'EV-1"},
		{"GET /api/issue-records/{id}/history", "/api/issue-records/D%3BEV-1/history"},
		{"GET /api/issue-records/{id}/context", "/api/issue-records/D%22EV-1/context"},
		{"GET /api/issue-records/{id}/related", "/api/issue-records/D'EV-1/related"},
		{"GET /api/issue-records/{id}/similar", "/api/issue-records/D'EV-1/similar"},
		{"GET /api/issue-records/{id}/suggestions", "/api/issue-records/D'EV-1/suggestions"},
		{"GET /api/issues/{id}/suggestions", "/api/issues/D'EV-1/suggestions"},
		{"DELETE /api/application-policies/{id}", "/api/application-policies/O%27Brien"},
		{"GET /api/application-policies/{id}/authorization", "/api/application-policies/O%27Brien/authorization"},
		{"POST /api/application-policies/{id}/oauth/start", "/api/application-policies/O%27Brien/oauth/start"},
		{"PUT /api/application-policies/{id}/headers", "/api/application-policies/O%27Brien/headers"},
		{"POST /api/application-policies/{id}/connect", "/api/application-policies/O%27Brien/connect"},
		{"POST /internal/coding-runtime/mcp/{server}", "/internal/coding-runtime/mcp/O%27Brien"},
		{"GET /{workspace}/issue-label/{name}", "/acme/issue-label/O'Brien%2FUX"},
		{"GET /{workspace}/project-label/{name}", "/acme/project-label/a%22b"},
		{"GET /{workspace}/initiative-label/{name}", "/acme/initiative-label/a%3bb"},
		{"GET /{workspace}/team/{key}/overview", "/acme/team/D'EV/overview"},
		{"GET /{workspace}/settings/teams/{key}", "/acme/settings/teams/D%22EV"},
		{"GET /{workspace}/issue/{id}/{slug}", "/acme/issue/D%3BEV-1/hello"},
		{"GET /{workspace}/issue/{id}/{slug}", "/%E9%83%A8/issue/D%3BEV-1/%E6%96%87"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			method, pattern, _ := strings.Cut(tc.pattern, " ")
			mux := http.NewServeMux()
			type outcome struct {
				status                              int
				pattern, location, query, path, raw string
				values, parts                       []string
				matched                             bool
			}
			var seen outcome
			mux.HandleFunc(tc.pattern, func(w http.ResponseWriter, r *http.Request) {
				seen.pattern, seen.query, seen.path, seen.raw = r.Pattern, r.URL.RawQuery, r.URL.Path, r.URL.RawPath
				for _, part := range strings.Split(pattern, "/") {
					if strings.HasPrefix(part, "{") {
						seen.values = append(seen.values, r.PathValue(strings.Trim(part, "{}.")))
					}
				}
				seen.parts, seen.matched = scaleEscapedRouteParts(r, pattern)
				w.WriteHeader(http.StatusNoContent)
			})
			run := func(h http.Handler) outcome {
				seen = outcome{}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(method, tc.target, nil))
				seen.status, seen.location = w.Code, w.Header().Get("Location")
				return seen
			}
			want := run(mux)
			if tc.target == "/api//live?x=1" {
				if want.status != http.StatusMovedPermanently || want.location != "/api/live?x=1" {
					t.Fatalf("redirect: %+v", want)
				}
			} else if want.status != http.StatusNoContent || want.pattern != tc.pattern {
				t.Fatalf("unmatched fixture: %+v", want)
			}
			if got := run(pathGuard{next: mux}); !reflect.DeepEqual(got, want) {
				t.Fatalf("guarded %+v, plain %+v", got, want)
			}
		})
	}
}

func TestPathGuardPlainPathAllocations(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/issue-records/issue_123/history", nil)
	w := httptest.NewRecorder()
	handler := pathGuard{next: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
	if n := testing.AllocsPerRun(100, func() { handler.ServeHTTP(w, req) }); n != 0 {
		t.Fatalf("plain path allocated %v times", n)
	}
}
