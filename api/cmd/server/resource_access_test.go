package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func resourceAccessScaleFixture(t *testing.T, repo *store.SQLiteStore) scalePlatformFixture {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	svc := &server{store: repo, uploadPath: t.TempDir()}
	host := httptest.NewServer(newTestHandler(t, svc))
	t.Cleanup(host.Close)
	return scaleCreateFixture(t, repo, svc, host)
}

func resourceAccessScaleJoin(t *testing.T, f scalePlatformFixture, name, email, role string, teams ...string) (*http.Client, domain.User) {
	t.Helper()
	client, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, name, email)
	invites := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.data.Workspace.URLKey+"/invitations", map[string]any{"emails": []string{user.Email}, "role": role, "teamIds": teams}, "", http.StatusCreated)
	authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, f.host.URL+"/api/invitations/accept", map[string]string{"token": invites[0].Token}, "", http.StatusOK)
	return client, user
}

func scaleKey(t *testing.T, f scalePlatformFixture, scopes, teamIDs []string) string {
	t.Helper()
	input := map[string]any{"name": fmt.Sprintf("P03 key %d", time.Now().UnixNano()), "scopes": scopes}
	if teamIDs != nil {
		input["teamIds"] = teamIDs
	}
	return authRequest[struct{ Secret string }](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", input, f.data.Workspace.URLKey, http.StatusCreated).Secret
}

func resourceAccessScaleRead(t *testing.T, f scalePlatformFixture, client *http.Client, token, method, path, workspace string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("X-Workspace-Key", workspace)
	r.Header.Set("X-Request-ID", "scale-p03-differential")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if client != nil {
		origin, _ := url.Parse(f.host.URL)
		for _, cookie := range client.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w
}

func TestScaleResourceAccessGolden(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			ctx := context.Background()
			suffix := fmt.Sprint(time.Now().UnixNano())
			public := "p03-public-" + suffix
			private := "p03-private-" + suffix
			child := "p03-child-" + suffix
			retired := "p03-retired-" + suffix
			archived := "p03-archived-" + suffix
			now := time.Now().UTC()
			err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p03.seeded", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: public, Key: "P3O"}, domain.Team{ID: private, Key: "P3P", Private: true}, domain.Team{ID: child, Key: "P3C"}, domain.Team{ID: retired, Key: "P3R", RetiredAt: &now}, domain.Team{ID: archived, Key: "P3A", ArchivedAt: &now})
				data.TeamSettings[public] = domain.TeamSettings{TeamID: public, Access: "public"}
				data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
				data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: private, Access: "public"}
				data.Projects = append(data.Projects,
					domain.Project{ID: "p03-open", Name: "Open", SlugID: "renamed-000000000003", PreviousSlugIDs: []string{"old-name"}, TeamIDs: []string{public}, DependencyIDs: []string{"p03-secret", "P03-SECRET", "p03-mixed", "missing"}, Initiatives: []string{"p03-hidden"}, IssueCount: 99, Lead: &data.Viewer, Comments: []domain.Comment{{ID: "comment", Body: "Full body", User: data.Viewer, Reactions: map[string][]string{"like": {data.Viewer.ID}}}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "revision", Description: "Earlier body", Author: data.Viewer}}},
					domain.Project{ID: "p03-secret", Name: "Secret", SlugID: "secret-000000000004", TeamIDs: []string{private}},
					domain.Project{ID: "p03-mixed", TeamIDs: []string{public, private}},
					domain.Project{ID: "p03-unscoped", TeamIDs: []string{}, DependencyIDs: []string{}},
					domain.Project{ID: "p03-child", TeamIDs: []string{child}},
					domain.Project{ID: "p03-retired", TeamIDs: []string{retired}},
					domain.Project{ID: "p03-archived-team", TeamIDs: []string{archived}},
					domain.Project{ID: "p03-archived", TeamIDs: []string{public}, ArchivedAt: &now},
					domain.Project{ID: "p03-alias", SlugID: "project-alias"},
					domain.Project{ID: "p03-alias-selected", PreviousSlugIDs: []string{"project-alias"}, TeamIDs: []string{public}},
				)
				data.Initiatives = append(data.Initiatives,
					domain.Initiative{ID: "p03-linked", Name: "Linked", SlugID: "linked-000000000005", PreviousSlugIDs: []string{"old-initiative"}, ProjectIDs: []string{"p03-open", "p03-secret", "missing"}, ParentInitiativeIDs: []string{"p03-hidden", "p03-parent", "missing"}, ContributingTeamIDs: []string{public, private}, Creator: data.Viewer, Owner: &data.Viewer, Comments: []domain.Comment{{ID: "ic", Body: "Initiative discussion", User: data.Viewer}}, DescriptionHistory: []domain.InitiativeDescriptionRevision{{ID: "ih", Description: "Prior initiative", Editor: data.Viewer}}},
					domain.Initiative{ID: "p03-hidden", ProjectIDs: []string{"p03-secret"}},
					domain.Initiative{ID: "p03-parent", ProjectIDs: []string{"p03-open"}},
					domain.Initiative{ID: "p03-shell", ProjectIDs: []string{}, ParentInitiativeIDs: []string{}},
					domain.Initiative{ID: "p03-lead", LeadTeamID: private, ProjectIDs: []string{"p03-open"}},
					domain.Initiative{ID: "p03-contributing", ContributingTeamIDs: []string{public}},
					domain.Initiative{ID: "p03-unscoped-project", ProjectIDs: []string{"p03-unscoped"}},
					domain.Initiative{ID: "p03-alias", SlugID: "initiative-alias"},
					domain.Initiative{ID: "p03-alias-selected", PreviousSlugIDs: []string{"initiative-alias"}, ProjectIDs: []string{"p03-open"}},
				)
				data.InitiativeRelations = append(data.InitiativeRelations, domain.InitiativeRelation{ID: "legacy-parent", Type: "parent", InitiativeID: "p03-linked", RelatedInitiativeID: "p03-shell"})
				data.Favorites = append(data.Favorites, domain.Favorite{ID: "p03-favorite", UserID: data.Viewer.ID, ResourceType: "initiative", ResourceID: "p03-linked"})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, private, f.data.Viewer.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			member, memberUser := resourceAccessScaleJoin(t, f, "P03 member", "p03-member-"+suffix+"@example.com", "member", public)
			outsideAdmin, outsideAdminUser := resourceAccessScaleJoin(t, f, "P03 outside admin", "p03-admin-"+suffix+"@example.com", "admin", public)
			guest, _ := resourceAccessScaleJoin(t, f, "P03 guest", "p03-guest-"+suffix+"@example.com", "guest", public, private)
			inherited, _ := resourceAccessScaleJoin(t, f, "P03 inherited", "p03-inherited-"+suffix+"@example.com", "member", private)
			sharedGuest, sharedUser := resourceAccessScaleJoin(t, f, "P03 shared guest", "p03-shared-"+suffix+"@example.com", "guest", public)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "P03 shared private issue", "teamId": private, "projectId": "p03-secret"}, workspace, http.StatusCreated)
			authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": sharedUser.ID, "role": "viewer"}}}, workspace, http.StatusOK)
			otherWorkspace := "p03-other-" + suffix
			if _, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "P03 other", otherWorkspace, "us"); err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, otherWorkspace)
			if _, err := repo.ReplaceTeamDefaultFavorites(ctx, workspace, public, []domain.TeamDefaultFavorite{{ResourceType: "initiative", ResourceID: "p03-parent"}}); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetTeamDefaultFavoriteOverride(ctx, workspace, memberUser.ID, "initiative", "p03-parent", true); err != nil {
				t.Fatal(err)
			}
			unrestricted := scaleKey(t, f, []string{"read"}, nil)
			legacyScopes := scaleKey(t, f, nil, nil)
			emptyScopes := scaleKey(t, f, []string{}, nil)
			selected := scaleKey(t, f, []string{"read"}, []string{public})
			empty := "p03-selected-empty-" + suffix
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p03.seeded", "", nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "p03-selected-empty", Name: "P03 persisted selected empty", SecretHash: secretHash(empty), CreatorID: f.data.Viewer.ID, Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.host.URL+"/api/oauth-applications", map[string]any{"name": "P03 application", "scopes": []string{"read", "initiative:read"}, "supportsClientCredentials": true}, workspace, http.StatusCreated)
			appRead := applicationFormToken(t, f.host, app, "read", http.StatusOK).Token
			appToken := applicationFormToken(t, f.host, app, "read initiative:read", http.StatusOK)
			appInitiatives := appToken.Token
			f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{workspace, appToken.Subject})
			principals := []struct {
				name   string
				client *http.Client
				token  string
			}{
				{"admin-member", f.admin, ""}, {"admin-private-outsider", outsideAdmin, ""}, {"member-private-outsider", member, ""},
				{"guest-explicit-teams", guest, ""}, {"subteam-inheritance", inherited, ""},
				{"guest-explicit-issue-grant", sharedGuest, ""},
				{"key-unrestricted", nil, unrestricted}, {"key-selected-set", nil, selected}, {"key-selected-empty", nil, empty},
				{"key-legacy-nil-scopes", nil, legacyScopes}, {"key-empty-scopes", nil, emptyScopes},
				{"app-read", nil, appRead}, {"app-initiative-read", nil, appInitiatives},
			}
			paths := []string{}
			for _, id := range []string{"p03-open", "renamed-000000000003", "stale-000000000003", "000000000003", "old-name", "p03-secret", "p03-mixed", "p03-unscoped", "p03-child", "p03-retired", "p03-archived-team", "p03-archived", "project-alias", "missing"} {
				paths = append(paths, "/api/projects/"+id)
			}
			for _, id := range []string{"p03-linked", "linked-000000000005", "stale-000000000005", "old-initiative", "p03-hidden", "p03-parent", "p03-shell", "p03-lead", "p03-contributing", "p03-unscoped-project", "initiative-alias", "missing"} {
				paths = append(paths, "/api/initiatives/"+id)
			}
			paths = append(paths, "/api/projects/p03-open%2Fmissing")
			const privateMember = "200 200 200 200 200 200 200 200 200 403 403 200 200 403   200 200 200 200 200 200 200 200 200 200 200 403   404"
			const outsider = "200 200 200 200 200 403 200 200 403 403 403 200 200 403   200 200 200 200 403 200 200 403 200 200 200 403   404"
			const selectedPublic = "200 200 200 200 200 403 200 404 403 403 403 200 200 403   200 200 200 200 403 200 404 403 404 404 200 403   404"
			const noScope = "401 401 401 401 401 401 401 401 401 401 401 401 401 401   401 401 401 401 401 401 401 401 401 401 401 401   401"
			// The three groups are projects, initiatives and the escaped slash.
			status := map[string]string{
				"admin-member": privateMember, "admin-private-outsider": outsider, "member-private-outsider": outsider,
				"guest-explicit-teams":       "200 200 200 200 200 200 200 200 403 403 403 200 200 403   403 403 403 403 403 403 403 403 403 403 403 403   404",
				"subteam-inheritance":        privateMember,
				"guest-explicit-issue-grant": "200 200 200 200 200 403 200 200 403 403 403 200 200 403   403 403 403 403 403 403 403 403 403 403 403 403   404",
				"key-unrestricted":           privateMember,
				"key-selected-set":           selectedPublic,
				"key-selected-empty":         "403 403 403 403 403 403 403 404 403 403 403 403 404 403   403 403 403 403 403 403 404 403 403 404 404 403   403",
				"key-legacy-nil-scopes":      privateMember,
				"key-empty-scopes":           noScope,
				"app-read":                   noScope,
				"app-initiative-read":        selectedPublic,
			}
			check := func(t *testing.T, client *http.Client, token, row string) {
				t.Helper()
				codes := strings.Fields(row)
				if len(codes) != len(paths) {
					t.Fatalf("status row has %d outcomes for %d paths", len(codes), len(paths))
				}
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					for i, path := range paths {
						got := resourceAccessScaleRead(t, f, client, token, method, path, workspace)
						if strconv.Itoa(got.Code) != codes[i] {
							t.Errorf("%s %s: status %d, want %s", method, path, got.Code, codes[i])
						}
						if method != http.MethodGet || got.Code != http.StatusOK {
							continue
						}
						want := path[strings.LastIndexByte(path, '/')+1:]
						switch {
						case i < 5:
							want = "p03-open"
						case want == "project-alias":
							want = "p03-alias"
						case i >= 14 && i < 18:
							want = "p03-linked"
						case want == "initiative-alias":
							want = "p03-alias"
						}
						if want == "p03-alias" && (token == selected || token == appInitiatives) {
							want = "p03-alias-selected"
						}
						if item := decodeInto[struct{ ID string }](t, got.Body.Bytes()); item.ID != want {
							t.Errorf("%s resolved %q, want %q", path, item.ID, want)
						}
					}
				}
			}
			for _, state := range []string{"warm", "reloaded"} {
				if state == "reloaded" {
					if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
						t.Fatal(err)
					}
				}
				for _, principal := range principals {
					t.Run(state+"/"+principal.name, func(t *testing.T) {
						check(t, principal.client, principal.token, status[principal.name])
					})
				}
			}
			got := resourceAccessScaleRead(t, f, member, "", http.MethodGet, "/api/projects/p03-open", workspace)
			project := decodeInto[domain.Project](t, got.Body.Bytes())
			if got.Code != http.StatusOK || project.IssueCount != 0 || !slices.Equal(project.DependencyIDs, []string{"p03-mixed"}) || !slices.Equal(project.Initiatives, []string{"p03-hidden"}) || project.Lead == nil || project.Lead.ID != f.data.Viewer.ID || len(project.Comments) != 1 || project.Comments[0].Body != "Full body" || len(project.DescriptionRevisions) != 1 || project.DescriptionRevisions[0].Author.ID != f.data.Viewer.ID {
				t.Fatalf("project status=%d count=%d dependencies=%v initiatives=%v lead=%v comments=%d revisions=%d", got.Code, project.IssueCount, project.DependencyIDs, project.Initiatives, project.Lead != nil, len(project.Comments), len(project.DescriptionRevisions))
			}
			got = resourceAccessScaleRead(t, f, nil, selected, http.MethodGet, "/api/projects/p03-open", workspace)
			if project := decodeInto[domain.Project](t, got.Body.Bytes()); got.Code != http.StatusOK || len(project.Initiatives) != 0 || !slices.Equal(project.TeamIDs, []string{public}) {
				t.Fatalf("selected project status=%d teams=%v initiatives=%v", got.Code, project.TeamIDs, project.Initiatives)
			}
			if got := resourceAccessScaleRead(t, f, member, "", http.MethodGet, "/api/projects/p03-open", "does-not-exist"); got.Code != http.StatusNotFound {
				t.Fatalf("cross-workspace request: %d", got.Code)
			}
			if got := resourceAccessScaleRead(t, f, member, "", http.MethodGet, "/api/projects/p03-open", otherWorkspace); got.Code != http.StatusForbidden {
				t.Fatalf("existing foreign workspace: %d", got.Code)
			}
			if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, private, outsideAdminUser.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			t.Run("admin-after-private-team-grant", func(t *testing.T) {
				check(t, outsideAdmin, "", privateMember)
			})
		})
	}
}

func TestScaleNarrowResourceRoutes(t *testing.T) {
	for _, check := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api/projects/id", true}, {http.MethodHead, "/api/initiatives/slug", true},
		{http.MethodPatch, "/api/projects/id", false}, {http.MethodPost, "/api/initiatives/id", false},
		{http.MethodGet, "/api/projects", false}, {http.MethodGet, "/api/projects/id/comments", false},
		{http.MethodGet, "/api/project-milestones/id", false}, {http.MethodGet, "/api/documents/id", false},
	} {
		if _, _, got := recordAccessRoute(httptest.NewRequest(check.method, check.path, nil)); got != check.want {
			t.Fatalf("route %s %s = %v", check.method, check.path, got)
		}
	}
}

func TestScaleResourceReadHandoffRevocation(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		ctx := context.Background()
		err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p03.seeded", "", nil, func(data *domain.Bootstrap) error {
			data.Teams = append(data.Teams, domain.Team{ID: "p03-revoke", Private: true})
			data.TeamSettings["p03-revoke"] = domain.TeamSettings{TeamID: "p03-revoke", Access: "private"}
			data.Projects = append(data.Projects, domain.Project{ID: "p03-revoke", TeamIDs: []string{"p03-revoke"}})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		member, user := resourceAccessScaleJoin(t, f, "P03 revoke", fmt.Sprintf("p03-revoke-%d@example.com", time.Now().UnixNano()), "member", "p03-revoke")
		const path = "/api/projects/p03-revoke"
		if before := resourceAccessScaleRead(t, f, member, "", http.MethodGet, path, workspace); before.Code != http.StatusOK {
			t.Fatalf("member could not read the project before revocation: %d %s", before.Code, before.Body)
		}
		r := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
		r.SetPathValue("id", "p03-revoke")
		r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, user))
		r.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range member.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		r, release := beginRequestResourceReads(r)
		defer release()
		if !f.service.resourceAllowed(r, workspace, user.ID) {
			t.Fatal("initial membership denied")
		}
		if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, "p03-revoke", user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		f.service.getProjectRecord(w, r)
		// The handed-off detail still needs live authorization at delivery.
		if w.Code != http.StatusForbidden {
			t.Fatalf("retained detail survived revocation: %d %s", w.Code, w.Body)
		}
		if next := resourceAccessScaleRead(t, f, member, "", http.MethodGet, path, workspace); next.Code != http.StatusForbidden {
			t.Fatalf("next request survived revocation: %d", next.Code)
		}
	}
}

func TestResourceReadDeliveryRechecksAdmittedAPIKey(t *testing.T) {
	db := newScaleDatabase(t)
	repo, owner, actor := db.repo, db.users[0], db.users[1]
	if !repo.RecordJournalReady() {
		t.Fatal("serving store opened without journal capture")
	}
	service := &server{store: repo}
	const id, slug, description = "key-delivery-project", "renamed-000000000003", "Key delivery detail"
	var teamID string
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.key_delivery_project", id, nil, func(data *domain.Bootstrap) error {
		teamID = data.Teams[0].ID
		data.Projects = append(data.Projects, domain.Project{ID: id, SlugID: slug, PreviousSlugIDs: []string{"previous-name"}, TeamIDs: []string{teamID}, Description: description})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}", service.getProjectRecord)

	for _, change := range []string{"actor", "usage", "metadata", "subject", "scopes", "scope-removed", "teams", "revocation"} {
		t.Run(change, func(t *testing.T) {
			keyID := "key-delivery-" + change
			bearer := "test-bearer-" + change
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.key_delivery", id, nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, domain.APIKey{ID: keyID, CreatorID: owner.ID, SecretHash: secretHash(bearer), Scopes: []string{"read"}, TeamRestriction: "all"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, err := repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil || before == "" {
				t.Fatalf("read admitted authorization epoch: %q, %v", before, err)
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects/"+slug, nil)
			r.Header.Set("X-Workspace-Key", db.key)
			r.Header.Set("Authorization", "Bearer "+bearer)
			// Keep automatic usage logging out of the interleaving below.
			r, release := beginRequestResourceReads(r)
			defer release()
			lookups := 0
			w := httptest.NewRecorder()
			service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if change == "actor" {
					r.Header.Del("Authorization")
					r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, actor))
				}
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
					if !strings.Contains(query, "FROM api_key_lookup locator") {
						return
					}
					lookups++
					if lookups != 1 || change == "actor" {
						return
					}
					if change == "metadata" {
						writeUnrelatedAgentSkill(t, db, "during-project-delivery")
						return
					}
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.key_delivery_update", keyID, nil, func(data *domain.Bootstrap) error {
						for i := range data.APIKeys {
							key := &data.APIKeys[i]
							if key.ID != keyID {
								continue
							}
							switch change {
							case "usage":
								key.LastUsedAt = new(time.Now().UTC())
							case "subject":
								key.SubjectUserID = actor.ID
							case "scopes":
								key.Scopes = []string{"read", "write"}
							case "scope-removed":
								key.Scopes = []string{"create_issues"}
							case "teams":
								key.TeamRestriction, key.TeamIDs = "selected", []string{teamID}
							case "revocation":
								key.RevokedAt = new(time.Now().UTC())
							}
							return nil
						}
						return fmt.Errorf("fixture key missing")
					}); err != nil {
						t.Fatal(err)
					}
				}))
				mux.ServeHTTP(w, r)
			})).ServeHTTP(w, r)
			want := http.StatusForbidden
			if change == "actor" || change == "usage" || change == "metadata" {
				want = http.StatusOK
			}
			if w.Code != want || strings.Contains(w.Body.String(), description) != (want == http.StatusOK) {
				t.Fatalf("project delivery status=%d, want %d: %.200s", w.Code, want, w.Body)
			}
			if lookups != 1 {
				t.Fatalf("delivery checked credential %d times, want one live check", lookups)
			}
			after, err := repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil || (before != after) != (want == http.StatusForbidden) {
				t.Fatalf("authorization epoch after %s: %q -> %q, %v", change, before, after, err)
			}
		})
	}
}

func TestScaleResourceAccessPeerRevocation(t *testing.T) {
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	admin := f.admin
	suffix := fmt.Sprint(time.Now().UnixNano())
	workspace := f.data.Workspace.URLKey
	team := authRequest[domain.Team](t, admin, http.MethodPost, peers.first.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "P03 peer private", "key": "P03", "private": true}, "", http.StatusCreated)
	project := authRequest[domain.Project](t, admin, http.MethodPost, peers.first.URL+"/api/projects", map[string]any{"name": "P03 peer project", "teamIds": []string{team.ID}}, workspace, http.StatusCreated)
	member, user := resourceAccessScaleJoin(t, f, "P03 peer member", "p03-peer-member-"+suffix+"@example.com", "member", team.ID)
	for _, name := range []string{"P03 peer first edit", "P03 peer second edit"} {
		authRequest[domain.Project](t, admin, http.MethodPatch, peers.first.URL+"/api/projects/"+project.ID, map[string]any{"name": name}, workspace, http.StatusOK)
		for _, origin := range []string{peers.first.URL, peers.second.URL} {
			got := authRequest[domain.Project](t, member, http.MethodGet, origin+"/api/projects/"+project.ID, nil, workspace, http.StatusOK)
			if got.ID != project.ID || got.Name != name || !slices.Equal(got.TeamIDs, []string{team.ID}) {
				t.Fatalf("peer did not serve committed project %s %q", project.ID, name)
			}
		}
	}
	authRequest[any](t, admin, http.MethodPut, peers.first.URL+"/api/workspaces/"+workspace+"/teams/"+team.ID+"/members/"+user.ID, map[string]any{"member": false, "role": "member"}, "", http.StatusNoContent)
	authRequest[any](t, member, http.MethodGet, peers.second.URL+"/api/projects/"+project.ID, nil, workspace, http.StatusForbidden)
}
