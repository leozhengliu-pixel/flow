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
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestLegacyIssueReadAndLabelAuthorization(t *testing.T) {

	t.Run("label-only-hook-and-literal-denial-boundary", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if !issueLabelPointRequest(httptest.NewRequest(method, "/api/issue-labels/missing", nil)) {
				t.Fatal("issue-label point not selected", method)
			}
		}
		for _, request := range []struct{ method, path string }{
			{http.MethodPost, "/api/issue-labels/id"}, {http.MethodPatch, "/api/issue-labels/id"},
			{http.MethodDelete, "/api/issue-labels/id"}, {http.MethodGet, "/api/issue-labels"},
			{http.MethodGet, "/api/issue-labels/"}, {http.MethodGet, "/api/issue-labels/id/children"},
			{http.MethodGet, "/api/issue-suggestions/id"}, {http.MethodGet, "/api/issues/id/permissions"},
			{http.MethodHead, "/api/issues/id/comment-actions"}, {http.MethodGet, "/api/issues/id/suggestions"},
			{http.MethodGet, "/api/issue-records/id/permissions"},
		} {
			if issueLabelPointRequest(httptest.NewRequest(request.method, request.path, nil)) {
				t.Fatal("label helper captured another authorization contract", request)
			}
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), "auth.go", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		text := func(node ast.Node) string {
			var out bytes.Buffer
			if err := format.Node(&out, token.NewFileSet(), node); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		hooks, issueGuards := 0, 0
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Name.Name != "resourceAllowedLegacy" {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				branch, ok := node.(*ast.IfStmt)
				if ok && branch.Init == nil && text(branch.Cond) == "issueIndex < 0" &&
					text(branch.Body) == "{\n\treturn false\n}" {
					issueGuards++
				}
				return true
			})
			for _, statement := range function.Body.List {
				branch, ok := statement.(*ast.IfStmt)
				if !ok || branch.Init == nil ||
					text(branch.Init) != "allowed, handled := s.boundedIssueLabelPointAuthorization(r, workspace, userID)" {
					continue
				}
				hooks++
				if text(branch.Cond) != "handled" || branch.Else != nil || len(branch.Body.List) != 1 ||
					text(branch.Body.List[0]) != "return allowed" {
					t.Fatal("label hook lost explicit binding or handled-only return")
				}
			}
		}
		if hooks != 1 || issueGuards != 1 {
			t.Fatal("label hook or literal issue-index refusal changed", hooks, issueGuards)
		}
	})
	type outcome struct {
		Allowed bool
		Status  int
		Body    string
	}
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			other := resourceAccessScaleFixture(t, repo)
			f := setupPolicyDifferential(t, repo)
			workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw256-")
			public := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]any{"title": "SW256 visible issue", "teamId": f.public}, workspace, http.StatusCreated)
			metadata, found := repo.WorkspaceMetadata(workspace)
			if !found || len(metadata.Issues) != 0 {
				t.Fatal("ordinary literal metadata unexpectedly contains issue records")
			}
			privateTeam := ""
			for _, project := range metadata.Projects {
				if project.ID == "m2-unrelated" && len(project.TeamIDs) == 1 {
					privateTeam = project.TeamIDs[0]
				}
			}
			page, err := repo.QueryIssueRecords(t.Context(), store.IssueRecordQuery{Workspace: workspace, Archived: "all", Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			private := domain.Issue{}
			for _, issue := range page.Items {
				if issue.Team.ID == privateTeam && slices.ContainsFunc(issue.Permissions, func(permission domain.IssuePermission) bool {
					return permission.SubjectType == "user" && permission.SubjectID == f.principals[3].user.ID && permission.Role == "viewer"
				}) {
					private = issue
				}
			}
			if private.ID == "" {
				t.Fatal("existing M fixture's private issue with explicit guest grant is missing")
			}
			label := prefix + "label"
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw256_label", "", nil, func(data *domain.Bootstrap) error {
				data.Labels = append(data.Labels, domain.IssueLabel{ID: label, Name: "SW256 label", Scope: "workspace"})
				if data.WorkspaceSettings.FeatureFlags == nil {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{}
				}
				data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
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
			visibleDenials := 0
			for _, row := range []struct {
				name, path, issueID string
				methods             []string
				label, foreign      bool
			}{
				{name: "label-present", path: "/api/issue-labels/" + label, methods: []string{http.MethodGet, http.MethodHead}, label: true},
				{name: "label-missing", path: "/api/issue-labels/" + prefix + "missing", methods: []string{http.MethodGet, http.MethodHead}, label: true},
				{name: "label-foreign", path: "/api/issue-labels/" + label, methods: []string{http.MethodGet, http.MethodHead}, label: true, foreign: true},
				{name: "permissions-public", path: "/api/issues/" + public.ID + "/permissions", issueID: public.ID, methods: []string{http.MethodGet, http.MethodHead}},
				{name: "permissions-private-grant", path: "/api/issues/" + private.ID + "/permissions", issueID: private.ID, methods: []string{http.MethodGet, http.MethodHead}},
				{name: "permissions-identifier", path: "/api/issues/" + public.Identifier + "/permissions", issueID: public.ID, methods: []string{http.MethodGet, http.MethodHead}},
				{name: "suggestions-public", path: "/api/issues/" + public.ID + "/suggestions", issueID: public.ID, methods: []string{http.MethodGet, http.MethodHead}},
				{name: "suggestions-private-grant", path: "/api/issues/" + private.ID + "/suggestions", issueID: private.ID, methods: []string{http.MethodGet, http.MethodHead}},
				{name: "comment-actions-head", path: "/api/issues/" + public.ID + "/comment-actions", issueID: public.ID, methods: []string{http.MethodHead}},
				{name: "permissions-missing", path: "/api/issues/" + prefix + "missing/permissions", methods: []string{http.MethodGet, http.MethodHead}},
				{name: "suggestions-missing", path: "/api/issues/" + prefix + "missing/suggestions", methods: []string{http.MethodGet, http.MethodHead}},
				{name: "suggestions-foreign", path: "/api/issues/" + public.ID + "/suggestions", issueID: public.ID, methods: []string{http.MethodGet, http.MethodHead}, foreign: true},
			} {
				for _, method := range row.methods {
					t.Run(method+" "+row.name, func(t *testing.T) {
						f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
							source := f.probe
							request := f.literalRequest(user, key, nil)
							request.Method = method
							var err error
							request.URL, err = url.Parse(row.path)
							if err != nil {
								t.Fatal(err)
							}
							if row.foreign {
								request.Header.Set("X-Workspace-Key", other.data.Workspace.URLKey)
							}
							request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
							request, release := beginRequestResourceReads(request)
							defer release()
							service := &server{store: source}
							sqlVisible := false
							if row.issueID != "" && !row.foreign {
								data, access, err := service.requestIssueQueryAccess(request)
								if err != nil {
									t.Fatal(err)
								}
								query := store.IssueRecordQuery{Workspace: workspace, Archived: "all"}
								query.Access, query.AllowedTeamIDs = service.issueRecordAccess(request, data, access)
								visible, err := source.VisibleIssueRecordIDs(request.Context(), query, []string{row.issueID})
								if err != nil {
									t.Fatal(err)
								}
								sqlVisible = visible[row.issueID]
							}
							statements := 0
							request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) {
								statements++
							}))
							recorder := httptest.NewRecorder()
							allowed := service.authorizeWorkspaceRequest(recorder, request, user)
							if allowed {
								recorder.WriteHeader(http.StatusNoContent)
							}
							got := outcome{allowed, recorder.Code, recorder.Body.String()}
							expected := row.label && !row.foreign
							wantStatus := http.StatusForbidden
							if expected {
								wantStatus = http.StatusNoContent
							}
							if got.Allowed != expected || got.Status != wantStatus {
								t.Fatalf("literal compatibility requires authorization=%t got=%+v SQL-visible=%t", expected, got, sqlVisible)
							}
							if sqlVisible && !allowed {
								visibleDenials++
							}
							if row.label && allowed && request.Context().Value(issueRequestAccessKey{}) == nil {
								t.Fatal("label authorization did not reuse existing query access")
							}
							if request.Context().Value(pagedMetadataHandoffKey{}) != nil {
								t.Fatal("bounded authorization created a complete paged handoff")
							}
							if statements > 32 {
								t.Fatalf("point authorization exceeded its SQL budget: %d statements", statements)
							}
							release()
							if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
								t.Fatal("authorization leaked work or decoded complete workspace metadata")
							}
						})
					})
				}
			}
			if visibleDenials == 0 {
				t.Fatal("ordinary legacy-denial table never exercised an SQL-visible target")
			}
			t.Run("feature-off-exact-refusal", func(t *testing.T) {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw256_feature_off", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
					t.Fatal(err)
				}
				user := f.principals[2].user
				source := f.probe
				request := f.literalRequest(user, nil, nil)
				request.Method, request.URL.Path = http.MethodGet, "/api/issues/"+public.ID+"/suggestions"
				request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
				request, release := beginRequestResourceReads(request)
				defer release()
				statements := 0
				request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) { statements++ }))
				recorder := httptest.NewRecorder()
				allowed := (&server{store: source}).authorizeWorkspaceRequest(recorder, request, user)
				got := outcome{allowed, recorder.Code, recorder.Body.String()}
				if allowed || recorder.Code != http.StatusForbidden || !bytes.Contains(recorder.Body.Bytes(), []byte("This workspace feature is disabled")) {
					t.Fatalf("feature-off route did not retain its outer refusal: %+v", got)
				}
				if statements > 32 {
					t.Fatalf("feature refusal exceeded its SQL budget: %d statements", statements)
				}
				if request.Context().Value(pagedMetadataHandoffKey{}) != nil {
					t.Fatal("feature-off refusal reached the whole projection")
				}
				release()
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
					t.Fatal("feature-off refusal retained work or decoded complete metadata")
				}
			})
		})
	}
}
