package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// Open the reader after seeding so both servers start with the same directory.
func policyReader(t *testing.T, config store.DatabaseConfig, f scalePlatformFixture) *server {
	t.Helper()
	redis := miniredis.RunT(t)
	c, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: f.data.Workspace.URLKey, ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s := &server{store: openScaleServerTestStore(t, config), coordinator: c, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	s.coordinationStarted.Store(true)
	return s
}

func TestSyncChangesCoordinatedPolicyReset(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	ws := f.data.Workspace.URLKey
	teams := []string{f.data.Teams[0].ID}
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]any{"title": "Scope", "teamIds": teams}, ws, http.StatusCreated)
	cursor := syncAccessRaceCursor(t, f)
	s := policyReader(t, config, f)
	cleanupTestServer(t, s)
	mux := http.NewServeMux()
	changes := 0
	mux.HandleFunc("GET /api/sync/changes", func(w http.ResponseWriter, r *http.Request) {
		// Change scope once per dispatch. A reset reads the head again
		// within that dispatch and must see the committed scope.
		first := true
		s.syncChangesWithJournal(w, r, scaleJournalFunc(func(ctx context.Context, id, after string, limit, maxBytes int) (store.CommittedPage, error) {
			page, err := s.store.ReadCommittedChanges(ctx, id, after, limit, maxBytes)
			if first && err == nil && changes < 2 {
				first = false
				next := []string{}
				if changes == 1 {
					next = teams
				}
				authRequest[domain.Document](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+doc.ID,
					map[string]any{"teamIds": next}, ws, http.StatusOK)
				changes++
				if epoch, err := f.repository.AuthzEpoch(t.Context(), id); err != nil || epoch == page.AuthzEpoch {
					t.Fatalf("scope change %d did not move policy: %v", changes, err)
				}
			}
			return page, err
		}))
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+"/api/sync/changes?after="+cursor, nil)
	req.Header.Set("X-Workspace-Key", ws)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.withColdMetadataRouteMux(mux, s.authenticate(mux)).ServeHTTP(w, req)
	if changes == 0 || w.Code != http.StatusOK {
		t.Fatalf("sync after %d scope changes: status %d", changes, w.Code)
	}
	var page syncV2ChangesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	epoch, err := f.repository.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil || !page.ResyncRequired || page.Next != cursor || page.Head != syncAccessRaceCursor(t, f) ||
		page.AuthzEpoch != epoch || page.HasMore || len(page.Transactions) != 0 {
		t.Fatalf("expected empty reset at current authority after %d scope changes: %v", changes, err)
	}
}

func TestCoordinatedBootstrapSessionPolicy(t *testing.T) {
	config := store.DatabaseConfig{Driver: "sqlite", Path: t.TempDir() + "/session.db", MaxOpenConns: 4}
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	ws, workspaceID, team := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Teams[0].ID
	memberClient, member := resourceAccessScaleJoin(t, f, "Policy member", idgen.New("policy-member-")+"@example.test", "member", team)
	agedClient, _ := resourceAccessScaleJoin(t, f, "Aged member", idgen.New("aged-member-")+"@example.test", "member", team)
	settingsClient, _ := resourceAccessScaleJoin(t, f, "Settings member", idgen.New("settings-member-")+"@example.test", "member", team)
	agedURL := httptest.NewRequest(http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil).URL
	var agedToken string
	for _, cookie := range agedClient.Jar.Cookies(agedURL) {
		if cookie.Name == sessionCookieName {
			agedToken = cookie.Value
		}
	}
	if agedToken == "" {
		t.Fatal("missing aged member session cookie")
	}
	if err := f.repository.BackdateSessionForTesting(t.Context(), agedToken, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	s := policyReader(t, config, f)
	handler := newTestHandler(t, s)

	run := func(t *testing.T, client *http.Client, onEpochCheck int, mutate func()) (*httptest.ResponseRecorder, int, int) {
		t.Helper()
		before, err := f.repository.AuthzEpoch(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		projections, epochChecks := 0, 0
		changed := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "projection_work") && strings.Contains(q, "team_default_favorite_overrides") {
				projections++
			}
			if projections > 0 && strings.Contains(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
				epochChecks++
				if !changed && epochChecks == onEpochCheck {
					changed = true
					mutate()
				}
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
		req.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		after, err := f.repository.AuthzEpoch(t.Context(), workspaceID)
		if !changed || err != nil || after == before {
			t.Fatalf("authority change during projection: changed=%t epochChecks=%d err=%v", changed, epochChecks, err)
		}
		return w, projections, epochChecks
	}

	t.Run("key-only", func(t *testing.T) {
		w, projections, epochChecks := run(t, f.admin, 1, func() {
			scaleKey(t, f, []string{"read"}, nil)
		})
		if projections != 1 || epochChecks < 3 || w.Code != http.StatusOK {
			t.Fatalf("cookie bootstrap: %d projections, %d epoch checks, status %d", projections, epochChecks, w.Code)
		}
	})

	t.Run("membership", func(t *testing.T) {
		w, projections, _ := run(t, memberClient, 1, func() {
			if err := f.repository.SuspendMember(t.Context(), workspaceID, member.ID); err != nil {
				t.Fatal(err)
			}
			scaleKey(t, f, []string{"read"}, nil)
		})
		if projections != 1 || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), workspaceID) {
			t.Fatalf("suspended member bootstrap: %d projections, status %d", projections, w.Code)
		}
	})

	t.Run("session-policy", func(t *testing.T) {
		t.Cleanup(func() {
			authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences",
				map[string]any{"sessionDurationDays": 30}, ws, http.StatusOK)
		})
		w, projections, _ := run(t, agedClient, 3, func() {
			authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences",
				map[string]any{"sessionDurationDays": 1}, ws, http.StatusOK)
			scaleKey(t, f, []string{"read"}, nil)
		})
		if projections != 1 || w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), workspaceID) {
			t.Fatalf("expired session policy bootstrap: %d projections, status %d", projections, w.Code)
		}
	})

	t.Run("sign-in-settings", func(t *testing.T) {
		t.Cleanup(func() {
			authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences",
				map[string]any{"emailAuthEnabled": true}, ws, http.StatusOK)
		})
		w, projections, _ := run(t, settingsClient, 3, func() {
			authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences",
				map[string]any{"emailAuthEnabled": false}, ws, http.StatusOK)
			scaleKey(t, f, []string{"read"}, nil)
		})
		var refused map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &refused)
		if projections != 1 || w.Code != http.StatusForbidden || refused["code"] != "authentication_method_required" || strings.Contains(w.Body.String(), workspaceID) {
			t.Fatalf("sign-in settings bootstrap: %d projections, status %d, body=%q", projections, w.Code, w.Body.String())
		}
	})
}
