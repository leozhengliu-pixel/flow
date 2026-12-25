package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPinnedSaveAdmission(t *testing.T) {
	t.Run("mixed_and_limited", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		path := "/api/documents/" + f.doc.ID
		save := func(body string) {
			t.Helper()
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			var granted atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "LEFT JOIN auth_sessions s ON s.token_hash=?") {
					granted.Store(true)
				}
			})
			if w := f.patch(ctx, path, body); !granted.Load() || w.Code != http.StatusOK {
				t.Fatalf("grant=%t status=%d %s", granted.Load(), w.Code, w.Body.String())
			}
		}
		save(`{"title":"Mixed","content":"Title and body"}`)
		save(`{"icon":"book","content":"Icon and body"}`)
		limits := defaultAPIRateLimitConfig()
		limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
		prior := f.service.apiRateLimits()
		f.service.apiRateLimiter = newAPIRateLimiter(limits, nil)
		defer func() { f.service.apiRateLimiter = prior }()
		save(`{"content":"Within budget"}`)
		if w := f.patch(t.Context(), path, `{"content":"Over budget"}`); w.Code != http.StatusTooManyRequests {
			t.Fatalf("second request: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("text_policy_before_dispatch", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey
		client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("text-policy-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(client)
		if err := f.repository.SetSessionAuthentication(t.Context(), token, "password", "", false); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			email bool
			code  string
		}{{false, "authentication_method_required"}, {true, "mfa_required"}} {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.EmailAuthEnabled = tc.email
				data.WorkspaceSettings.RequireTwoFactor = true
				data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": false}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM document_body_generations g") {
					t.Error("handler ran before sign-in refusal")
				}
			})
			w := d.save(ctx, sign, `{"content":"Denied","expectedVersion":-1}`)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("want %s, got %d %s", tc.code, w.Code, w.Body.String())
			}
		}
	})
	t.Run("text_refusals_before_conflict", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey
		client, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Writer", idgen.New("text-editor-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(client)
		const stale = `{"content":"Refused","expectedVersion":-1}`
		check := func(want int, message string) {
			t.Helper()
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			w := d.save(t.Context(), sign, stale)
			if w.Code != want || !strings.Contains(w.Body.String(), message) || want != http.StatusConflict && strings.Contains(w.Body.String(), "VERSION_CONFLICT") {
				t.Fatalf("want %d %q, got %d %s", want, message, w.Code, w.Body.String())
			}
		}
		check(http.StatusConflict, "VERSION_CONFLICT")
		missing := d
		missing.path = "/api/documents/" + idgen.New("missing-")
		if w := missing.save(t.Context(), sign, stale); w.Code != http.StatusNotFound {
			t.Fatalf("missing document: %d %s", w.Code, w.Body.String())
		}
		t.Run("busy", func(t *testing.T) {
			var attempted atomic.Bool
			f.repository.SetWriteCommitForTesting(t, true, func() error { attempted.Store(true); return store.ErrDatabaseWriteBusy }, nil, false)
			w := d.save(t.Context(), sign, `{"content":"Busy"}`)
			if !attempted.Load() || w.Code != http.StatusServiceUnavailable {
				t.Fatalf("attempted=%t status=%d %s", attempted.Load(), w.Code, w.Body.String())
			}
		})
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "document.restricted", f.doc.ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Documents {
				if data.Documents[i].ID == f.doc.ID {
					data.Documents[i].Restricted = true
					data.Documents[i].Permissions = nil
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		check(http.StatusForbidden, "")
		if err := f.repository.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
			t.Fatal(err)
		}
		check(http.StatusForbidden, "You don't have access to this workspace")
		if err := f.repository.Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		check(http.StatusUnauthorized, "")
		if got := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, http.StatusOK); got.Content != f.doc.Content {
			t.Fatal("refused edit changed the stored body")
		}
	})

	t.Run("text_deleted_workspace", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		peer := openScaleServerTestStore(t, f.config)
		if err := peer.DeleteWorkspace(workspaceFixtureContext(t.Context()), ws); err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = slices.DeleteFunc(f.resources.workspaces, func(key string) bool { return key == ws })
		if w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, `{"content":"Removed","expectedVersion":-1}`); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "workspace not found") {
			t.Fatalf("removed workspace: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("text_logout_before_conflict", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		peer := openScaleServerTestStore(t, f.config)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(f.admin)
		var ended atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM document_body_generations g") && !ended.Swap(true) {
				if err := peer.Logout(t.Context(), token); err != nil {
					t.Error(err)
				}
			}
		})
		if w := d.save(ctx, sign, `{"content":"Signed out","expectedVersion":-1}`); !ended.Load() || w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
			t.Fatalf("ended=%t status=%d %s", ended.Load(), w.Code, w.Body.String())
		}
	})

	t.Run("text_behind_policy", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("text-age-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(client)
		policy := func(repo *store.SQLiteStore, days int, enabled bool) {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.SessionDurationDays = days
				data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": enabled}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		policy(f.repository, 1, false)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.BackdateSessionForTesting(t.Context(), token, 5*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		peer := openScaleServerTestStore(t, f.config)
		policy(peer, 30, true)
		var pinned atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=?") {
				pinned.Store(true)
			}
		})
		if got := decodeRecorder[domain.Document](t, d.save(ctx, sign, `{"content":"Allowed"}`), http.StatusOK); got.Content != "Allowed" || !pinned.Load() {
			t.Fatalf("lengthened policy: saved=%q pinned=%t", got.Content, pinned.Load())
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		policy(peer, 30, false)
		if w := d.save(t.Context(), sign, `{"content":"Disabled"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "This workspace feature is disabled") {
			t.Fatalf("disabled: %d %s", w.Code, w.Body.String())
		}
		policy(peer, 1, true)
		if w := d.save(t.Context(), sign, `{"content":"Expired","expectedVersion":-1}`); w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
			t.Fatalf("expired: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("deactivated_and_auth_checks", func(t *testing.T) {
		for _, mode := range []string{"solo", "redis"} {
			t.Run(mode, func(t *testing.T) {
				f := newPinnedRequestFixture(t, mode)
				ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID
				editorClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("pinned-ed-")+"@example.test", "member", f.teamID)
				d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
				editorSign, editorToken := d.session(editorClient)

				// Missing workspace -> 404.
				req := httptest.NewRequest(http.MethodPatch, f.host.URL+"/api/documents/"+f.doc.ID, strings.NewReader(`{"title":"No ws"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Workspace-Key", "nonexistent-workspace-key")
				req.Header.Set("Origin", f.host.URL)
				editorSign(req)
				rec := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "workspace not found") {
					t.Errorf("missing workspace: %d %s", rec.Code, rec.Body.String())
				}

				// Invalid UTF-8 path -> 404 and never sent to SQL.
				badPath := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/%FF"}
				argCtx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
					for _, arg := range args {
						if s, ok := arg.(string); ok && !utf8.ValidString(s) {
							t.Errorf("invalid UTF-8 sent to SQL %s", query)
						}
					}
				})
				if w := badPath.save(argCtx, editorSign, `{"title":"Bad ref"}`); w.Code != http.StatusNotFound {
					t.Errorf("invalid UTF-8 ref returned %d, want 404", w.Code)
				}

				// Disabled documents feature -> 403 with exact message.
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": false}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if w := d.save(t.Context(), editorSign, `{"title":"Feature off"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "This workspace feature is disabled") {
					t.Errorf("disabled feature: %d %s", w.Code, w.Body.String())
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": true}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// 2FA required -> 403 with code mfa_required.
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if w := d.save(t.Context(), editorSign, `{"title":"No MFA"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"mfa_required"`) {
					t.Errorf("require 2FA: %d %s", w.Code, w.Body.String())
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = false
					data.WorkspaceSettings.EmailAuthEnabled = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// Disallowed auth method -> 403 with code authentication_method_required.
				if w := d.save(t.Context(), editorSign, `{"title":"No email auth"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"authentication_method_required"`) {
					t.Errorf("email auth off: %d %s", w.Code, w.Body.String())
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.EmailAuthEnabled = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// Deactivated account (auth_users.active=0 via SCIM deprovisioning in another
				// workspace while membership in this workspace stays active), flipped post-
				// authenticateSession right before readSavePrincipal -> 403 and no commit.
				ws2Key := idgen.New("pinned-ws2-")
				ws2 := authRequest[domain.Bootstrap](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces",
					map[string]any{"name": "Second WS", "urlKey": ws2Key, "tutorial": false}, "", http.StatusCreated)
				f.resources.workspaces = append(f.resources.workspaces, ws2.Workspace.URLKey)
				scimEmail := idgen.New("pinned-scim-") + "@example.test"
				scimCreated, err := f.repository.CreateSCIMUser(t.Context(), ws2.Workspace.ID, store.SCIMUserInput{
					ExternalID: scimEmail, UserName: scimEmail, Email: scimEmail, DisplayName: "SCIM Editor", Active: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				f.resources.users = append(f.resources.users, scimCreated.User)
				magic := authRequest[map[string]any](t, authClient(t), http.MethodPost, f.host.URL+"/api/auth/magic-link",
					map[string]string{"email": scimEmail}, "", http.StatusOK)
				loginToken, _ := magic["loginToken"].(string)
				if loginToken == "" {
					t.Fatal("expected dev loginToken for SCIM user")
				}
				scimClient := authClient(t)
				authRequest[domain.AuthSession](t, scimClient, http.MethodPost, f.host.URL+"/api/auth/token-login",
					map[string]any{"email": scimEmail, "authToken": loginToken, "service": "email"}, "", http.StatusOK)
				invites := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/invitations",
					map[string]any{"emails": []string{scimEmail}, "role": "member", "teamIds": []string{f.teamID}}, "", http.StatusCreated)
				authRequest[domain.WorkspaceMembership](t, scimClient, http.MethodPost, f.host.URL+"/api/invitations/accept",
					map[string]string{"token": invites[0].Token}, "", http.StatusOK)
				scimSign, _ := d.session(scimClient)
				var flipped atomic.Bool
				deactCtx := store.WithSQLStatementObserver(t.Context(), func(query string) {
					if strings.Contains(query, "FROM workspace_states CROSS JOIN record_journal_mode") && !flipped.Swap(true) {
						if _, err := f.repository.DeprovisionSCIMUser(t.Context(), ws2.Workspace.ID, scimCreated.User.ID); err != nil {
							t.Errorf("deprovision SCIM user: %v", err)
						}
					}
				})
				if w := d.save(deactCtx, scimSign, `{"title":"Deactivated save"}`); !flipped.Load() || w.Code != http.StatusForbidden {
					t.Errorf("deactivated user: flipped=%t status=%d body=%s", flipped.Load(), w.Code, w.Body.String())
				}
				if _, status, err := f.repository.WorkspaceRole(t.Context(), wsID, scimCreated.User.ID); err != nil || status != "active" {
					t.Errorf("expected ws1 membership to remain active while account is deactivated: status=%q err=%v", status, err)
				}

				// Active collaboration body generation with denied caller (2FA required)
				// must return 403+mfa_required before CRDT merge (not 409).
				if err := f.repository.RegisterDocumentBodyGeneration(t.Context(), ws, f.doc.ID, firstNonEmpty(f.doc.CollaborationID, f.doc.ID), nil); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if w := d.save(t.Context(), editorSign, `{"content":"Blocked collab body"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"mfa_required"`) {
					t.Errorf("collab body denied caller: %d %s", w.Code, w.Body.String())
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// Expired session (backdated past SessionDurationDays) -> 401 + Set-Cookie clear.
				if err := f.repository.BackdateSessionForTesting(t.Context(), editorToken, 40*24*time.Hour); err != nil {
					t.Fatal(err)
				}
				if w := d.save(t.Context(), editorSign, `{"title":"Expired session"}`); w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
					t.Errorf("expired session: status=%d body=%s", w.Code, w.Body.String())
				}

				// Verify none of the refused saves changed the document.
				saved := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil, ws, http.StatusOK)
				if saved.Title != "Initial doc" {
					t.Fatalf("refused save modified document title to %q (wsID=%s)", saved.Title, wsID)
				}
			})
		}
	})

	// pending checkpoint on Redis lagging peer with blocked refresh (200) vs revoked (403, receipt kept).
	t.Run("pending_checkpoint_redis_peer", func(t *testing.T) {
		f := newCheckpointHTTPFixture(t)
		title, _ := f.seed(t, "Title")
		revoked := f.grant(t, f.create(t, "Editor"), "editor")
		pending := f.patch(t, f.owner, revoked, f.first, http.StatusAccepted)
		peer := documentDetailPeer(t, f.db.config, f.db.key)
		mux := http.NewServeMux()
		mux.HandleFunc("PATCH /api/documents/{id}", peer.updateDocument)
		handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
		send := func(ctx context.Context, client *http.Client, id string, body map[string]any) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.path(id), strings.NewReader(string(mustJSON(t, body))))
			r.Header.Set("X-Workspace-Key", f.db.key)
			r.Header.Set("Content-Type", "application/json")
			for _, cookie := range client.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		w := send(t.Context(), f.owner, title.ID, map[string]any{"title": "Text only"})
		renamed := decodeRecorder[domain.Document](t, w, http.StatusOK)
		if renamed.Title != "Text only" || renamed.Content != checkpointHTTPBase+" first" || renamed.Version != title.Version+2 {
			t.Fatalf("unexpected folded doc: %+v", renamed)
		}
		suspended := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if !suspended && strings.HasPrefix(query, "SELECT workspace_key,document_id,receipt,sequence_no") {
				suspended = true
				if err := f.db.repo.SuspendMember(t.Context(), f.db.workspaceID, f.db.users[1].ID); err != nil {
					t.Error(err)
				}
			}
		})
		if w := send(ctx, f.viewer, revoked.ID, map[string]any{"title": "Revoked"}); w.Code != http.StatusForbidden {
			t.Fatalf("revoked checkpoint save returned %d, want 403 (%s)", w.Code, w.Body.String())
		}
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, revoked.ID); !suspended || err != nil || head.Receipt != pending.Receipt {
			t.Fatalf("suspended=%t receipt kept=%t err=%v", suspended, head.Receipt == pending.Receipt, err)
		}
	})
}
