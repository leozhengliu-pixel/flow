package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func movedDocumentID(issue string, i int) string { return fmt.Sprintf("%s-doc-%04d", issue, i) }

func seedMovedDocuments(t *testing.T, timed bool) referenceFixture {
	t.Helper()
	issues, projects, people := 3, 2, 3
	if timed {
		issues, projects, people = 20_000, 2_500, 800
	}
	f := seedReferenceLists(t, issues, projects, people)
	ws := f.data.Workspace
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	other := domain.Team{ID: "moved-team", Key: "MOV", Name: "Destination"}
	if err := f.repository.MutateWorkspace(ctx, ws.URLKey, "test.move_documents", "", nil, func(d *domain.Bootstrap) error {
		d.Teams = append(d.Teams, other)
		d.TeamSettings[other.ID] = domain.TeamSettings{TeamID: other.ID, Access: "public"}
		d.States = append(d.States, domain.WorkflowState{ID: "moved-todo", TeamID: other.ID, Name: "Todo", Type: "unstarted", Default: true})
		at := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
		for index, count := range []int{5, 500, 1} {
			issue := referenceIssue(index)
			for i := count - 1; i >= 0; i-- {
				id := movedDocumentID(issue, i)
				team := f.data.Teams[0].ID
				d.Documents = append(d.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: f.data.Viewer, IssueID: issue, IssueTeamID: team, InheritedTeamIDs: []string{team}, CreatedAt: at, UpdatedAt: at})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.SetTeamMembership(ctx, ws.ID, other.ID, f.viewer.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !f.repository.RecordJournalReady() || !f.repository.BoundedMetadataEnabled() {
		t.Fatalf("move fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE workspace_metadata_records, metadata_catalog_relations, record_versions, metadata_search_documents, team_memberships"); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, people)
	return f
}

type movedDocumentSQL struct {
	orders, reads, writes, rows, singles int
	ids                                  []string
}

func (s *movedDocumentSQL) observe(q string, args []any) string {
	if len(args) < 2 || args[1] != "documents" {
		return "other"
	}
	switch {
	case strings.HasPrefix(q, "SELECT collection_order FROM workspace_metadata_records WHERE"), strings.HasPrefix(q, "SELECT record_key,collection_order FROM workspace_metadata_records WHERE"):
		s.orders++
		s.reads += len(args) - 2
		return "orders"
	case strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES"):
		s.writes++
		if len(args) == 5 {
			s.singles++
		}
		for row := range slices.Chunk(args, 5) {
			s.rows++
			s.ids = append(s.ids, row[2].(string))
		}
		return "upserts"
	case strings.HasPrefix(q, "INSERT INTO metadata_search_documents("):
		return "search"
	}
	return "other"
}

func measureMovedDocuments(t *testing.T, f referenceFixture, rec *telemetry.Recorder, issue, team string, n int, report bool) (movedDocumentSQL, time.Duration, time.Duration) {
	t.Helper()
	r := f.request(t, http.MethodPatch, "/api/issue-records/"+issue, map[string]string{"teamId": team})
	ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	var tx atomic.Int64
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	var mu sync.Mutex
	var stats movedDocumentSQL
	var previous, commitBefore, held time.Duration
	driver := map[string]time.Duration{}
	group := "other"
	split := func() {
		sql := elapsed(telemetry.SQL)
		driver[group] += sql - previous
		previous = sql
	}
	// The document lock query has returned by the next statement. Measure
	// through the final observed statement before commit, plus SQL commit
	// itself. This excludes acquisition and gives a lower bound without
	// installing a commit hook (which changes SQLite journal flushing).
	var locked time.Time
	var locking, done bool
	mark := func() {
		if done {
			return
		}
		if locking {
			locked = time.Now()
			locking = false
			commitBefore = elapsed(telemetry.CommitSQL)
		}
		if !locked.IsZero() {
			if committed := elapsed(telemetry.CommitSQL) - commitBefore; committed > 0 {
				held += committed
				done = true
			} else {
				held = time.Since(locked)
			}
		}
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		mark()
		if locked.IsZero() && len(args) > 2 && args[1] == "documents" && strings.Contains(q, "record_key IN (") {
			// The standalone SQLite writer already holds the write lock
			// when it reads the attached rows' orders and sizes.
			if f.db.driver == "sqlite" {
				locking = strings.HasPrefix(q, "SELECT record_key,collection_order,LENGTH(CAST(data AS BLOB)) FROM workspace_metadata_records ")
			} else {
				locking = strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR UPDATE")
			}
		}
		split()
		group = stats.observe(q, args)
	})
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	mark()
	split()
	if report {
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
		control := elapsed(telemetry.SQLBegin) + elapsed(telemetry.CommitSQL)
		t.Logf("documents=%d tx=%d order statements/keys=%d/%d upsert statements/rows=%d/%d single=%d driverSQL=%v begin+commit=%s admissionWait=%s serverIncludingUninstrumentedSQL=%s wall=%s", n, tx.Load(), stats.orders, stats.reads, stats.writes, stats.rows, stats.singles, driver, control, wait, wall-previous-wait-control, wall)
	}
	var got domain.Issue
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != issue || got.Team.ID != team {
		t.Fatalf("move %s: HTTP %d issue=%q team=%q", issue, w.Code, got.ID, got.Team.ID)
	}
	if stats.rows != n || !done || held <= 0 {
		t.Fatalf("move %s: document rows=%d want %d, observed commit=%t held=%s", issue, stats.rows, n, done, held)
	}
	slices.Sort(stats.ids)
	for i, id := range stats.ids {
		if id != movedDocumentID(issue, i) {
			t.Fatalf("document %d: %s", i, id)
		}
	}
	return stats, wall, held
}

func movedDocumentRecorder(t *testing.T) *telemetry.Recorder {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

func TestMovedDocumentsCost(t *testing.T) {
	useProductionAggregateLookups(t)
	timed := flag.Lookup("test.run").Value.String() == "^TestMovedDocumentsCost$"
	f := seedMovedDocuments(t, timed)
	rec := movedDocumentRecorder(t)
	for index, n := range []int{5, 500} {
		issue := referenceIssue(index)
		measureMovedDocuments(t, f, rec, issue, "moved-team", n, true)
		if !timed {
			continue
		}
		var wall, held [7]time.Duration
		for i := range wall {
			team := f.data.Teams[0].ID
			if i%2 == 1 {
				team = "moved-team"
			}
			_, wall[i], held[i] = measureMovedDocuments(t, f, rec, issue, team, n, false)
		}
		slices.Sort(wall[:])
		slices.Sort(held[:])
		t.Logf("documents=%d n=7 request p50=%s document locks held p50 lower bound=%s", n, wall[3], held[3])
	}
}

func TestMovedDocumentsStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedMovedDocuments(t, false)
	rec := movedDocumentRecorder(t)
	grouped := f.db.driver != "sqlite"
	if f.db.driver == "mysql" {
		var packet int
		if err := f.db.QueryRow("SELECT @@SESSION.max_allowed_packet").Scan(&packet); err != nil {
			t.Fatal(err)
		}
		grouped = packet >= 4<<20
	}
	for index, n := range []int{5, 500, 1} {
		stats, _, _ := measureMovedDocuments(t, f, rec, referenceIssue(index), "moved-team", n, true)
		want := n
		if grouped {
			want = (n + 31) / 32
		}
		if stats.orders != 0 || stats.writes != want {
			t.Errorf("%d documents: order reads=%d writes=%d, want 0 and %d", n, stats.orders, stats.writes, want)
		}
	}

	// A stale move must stop before changing a document or its version.
	r := f.request(t, http.MethodPatch, "/api/issue-records/"+referenceIssue(1), map[string]any{"teamId": f.data.Teams[0].ID, "expectedVersion": 99})
	w := httptest.NewRecorder()
	var writes atomic.Int64
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if len(args) > 1 && args[1] == "documents" && strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(") {
			writes.Add(1)
		}
	})
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	if w.Code != http.StatusConflict || writes.Load() != 0 {
		t.Fatalf("stale move: HTTP %d writes=%d", w.Code, writes.Load())
	}
}

// SQLite serializes writers before the move can read the attachments. Let
// the save commit when the issue writer reaches its transaction boundary.
type movedDocumentWriterContext struct {
	context.Context
	commit func()
}

func (c movedDocumentWriterContext) Value(key any) any {
	if calledFrom(".beginTxOn") && calledFrom("(*issueRowWrite).apply") {
		c.commit()
	}
	return c.Context.Value(key)
}

func TestMovedDocumentsEditorSave(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	target := createReferenceTeam(t, f.scalePlatformFixture, "DST", true)
	join := func(name, team string) *http.Client {
		client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, name+"-"+f.key+"@example.test", "member", f.public, team)
		return client
	}
	editor, reader := join("Source", f.private), join("Destination", target.ID)
	for _, order := range []string{"move first", "save first"} {
		t.Run(order, func(t *testing.T) {
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]string{"teamId": f.private, "title": "Move with attachments"}, f.key, http.StatusCreated)
			create := func(title, content string) domain.Document {
				t.Helper()
				return authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
					map[string]string{"issueId": issue.ID, "title": title, "content": content}, f.key, http.StatusCreated)
			}
			doc, sibling := create("Draft", "Original text"), create("Notes", "Other text")
			if err := f.peers.stores[1].ReloadWorkspace(t.Context(), f.key); err != nil {
				t.Fatal(err)
			}
			check := func(w *httptest.ResponseRecorder, want domain.Document, team string) {
				t.Helper()
				var got domain.Document
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
					got.ID != want.ID || got.Title != want.Title || got.Content != want.Content || got.Version != want.Version ||
					got.IssueID != issue.ID || got.IssueTeamID != team || !slices.Equal(got.InheritedTeamIDs, []string{team}) || len(got.TeamIDs) != 0 {
					t.Fatalf("want %s on %s with %q at version %d, HTTP %d %s", want.ID, team, want.Content, want.Version, w.Code, w.Body)
				}
			}
			access := func(want domain.Document, team string, allowed, denied *http.Client) {
				t.Helper()
				path := "/api/documents/" + want.ID
				check(resourceAccessScaleRead(t, f.scalePlatformFixture, allowed, "", http.MethodGet, path, f.key), want, team)
				w := resourceAccessScaleRead(t, f.scalePlatformFixture, denied, "", http.MethodGet, path, f.key)
				if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), want.Content) {
					t.Fatalf("outside %s, GET %s HTTP %d %s", team, path, w.Code, w.Body)
				}
			}
			access(doc, f.private, editor, reader)
			access(sibling, f.private, editor, reader)

			d := documentSaves{f.admin, f.host, f.key, "/api/documents/" + doc.ID}
			sign, _ := d.session(editor)
			admin, _ := d.session(f.admin)
			path := "/api/issue-records/" + issue.ID
			request := outageRequest{http.MethodPatch, path, string(mustJSON(t, map[string]any{"teamId": target.ID, "expectedVersion": issue.Version})), func(r *http.Request) {
				r.Header.Set("X-Workspace-Key", f.key)
				admin(r)
			}}
			body := string(mustJSON(t, map[string]any{"content": "Saved text", "expectedVersion": doc.Version}))
			var saved, moved *httptest.ResponseRecorder
			save := func(ctx context.Context) {
				saved = d.saveThrough(f.peers.second.Config.Handler, ctx, sign, body)
				t.Logf("save HTTP %d %s", saved.Code, saved.Body)
			}
			move := func(ctx context.Context) {
				moved = request.serve(ctx, f.host.Config.Handler)
				t.Logf("move HTTP %d %s", moved.Code, moved.Body)
			}
			if order == "move first" {
				// The callback has prepared a real edit, but has no SQL locks yet.
				restore := store.SetResidentWriteBeforeCommitForTesting(func() {
					if moved == nil && calledFrom(".writeResidentDocumentOnce") {
						move(t.Context())
					}
				})
				defer restore()
				save(t.Context())
				if moved == nil || saved.Code != http.StatusForbidden || strings.Contains(saved.Body.String(), doc.Content) {
					t.Fatalf("move after preparation=%t, save HTTP %d %s", moved != nil, saved.Code, saved.Body)
				}
			} else {
				if config.Driver == "sqlite" {
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
					defer cancel()
					commit, finish := stageSavePeer(t, ctx, f.peers.stores[1], "commitRows", func() { save(ctx) })
					var reached atomic.Bool
					move(movedDocumentWriterContext{ctx, sync.OnceFunc(func() {
						reached.Store(true)
						commit()
					})})
					finish()
					if !reached.Load() {
						t.Fatal("move did not wait for the save")
					}
				} else {
					db := &scaleDatabase{config: config}
					defer db.sqlDB(t).Close()
					var locked atomic.Bool
					holdIssueReferenceWrite(t, db, save, move, func(q string) bool {
						return strings.HasPrefix(q, "INSERT INTO domain_events(")
					}, func(q string, args []any) {
						if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR UPDATE") &&
							len(args) == 4 && args[1] == "documents" && slices.Contains(args, any(doc.ID)) && slices.Contains(args, any(sibling.ID)) {
							locked.Store(true)
						}
					}, nil)
					if !locked.Load() {
						t.Fatal("move did not lock both attachments")
					}
				}
				doc.Content = "Saved text"
				doc.Version++
				check(saved, doc, f.private)
			}
			for _, w := range []*httptest.ResponseRecorder{moved, resourceAccessScaleRead(t, f.scalePlatformFixture, f.admin, "", http.MethodGet, path, f.key)} {
				var got domain.Issue
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != issue.ID ||
					got.Team.ID != target.ID || got.Title != issue.Title || got.Version != issue.Version+1 {
					t.Fatalf("move %s to %s, HTTP %d %s", issue.ID, target.ID, w.Code, w.Body)
				}
			}
			access(doc, target.ID, reader, editor)
			access(sibling, target.ID, reader, editor)
		})
	}
}
