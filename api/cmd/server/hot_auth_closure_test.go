package main

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestHotAuthorizationClosureGolden(t *testing.T) {
	t.Run("finite-registered-shapes-and-literal-decisions", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if !membershipAuthorizationRequest(httptest.NewRequest(method, "/api/files/sign?url=/uploads/image.png", nil)) {
				t.Fatal("file-signing membership shape absent", method)
			}
			if !membershipAuthorizationRequest(httptest.NewRequest(method, "/api/workflow-runs", nil)) {
				t.Fatal("workflow history membership shape absent", method)
			}
			for _, kind := range []string{"projects", "initiatives"} {
				got, ref, handled := resourceAuthorizationRequestShape(httptest.NewRequest(method, "/api/"+kind+"/target/updates/diff-preview", nil))
				if !handled || got != kind || ref != "target" {
					t.Fatal("composer preview did not reuse source-resource authorization", method, kind, got, ref, handled)
				}
			}
		}
		if !membershipAuthorizationRequest(httptest.NewRequest(http.MethodPost, "/api/workflows/workflow/run", nil)) {
			t.Fatal("finite manual workflow-run membership shape absent")
		}
		for _, path := range []string{"/api/workflow-runs/id/retry", "/api/workflow-runs/a%2Fb/%72etry", "/api/workflows/a%2Fb/run", "/%61pi/workflows/a%2Fb/%72un", "/api/workflows/%2F/run"} {
			if !membershipAuthorizationRequest(httptest.NewRequest(http.MethodPost, path, nil)) {
				t.Fatal("registered escaped workflow segment was rejected", path)
			}
		}
		for _, row := range []struct{ method, path string }{
			{http.MethodPost, "/api/files/sign"}, {http.MethodGet, "/api/files/sign/"},
			{http.MethodGet, "/api/files/signed/image.png"}, {http.MethodGet, "/api/files/uploads/token"},
			{http.MethodGet, "/api/files/sign/child"}, {http.MethodPost, "/api/projects/id/updates/diff-preview"},
			{http.MethodGet, "/api/projects//updates/diff-preview"}, {http.MethodHead, "/api/projects/id/relations/diff-preview"},
			{http.MethodGet, "/api/initiatives/id/updates/diff-preview/"}, {http.MethodGet, "/api/projects/id/updates/not-diff-preview"},
			{http.MethodGet, "/api/projects/id/updates/diff-preview/child"},
			{http.MethodGet, "/api/workflows/workflow/run"}, {http.MethodPost, "/api/workflows//run"},
			{http.MethodPost, "/api/workflows/workflow/run/"}, {http.MethodPost, "/api/workflows/workflow/run/child"},
			{http.MethodPost, "/api/workflows"}, {http.MethodPost, "/api/workflows/workflow/retry"},
			{http.MethodGet, "/api/workflow-runs/id/retry"}, {http.MethodPost, "/api/workflow-runs/id/run"}, {http.MethodGet, "/api/workflow-runs/id"},
		} {
			request := httptest.NewRequest(row.method, row.path, nil)
			if membershipAuthorizationRequest(request) {
				t.Fatal("membership extension captured another contract", row)
			}
			if _, _, handled := resourceAuthorizationRequestShape(request); handled {
				t.Fatal("point extension captured another contract", row)
			}
		}
		text := func(node ast.Node) string {
			var output bytes.Buffer
			if err := format.Node(&output, token.NewFileSet(), node); err != nil {
				t.Fatal(err)
			}
			return output.String()
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), "auth.go", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		projects, initiatives, fallback := 0, 0, 0
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Name.Name != "resourceAllowedLegacy" {
				continue
			}
			if text(function.Body.List[len(function.Body.List)-1]) != "return true" {
				t.Fatal("literal default resource decision changed")
			}
			for _, statement := range function.Body.List {
				selection, ok := statement.(*ast.SwitchStmt)
				if !ok || selection.Tag == nil || text(selection.Tag) != "parts[1]" {
					continue
				}
				for _, statement := range selection.Body.List {
					clause := statement.(*ast.CaseClause)
					for _, value := range clause.List {
						switch text(value) {
						case `"files"`, `"workflows"`:
							t.Fatal("membership-only route gained a literal per-resource authorization predicate", text(value))
						case `"projects"`, `"initiatives"`:
							name := text(value)
							for _, branch := range clause.Body {
								if branch, ok := branch.(*ast.IfStmt); ok {
									if name == `"projects"` && text(branch.Cond) == "!projectAllowed(parts[2])" {
										projects++
									}
									if name == `"initiatives"` && text(branch.Cond) == "!initiativeAllowed(parts[2])" {
										initiatives++
									}
									// An updates-specific predicate would invalidate
									// reusing the existing point decision.
									ast.Inspect(branch.Cond, func(node ast.Node) bool {
										if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING && literal.Value == `"updates"` {
											t.Fatal("literal preview gained a child-resource predicate", name)
										}
										return true
									})
								}
							}
							if text(clause.Body[len(clause.Body)-1]) != "return true" {
								t.Fatal("literal preview no longer ends in source-resource success", name)
							}
						}
					}
				}
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok && text(call.Fun) == "repo.PagedWorkspaceMetadata" {
					fallback++
				}
				return true
			})
		}
		if projects != 1 || initiatives != 1 || fallback != 1 {
			t.Fatal("literal resource/default/fallback contracts changed", projects, initiatives, fallback)
		}
		registered := map[string]bool{
			"GET /api/files/sign":                            false,
			"GET /api/projects/{id}/updates/diff-preview":    false,
			"GET /api/initiatives/{id}/updates/diff-preview": false,
			"POST /api/workflows/{id}/run":                   false,
		}
		for _, filename := range []string{"main.go", "public_api_routes.go"} {
			parsed, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) < 1 {
					return true
				}
				function, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || function.Sel.Name != "HandleFunc" {
					return true
				}
				if literal, ok := call.Args[0].(*ast.BasicLit); ok && literal.Kind == token.STRING {
					pattern, err := strconv.Unquote(literal.Value)
					if err == nil {
						if _, selected := registered[pattern]; selected {
							registered[pattern] = true
						}
					}
				}
				return true
			})
		}
		for pattern, found := range registered {
			if !found {
				t.Fatal("proposed authorization shape is no longer registered", pattern)
			}
		}
	})
	type outcome struct {
		Allowed bool
		Status  int
		Body    string
		Pattern string
	}
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			other := resourceAccessScaleFixture(t, repo)
			f := setupPolicyDifferential(t, repo)
			workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw323-")
			project, initiative := prefix+"project", prefix+"initiative"
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw323_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects,
					domain.Project{ID: project, SlugID: prefix + "project-current", PreviousSlugIDs: []string{prefix + "project-old"}, TeamIDs: []string{f.public}},
					domain.Project{ID: prefix + "unscoped-project", TeamIDs: []string{}},
				)
				data.Initiatives = append(data.Initiatives,
					domain.Initiative{ID: initiative, SlugID: prefix + "initiative-current", PreviousSlugIDs: []string{prefix + "initiative-old"}, ProjectIDs: []string{project}, ContributingTeamIDs: []string{f.public}},
					domain.Initiative{ID: prefix + "unscoped-initiative", ProjectIDs: []string{}, ContributingTeamIDs: []string{}},
				)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			tokens := map[string]string{}
			for _, principal := range f.principals {
				_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
				if err != nil {
					t.Fatal(err)
				}
				tokens[principal.user.ID] = token
			}
			mux := http.NewServeMux()
			for _, pattern := range []string{"GET /api/files/sign", "GET /api/projects/{id}/updates/diff-preview", "GET /api/initiatives/{id}/updates/diff-preview", "POST /api/workflows/{id}/run"} {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						w.WriteHeader(http.StatusAccepted)
					} else {
						w.WriteHeader(http.StatusNoContent)
					}
				})
			}
			checks, successes, denials, maxSQL := 0, 0, 0, 0
			for _, row := range []struct {
				name, kind, ref                     string
				foreign, missing, unscoped, private bool
			}{
				{name: "sign-membership"},
				{name: "sign-foreign", foreign: true},
				{name: "project-public", kind: "projects", ref: project},
				{name: "project-old-slug", kind: "projects", ref: prefix + "project-old"},
				{name: "project-private", kind: "projects", ref: "m2-unrelated", private: true},
				{name: "project-unscoped", kind: "projects", ref: prefix + "unscoped-project", unscoped: true},
				{name: "project-missing", kind: "projects", ref: prefix + "missing", missing: true},
				{name: "project-foreign", kind: "projects", ref: project, foreign: true},
				{name: "initiative-public", kind: "initiatives", ref: initiative},
				{name: "initiative-old-slug", kind: "initiatives", ref: prefix + "initiative-old"},
				{name: "initiative-unscoped", kind: "initiatives", ref: prefix + "unscoped-initiative", unscoped: true},
				{name: "initiative-missing", kind: "initiatives", ref: prefix + "missing", missing: true},
				{name: "workflow-run-admin-gate", kind: "workflows", ref: prefix + "workflow"},
				{name: "workflow-run-escaped-id", kind: "workflows", ref: prefix + "workflow/escaped"},
				{name: "workflow-run-foreign", kind: "workflows", ref: prefix + "workflow", foreign: true},
			} {
				t.Run(row.name, func(t *testing.T) {
					methods := []string{http.MethodGet, http.MethodHead}
					path, pattern := "/api/files/sign?url=/uploads/sw323-policy-only.png", "GET /api/files/sign"
					status := http.StatusNoContent
					if row.kind == "workflows" {
						methods = []string{http.MethodPost}
						path = "/api/workflows/" + url.PathEscape(row.ref) + "/run"
						pattern, status = "POST /api/workflows/{id}/run", http.StatusAccepted
					} else if row.kind != "" {
						path = "/api/" + row.kind + "/" + row.ref + "/updates/diff-preview"
						pattern = "GET /api/" + row.kind + "/{id}/updates/diff-preview"
					}
					for _, method := range methods {
						t.Run(method, func(t *testing.T) {
							f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
								guest := user.ID == f.principals[3].user.ID
								admin := user.ID == f.principals[0].user.ID || user.ID == f.principals[1].user.ID
								privateMember := user.ID == f.principals[1].user.ID || user.ID == f.principals[4].user.ID
								selected := key != nil && apiKeyTeamRestrictionSelected(*key)
								denial := ""
								switch {
								case row.foreign:
									denial = "You don't have access to this workspace"
								case row.kind == "workflows":
									if !admin {
										denial = "Workspace admin access required"
									}
								case row.kind == "initiatives" && guest:
									denial = "Guests cannot access this workspace resource"
								case row.missing, row.private && (!privateMember || selected):
									denial = "This resource is outside your teams"
								case row.kind != "" && !row.unscoped && selected && len(key.TeamIDs) == 0:
									denial = "This resource is outside your teams"
								}
								want := outcome{Allowed: true, Status: status, Pattern: pattern}
								if denial != "" {
									want = outcome{Status: http.StatusForbidden, Body: "{\"error\":" + strconv.Quote(denial) + "}\n"}
								}
								for _, view := range []struct {
									name   string
									source *store.SQLiteStore
								}{{"serving", repo}, {"snapshot", f.probe}} {
									source := view.source
									request := f.literalRequest(user, key, nil)
									request.Method = method
									var err error
									request.URL, err = url.Parse(path)
									if err != nil {
										t.Fatal(err)
									}
									if row.foreign {
										request.Header.Set("X-Workspace-Key", other.data.Workspace.URLKey)
									}
									request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
									request, release := beginRequestResourceReads(request)
									service := &server{store: source}
									statements := 0
									request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) { statements++ }))
									recorder := httptest.NewRecorder()
									allowed := service.authorizeWorkspaceRequest(recorder, request, user)
									actualPattern := ""
									if allowed {
										_, actualPattern = mux.Handler(request)
										mux.ServeHTTP(recorder, request)
									}
									got := outcome{allowed, recorder.Code, recorder.Body.String(), actualPattern}
									handoff := request.Context().Value(pagedMetadataHandoffKey{})
									release()
									if got != want {
										t.Fatalf("%s authorization got %+v, want %+v", view.name, got, want)
									}
									checks++
									maxSQL = max(maxSQL, statements)
									if allowed {
										successes++
									} else {
										denials++
									}
									if handoff != nil || source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
										t.Fatal("bounded policy leaked work or decoded complete metadata", view.name)
									}
								}
							})
						})
					}
				})
			}
			if !t.Failed() && (checks != 1080 || successes != 488 || denials != 592) {
				t.Fatal("grouped policy table lost cells or required controls", checks, successes, denials)
			}
			t.Logf("authorization cases=%d allows=%d denials=%d max SQL per case=%d", checks, successes, denials, maxSQL)
		})
	}
}
