package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

type pinnedRequestFixture struct {
	scalePlatformFixture
	config  store.DatabaseConfig
	mode    string
	teamID  string
	editor  domain.User
	project domain.Project
	doc     domain.Document
	issue   domain.Issue
	webhook domain.Webhook
	sign    func(*http.Request)
}

func newPinnedRequestFixture(t *testing.T, mode string) *pinnedRequestFixture {
	return pinnedRequestWorkspace(t, mode, true)
}

func pinnedRequestWorkspace(t *testing.T, mode string, linked bool) *pinnedRequestFixture {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.DocumentCheckpoints = new(true)
	repo := openScaleServerTestStore(t, config)
	var f scalePlatformFixture
	if mode == "redis" {
		redis := miniredis.RunT(t)
		c, err := coordination.Open(t.Context(), coordination.Config{
			Mode: "standalone", Addrs: []string{redis.Addr()},
			Prefix:         fmt.Sprintf("pinned-steps-%d", time.Now().UnixNano()),
			ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		repo.SetWorkspaceCoordinator(c)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		s := &server{store: repo, uploadPath: t.TempDir(), coordinator: c, coordinationContext: ctx}
		host := httptest.NewServer(newTestHandler(t, s))
		t.Cleanup(host.Close)
		f = scaleCreateFixture(t, repo, s, host)
	} else {
		f = resourceAccessScaleFixture(t, repo)
	}
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	var editor domain.User
	var hook domain.Webhook
	if linked {
		_, editor = resourceAccessScaleJoin(t, f, "Watcher", idgen.New("pinned-watch-")+"@example.test", "member", team)
		receiver := newWebhookReceiver(t, http.StatusOK)
		hook = domain.Webhook{
			ID:              idgen.New("wh-pinned-"),
			URL:             receiver.server.URL,
			Enabled:         true,
			PayloadVersion:  1,
			ResourceTypes:   []string{"issues", "documents", "projects"},
			TeamRestriction: "selected",
			TeamIDs:         []string{team},
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.webhook_added", "", nil, func(data *domain.Bootstrap) error {
			data.Webhooks = append(data.Webhooks, hook)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
		map[string]any{"name": "Linked project", "teamIds": []string{team}}, ws, http.StatusCreated)
	input := map[string]any{"title": "Initial doc", "teamIds": []string{team}}
	if linked {
		input["content"] = "Initial body"
		input["projectIds"] = []string{project.ID}
		input["subscriberIds"] = []string{editor.ID}
	}
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", input, ws, http.StatusCreated)
	if linked {
		authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+doc.ID+"/permissions",
			map[string]any{"permissions": []map[string]string{{"subjectType": "team", "subjectId": team, "role": "editor"}}}, ws, http.StatusOK)
	}
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "Initial issue", "teamId": team}, ws, http.StatusCreated)
	if linked {
		issue = authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issue.ID,
			map[string]any{"subscriberIds": []string{f.data.Viewer.ID, editor.ID}}, ws, http.StatusOK)

	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	cookies := f.admin.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL+"/api/documents/"+doc.ID, nil).URL)
	sign := func(r *http.Request) {
		for _, c := range cookies {
			r.AddCookie(c)
		}
	}
	out := &pinnedRequestFixture{
		scalePlatformFixture: f, config: config, mode: mode, teamID: team,
		editor: editor, project: project, doc: doc, issue: issue, webhook: hook, sign: sign,
	}
	out.drainEvents(t)
	return out
}

func (f *pinnedRequestFixture) patch(ctx context.Context, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	r.Header.Set("Origin", f.host.URL)
	f.sign(r)
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w
}

func (f *pinnedRequestFixture) get(ctx context.Context, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+path, nil)
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	f.sign(r)
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w
}

func (f *pinnedRequestFixture) drainEvents(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		q := &f.service.waitingEvents
		q.mu.Lock()
		idle := len(q.events) == 0 && !q.running
		q.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("waitingEvents did not drain")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pinnedRequestRebind(driver, query string) string {
	if driver != "postgres" && driver != "postgresql" {
		return query
	}
	var out strings.Builder
	arg := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			fmt.Fprintf(&out, "$%d", arg)
			arg++
		} else {
			out.WriteByte(query[i])
		}
	}
	return out.String()
}

func bumpMetadataRevision(t *testing.T, config store.DatabaseConfig, workspace string) {
	t.Helper()
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	q := `INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,'metadata',0,1) ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1`
	if config.Driver == "mysql" {
		q = `INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,'metadata',0,1) ON DUPLICATE KEY UPDATE revision=revision+1`
	} else if config.Driver == "postgres" || config.Driver == "postgresql" {
		q = pinnedRequestRebind(config.Driver, q)
	}
	if _, err := db.ExecContext(t.Context(), q, workspace); err != nil {
		t.Fatalf("bump metadata revision: %v", err)
	}
}

func (f *pinnedRequestFixture) maxJournalSeq(t *testing.T) int64 {
	t.Helper()
	db := (&scaleDatabase{config: f.config}).sqlDB(t)
	defer db.Close()
	var head int64
	if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT COALESCE(MAX(seq),0) FROM record_journal WHERE workspace_id=?`), f.data.Workspace.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}

func (f *pinnedRequestFixture) noticeOccurrences(t *testing.T) int {
	t.Helper()
	db := (&scaleDatabase{config: f.config}).sqlDB(t)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification'`), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	total := 0
	for rows.Next() {
		var raw []byte
		var n domain.Notification
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		total += max(n.OccurrenceCount, 1)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return total
}

func (f *pinnedRequestFixture) maxEventSeq(t *testing.T) int64 {
	t.Helper()
	db := (&scaleDatabase{config: f.config}).sqlDB(t)
	defer db.Close()
	var head int64
	if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT COALESCE(MAX(seq),0) FROM domain_events WHERE workspace_id=?`), f.data.Workspace.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}

func TestPinnedRequestStatements(t *testing.T) {
	f := pinnedRequestWorkspace(t, "redis", false)
	doc := "/api/documents/" + f.doc.ID
	// Use an unlinked document and title-only edits. Keep setup and the
	// independent outbound workers out of the request's SQL count.
	for _, tc := range []struct {
		name, path, body        string
		sqlite, mysql, postgres int64
	}{
		{"document", doc, "", 12, 12, 12},
		{"list", "/api/projects", "", 11, 11, 11},
		{"save", doc, `{"title":"Saved"}`, 48, 75, 73},
		{"issue", "/api/issue-records/" + f.issue.ID, `{"title":"Edited issue"}`, 43, 67, 65},
		{"project", "/api/projects/" + f.project.ID, `{"summary":"Edited project"}`, 81, 105, 103},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			var count requestStatementCounts
			ctx := store.WithSQLStatementObserver(t.Context(), count.observe)
			var response *httptest.ResponseRecorder
			if tc.body == "" {
				response = f.get(ctx, tc.path)
			} else {
				response = f.patch(ctx, tc.path, tc.body)
			}
			if response.Code != http.StatusOK {
				t.Fatalf("status %d: %s", response.Code, response.Body.String())
			}
			limit := tc.sqlite
			switch f.config.Driver {
			case "mysql":
				limit = tc.mysql
			case "postgres", "postgresql":
				limit = tc.postgres
			}
			got, sites := count.snapshot()
			t.Logf("%s %d statements, limit %d", f.config.Driver, got, limit)
			if got > limit {
				t.Errorf("%d statements, want at most %d: %s", got, limit, sites)
			}
		})
	}
}
