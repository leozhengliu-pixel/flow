package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
			Prefix:         fmt.Sprintf("pinned-requests-%d", time.Now().UnixNano()),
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
		idle := len(q.events) == 0 && !q.running && len(q.starts.events) == 0 && !q.starts.running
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
	// Use an unlinked document for all three saves. Keep setup and the
	// independent outbound workers out of the request's SQL count.
	for _, tc := range []struct {
		name, path, body        string
		sqlite, mysql, postgres int64
	}{
		{"document", doc, "", 12, 12, 12},
		{"list", "/api/projects", "", 11, 11, 11},
		// Baselines with a warm directory, including both preparation readers.
		{"title", doc, `{"title":"Saved"}`, 39, 63, 53},
		// The live age check includes copy freshness; the directory is warm.
		{"save", doc, `{"content":"New body"}`, 44, 68, 58},
		{"both", doc, `{"title":"Together","content":"Combined body"}`, 44, 68, 58},
		{"issue", "/api/issue-records/" + f.issue.ID, `{"title":"Edited issue"}`, 43, 67, 65},
		{"project", "/api/projects/" + f.project.ID, `{"summary":"Edited project"}`, 81, 105, 103},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			if tc.path == doc && tc.body != "" {
				if dir := f.service.memberDirectoryForWorkspace(t.Context(), f.data.Workspace.ID, true); !dir.loaded || dir.epoch == "" {
					t.Fatal("missing editor directory")
				}
			}
			var count requestStatementCounts
			var transactions, checks, ages atomic.Int64
			var sessionLocks, joined, drained, grants, pinnedAge, editorLocks atomic.Int64
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				count.observe(query)
				if strings.HasPrefix(query, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
					sessionLocks.Add(1)
				}
				if strings.Contains(query, "FROM record_journal_dirty d LEFT JOIN record_versions v") {
					joined.Add(1)
				}
				if query == "DELETE FROM record_journal_dirty WHERE tx_id=?" || query == "DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?" {
					drained.Add(1)
				}
				switch tc.name {
				case "issue":
					if strings.Contains(query, "document_checkpoints") {
						t.Error("plain issue edit probed document checkpoints")
					}
					if query == "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?" {
						t.Error("issue admission reread the session")
					}
					if strings.HasPrefix(query, "DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=?") {
						t.Error("short issue journal page drained by key")
					}
				case "title", "save", "both":
					if strings.HasPrefix(query, "SELECT provider,issuer,mfa_verified_at FROM auth_session_security") {
						checks.Add(1)
					}
					if query == "SELECT created_at FROM auth_sessions WHERE token_hash=?" {
						ages.Add(1)
					}
					if strings.Contains(query, "LEFT JOIN auth_sessions s ON s.token_hash=?") {
						grants.Add(1)
					}
					if strings.HasPrefix(query, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=?") {
						pinnedAge.Add(1)
					}
					if strings.HasPrefix(query, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
						editorLocks.Add(1)
					}
					if strings.Contains(query, "current_stamp") {
						t.Error("unchanged save built the link probes")
					}
					if f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers && strings.Contains(query, "record_key='sessionDurationDays'") {
						t.Error("installed save reread the duration")
					}
				}
			})
			ctx = store.WithSQLTransactionCountForTesting(ctx, &transactions)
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
			if tc.path == doc && tc.body != "" {
				var want int64
				if f.repository.RecordJournalCapture() == store.RecordJournalCaptureApplication {
					want = 1
				}
				if grants.Load() != want || pinnedAge.Load() != want || editorLocks.Load() != 1 {
					t.Errorf("live grants=%d pinned ages=%d, want %d of each and one editor lock, got %d", grants.Load(), pinnedAge.Load(), want, editorLocks.Load())
				}
			}
			if tc.name == "project" && sessionLocks.Load() != 1 {
				t.Errorf("project session locks %d, want one", sessionLocks.Load())
			}
			if tc.name == "issue" && (f.config.Driver == "mysql" || strings.HasPrefix(f.config.Driver, "postgres")) && (joined.Load() == 0 || drained.Load() == 0) {
				t.Errorf("issue journal joins %d, page deletes %d", joined.Load(), drained.Load())
			}
			got, sites := count.snapshot()
			t.Logf("%s %d statements, limit %d", f.config.Driver, got, limit)
			if tc.path == doc && tc.body != "" && f.config.Driver != "sqlite" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers {
				// Derived from 63/68 (MySQL) and 53/58 (PostgreSQL).
				// Remove duration, session evidence, provider policy and
				// directory epoch. The two readers share one snapshot.
				want := limit - 4
				if tc.name != "title" {
					// Derived: the unjoined ID probe replaces the seed read
					// and the previous-slug search is unnecessary.
					want--
				}
				t.Logf("direct save: %d statements, %d transactions (previously %d and 4)", got, transactions.Load(), limit)
				if got != want || transactions.Load() != 3 || checks.Load() != 1 || ages.Load() != 0 {
					t.Errorf("want %d statements, 3 transactions, 1 evidence read and no separate age read, got %d/%d/%d/%d: %s", want, got, transactions.Load(), checks.Load(), ages.Load(), sites)
				}
			} else if got > limit {
				t.Errorf("%d statements, want at most %d: %s", got, limit, sites)
			}
		})
	}
}

func TestPinnedRequestParity(t *testing.T) {
	for _, mode := range []string{"redis", "solo"} {
		t.Run(mode, func(t *testing.T) {
			f := newPinnedRequestFixture(t, mode)
			ctx := t.Context()
			ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID
			db := (&scaleDatabase{config: f.config}).sqlDB(t)
			defer db.Close()
			q := func(query string) string { return pinnedRequestRebind(f.config.Driver, query) }
			each := func(query string, scan func(*sql.Rows) error, args ...any) {
				t.Helper()
				rows, err := db.QueryContext(ctx, q(query), args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					if err := scan(rows); err != nil {
						t.Fatal(err)
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			}
			deliveries := func(kind string) int {
				t.Helper()
				var total int
				if err := db.QueryRowContext(ctx, q(`SELECT COUNT(*) FROM webhook_deliveries WHERE workspace_key=? AND webhook_id=? AND event_type=? AND action='update'`), ws, f.webhook.ID, kind).Scan(&total); err != nil {
					t.Fatal(err)
				}
				return total
			}
			path := "/api/documents/" + f.doc.ID
			initial := decodeRecorder[domain.Document](t, f.get(ctx, path), http.StatusOK)
			events, journal, notices := f.maxEventSeq(t), f.maxJournalSeq(t), f.noticeOccurrences(t)
			webhooks := map[string]int{"Document": deliveries("Document") + 2, "Issue": deliveries("Issue") + 1, "Project": deliveries("Project") + 1}
			first := decodeRecorder[domain.Document](t, f.patch(ctx, path, `{"title":"Saved once","content":"Updated body one"}`), http.StatusOK)
			if first.ID != f.doc.ID || first.Title != "Saved once" || first.Content != "Updated body one" || first.Version != initial.Version+1 {
				t.Fatalf("first save %+v", first)
			}
			checkDoc := func(doc domain.Document) {
				t.Helper()
				if doc.ID != f.doc.ID || doc.Title != "Saved twice" || doc.Content != "Updated body two" || doc.Version != initial.Version+2 {
					t.Fatalf("second document %+v", doc)
				}
			}
			second := decodeRecorder[domain.Document](t, f.patch(ctx, path, `{"title":"Saved twice","content":"Updated body two"}`), http.StatusOK)
			checkDoc(second)
			checkDoc(decodeRecorder[domain.Document](t, f.get(ctx, path), http.StatusOK))
			list := decodeRecorder[struct{ Items []domain.Project }](t, f.get(ctx, "/api/projects"), http.StatusOK)
			found := false
			for _, item := range list.Items {
				if item.ID == f.project.ID && item.Name == "Linked project" {
					found = true
				}
			}
			if !found {
				t.Fatal("linked project missing")
			}
			issue := decodeRecorder[domain.Issue](t, f.patch(ctx, "/api/issue-records/"+f.issue.ID, `{"title":"Edited issue title"}`), http.StatusOK)
			if issue.ID != f.issue.ID || issue.Title != "Edited issue title" || issue.Version != f.issue.Version+1 {
				t.Fatalf("issue %+v", issue)
			}
			project := decodeRecorder[domain.Project](t, f.patch(ctx, "/api/projects/"+f.project.ID, `{"summary":"Edited project summary"}`), http.StatusOK)
			if project.ID != f.project.ID || project.Summary != "Edited project summary" {
				t.Fatalf("project %+v", project)
			}
			f.drainEvents(t)
			read := func(field, id string, out any) {
				t.Helper()
				var data []byte
				if err := db.QueryRowContext(ctx, q(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`), ws, field, id).Scan(&data); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, out); err != nil {
					t.Fatal(err)
				}
			}
			// Older revisions are stored offloaded and do not decode as a document.
			var stored struct {
				ID, Title string
				Version   int64
			}
			read("documents", f.doc.ID, &stored)
			if stored.ID != f.doc.ID || stored.Version != initial.Version+2 || stored.Title != "Saved twice" {
				t.Fatalf("stored document %+v", stored)
			}
			var linked domain.Project
			read("projects", f.project.ID, &linked)
			title := ""
			for _, r := range linked.Resources {
				if r.ID == f.doc.ID {
					title = r.Title
					if r.URL != "/"+ws+"/document/"+second.SlugID {
						t.Fatalf("project URL %q for slug %q", r.URL, second.SlugID)
					}
				}
			}
			if linked.Summary != project.Summary || title != "Saved twice" {
				t.Fatalf("stored project %+v", linked)
			}
			var version int64
			if err := db.QueryRowContext(ctx, q(`SELECT title,version FROM issue_records WHERE workspace_key=? AND id=?`), ws, f.issue.ID).Scan(&title, &version); err != nil || title != issue.Title || version != issue.Version {
				t.Fatalf("stored issue %q v%d err=%v", title, version, err)
			}

			want := map[string]int{"document.updated/" + f.doc.ID: 2, "issue.updated/" + f.issue.ID: 1, "project.updated/" + f.project.ID: 1}
			each(`SELECT seq,event_type,aggregate_id,payload FROM domain_events WHERE workspace_id=? AND (seq IS NULL OR seq>?) ORDER BY seq`, func(rows *sql.Rows) error {
				var seq int64
				var kind, id string
				var raw []byte
				if err := rows.Scan(&seq, &kind, &id, &raw); err != nil {
					return err
				}
				events++
				if seq != events {
					t.Errorf("event number %d want %d", seq, events)
				}
				k := kind + "/" + id
				if _, ok := want[k]; ok {
					if !json.Valid(raw) {
						t.Errorf("invalid payload %s", k)
					}
					want[k]--
				}
				return nil
			}, wsID, events)
			for k, n := range want {
				if n != 0 {
					t.Errorf("event %s count off by %d", k, n)
				}
			}
			records := map[string]int{}
			each(`SELECT seq,payload FROM record_journal WHERE workspace_id=? AND (seq IS NULL OR seq>?) ORDER BY seq`, func(rows *sql.Rows) error {
				var seq int64
				var raw []byte
				if err := rows.Scan(&seq, &raw); err != nil {
					return err
				}
				var change store.CommittedChange
				if err := json.Unmarshal(raw, &change); err != nil {
					return err
				}
				for _, r := range change.Records {
					if !r.Deleted {
						records[r.Key.Kind+"/"+r.Key.ID]++
					}
				}
				return nil
			}, wsID, journal)
			for key, n := range map[string]int{"documents/" + f.doc.ID: 2, "issues/" + issue.ID: 1, "projects/" + project.ID: 3} {
				if records[key] != n {
					t.Errorf("journal %s got %d want %d", key, records[key], n)
				}
			}
			for kind, n := range webhooks {
				if got := deliveries(kind); got != n {
					t.Errorf("%s webhook deliveries %d want %d", kind, got, n)
				}
			}
			notified := false
			each(`SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification'`, func(rows *sql.Rows) error {
				var raw []byte
				if err := rows.Scan(&raw); err != nil {
					return err
				}
				var n domain.Notification
				if err := json.Unmarshal(raw, &n); err != nil {
					return err
				}
				if n.RecipientID == f.editor.ID && n.Type == notificationDocumentChanges && n.Actor.ID == f.data.Viewer.ID {
					notified = true
				}
				return nil
			}, ws)
			if !notified || f.noticeOccurrences(t) <= notices {
				t.Error("watcher document change notice missing")
			}
			t.Run("body_only", func(t *testing.T) {
				if err := f.repository.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
					t.Fatal(err)
				}
				head, seq, hooks := f.maxJournalSeq(t), f.maxEventSeq(t), deliveries("Document")
				edited := decodeRecorder[domain.Document](t, f.patch(ctx, path, `{"content":"Body only"}`), http.StatusOK)
				f.drainEvents(t)
				read("documents", f.doc.ID, &stored)
				if edited.ID != f.doc.ID || edited.Content != "Body only" || edited.Title != "Saved twice" || edited.Version != initial.Version+3 || stored.Version != edited.Version {
					t.Fatalf("body edit returned %q v%d, stored v%d", edited.Content, edited.Version, stored.Version)
				}
				if got := decodeRecorder[domain.Document](t, f.get(ctx, path), http.StatusOK); got.Content != edited.Content || got.Version != edited.Version {
					t.Fatal("body readback differs")
				}
				var n int
				if err := db.QueryRowContext(ctx, q(`SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND seq>? AND event_type='document.updated' AND aggregate_id=?`), wsID, seq, f.doc.ID).Scan(&n); err != nil || n != 1 {
					t.Fatalf("document events=%d err=%v", n, err)
				}
				writes := 0
				each(`SELECT payload FROM record_journal WHERE workspace_id=? AND seq>?`, func(rows *sql.Rows) error {
					var raw []byte
					if err := rows.Scan(&raw); err != nil {
						return err
					}
					var change store.CommittedChange
					if err := json.Unmarshal(raw, &change); err != nil {
						return err
					}
					for _, record := range change.Records {
						if record.Key.Kind == "documents" && record.Key.ID == f.doc.ID && !record.Deleted {
							writes++
						}
					}
					return nil
				}, wsID, head)
				if hooksAfter := deliveries("Document"); writes != 1 || hooksAfter != hooks+1 {
					t.Fatalf("body edit journal records=%d deliveries=%d", writes, hooksAfter-hooks)
				}
			})
		})
	}
}

func TestPinnedSaveGenerationPools(t *testing.T) {
	for _, actor := range []string{"browser", "key"} {
		t.Run(actor, func(t *testing.T) {
			f := pinnedRequestWorkspace(t, "redis", false)
			ctx := t.Context()
			ws := f.data.Workspace.URLKey
			sign := f.sign
			if actor == "key" {
				sign = signedByKey(scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, nil))
			}
			for _, joined := range []bool{false, true} {
				before := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Original", "content": "Before", "teamIds": []string{f.teamID}}, ws, http.StatusCreated)
				doc := decodeRecorder[domain.Document](t, f.patch(ctx, "/api/documents/"+before.ID, `{"title":"Renamed"}`), http.StatusOK)
				if doc.SlugID == before.SlugID || before.SlugID == "" {
					t.Fatal("missing former slug")
				}
				if joined {
					_, seed := encodeBodyTestState(t, "Before")
					if err := f.repository.RegisterDocumentBodyGeneration(ctx, ws, doc.ID, firstNonEmpty(doc.CollaborationID, doc.ID), seed); err != nil {
						t.Fatal(err)
					}
				}
				for i, ref := range []string{doc.ID, doc.SlugID, before.SlugID} {
					if err := f.repository.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
						t.Fatal(err)
					}
					var probes, seeds, aliases atomic.Int32
					observed := store.WithSQLQueryPoolObserverForTesting(ctx, func(q string, critical bool) {
						if !strings.Contains(q, "FROM document_body_generations g") {
							return
						}
						switch {
						case strings.Contains(q, "previousSlugIds"):
							aliases.Add(1)
							if critical {
								t.Error("alias search used session pool")
							}
						case strings.Contains(q, "g.seed"):
							seeds.Add(1)
							if critical {
								t.Error("seed read used session pool")
							}
						default:
							probes.Add(1)
							if !critical || strings.Contains(q, "workspace_metadata_records") {
								t.Error("expected a session-pool marker probe")
							}
						}
					})
					d := documentSaves{f.admin, f.host, ws, "/api/documents/" + ref}
					content := fmt.Sprintf("Updated %d", i)
					got := decodeRecorder[domain.Document](t, d.save(observed, sign, pinnedSaveKind("text").body(t, content)), http.StatusOK)
					if got.ID != doc.ID || strings.TrimSpace(got.Content) != content {
						t.Fatalf("joined=%t ref=%d returned wrong document or text", joined, i)
					}
					var wantProbes, wantSeeds, wantAliases int32 = 0, 1, 1
					if i == 0 && joined {
						wantAliases = 0
					}
					if actor == "browser" && i == 0 && f.config.Driver != "sqlite" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers {
						wantProbes = 1
						if !joined {
							wantSeeds, wantAliases = 0, 0
						}
					}
					if probes.Load() != wantProbes || seeds.Load() != wantSeeds || aliases.Load() != wantAliases {
						t.Errorf("joined=%t ref=%d marker/seed/alias reads %d/%d/%d, want %d/%d/%d", joined, i, probes.Load(), seeds.Load(), aliases.Load(), wantProbes, wantSeeds, wantAliases)
					}
				}
			}
		})
	}
}
