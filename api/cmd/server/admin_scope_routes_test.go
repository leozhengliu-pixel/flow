package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// These handlers always demanded a workspace admin, but a key without the
// admin scope reached them.
var adminScopeRoutes = []string{
	"GET /api/scim/tokens",
	"POST /api/scim/tokens",
	"DELETE /api/scim/tokens/x",
	"POST /api/scim/tokens/x/rotate",
	"POST /api/workspaces/{workspaceKey}/logo",
	"POST /api/integrations/github-app/install",
	"GET /api/integrations/github-app/available-installations",
	"POST /api/integrations/github-app/installations",
	"DELETE /api/integrations/github-app/installations/x",
	"POST /api/coding/environments",
	"PATCH /api/coding/settings",
}

// adminRoleHandlers read the workspace admin role on routes that do not
// demand it from every caller, or that a key cannot use for another reason.
var adminRoleHandlers = map[string]string{
	"appendApplicationAgentActivity": "or the requester",
	"applicationConsentTeams":        "browser session only",
	"createExport":                   "only for private data",
	"createReleasePipeline":          "any member",
	"decideOAuthAuthorization":       "browser session only",
	"deleteDashboard":                "or the owner",
	"deleteMeeting":                  "or the organizer",
	"deletePost":                     "or the author",
	"finishConnectorOAuth":           "signed callback",
	"finishIntegrationOAuth":         "signed callback",
	"getCodingSnapshotLogs":          "or an environment owner",
	"getCodingStatus":                "admins see more",
	"getCodingUsage":                 "admins see more",
	"listAPIKeys":                    "browser session only",
	"listAuthorizedApplications":     "browser session only",
	"oauthConsentInstallation":       "browser session only",
	"saveApplicationPolicy":          "checks the scope itself",
	"shareDashboard":                 "or the owner",
	"updateCodingEnvironment":        "or an environment owner",
	"updateDashboard":                "or the owner",
	"updateMeeting":                  "or the organizer",
	"updatePost":                     "or the author",
}

var routeWildcard = regexp.MustCompile(`\{[^}]*\}`)

// Every admin-only route refuses a key without the admin scope.
func TestAdminOnlyRoutesNeedTheAdminScope(t *testing.T) {
	allowed := func(method, path string, scopes ...string) bool {
		key := domain.APIKey{Scopes: scopes}
		r := httptest.NewRequest(method, path, nil)
		return apiKeyAllowsRequest(r, key) && (!oauthCredentialPath(path) || apiKeyOAuthCredentialDenial(key) == "")
	}
	routes := slices.Clone(adminScopeRoutes)
	for _, pattern := range authFallbackClosurePatterns(t) {
		method, path, found := strings.Cut(pattern, " ")
		if !found {
			continue
		}
		for _, provider := range []string{"slack", "gitlab", "feishu"} {
			target := routeWildcard.ReplaceAllString(strings.ReplaceAll(path, "{provider}", provider), "x")
			if adminOnlyRequest(httptest.NewRequest(method, target, nil)) {
				routes = append(routes, method+" "+target)
			}
		}
	}
	slices.Sort(routes)
	routes = slices.Compact(routes)
	if len(routes) < 100 {
		t.Fatalf("only %d admin-only routes found", len(routes))
	}
	for _, route := range routes {
		method, path, _ := strings.Cut(route, " ")
		path = routeWildcard.ReplaceAllString(path, "x")
		for _, scope := range []string{"read", "write"} {
			if allowed(method, path, scope) {
				t.Errorf("%s accepts a %s key", route, scope)
			}
		}
		if !allowed(method, path, "admin") {
			t.Errorf("%s refuses an admin key", route)
		}
	}
	t.Logf("%d admin-only routes", len(routes))
}

// A new route whose handler reads the admin role must be in adminOnlyRequest
// or say in adminRoleHandlers why not.
func TestAdminRoleHandlersAreAdminOnlyRoutes(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	names, routes := map[string]map[string]bool{}, map[string][]string{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		mentioned := func(node ast.Node) map[string]bool {
			result := map[string]bool{}
			ast.Inspect(node, func(node ast.Node) bool {
				if ident, ok := node.(*ast.Ident); ok {
					result[ident.Name] = true
				}
				return true
			})
			return result
		}
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				names[function.Name.Name] = mentioned(function.Body)
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			literal, isLiteral := call.Args[0].(*ast.BasicLit)
			if !ok || !isLiteral || selector.Sel.Name != "HandleFunc" && selector.Sel.Name != "Handle" {
				return true
			}
			pattern, _ := strconv.Unquote(literal.Value)
			for handler := range mentioned(call.Args[1]) {
				routes[handler] = append(routes[handler], pattern)
			}
			return true
		})
	}
	readsRole := func(name string) bool {
		for mention := range names[name] {
			if mention == "requireWorkspaceAdmin" || mention == "workspaceAdminRole" || mention == "admin" || names[mention]["requireWorkspaceAdmin"] {
				return true
			}
		}
		return false
	}
	// These browser reads always require a workspace admin, including when
	// their handler delegates the role check to workspace authorization.
	for handler, pattern := range map[string]string{
		"listApplicationInstallations": "GET /api/application-installations",
		"listAuditLog":                 "GET /api/workspace/audit-log",
		"listWebhooks":                 "GET /api/webhooks",
		"listWebhookDeliveries":        "GET /api/webhooks/{id}/deliveries",
	} {
		method, path, _ := strings.Cut(pattern, " ")
		if !slices.Contains(routes[handler], pattern) || !adminOnlyRequest(httptest.NewRequest(method, routeWildcard.ReplaceAllString(path, "x"), nil)) {
			t.Errorf("%s must require a workspace admin for %s", handler, pattern)
		}
	}
	unused := maps.Clone(adminRoleHandlers)
	for handler, patterns := range routes {
		if !readsRole(handler) {
			continue
		}
		for _, pattern := range patterns {
			method, path, _ := strings.Cut(pattern, " ")
			if adminOnlyRequest(httptest.NewRequest(method, routeWildcard.ReplaceAllString(path, "x"), nil)) {
				continue
			}
			if adminRoleHandlers[handler] == "" {
				t.Errorf("%s (%s) reads the admin role: add it to adminOnlyRequest, or to adminRoleHandlers with the reason", pattern, handler)
			}
			delete(unused, handler)
		}
	}
	if len(unused) != 0 {
		t.Errorf("adminRoleHandlers entries no longer needed: %v", unused)
	}
}

func TestAdminScopeRoutesWithRealKeys(t *testing.T) {
	_, host, admin, data := applicationHTTPFixture(t)
	workspace := data.Workspace.URLKey
	key := func(scopes ...string) string {
		return createAPIKey(t, host, admin, workspace, map[string]any{"name": strings.Join(scopes, "-"), "scopes": scopes})
	}
	readKey, writeKey, adminKey := key("read"), key("read", "write"), key("admin")
	for _, route := range adminScopeRoutes {
		method, path, _ := strings.Cut(strings.ReplaceAll(route, "{workspaceKey}", workspace), " ")
		for _, secret := range []string{readKey, writeKey} {
			if status, _, _ := credentialKeyRequest(t, host, secret, workspace, method, path, map[string]any{}); status != http.StatusUnauthorized {
				t.Errorf("%s without the admin scope = %d, want 401", route, status)
			}
		}
		if status, _, _ := credentialKeyRequest(t, host, adminKey, workspace, method, path, map[string]any{}); status == http.StatusUnauthorized {
			t.Errorf("%s refuses an admin key", route)
		}
	}
	if status, _, body := credentialKeyRequest(t, host, adminKey, workspace, http.MethodPost, "/api/scim/tokens", map[string]any{"name": "Directory"}); status != http.StatusCreated {
		t.Errorf("SCIM token with an admin key = %d %v", status, body["error"])
	}
	authRequest[[]any](t, admin, http.MethodGet, host.URL+"/api/scim/tokens", nil, workspace, http.StatusOK)
}
