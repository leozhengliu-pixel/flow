package main

import (
	"encoding/json"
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

type pinnedSaveKind string

func (kind pinnedSaveKind) fields(value string) map[string]any {
	fields := map[string]any{}
	if kind != "text" {
		fields["title"] = value
	}
	if kind != "title" {
		fields["content"] = value
	}
	return fields
}

func (kind pinnedSaveKind) body(t *testing.T, value string) string {
	t.Helper()
	return string(mustJSON(t, kind.fields(value)))
}

func TestPinnedSaveAdmission(t *testing.T) {
	for _, kind := range []pinnedSaveKind{"text", "title", "both"} {
		t.Run(string(kind), func(t *testing.T) { testPinnedSaveAdmission(t, kind) })
	}
}

func testPinnedSaveAdmission(t *testing.T, kind pinnedSaveKind) {
	stale := func(value string) string {
		fields := kind.fields(value)
		fields["expectedVersion"] = -1
		return string(mustJSON(t, fields))
	}
	t.Run("slugs", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", kind == "title")
		prefix := "/api/documents/"
		path := prefix + f.doc.ID
		before := decodeRecorder[domain.Document](t, f.get(t.Context(), path), http.StatusOK)
		notices := f.noticeOccurrences(t)
		const rename = `{"title":"Renamed"}`
		renamed := decodeRecorder[domain.Document](t, f.patch(t.Context(), path+"?history=summary", rename), http.StatusOK)
		if renamed.Title != "Renamed" || renamed.Version != before.Version+1 || renamed.Content != before.Content ||
			renamed.SlugID == before.SlugID || !slices.Contains(renamed.PreviousSlugIDs, before.SlugID) {
			t.Fatalf("unexpected rename %+v", renamed)
		}
		if kind == "title" {
			f.drainEvents(t)
			if f.noticeOccurrences(t) <= notices {
				t.Fatal("missing title change notice")
			}
			db := (&scaleDatabase{config: f.config}).sqlDB(t)
			defer db.Close()
			var raw []byte
			ws := f.data.Workspace.URLKey
			if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`), ws, f.project.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var project domain.Project
			if err := json.Unmarshal(raw, &project); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(project.Resources, func(r domain.ProjectResource) bool {
				return r.ID == f.doc.ID && r.Title == "Renamed" && r.URL == "/"+ws+"/document/"+renamed.SlugID
			}) {
				t.Fatal("project link did not follow the rename")
			}
			same := decodeRecorder[domain.Document](t, f.patch(t.Context(), path, rename), http.StatusOK)
			if same.Version != renamed.Version || same.SlugID != renamed.SlugID || !slices.Equal(same.PreviousSlugIDs, renamed.PreviousSlugIDs) {
				t.Fatal("repeated title changed the version or slug history")
			}
		}
		for i, slug := range []string{renamed.SlugID, before.SlugID} {
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			var grant atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "LEFT JOIN auth_sessions s ON s.token_hash=?") {
					grant.Store(true)
				}
			})
			value := []string{"Current", "Former"}[i]
			got := decodeRecorder[domain.Document](t, f.patch(ctx, prefix+slug, kind.body(t, value)), http.StatusOK)
			if !grant.Load() || got.ID != renamed.ID || got.Version != renamed.Version+int64(i+1) || kind != "text" && got.Title != value || kind != "title" && got.Content != value {
				t.Fatalf("slug %q grant=%t doc=%+v", slug, grant.Load(), got)
			}
		}
	})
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
		mixed := kind.fields("Mixed")
		mixed["color"] = "#112233"
		save(string(mustJSON(t, mixed)))
		mixed = kind.fields("Icon")
		mixed["icon"] = "book"
		save(string(mustJSON(t, mixed)))
		limits := defaultAPIRateLimitConfig()
		limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
		prior := f.service.apiRateLimits()
		f.service.apiRateLimiter = newAPIRateLimiter(limits, nil)
		defer func() { f.service.apiRateLimiter = prior }()
		save(kind.body(t, "Within budget"))
		if w := f.patch(t.Context(), path, kind.body(t, "Over budget")); w.Code != http.StatusTooManyRequests {
			t.Fatalf("second request: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("policy_before_dispatch", func(t *testing.T) {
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
				if strings.Contains(q, "FROM document_body_generations g") || kind == "title" && strings.Contains(q, "projects.live") {
					t.Error("handler ran before sign-in refusal")
				}
			})
			w := d.save(ctx, sign, stale("Denied"))
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("want %s, got %d %s", tc.code, w.Code, w.Body.String())
			}
		}
	})
	t.Run("refusals_before_conflict", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey
		client, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Writer", idgen.New("text-editor-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(client)
		refused := stale("Refused")
		check := func(want int, message string) {
			t.Helper()
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			w := d.save(t.Context(), sign, refused)
			if w.Code != want || !strings.Contains(w.Body.String(), message) || want != http.StatusConflict && strings.Contains(w.Body.String(), "VERSION_CONFLICT") {
				t.Fatalf("want %d %q, got %d %s", want, message, w.Code, w.Body.String())
			}
		}
		check(http.StatusConflict, "VERSION_CONFLICT")
		missing := d
		missing.path = "/api/documents/" + idgen.New("missing-")
		if w := missing.save(t.Context(), sign, refused); w.Code != http.StatusNotFound {
			t.Fatalf("missing document: %d %s", w.Code, w.Body.String())
		}
		t.Run("busy", func(t *testing.T) {
			var attempted atomic.Bool
			f.repository.SetWriteCommitForTesting(t, true, func() error {
				// The document save uses MutateWorkspace. Webhook health uses the scoped writer.
				if !calledFrom(".MutateWorkspace") || calledFrom(".MutateWorkspaceScoped") {
					return nil
				}
				attempted.Store(true)
				return store.ErrDatabaseWriteBusy
			}, nil, false)
			w := d.save(t.Context(), sign, kind.body(t, "Busy"))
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
		if got := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, http.StatusOK); got.Content != f.doc.Content || got.Title != f.doc.Title {
			t.Fatal("refused edit changed the stored body")
		}
	})

	t.Run("deleted_workspace", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		peer := openScaleServerTestStore(t, f.config)
		if err := peer.DeleteWorkspace(workspaceFixtureContext(t.Context()), ws); err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = slices.DeleteFunc(f.resources.workspaces, func(key string) bool { return key == ws })
		if w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, stale("Removed")); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "workspace not found") {
			t.Fatalf("removed workspace: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("logout_before_conflict", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		peer := openScaleServerTestStore(t, f.config)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		sign, token := d.session(f.admin)
		var ended atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if (strings.Contains(q, "FROM document_body_generations g") || kind == "title" && strings.Contains(q, "projects.live")) && !ended.Swap(true) {
				if err := peer.Logout(t.Context(), token); err != nil {
					t.Error(err)
				}
			}
		})
		if w := d.save(ctx, sign, stale("Signed out")); !ended.Load() || w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
			t.Fatalf("ended=%t status=%d %s", ended.Load(), w.Code, w.Body.String())
		}
	})

	t.Run("behind_policy", func(t *testing.T) {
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
		if got := decodeRecorder[domain.Document](t, d.save(ctx, sign, kind.body(t, "Allowed")), http.StatusOK); kind != "title" && got.Content != "Allowed" || kind != "text" && got.Title != "Allowed" || !pinned.Load() {
			t.Fatalf("lengthened policy: saved=%q pinned=%t", got.Content, pinned.Load())
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		policy(peer, 30, false)
		if w := d.save(t.Context(), sign, kind.body(t, "Disabled")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "This workspace feature is disabled") {
			t.Fatalf("disabled: %d %s", w.Code, w.Body.String())
		}
		policy(peer, 1, true)
		if w := d.save(t.Context(), sign, stale("Expired")); w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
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
				req := httptest.NewRequest(http.MethodPatch, f.host.URL+"/api/documents/"+f.doc.ID, strings.NewReader(kind.body(t, "No ws")))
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
				if w := badPath.save(argCtx, editorSign, kind.body(t, "Bad ref")); w.Code != http.StatusNotFound {
					t.Errorf("invalid UTF-8 ref returned %d, want 404", w.Code)
				}

				// Disabled documents feature -> 403 with exact message.
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": false}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if w := d.save(t.Context(), editorSign, kind.body(t, "Feature off")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "This workspace feature is disabled") {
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
				if w := d.save(t.Context(), editorSign, kind.body(t, "No MFA")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"mfa_required"`) {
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
				if w := d.save(t.Context(), editorSign, kind.body(t, "No email auth")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"authentication_method_required"`) {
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
				// Admission reads this stamp first on MySQL without triggers, the
				// writer everywhere else. Each refuses in its own words.
				w := d.save(deactCtx, scimSign, kind.body(t, "Deactivated save"))
				var refusal struct{ Error string }
				if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || !flipped.Load() || w.Code != http.StatusForbidden ||
					refusal.Error != "You don't have permission to perform this action" && refusal.Error != "This resource is outside your teams" {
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
				if w := d.save(t.Context(), editorSign, kind.body(t, "Blocked collab body")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"mfa_required"`) {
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
				if w := d.save(t.Context(), editorSign, kind.body(t, "Expired session")); w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
					t.Errorf("expired session: status=%d body=%s", w.Code, w.Body.String())
				}

				// Verify none of the refused saves changed the document.
				saved := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil, ws, http.StatusOK)
				if saved.Title != "Initial doc" || saved.Content != f.doc.Content {
					t.Fatalf("refused save modified document title to %q (wsID=%s)", saved.Title, wsID)
				}
			})
		}
	})

	t.Run("late_checkpoint", func(t *testing.T) {
		f := newCheckpointHTTPFixture(t)
		doc := f.create(t, "Before")
		peer := documentDetailPeer(t, f.db.config, f.db.key)
		peer.store.SetWorkspaceCoordinator(peer.coordinator)
		if err := peer.store.ReloadWorkspaceFromSQLForTesting(t.Context(), f.db.key); err != nil {
			t.Fatal(err)
		}
		attempts := 0
		mux := http.NewServeMux()
		mux.HandleFunc("PATCH /api/documents/{id}", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts == 1 {
				if writeAdmissionFrom(r.Context()) != nil && peer.store.RecordJournalCapture() == store.RecordJournalCaptureTriggers {
					t.Fatal("ordinary save took a grant")
				}
				f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
			} else if writeAdmissionFrom(r.Context()) == nil {
				t.Fatal("checkpoint retry needs a fresh grant")
			}
			peer.updateDocument(w, r)
		})
		handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
		fields := kind.fields("After")
		if kind != "title" {
			fields["expectedVersion"] = doc.Version
		}
		r := httptest.NewRequest(http.MethodPatch, f.path(doc.ID), strings.NewReader(string(mustJSON(t, fields))))
		r.Header.Set("X-Workspace-Key", f.db.key)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.owner.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if kind == "title" {
			got := decodeRecorder[domain.Document](t, w, http.StatusOK)
			if got.Title != "After" || got.Content != checkpointHTTPBase+" first" || got.Version != doc.Version+2 {
				t.Fatalf("late checkpoint %+v", got)
			}
		} else {
			got := decodeRecorder[struct{ Current domain.Document }](t, w, http.StatusConflict).Current
			if got.Title != doc.Title || got.Content != checkpointHTTPBase+" first" || got.Version != doc.Version+1 {
				t.Fatalf("conflict %+v", got)
			}
		}
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != "" {
			t.Fatal("late checkpoint not folded", err)
		}
	})
	t.Run("pending_checkpoint_redis_peer", func(t *testing.T) {
		f := newCheckpointHTTPFixture(t)
		title, original := f.seed(t, "Title")
		revoked := f.grant(t, f.create(t, "Editor"), "editor")
		pending := f.patch(t, f.owner, revoked, f.first, http.StatusAccepted)
		peer := documentDetailPeer(t, f.db.config, f.db.key)
		send := checkpointPatchHandler(t, f, peer)
		w := send(t.Context(), f.owner, title.ID, kind.fields("Edited"))
		if kind == "title" {
			renamed := decodeRecorder[domain.Document](t, w, http.StatusOK)
			if renamed.Title != "Edited" || renamed.Content != checkpointHTTPBase+" first" || renamed.Version != title.Version+2 {
				t.Fatalf("unexpected folded doc: %+v", renamed)
			}
		} else if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, title.ID); w.Code != http.StatusConflict || err != nil || head.Receipt != original.Receipt {
			t.Fatalf("unversioned body status=%d receipt kept=%t err=%v", w.Code, head.Receipt == original.Receipt, err)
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
		fields := kind.fields("Revoked")
		if kind != "title" {
			fields["expectedVersion"] = revoked.Version
		}
		if w := send(ctx, f.viewer, revoked.ID, fields); w.Code != http.StatusForbidden {
			t.Fatalf("revoked checkpoint save returned %d, want 403 (%s)", w.Code, w.Body.String())
		}
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, revoked.ID); !suspended || err != nil || head.Receipt != pending.Receipt {
			t.Fatalf("suspended=%t receipt kept=%t err=%v", suspended, head.Receipt == pending.Receipt, err)
		}
	})
}
