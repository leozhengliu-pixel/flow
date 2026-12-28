package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Check the provider aggregate independently so the document count includes
// the default favorite lookup on the same basis as the original measurement.
func checkAccessReads(t *testing.T, name string, statements []string, want, wantProviders int) {
	t.Helper()
	var reads []string
	providers := 0
	for _, query := range statements {
		if !strings.HasPrefix(query, "SELECT ") {
			continue
		}
		if strings.Contains(query, "r.field='identityProviders'") {
			providers++
			continue
		}
		for _, part := range []string{"FROM auth_sessions ", "FROM auth_session_security ", "FROM auth_users ",
			"FROM workspace_memberships ", "FROM team_memberships ", "FROM team_default_favorites ", "FROM agent_run_tokens ",
			"FROM workspace_cache_revisions ", "FROM workspace_authz_epochs "} {
			if strings.Contains(query, part) {
				reads = append(reads, query)
				break
			}
		}
	}
	if len(reads) != want || providers != wantProviders {
		t.Errorf("%s: %d reads and %d provider queries, want %d and %d: %v", name, len(reads), providers, want, wantProviders, reads)
	}
}

func TestJoinedAccessStatementCounts(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		doc := liveEditDocument(t, f, "Access counts")
		workspace := f.data.Workspace.URLKey
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"teamId": f.data.Teams[0].ID, "title": "Access counts"}, workspace, http.StatusCreated)
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		queries, _ := scaleSQLStatements(t, f, "/api/documents/"+doc+"?history=summary&checkpoint=latest")
		checkAccessReads(t, "document", queries, 8, 1)
		for _, path := range []string{"/api/issue-records/" + issue.ID, "/api/issue-records?projection=list&limit=25"} {
			queries, _ = scaleSQLStatements(t, f, path)
			checkAccessReads(t, path, queries, 3, 1)
		}

		s, handler := f.service, f.host.Config.Handler
		s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WorkerSecret = true, true, testWorkerSecret
		_, token := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: workspace, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat},
			agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
		var mu sync.Mutex
		var tool []string
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			mu.Lock()
			defer mu.Unlock()
			tool = append(tool, q)
		})
		mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, token, "", "get_issue", map[string]any{"id": issue.ID}))
		mu.Lock()
		checkAccessReads(t, "get_issue", tool, 6, 0)
		mu.Unlock()
	}
}

// Issues check membership before age. A document checks the same two
// conditions in the other order, even with a missing sign-in record.
func TestJoinedReadDenialOrder(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	doc := liveEditDocument(t, f, "Session checks")
	client, member := resourceAccessScaleJoin(t, f, "Read checks", idgen.New("read-")+"@example.test", "member", f.data.Teams[0].ID)
	_, token := (documentSaves{host: f.host}).session(client)
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(config.Driver, "DELETE FROM auth_session_security WHERE token_hash=?"), store.SessionHash(token)); err != nil {
		t.Fatal(err)
	}
	f.admin = client
	for _, tc := range []struct {
		path    string
		status  int
		message string
	}{
		{"/api/issue-records?projection=list&limit=25", http.StatusForbidden, "You don't have access to this workspace"},
		{"/api/documents/" + doc, http.StatusUnauthorized, "Your workspace session has expired"},
		{"/api/documents/" + doc, http.StatusUnauthorized, "Your session has expired"},
	} {
		r := scaleSmallReadRequest(f, tc.path)
		ctx := store.WithSessionDurationClockForTesting(r.Context(), func() time.Time { return time.Now().Add(366 * 24 * time.Hour) })
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
		if w.Code != tc.status || decodeErrorBody(t, w)["error"] != tc.message {
			t.Fatalf("%s: status %d, expected %d with %q", tc.path, w.Code, tc.status, tc.message)
		}
	}
}
