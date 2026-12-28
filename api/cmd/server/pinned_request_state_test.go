package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPinnedRequestStateChanges(t *testing.T) {

	// state changes between BeginIssueReadSnapshot and the dropped
	// stamp checks in directorySnapshot (document), resolveAccess/projectReadStamp
	// (list) and beginIssueSnapshotAuthorization (issue write).
	t.Run("state_change_after_snapshot_stamp", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID

		// (a) Document: member suspended right after snapshot stamp -> live check refuses (403/404).
		memberClient, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S7 Doc", idgen.New("case7-doc-")+"@example.test", "member", f.teamID)
		memberSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		var suspended atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_memberships ") && strings.Contains(q, "JOIN auth_users ") && strings.Contains(q, "FROM team_memberships ") && !suspended.Swap(true) {
				if err := f.repository.SuspendMember(t.Context(), wsID, member.ID); err != nil {
					t.Errorf("suspend member: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !suspended.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("doc suspended: suspended=%t status=%d body=%s", suspended.Load(), rec.Code, rec.Body.String())
		}

		// (b) Project list: member suspended right after snapshot stamp -> live check refuses (403).
		listClient, listMember := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S7 List", idgen.New("case7-list-")+"@example.test", "member", f.teamID)
		listSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(listClient)
		suspended.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_memberships ") && strings.Contains(q, "JOIN auth_users ") && strings.Contains(q, "FROM team_memberships ") && !suspended.Swap(true) {
				if err := f.repository.SuspendMember(t.Context(), wsID, listMember.ID); err != nil {
					t.Errorf("suspend list member: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		listSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !suspended.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("list suspended: suspended=%t status=%d body=%s", suspended.Load(), rec.Code, rec.Body.String())
		}

		// (c) Issue write: member suspended right after snapshot stamp -> refuses (403) and does not write.
		issueClient, issueMember := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S7 Issue", idgen.New("case7-issue-")+"@example.test", "member", f.teamID)
		issueSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(issueClient)
		suspended.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_memberships WHERE workspace_id=") && !suspended.Swap(true) {
				if err := f.repository.SuspendMember(t.Context(), wsID, issueMember.ID); err != nil {
					t.Errorf("suspend issue member: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"Should fail"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		issueSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !suspended.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("issue suspended: suspended=%t status=%d body=%s", suspended.Load(), rec.Code, rec.Body.String())
		}
		gotIssue := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+f.issue.ID, nil, ws, http.StatusOK)
		if gotIssue.Title != "Initial issue" {
			t.Errorf("suspended issue edit wrote title %q", gotIssue.Title)
		}
	})

	// state change between first principal read and dropped second
	// principal read, plus qualification: API keys, chat identities and apps
	// keep the old path; filtered team slices never leak as full membership.
	t.Run("principal_state_change_and_qualifications", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID

		// Create a private team + private project + private document.
		privTeam := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": "Private S8", "key": "PS8", "private": true}, "", http.StatusCreated)
		privProj := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": "Private S8 Proj", "teamIds": []string{privTeam.ID}}, ws, http.StatusCreated)
		privDoc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]any{"title": "Private S8 Doc", "content": "Secret", "teamIds": []string{privTeam.ID}}, ws, http.StatusCreated)
		memberClient, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S8 Member", idgen.New("case8-mem-")+"@example.test", "member", privTeam.ID)
		memberSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}

		// (a) Remove member from private team right after IssueQueryAccess (before documentDetailViewer):
		// live delivery check sees epoch bump -> retries -> 404 on private doc!
		var removed atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM auth_session_security WHERE token_hash=") && !removed.Swap(true) {
				db := (&scaleDatabase{config: f.config}).sqlDB(t)
				defer db.Close()
				if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
					`DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`), wsID, privTeam.ID, member.ID); err != nil {
					t.Errorf("remove team membership: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+privDoc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !removed.Load() || rec.Code != http.StatusNotFound {
			t.Errorf("private doc after team removal: removed=%t status=%d body=%s", removed.Load(), rec.Code, rec.Body.String())
		}

		// (b) Same for project list: private project must not appear after team removal!
		addDB := (&scaleDatabase{config: f.config}).sqlDB(t)
		_, addErr := addDB.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
			`INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`),
			wsID, privTeam.ID, member.ID, time.Now().UTC().Format(time.RFC3339Nano))
		addDB.Close()
		if addErr != nil {
			t.Fatal(addErr)
		}
		removed.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM auth_session_security WHERE token_hash=") && !removed.Swap(true) {
				db := (&scaleDatabase{config: f.config}).sqlDB(t)
				defer db.Close()
				if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
					`DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`), wsID, privTeam.ID, member.ID); err != nil {
					t.Errorf("remove team membership for list: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !removed.Load() || rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), privProj.ID) {
			t.Errorf("list leaked private project after removal: removed=%t status=%d contains=%t", removed.Load(), rec.Code, strings.Contains(rec.Body.String(), privProj.ID))
		}

		// (c) Personal API key must keep the old path.
		createdKey := authRequest[struct {
			Secret string `json:"secret"`
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
			map[string]any{"name": "S8 Key", "scopes": []string{"read"}}, ws, http.StatusCreated)
		for _, path := range []string{"/api/documents/" + f.doc.ID, "/api/projects"} {
			r := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
			r.Header.Set("X-Workspace-Key", ws)
			r.Header.Set("Authorization", "Bearer "+createdKey.Secret)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("API key GET %s: status=%d body=%s", path, w.Code, w.Body.String())
			}
		}

		// (d) Chat identity must keep the old path.
		chatCtx := withChatIdentityAuthentication(t.Context(), domain.ChatIdentity{
			UserID: f.data.Viewer.ID, AuthProvider: "password", AuthenticatedAt: time.Now().UTC(),
		})
		if w := f.get(chatCtx, "/api/projects"); w.Code != http.StatusOK {
			t.Fatalf("chat GET /api/projects: %d %s", w.Code, w.Body.String())
		}
	})

	// policy/MFA/IDP/session-duration/session/workspace changes between
	// admission and delivery on document and project list; plus Round 2 limits:
	// issue reads keep repeated policy check, and chat identities keep repeated
	// policy check (catching wall-clock chat MFA expiry with unchanged epoch).
	t.Run("policy_change_and_route_limits", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey

		// (a) Issue read (GET /api/issue-records) MUST still repeat authorizeAuthenticationPolicy!
		secCount, idpCount := 0, 0
		obsCtx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM auth_session_security WHERE token_hash=") {
				secCount++
			}
			if strings.Contains(q, "r.field='identityProviders'") {
				idpCount++
			}
		})
		if w := f.get(obsCtx, "/api/issue-records"); w.Code != http.StatusOK {
			t.Fatalf("GET /api/issue-records: %d %s", w.Code, w.Body.String())
		}
		if secCount < 2 || idpCount < 2 {
			t.Errorf("issue read did not repeat authentication policy: sec=%d idp=%d (want >=2 each)", secCount, idpCount)
		}

		// Join both members BEFORE turning RequireTwoFactor ON (admin has no MFA).
		memberClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S9 Mem", idgen.New("case9-mem-")+"@example.test", "member", f.teamID)
		memberSign, memberToken := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		editorClient, editorUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S9 Chat", idgen.New("case9-chat-")+"@example.test", "member", f.teamID)
		editorSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(editorClient)

		// (b) Project list: RequireTwoFactor turned ON between admission and delivery -> 403 mfa_required!
		var toggled atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM issue_records") && !toggled.Swap(true) {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = true
					return nil
				}); err != nil {
					t.Errorf("enable 2FA: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !toggled.Load() || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"mfa_required"`) {
			t.Errorf("list RequireTwoFactor mid-read: toggled=%t status=%d body=%s", toggled.Load(), rec.Code, rec.Body.String())
		}

		// (c) Chat identity with MFA verified at admission that ages out by wall clock
		// before delivery WITHOUT moving workspace_authz_epochs -> MUST still refuse 403 mfa_required!
		mfaAt := time.Now().UTC()
		var aged atomic.Bool
		chatIdentity := domain.ChatIdentity{
			UserID: editorUser.ID, AuthProvider: "password", AuthenticatedAt: time.Now().UTC(), MFAVerifiedAt: &mfaAt,
		}
		chatCtx := withChatIdentityAuthentication(t.Context(), chatIdentity)
		chatCtx = store.WithSQLStatementObserver(chatCtx, func(q string) {
			if strings.Contains(q, "FROM issue_records") && !aged.Swap(true) {
				// Age out chat MFA in place without touching SQL (epoch unchanged).
				mfaAt = time.Now().UTC().Add(-40 * 24 * time.Hour)
			}
		})
		req = httptest.NewRequestWithContext(chatCtx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		editorSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !aged.Load() || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"mfa_required"`) {
			t.Errorf("chat MFA wall-clock expiry: aged=%t status=%d body=%s", aged.Load(), rec.Code, rec.Body.String())
		}

		// (d) Disable 2FA, verify auth_session_security provider change + enforced IDP + session logout + shortened duration.
		if err := f.repository.SetSessionAuthentication(t.Context(), memberToken, "password", "", true); err != nil {
			t.Fatal(err)
		}
		// While 2FA is ON, clear MFA on auth_session_security mid-read -> epoch moves -> 403 mfa_required!
		toggled.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM issue_records") && !toggled.Swap(true) {
				if err := f.repository.SetSessionAuthentication(t.Context(), memberToken, "password", "", false); err != nil {
					t.Errorf("clear session MFA: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !toggled.Load() || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"mfa_required"`) {
			t.Errorf("session MFA revoked mid-read: toggled=%t status=%d body=%s", toggled.Load(), rec.Code, rec.Body.String())
		}

		// Turn 2FA off, backdate session by 5 days, shorten sessionDurationDays to 1 mid-read -> 401 + Set-Cookie clear!
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.RequireTwoFactor = false
			data.WorkspaceSettings.SessionDurationDays = 30
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.BackdateSessionForTesting(t.Context(), memberToken, 5*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		toggled.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM issue_records") && !toggled.Swap(true) {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.SessionDurationDays = 1
					return nil
				}); err != nil {
					t.Errorf("shorten sessionDurationDays: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !toggled.Load() || rec.Code != http.StatusUnauthorized {
			t.Errorf("sessionDurationDays shortened mid-read: toggled=%t status=%d body=%s", toggled.Load(), rec.Code, rec.Body.String())
		}

		// Logout mid-read on document GET -> live SessionValid refuses 403!
		logoutClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S9 Out", idgen.New("case9-out-")+"@example.test", "member", f.teamID)
		logoutSign, logoutToken := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(logoutClient)
		toggled.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !toggled.Swap(true) {
				if err := f.repository.Logout(t.Context(), logoutToken); err != nil {
					t.Errorf("logout: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		logoutSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !toggled.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("logout mid-doc-read: toggled=%t status=%d body=%s", toggled.Load(), rec.Code, rec.Body.String())
		}
	})

	// keep LAST delivery check and drop earlier one in getDocument.
	// Proves: (a) unrelated moved policy retries to 200 (not 503!),
	// (b) revoked session / suspended member / deleted workspace refuse 403,
	// (c) offloaded revision body still validates AFTER reading metadata_blobs.
	t.Run("last_delivery_retry_and_offloaded_revocation", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID

		// (a) Unrelated policy epoch bump right after team_default_favorites (between snapshot read and final check):
		// retryIssueRead must rerun on a fresh snapshot and return 200 OK (no 503!).
		var bumped atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !bumped.Swap(true) {
				db := (&scaleDatabase{config: f.config}).sqlDB(t)
				defer db.Close()
				if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
					`UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?`), wsID); err != nil {
					t.Errorf("bump epoch: %v", err)
				}
			}
		})
		if w := f.get(ctx, "/api/documents/"+f.doc.ID); !bumped.Load() || w.Code != http.StatusOK {
			t.Fatalf("moved policy should retry to 200: bumped=%t status=%d body=%s", bumped.Load(), w.Code, w.Body.String())
		}

		// (b) Member suspended before final delivery check -> retries -> 403!
		memberClient, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S10 Mem", idgen.New("case10-mem-")+"@example.test", "member", f.teamID)
		memberSign, memberToken := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		bumped.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !bumped.Swap(true) {
				if err := f.repository.SuspendMember(t.Context(), wsID, member.ID); err != nil {
					t.Errorf("suspend member: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !bumped.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("suspended member: bumped=%t status=%d body=%s", bumped.Load(), rec.Code, rec.Body.String())
		}

		// (c) Session revoked before final delivery check -> 403!
		revClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S10 Rev", idgen.New("case10-rev-")+"@example.test", "member", f.teamID)
		revSign, revToken := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(revClient)
		_ = memberToken
		bumped.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !bumped.Swap(true) {
				if err := f.repository.Logout(t.Context(), revToken); err != nil {
					t.Errorf("logout: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		revSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !bumped.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("revoked session: bumped=%t status=%d body=%s", bumped.Load(), rec.Code, rec.Body.String())
		}

		// (d) Offloaded revision body: revoke session AFTER initial check while reading metadata_blobs ->
		// encodeDocumentVersion MUST still call validateDocumentDetailDelivery and abort!
		now := time.Now().UTC().Truncate(time.Second)
		started := now.Add(-time.Hour)
		oldBody := strings.Repeat("Offloaded revision body text. ", 200)
		offDocID := idgen.New("doc-off-")
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.offload_doc", offDocID, nil, func(data *domain.Bootstrap) error {
			data.Documents = append(data.Documents, domain.Document{
				ID: offDocID, SlugID: offDocID, Title: "Offloaded doc", Content: "Current",
				Creator: data.Viewer, TeamIDs: []string{f.teamID}, CreatedAt: now, UpdatedAt: now, Version: 1,
				Revisions: []domain.DocumentRevision{
					{ID: idgen.New("rev-new-"), DocumentID: offDocID, Title: "Offloaded doc", Content: "Current", Author: data.Viewer, CreatedAt: now, StartedAt: &started},
					{ID: idgen.New("rev-old-"), DocumentID: offDocID, Title: "Old", Content: oldBody, Author: data.Viewer, CreatedAt: now.Add(-2 * time.Hour), StartedAt: &started},
				},
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		offClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S10 Off", idgen.New("case10-off-")+"@example.test", "member", f.teamID)
		offSign, offToken := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(offClient)
		// Open a second coordinated server with ContentCacheBytes=1 so the
		// offloaded revision body is guaranteed to load from metadata_blobs.
		offCfg := f.config
		offCfg.ContentCacheBytes = 1
		offRepo := openScaleServerTestStore(t, offCfg)
		offRepo.SetWorkspaceCoordinator(f.service.coordinator)
		offSvc := &server{store: offRepo, uploadPath: t.TempDir(), coordinator: f.service.coordinator, coordinationContext: f.service.coordinationContext}
		offHandler := newTestHandler(t, offSvc)
		var blobHit atomic.Bool
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM metadata_blobs") && !blobHit.Swap(true) {
				if err := f.repository.Logout(t.Context(), offToken); err != nil {
					t.Errorf("logout during blob read: %v", err)
				}
			}
		})
		aborted := false
		var offStatus int
		var offBody string
		func() {
			defer func() {
				if r := recover(); r == http.ErrAbortHandler {
					aborted = true
				} else if r != nil {
					panic(r)
				}
			}()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+offDocID, nil)
			req.Header.Set("X-Workspace-Key", ws)
			offSign(req)
			rec := httptest.NewRecorder()
			offHandler.ServeHTTP(rec, req)
			offStatus, offBody = rec.Code, rec.Body.String()
		}()
		if !blobHit.Load() || strings.Contains(offBody, oldBody[:100]) {
			t.Errorf("offloaded revocation leaked or missed blob: blobHit=%t aborted=%t status=%d", blobHit.Load(), aborted, offStatus)
		}
		if offRepo.DocumentCheckpointsAvailable() {
			if !aborted {
				t.Errorf("streaming offloaded revocation did not abort: status=%d", offStatus)
			}
		} else if aborted || offStatus != http.StatusForbidden {
			t.Errorf("buffered offloaded revocation: aborted=%t status=%d body=%s", aborted, offStatus, offBody)
		}

		// (e) Deleted workspace before final delivery check -> 403!
		fDel := newPinnedRequestFixture(t, "redis")
		delWS, delWSID := fDel.data.Workspace.URLKey, fDel.data.Workspace.ID
		var deleted atomic.Bool
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !deleted.Swap(true) {
				db := (&scaleDatabase{config: fDel.config}).sqlDB(t)
				defer db.Close()
				if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(fDel.config.Driver,
					`DELETE FROM workspace_states WHERE workspace_id=?`), delWSID); err != nil {
					t.Errorf("delete workspace: %v", err)
				}
			}
		})
		if w := fDel.get(ctx, "/api/documents/"+fDel.doc.ID); !deleted.Load() || w.Code != http.StatusForbidden {
			t.Errorf("deleted workspace (%s): deleted=%t status=%d body=%s", delWS, deleted.Load(), w.Code, w.Body.String())
		}
	})

	// policy change after exact save invalidates kept resident policy stamp!
	t.Run("policy_change_after_kept_stamp", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey
		memberClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S11 Mem", idgen.New("case11-mem-")+"@example.test", "member", f.teamID)
		memberSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, `{"title":"Keep stamp save","content":"Kept body"}`); w.Code != http.StatusOK {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
		if w := f.get(t.Context(), "/api/documents/"+f.doc.ID); w.Code != http.StatusOK {
			t.Fatalf("GET after save: %d %s", w.Code, w.Body.String())
		}
		// Now change policy in SQL directly on another store handle (so local resident
		// policy still holds old RequireTwoFactor=false at the old stamp, while SQL moves ahead).
		peer := openScaleServerTestStore(t, f.config)
		if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.RequireTwoFactor = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Next read on f must see the new SQL stamp, miss the kept resident policy, and refuse 403 mfa_required!
		req := httptest.NewRequest(http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"mfa_required"`) {
			t.Errorf("stale resident policy after peer policy change: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	// invisible document shadows visible document's former slug, plus
	// state change restricting the document mid-read.
	t.Run("invisible_slug_fallback_and_midread_restrict", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey
		privTeam := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": "Private S12", "key": "PS12", "private": true}, "", http.StatusCreated)
		memberClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S12 Mem", idgen.New("case12-mem-")+"@example.test", "member", f.teamID)
		memberSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)

		sharedSlug := "shared-slug-s12"
		now := time.Now().UTC().Truncate(time.Second)
		invisDoc := domain.Document{
			ID: idgen.New("doc-invis-"), SlugID: sharedSlug, Title: "Invisible Current", Content: "Hidden",
			Creator: f.data.Viewer, TeamIDs: []string{privTeam.ID}, Restricted: true, CreatedAt: now, UpdatedAt: now, Version: 1,
		}
		visDoc := domain.Document{
			ID: idgen.New("doc-vis-"), SlugID: "visible-new-slug-s12", PreviousSlugIDs: []string{sharedSlug},
			Title: "Visible Former", Content: "Shown",
			Creator: f.data.Viewer, TeamIDs: []string{f.teamID}, CreatedAt: now, UpdatedAt: now, Version: 1,
		}
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.slug_shadow", "", nil, func(data *domain.Bootstrap) error {
			// Put invisible current-slug doc BEFORE visible former-slug doc.
			data.Documents = append([]domain.Document{invisDoc, visDoc}, data.Documents...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		{
			req := httptest.NewRequest(http.MethodGet, f.host.URL+"/api/documents/"+sharedSlug, nil)
			req.Header.Set("X-Workspace-Key", ws)
			memberSign(req)
			rec := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET shadowed slug: status=%d body=%s", rec.Code, rec.Body.String())
			}
			var got domain.Document
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != visDoc.ID {
				t.Fatalf("got doc %s (%s), want visible former %s", got.ID, got.Title, visDoc.ID)
			}
		}

		// State change: restrict visDoc mid-read -> live epoch check retries -> 404!
		var restricted atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM team_default_favorites") && !restricted.Swap(true) {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "document.restricted", visDoc.ID, nil, func(data *domain.Bootstrap) error {
					for i := range data.Documents {
						if data.Documents[i].ID == visDoc.ID {
							data.Documents[i].Restricted = true
						}
					}
					return nil
				}); err != nil {
					t.Errorf("restrict doc: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/documents/"+visDoc.ID, nil)
		req.Header.Set("X-Workspace-Key", ws)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !restricted.Load() || rec.Code != http.StatusNotFound {
			t.Errorf("restricted doc mid-read: restricted=%t status=%d body=%s", restricted.Load(), rec.Code, rec.Body.String())
		}
	})

	// issue modified/deleted between admission and FOR UPDATE lock;
	// non-plain edits keep the seed read.
	t.Run("direct_lock_state_change_and_nonplain", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey

		// (a) Non-plain edit (stateId set) must NOT use direct lock!
		stateID := f.issue.State.ID
		if w := f.patch(t.Context(), "/api/issue-records/"+f.issue.ID, fmt.Sprintf(`{"title":"With state","stateId":%q}`, stateID)); w.Code != http.StatusOK {
			t.Fatalf("non-plain issue edit: %d %s", w.Code, w.Body.String())
		}

		// (b) Concurrent title/version change between admission and FOR UPDATE lock:
		// stale expectedVersion must return 409 Conflict!
		current := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+f.issue.ID, nil, ws, http.StatusOK)
		var bumped atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			// The direct lock is the writer's first statement on the issue.
			// Any later one would wait for this request's own row lock.
			if strings.Contains(q, "SELECT id,data FROM issue_records") && strings.HasSuffix(q, " FOR UPDATE") && !bumped.Swap(true) {
				if w := f.patch(t.Context(), "/api/issue-records/"+f.issue.ID, `{"title":"Concurrent title"}`); w.Code != http.StatusOK {
					t.Errorf("concurrent issue edit failed: %d %s", w.Code, w.Body.String())
				}
			}
		})
		if f.config.Driver != "sqlite" {
			// On SQLite, lockSQLiteOAuthWriter already holds the single writer lock before rows.load.
			w := f.patch(ctx, "/api/issue-records/"+f.issue.ID, fmt.Sprintf(`{"title":"Stale edit","expectedVersion":%d}`, current.Version))
			if !bumped.Load() || w.Code != http.StatusConflict {
				t.Errorf("stale expectedVersion: bumped=%t status=%d body=%s", bumped.Load(), w.Code, w.Body.String())
			}
		}

		// (c) Issue deleted between admission (grantWrite) and write tx -> returns 404 (not 500)!
		delIssue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"title": "Delete me", "teamId": f.teamID}, ws, http.StatusCreated)
		var deleted atomic.Bool
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "LEFT JOIN auth_sessions s ON s.token_hash=") && !deleted.Swap(true) {
				authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+delIssue.ID, nil, ws, http.StatusNoContent)
			}
		})
		w := f.patch(ctx, "/api/issue-records/"+delIssue.ID, `{"title":"After delete"}`)
		if !deleted.Load() || (w.Code != http.StatusNotFound && w.Code != http.StatusForbidden) {
			t.Errorf("deleted before direct lock: deleted=%t status=%d body=%s", deleted.Load(), w.Code, w.Body.String())
		}
	})

	// session ended/expired/shortened between CheckSessionDuration and
	// WriteAuthority/commit, plus API key qualification (keeps old path).
	t.Run("session_change_and_qualifications", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws := f.data.Workspace.URLKey

		// (a) Logout right after CheckSessionDuration (before WriteAuthority) -> ValidateSummarySession refuses 401!
		c1, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S14 Out", idgen.New("case14-out-")+"@example.test", "member", f.teamID)
		sign1, tok1 := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(c1)
		var changed atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=") && !changed.Swap(true) {
				if err := f.repository.Logout(t.Context(), tok1); err != nil {
					t.Errorf("logout: %v", err)
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"Logged out write"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		sign1(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !changed.Load() || rec.Code != http.StatusUnauthorized {
			t.Errorf("logout mid-admission: changed=%t status=%d body=%s", changed.Load(), rec.Code, rec.Body.String())
		}

		// (b) Session expires_at shortened into the past mid-admission -> ValidateSummarySession refuses 401!
		c2, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S14 Exp", idgen.New("case14-exp-")+"@example.test", "member", f.teamID)
		sign2, tok2 := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(c2)
		tok2Hash := fmt.Sprintf("%x", sha256.Sum256([]byte(tok2)))
		changed.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=") && !changed.Swap(true) {
				db := (&scaleDatabase{config: f.config}).sqlDB(t)
				defer db.Close()
				// Expire session via direct SQL (fires auth_sessions UPDATE trigger + live ValidateSummarySession check).
				if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
					`UPDATE auth_sessions SET expires_at=? WHERE token_hash=?`),
					time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano), tok2Hash); err != nil {
					t.Errorf("shorten expires_at: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"Expired write"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		sign2(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !changed.Load() || rec.Code != http.StatusUnauthorized {
			t.Errorf("expires_at shortened mid-admission: changed=%t status=%d body=%s", changed.Load(), rec.Code, rec.Body.String())
		}

		// (c) sessionDurationDays shortened mid-admission so backdated session expires -> restarts -> 401!
		c3, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S14 Dur", idgen.New("case14-dur-")+"@example.test", "member", f.teamID)
		sign3, tok3 := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(c3)
		if err := f.repository.BackdateSessionForTesting(t.Context(), tok3, 5*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		changed.Store(false)
		ctx = store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=") && !changed.Swap(true) {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.SessionDurationDays = 1
					return nil
				}); err != nil {
					t.Errorf("shorten sessionDurationDays: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"Shortened duration write"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		sign3(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !changed.Load() || rec.Code != http.StatusUnauthorized {
			t.Errorf("shortened duration: changed=%t status=%d body=%s", changed.Load(), rec.Code, rec.Body.String())
		}

		// (d) Personal API key on PATCH /api/issue-records/{id} keeps old path.
		createdKey := authRequest[struct {
			Secret string `json:"secret"`
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
			map[string]any{"name": "S14 Key", "scopes": []string{"read", "write"}}, ws, http.StatusCreated)
		req = httptest.NewRequest(http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"API key edit"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Authorization", "Bearer "+createdKey.Secret)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("API key issue edit: %d %s", rec.Code, rec.Body.String())
		}
	})

	// member removed between grant's authorizationPrincipal and
	// planner's issueQueryViewer; plus unfiltered team preservation and API key
	// qualification.
	t.Run("planner_principal_state_change_and_qualifications", func(t *testing.T) {
		f := newPinnedRequestFixture(t, "redis")
		ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID

		// Create a second private team so the caller belongs to 2 teams, while the
		// edited issue lives in only 1 team (ensuring point-grant filtering does not
		// truncate the unfiltered membership saved for the planner).
		team2 := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": "Team2 S22", "key": "T22", "private": true}, "", http.StatusCreated)
		memberClient, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "S22 Mem", idgen.New("case22-mem-")+"@example.test", "member", f.teamID)
		addDB := (&scaleDatabase{config: f.config}).sqlDB(t)
		_, addErr := addDB.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver,
			`INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`),
			wsID, team2.ID, member.ID, time.Now().UTC().Format(time.RFC3339Nano))
		addDB.Close()
		if addErr != nil {
			t.Fatal(addErr)
		}
		memberSign, _ := (documentSaves{admin: f.admin, host: f.host, workspace: ws}).session(memberClient)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}

		// (a0) Active 2-team browser edit reuses unfiltered grant principal in planner.
		req := httptest.NewRequest(http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"S22 Active"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		memberSign(req)
		rec := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("active 2-team edit: status=%d body=%s", rec.Code, rec.Body.String())
		}

		// (a) Suspend member right after authorizationPrincipal (before planner runs issueQueryViewer) -> refuses 403!
		var suspended atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id") && !suspended.Swap(true) {
				if err := f.repository.SuspendMember(t.Context(), wsID, member.ID); err != nil {
					t.Errorf("suspend member: %v", err)
				}
			}
		})
		req = httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"S22 Suspended"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Origin", f.host.URL)
		memberSign(req)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if !suspended.Load() || rec.Code != http.StatusForbidden {
			t.Errorf("suspended mid-grant: suspended=%t status=%d body=%s", suspended.Load(), rec.Code, rec.Body.String())
		}

		// (b) Personal API key on PATCH /api/issue-records/{id} keeps old path.
		createdKey := authRequest[struct {
			Secret string `json:"secret"`
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
			map[string]any{"name": "S22 Key", "scopes": []string{"read", "write"}}, ws, http.StatusCreated)
		req = httptest.NewRequest(http.MethodPatch, f.host.URL+"/api/issue-records/"+f.issue.ID, strings.NewReader(`{"title":"S22 Key Edit"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Authorization", "Bearer "+createdKey.Secret)
		rec = httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("API key issue edit: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("locked_bytes_field_history_parity", func(t *testing.T) {
		type fieldHistory struct {
			Version     int64            `json:"version"`
			BaseVersion int64            `json:"baseVersion"`
			Fields      map[string]int64 `json:"fields"`
		}
		f := newPinnedRequestFixture(t, "redis")
		if w := f.patch(t.Context(), "/api/issue-records/"+f.issue.ID, `{"title":"First locked edit","priority":2}`); w.Code != http.StatusOK {
			t.Fatalf("first edit: %d %s", w.Code, w.Body.String())
		}
		if w := f.patch(t.Context(), "/api/issue-records/"+f.issue.ID, `{"title":"Second locked edit","priority":3}`); w.Code != http.StatusOK {
			t.Fatalf("second edit: %d %s", w.Code, w.Body.String())
		}
		db := (&scaleDatabase{config: f.config}).sqlDB(t)
		defer db.Close()
		var raw []byte
		if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver,
			`SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' AND id=?`),
			f.data.Workspace.URLKey, f.issue.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got fieldHistory
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Version != f.issue.Version+2 || got.BaseVersion > f.issue.Version || got.Fields["title"] != got.Version || got.Fields["priority"] != got.Version {
			t.Fatalf("field history after two edits: %+v", got)
		}
	})
}
