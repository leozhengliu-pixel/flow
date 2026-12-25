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
	s := policyReader(t, config, f)
	handler := newTestHandler(t, s)
	before, err := f.repository.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	projections := 0
	changed := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "projection_work") && strings.Contains(q, "team_default_favorite_overrides") {
			projections++
		}
		if projections > 0 && !changed && strings.Contains(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
			changed = true
			scaleKey(t, f, []string{"read"}, nil)
		}
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
	req.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	after, err := f.repository.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if !changed || err != nil || after == before {
		t.Fatalf("key creation during projection: changed=%t err=%v", changed, err)
	}
	if projections != 1 || w.Code != http.StatusOK {
		t.Fatalf("cookie bootstrap: %d projections, status %d", projections, w.Code)
	}
}
