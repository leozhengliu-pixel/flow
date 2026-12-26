package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestNativeCommentJournalStatements(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
		t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	}
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]string{"title": "Target", "teamId": f.data.Teams[0].ID}, ws, http.StatusCreated)
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	var count requestStatementCounts
	var pairs atomic.Int32
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		count.observe(q)
		if strings.Contains(q, "workspace_record_journal_heads") && strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode m") && strings.Contains(q, "workspace_cache_revisions") {
			pairs.Add(1)
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+"/api/issue-records/"+issue.ID+"/comments", strings.NewReader(`{"body":"Comment"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", ws)
	r.Header.Set("Origin", f.host.URL)
	for _, cookie := range f.admin.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("comment status %d", w.Code)
	}
	n, sites := count.snapshot()
	t.Logf("%s statements=%d", config.Driver, n)
	if n == 0 || config.Driver == "sqlite" && (n > 46 || pairs.Load() != 3) || config.Driver != "sqlite" && pairs.Load() != 0 {
		t.Fatalf("statements=%d journal snapshots=%d sites=%s", n, pairs.Load(), sites)
	}
}
