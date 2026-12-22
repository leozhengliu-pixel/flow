package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func testSessionCookieToken(t *testing.T, client *http.Client, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range client.Jar.Cookies(parsed) {
		if c.Name == sessionCookieName {
			return c.Value
		}
	}
	t.Fatal("missing session cookie")
	return ""
}

func testLiveSessionRequest(ws string, user domain.User, token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", ws)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	ctx := context.WithValue(r.Context(), authUserContextKey{}, user)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, ws)
	ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{
		userID:       user.ID,
		sessionToken: token,
	})
	return r.WithContext(ctx)
}

func testLiveAPIKeyRequest(ws string, user domain.User, key domain.APIKey, rawSecret string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", ws)
	if rawSecret != "" {
		r.Header.Set("Authorization", "Bearer "+rawSecret)
	}
	ctx := context.WithValue(r.Context(), authUserContextKey{}, user)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, ws)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, key)
	ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{
		userID: user.ID,
		apiKey: &key,
	})
	return r.WithContext(ctx)
}

func TestRealtimeAccessEndingInvariants(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	s := f.service
	ws := f.data.Workspace.URLKey
	wsID := f.data.Workspace.ID
	pubTeam := f.data.Teams[0].ID
	prvTeam := idgen.New("ae_prv_")
	flipTeam := idgen.New("ae_flip_")
	docID := idgen.New("ae_doc_")
	projID := idgen.New("ae_proj_")
	now := time.Now().UTC().Truncate(time.Second)

	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.ae_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams,
			domain.Team{ID: prvTeam, Key: "AEP", Name: "Private Team", Private: true},
			domain.Team{ID: flipTeam, Key: "AEF", Name: "Flip Team", Private: false},
		)
		data.TeamSettings[prvTeam] = domain.TeamSettings{TeamID: prvTeam, Access: "private"}
		data.TeamSettings[flipTeam] = domain.TeamSettings{TeamID: flipTeam, Access: "open"}
		data.Documents = append(data.Documents, domain.Document{
			ID: docID, SlugID: "ae-doc-slug", Title: "Open Doc", TeamIDs: []string{pubTeam},
			Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		data.Projects = append(data.Projects, domain.Project{
			ID: projID, Name: "Open Project", SlugID: "ae-proj-slug", TeamIDs: []string{pubTeam},
			Creator: &data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetTeamMembership(t.Context(), wsID, prvTeam, f.data.Viewer.ID, "owner", true); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}

	readEpoch := func(workspaceKey string) string {
		t.Helper()
		_, ep, err := repo.LiveAuthzEpoch(t.Context(), workspaceKey)
		if err != nil {
			t.Fatalf("LiveAuthzEpoch(%s): %v", workspaceKey, err)
		}
		return ep
	}

	checkLiveShared := func(r *http.Request, ev domain.RealtimeEvent) (bool, error) {
		frame, handled, err := s.sharedEventFrame(r, ev)
		if handled {
			defer frame.Close()
		}
		if err != nil {
			return false, err
		}
		return frame.Visible(), nil
	}

	authAPIKey := func(workspaceKey, hash string) (store.APIKeyAuthentication, error) {
		var closers []func()
		defer func() {
			for i := len(closers) - 1; i >= 0; i-- {
				closers[i]()
			}
		}()
		ctx := store.WithMetadataOutputOwner(t.Context(), func(fn func()) bool {
			closers = append(closers, fn)
			return true
		})
		return repo.AuthenticateAPIKeyRecord(ctx, workspaceKey, hash, applicationApproved)
	}

	// Base member (not in prvTeam, in pubTeam).
	memberClient, memberUser := resourceAccessScaleJoin(t, f, "Access Member", idgen.New("ae-mem-")+"@example.test", "member", pubTeam)
	memberToken := testSessionCookieToken(t, memberClient, f.host.URL)
	if err := repo.SetSessionAuthentication(t.Context(), memberToken, "password", "", false); err != nil {
		t.Fatal(err)
	}
	memberReq := testLiveSessionRequest(ws, memberUser, memberToken)

	// 1. Issue moved to a private team (epoch(W) moves).
	t.Run("1-issue-moved-to-private-team", func(t *testing.T) {
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Move me", "teamId": pubTeam}, ws, http.StatusCreated)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 101, CreatedAt: now}
		if vis, err := checkLiveShared(memberReq, ev); err != nil || !vis {
			t.Fatalf("before move: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issue.ID, map[string]any{"teamId": prvTeam}, ws, http.StatusOK)
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when issue moves to private team")
		}
		if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		ev2 := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 102, CreatedAt: now}
		if _, oldVis, oldErr := s.legacyPagedRealtimeEvent(memberReq, ev2); oldErr != nil || oldVis {
			t.Fatalf("old path should hide moved issue: vis=%v err=%v", oldVis, oldErr)
		}
		if vis, err := checkLiveShared(memberReq, ev2); err != nil || vis {
			t.Fatalf("live path leaked moved issue: vis=%v err=%v", vis, err)
		}
	})

	// 2. Issue grant removed (epoch(W) moves).
	t.Run("2-issue-grant-removed", func(t *testing.T) {
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Granted private", "teamId": prvTeam}, ws, http.StatusCreated)
		authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+issue.ID+"/permissions", map[string]any{
			"permissions": []map[string]string{{"subjectType": "user", "subjectId": memberUser.ID, "role": "viewer"}},
		}, ws, http.StatusOK)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 103, CreatedAt: now}
		if vis, err := checkLiveShared(memberReq, ev); err != nil || !vis {
			t.Fatalf("before grant removal: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+issue.ID+"/permissions", map[string]any{
			"permissions": []map[string]string{},
		}, ws, http.StatusOK)
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when issue grant is removed")
		}
		ev2 := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 104, CreatedAt: now}
		if _, oldVis, oldErr := s.legacyPagedRealtimeEvent(memberReq, ev2); oldErr != nil || oldVis {
			t.Fatalf("old path should hide ungranted issue: vis=%v err=%v", oldVis, oldErr)
		}
		if vis, err := checkLiveShared(memberReq, ev2); err != nil || vis {
			t.Fatalf("live path leaked ungranted issue: vis=%v err=%v", vis, err)
		}
	})

	// 3. Document restricted (epoch(W) moves).
	t.Run("3-document-restricted", func(t *testing.T) {
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "document.updated", AggregateID: docID, Seq: 105, CreatedAt: now}
		if vis, err := checkLiveShared(memberReq, ev); err != nil || !vis {
			t.Fatalf("before restrict: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "document.updated", docID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Documents {
				if data.Documents[i].ID == docID {
					data.Documents[i].Restricted = true
					data.Documents[i].Permissions = []domain.DocumentPermission{{
						ID: "owner-only", SubjectType: "user", SubjectID: data.Viewer.ID, Role: "owner",
					}}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when document is restricted")
		}
		if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		ev2 := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "document.updated", AggregateID: docID, Seq: 106, CreatedAt: now}
		if _, oldVis, oldErr := s.legacyPagedRealtimeEvent(memberReq, ev2); oldErr != nil || oldVis {
			t.Fatalf("old path should hide restricted document: vis=%v err=%v", oldVis, oldErr)
		}
		if vis, err := checkLiveShared(memberReq, ev2); err != nil || vis {
			t.Fatalf("live path leaked restricted document: vis=%v err=%v", vis, err)
		}
	})

	// 4. Project's teams changed (epoch(W) moves AND record_versions advances).
	t.Run("4-project-teams-changed", func(t *testing.T) {
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "project.updated", AggregateID: projID, Seq: 107, CreatedAt: now}
		if vis, err := checkLiveShared(memberReq, ev); err != nil || !vis {
			t.Fatalf("before project team change: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		beforeVer, err := repo.RealtimeMetadataVersion(t.Context(), ws, store.RecordKey{Kind: "projects", ID: projID})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.updated", projID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID == projID {
					data.Projects[i].TeamIDs = []string{prvTeam}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when project teams change")
		}
		afterVer, err := repo.RealtimeMetadataVersion(t.Context(), ws, store.RecordKey{Kind: "projects", ID: projID})
		if err != nil || afterVer == beforeVer {
			t.Fatalf("expected project record_versions to advance: before=%q after=%q err=%v", beforeVer, afterVer, err)
		}
		if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		ev2 := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "project.updated", AggregateID: projID, Seq: 108, CreatedAt: now}
		if _, oldVis, oldErr := s.legacyPagedRealtimeEvent(memberReq, ev2); oldErr != nil || oldVis {
			t.Fatalf("old path should hide private-team project: vis=%v err=%v", oldVis, oldErr)
		}
		if vis, err := checkLiveShared(memberReq, ev2); err != nil || vis {
			t.Fatalf("live path leaked private-team project: vis=%v err=%v", vis, err)
		}
	})

	// 5. Team made private (epoch(W) moves).
	t.Run("5-team-made-private", func(t *testing.T) {
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Flip team issue", "teamId": flipTeam}, ws, http.StatusCreated)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 109, CreatedAt: now}
		if vis, err := checkLiveShared(memberReq, ev); err != nil || !vis {
			t.Fatalf("before team made private: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "team.updated", flipTeam, nil, func(data *domain.Bootstrap) error {
			for i := range data.Teams {
				if data.Teams[i].ID == flipTeam {
					data.Teams[i].Private = true
				}
			}
			data.TeamSettings[flipTeam] = domain.TeamSettings{TeamID: flipTeam, Access: "private"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when team becomes private")
		}
		if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		ev2 := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: issue.ID, Seq: 110, CreatedAt: now}
		if _, oldVis, oldErr := s.legacyPagedRealtimeEvent(memberReq, ev2); oldErr != nil || oldVis {
			t.Fatalf("old path should hide newly-private team issue: vis=%v err=%v", oldVis, oldErr)
		}
		if vis, err := checkLiveShared(memberReq, ev2); err != nil || vis {
			t.Fatalf("live path leaked newly-private team issue: vis=%v err=%v", vis, err)
		}
	})

	// Shared public issue for principal/credential/session ending tests (#6-#11).
	pubIssue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Public anchor", "teamId": pubTeam}, ws, http.StatusCreated)

	// 6. Member removed (epoch(W) moves).
	t.Run("6-member-removed", func(t *testing.T) {
		rmClient, rmUser := resourceAccessScaleJoin(t, f, "Removed Member", idgen.New("ae-rm-")+"@example.test", "member", pubTeam)
		rmToken := testSessionCookieToken(t, rmClient, f.host.URL)
		if err := repo.SetSessionAuthentication(t.Context(), rmToken, "password", "", false); err != nil {
			t.Fatal(err)
		}
		rmReq := testLiveSessionRequest(ws, rmUser, rmToken)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 111, CreatedAt: now}
		if vis, err := checkLiveShared(rmReq, ev); err != nil || !vis {
			t.Fatalf("before removal: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		if err := repo.RemoveMember(t.Context(), wsID, rmUser.ID); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when member is removed")
		}
		if _, _, err := s.legacyPagedRealtimeEvent(rmReq, ev); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("old path should refuse removed member: err=%v", err)
		}
		if _, err := checkLiveShared(rmReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 112, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("live path should refuse removed member: err=%v", err)
		}
	})

	// 7. Logout (epoch(W) moves; live session access cache relies on logout moving epoch).
	t.Run("7-logout", func(t *testing.T) {
		loClient, loUser := resourceAccessScaleJoin(t, f, "Logout Member", idgen.New("ae-lo-")+"@example.test", "member", pubTeam)
		loToken := testSessionCookieToken(t, loClient, f.host.URL)
		if err := repo.SetSessionAuthentication(t.Context(), loToken, "password", "", false); err != nil {
			t.Fatal(err)
		}
		loReq := testLiveSessionRequest(ws, loUser, loToken)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 113, CreatedAt: now}
		if vis, err := checkLiveShared(loReq, ev); err != nil || !vis {
			t.Fatalf("before logout: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		if err := repo.Logout(t.Context(), loToken); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move on logout")
		}
		if err := s.issueReadCredentialValid(t.Context(), loReq); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("old/connect credential check should refuse logged-out session: err=%v", err)
		}
		if _, err := checkLiveShared(loReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 114, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("live path should refuse logged-out session: err=%v", err)
		}
	})

	// 8. API key revoked (epoch(W) moves).
	t.Run("8-key-revoked", func(t *testing.T) {
		secret := "flow_key_" + idgen.New("rev_")
		key := domain.APIKey{
			ID: idgen.New("ae_key_"), Name: "Revoke Me", SecretHash: secretHash(secret),
			CreatorID: memberUser.ID, SubjectUserID: memberUser.ID, Actor: "user",
			Scopes: []string{"read"}, CreatedAt: now,
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "api_key.created", key.ID, nil, func(data *domain.Bootstrap) error {
			data.APIKeys = append(data.APIKeys, key)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		keyReq := testLiveAPIKeyRequest(ws, memberUser, key, secret)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 115, CreatedAt: now}
		if vis, err := checkLiveShared(keyReq, ev); err != nil || !vis {
			t.Fatalf("before key revoke: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		revokedAt := time.Now().UTC()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "api_key.revoked", key.ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.APIKeys {
				if data.APIKeys[i].ID == key.ID {
					data.APIKeys[i].RevokedAt = &revokedAt
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("expected epoch(W) to move when API key is revoked")
		}
		if _, err := authAPIKey(ws, secretHash(secret)); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("old/connect key auth should refuse revoked key: err=%v", err)
		}
		if _, err := checkLiveShared(keyReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 116, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("live path should refuse revoked API key: err=%v", err)
		}
	})

	// 9. Application suspended or scopes reduced in ANOTHER workspace (epoch(H) moves, epoch(W) stays unchanged).
	t.Run("9-application-suspended-or-scopes-reduced-in-another-workspace", func(t *testing.T) {
		homeData, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Foreign Home", idgen.New("ae-home-"), "us")
		if err != nil {
			t.Fatal(err)
		}
		home := homeData.Workspace.URLKey
		t.Cleanup(func() { _ = repo.DeleteWorkspace(context.Background(), home) })

		// 9a. Cross-workspace OAuth user token: reducing scopes in home workspace H moves only epoch(H).
		oauthApp := domain.OAuthApplication{
			ID: idgen.New("oauth_"), ClientID: idgen.New("flow_client_"), Name: "Foreign OAuth App",
			Scopes: []string{"read", "write"}, PublicEnabled: true, CreatorID: f.data.Viewer.ID, CreatedAt: now, UpdatedAt: now,
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), home, "oauth_app.created", oauthApp.ID, nil, func(data *domain.Bootstrap) error {
			data.OAuthApplications = append(data.OAuthApplications, oauthApp)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		oauthSecret := "flow_oauth_" + idgen.New("tok_")
		authGrant := domain.OAuthAuthorization{
			ID: idgen.New("grant_"), ClientID: oauthApp.ClientID, UserID: memberUser.ID, Scopes: []string{"read"}, CreatedAt: now,
		}
		oauthKey := domain.APIKey{
			ID: idgen.New("ae_okey_"), Name: "Foreign OAuth Token", SecretHash: secretHash(oauthSecret),
			CreatorID: memberUser.ID, SubjectUserID: memberUser.ID, Actor: "user",
			GrantType: "authorization_code", OAuthClientID: oauthApp.ClientID, AuthorizationID: authGrant.ID,
			Scopes: []string{"read"}, CreatedAt: now,
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "oauth_token.created", oauthKey.ID, nil, func(data *domain.Bootstrap) error {
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, authGrant)
			data.APIKeys = append(data.APIKeys, oauthKey)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		oauthReq := testLiveAPIKeyRequest(ws, memberUser, oauthKey, oauthSecret)
		ev := domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 117, CreatedAt: now}
		if vis, err := checkLiveShared(oauthReq, ev); err != nil || !vis {
			t.Fatalf("9a before foreign scope reduction: live vis=%v err=%v", vis, err)
		}
		beforeW, beforeH := readEpoch(ws), readEpoch(home)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), home, "oauth_app.updated", oauthApp.ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.OAuthApplications {
				if data.OAuthApplications[i].ID == oauthApp.ID {
					data.OAuthApplications[i].Scopes = []string{"write"} // drops "read"
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if afterW, afterH := readEpoch(ws), readEpoch(home); afterW != beforeW || afterH == beforeH {
			t.Fatalf("9a expected epoch(H) to move and epoch(W) unchanged: W %s->%s, H %s->%s", beforeW, afterW, beforeH, afterH)
		}
		if _, err := authAPIKey(ws, secretHash(oauthSecret)); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("9a old/connect auth should refuse narrowed foreign OAuth app: err=%v", err)
		}
		if _, err := checkLiveShared(oauthReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 118, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("9a live path should refuse narrowed foreign OAuth app: err=%v", err)
		}

		// 9b. App installation in W registered in another workspace H: removing/suspending the app registration in H moves only epoch(H).
		foreignApp := domain.OAuthApplication{
			ID: idgen.New("oauth_"), ClientID: idgen.New("flow_client_"), Name: "Foreign Installed App",
			Scopes: []string{"read", "write"}, PublicEnabled: true, CreatorID: f.data.Viewer.ID, CreatedAt: now, UpdatedAt: now,
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), home, "oauth_app.created", foreignApp.ID, nil, func(data *domain.Bootstrap) error {
			data.OAuthApplications = append(data.OAuthApplications, foreignApp)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		appInst, err := repo.InstallApplication(store.ContextWithActor(t.Context(), f.data.Viewer), ws, domain.ApplicationInstallation{
			ClientID: foreignApp.ClientID, Name: foreignApp.Name, Active: true, InstalledBy: f.data.Viewer.ID,
			Scopes: []string{"read", "write"}, TeamIDs: []string{pubTeam},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		appSecret := "flow_app_" + idgen.New("tok_")
		appGrant := domain.OAuthAuthorization{
			ID: idgen.New("agrant_"), ClientID: foreignApp.ClientID, UserID: appInst.UserID, Actor: "app", Scopes: []string{"read"}, CreatedAt: now,
		}
		appKey := domain.APIKey{
			ID: idgen.New("ae_akey_"), Name: "Foreign App Key", SecretHash: secretHash(appSecret),
			CreatorID: appInst.UserID, SubjectUserID: appInst.UserID, Actor: "app",
			OAuthClientID: foreignApp.ClientID, AuthorizationID: appGrant.ID,
			Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{pubTeam}, CreatedAt: now,
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "api_key.created", appKey.ID, nil, func(data *domain.Bootstrap) error {
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, appGrant)
			data.APIKeys = append(data.APIKeys, appKey)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		appAuth, err := authAPIKey(ws, secretHash(appSecret))
		if err != nil {
			t.Fatalf("9b initial app auth failed: %v", err)
		}
		appReq := testLiveAPIKeyRequest(ws, appAuth.User, appAuth.Key, appSecret)
		if vis, err := checkLiveShared(appReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 119, CreatedAt: now}); err != nil || !vis {
			t.Fatalf("9b before foreign app deletion/suspension: live vis=%v err=%v", vis, err)
		}
		beforeW, beforeH = readEpoch(ws), readEpoch(home)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), home, "oauth_app.deleted", foreignApp.ID, nil, func(data *domain.Bootstrap) error {
			filtered := data.OAuthApplications[:0]
			for _, a := range data.OAuthApplications {
				if a.ID != foreignApp.ID {
					filtered = append(filtered, a)
				}
			}
			data.OAuthApplications = filtered
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if afterW, afterH := readEpoch(ws), readEpoch(home); afterW != beforeW || afterH == beforeH {
			t.Fatalf("9b expected epoch(H) to move and epoch(W) unchanged: W %s->%s, H %s->%s", beforeW, afterW, beforeH, afterH)
		}
		if _, err := authAPIKey(ws, secretHash(appSecret)); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("9b old/connect auth should refuse deleted/suspended foreign app: err=%v", err)
		}
		if _, err := checkLiveShared(appReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 120, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("9b live path should refuse deleted/suspended foreign app: err=%v", err)
		}
	})

	// 10. Session older than session duration policy (both policy change moving epoch(W) AND clock crossing expiresAt with no epoch move).
	t.Run("10-session-older-than-session-duration-policy", func(t *testing.T) {
		// 10a. Policy tightened: 2-day-old session allowed at 30 days, denied when sessionDurationDays drops to 1 (epoch(W) moves).
		durClient, durUser := resourceAccessScaleJoin(t, f, "Duration Member", idgen.New("ae-dur-")+"@example.test", "member", pubTeam)
		durToken := testSessionCookieToken(t, durClient, f.host.URL)
		if err := repo.SetSessionAuthentication(t.Context(), durToken, "password", "", false); err != nil {
			t.Fatal(err)
		}
		if err := repo.BackdateSessionForTesting(t.Context(), durToken, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		durReq := testLiveSessionRequest(ws, durUser, durToken)
		if vis, err := checkLiveShared(durReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 121, CreatedAt: now}); err != nil || !vis {
			t.Fatalf("10a before policy tightening: live vis=%v err=%v", vis, err)
		}
		before := readEpoch(ws)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.SessionDurationDays = 1
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = repo.MutateWorkspace(workspaceFixtureContext(context.Background()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.SessionDurationDays = 30
				return nil
			})
		})
		if after := readEpoch(ws); after == before {
			t.Fatal("10a expected epoch(W) to move when sessionDurationDays changes")
		}
		// Check live path FIRST before EnforceSessionDuration deletes the auth_sessions row.
		if _, err := checkLiveShared(durReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 122, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("10a live path should refuse session older than sessionDurationDays: err=%v", err)
		}
		if err := repo.EnforceSessionDuration(t.Context(), durToken, 1); !errors.Is(err, store.ErrAuthExpired) {
			t.Fatalf("10a old/connect duration check should refuse old session: err=%v", err)
		}

		// 10b. Clock crossing created_at + sessionDurationDays (NO epoch move; enforced by expiresAt in EventAccess).
		clkClient, clkUser := resourceAccessScaleJoin(t, f, "Clock Member", idgen.New("ae-clk-")+"@example.test", "member", pubTeam)
		clkToken := testSessionCookieToken(t, clkClient, f.host.URL)
		if err := repo.SetSessionAuthentication(t.Context(), clkToken, "password", "", false); err != nil {
			t.Fatal(err)
		}
		// sessionDurationDays is currently 1 (24h). Backdate so deadline is ~800ms from now while auth_sessions.expires_at stays 30d away.
		if err := repo.BackdateSessionForTesting(t.Context(), clkToken, 24*time.Hour-800*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		created, err := repo.SessionCreatedAt(t.Context(), clkToken)
		if err != nil {
			t.Fatal(err)
		}
		deadline := created.Add(24 * time.Hour)
		clkReq := testLiveSessionRequest(ws, clkUser, clkToken)
		if vis, err := checkLiveShared(clkReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 123, CreatedAt: now}); err != nil || !vis {
			t.Fatalf("10b before clock deadline: live vis=%v err=%v", vis, err)
		}
		beforeClk := readEpoch(ws)
		if wait := time.Until(deadline.Add(40 * time.Millisecond)); wait > 0 {
			time.Sleep(wait)
		}
		if afterClk := readEpoch(ws); afterClk != beforeClk {
			t.Fatalf("10b expected NO epoch move when clock crosses session duration: %s -> %s", beforeClk, afterClk)
		}
		if _, err := checkLiveShared(clkReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 124, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("10b live path should refuse cached session once expiresAt passes: err=%v", err)
		}
		if err := repo.EnforceSessionDuration(t.Context(), clkToken, 1); !errors.Is(err, store.ErrAuthExpired) {
			t.Fatalf("10b old/connect duration check should refuse clock-expired session: err=%v", err)
		}
		// Restore 30d duration for subtest 11.
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.SessionDurationDays = 30
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 11. Sign-in method no longer allowed (epoch(W) moves; shared connect-path workspaceAuthenticationFailure refuses).
	t.Run("11-sign-in-method-no-longer-allowed", func(t *testing.T) {
		authClient, authUserObj := resourceAccessScaleJoin(t, f, "Auth Method Member", idgen.New("ae-auth-")+"@example.test", "member", pubTeam)
		authToken := testSessionCookieToken(t, authClient, f.host.URL)
		if err := repo.SetSessionAuthentication(t.Context(), authToken, "password", "", false); err != nil {
			t.Fatal(err)
		}
		authReq := testLiveSessionRequest(ws, authUserObj, authToken)
		if vis, err := checkLiveShared(authReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 125, CreatedAt: now}); err != nil || !vis {
			t.Fatalf("11 before disabling email auth: live vis=%v err=%v", vis, err)
		}
		t.Cleanup(func() {
			_ = repo.MutateWorkspace(workspaceFixtureContext(context.Background()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.EmailAuthEnabled = true
				data.WorkspaceSettings.RequireTwoFactor = false
				data.IdentityProviders = nil
				return nil
			})
		})

		// 11a. Disable emailAuthEnabled -> moves epoch(W) -> refused.
		before := readEpoch(ws)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.EmailAuthEnabled = false
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if after := readEpoch(ws); after == before {
			t.Fatal("11a expected epoch(W) to move when emailAuthEnabled changes")
		}
		authState, err := repo.SessionAuthentication(t.Context(), authToken)
		if err != nil {
			t.Fatal(err)
		}
		if fail := s.workspaceAuthenticationFailure(t.Context(), ws, domain.Bootstrap{Workspace: domain.Workspace{URLKey: ws}, WorkspaceSettings: domain.WorkspaceSettings{EmailAuthEnabled: false, GoogleAuthEnabled: true}}, "member", policyPrincipal{auth: authState, found: true}, false); fail == nil {
			t.Fatal("11a connect-path validator should refuse password session when emailAuthEnabled=false")
		}
		if _, err := checkLiveShared(authReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 126, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("11a live path should refuse password session when emailAuthEnabled=false: err=%v", err)
		}

		// 11b. Re-enable email auth, enforce an enterprise IdP -> moves epoch(W) -> refused.
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "identity_provider.updated", "idp_enforced", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.EmailAuthEnabled = true
			data.IdentityProviders = []domain.IdentityProvider{{
				ID: "idp_enforced", Type: "oidc", Issuer: "https://idp.example.test", Enabled: true, Enforced: true,
			}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if fail := s.workspaceAuthenticationFailure(t.Context(), ws, domain.Bootstrap{Workspace: domain.Workspace{URLKey: ws}, WorkspaceSettings: domain.WorkspaceSettings{EmailAuthEnabled: true, GoogleAuthEnabled: true}}, "member", policyPrincipal{auth: authState, found: true}, false); fail == nil {
			t.Fatal("11b connect-path validator should refuse password session when enterprise IdP is enforced")
		}
		if _, err := checkLiveShared(authReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 127, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("11b live path should refuse password session when enterprise IdP is enforced: err=%v", err)
		}

		// 11c. Clear enforced IdP, require 2FA -> moves epoch(W) -> refused on both shared and dedicated notification events.
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
			data.IdentityProviders = nil
			data.WorkspaceSettings.RequireTwoFactor = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := checkLiveShared(authReq, domain.RealtimeEvent{ID: idgen.New("ev_"), Type: "issue.updated", AggregateID: pubIssue.ID, Seq: 128, CreatedAt: now}); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("11c live path should refuse non-MFA session when requireTwoFactor=true: err=%v", err)
		}
		// Dedicated live event path must enforce the exact same policy.
		_, _, _, dedErr := s.liveDedicatedEvent(authReq, domain.RealtimeEvent{
			ID: idgen.New("ev_"), Type: "presence.updated", Payload: json.RawMessage(`{"presence":[]}`), CreatedAt: now,
		})
		if !errors.Is(dedErr, store.ErrAuthForbidden) {
			t.Fatalf("11c live dedicated path should refuse non-MFA session when requireTwoFactor=true: err=%v", dedErr)
		}
	})
}
