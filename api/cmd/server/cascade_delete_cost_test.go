package main

import (
	"cmp"
	"context"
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

type cascadeDeleteFixture struct {
	scalePlatformFixture
	db *scaleDatabase
}

func newCascadeDeleteFixture(t *testing.T, issues, projects, members int) cascadeDeleteFixture {
	t.Helper()
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	db := &scaleDatabase{config: cfg}
	reader := db.sqlDB(t)
	t.Cleanup(func() { reader.Close() })
	ws, team := f.data.Workspace, f.data.Teams[0]
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, members-1)
	directory, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(directory) != members {
		t.Fatalf("directory size %d: %v", len(directory), err)
	}
	repairFixtureJournal(t, repo)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	personalCheck(t, repo.MutateWorkspace(ctx, ws.URLKey, "test.cascade_seed", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = directory, nil
		for _, member := range directory {
			d.Users = append(d.Users, member.User)
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("cascade-project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at}
		}
		return nil
	}))
	for start := 0; start < issues; start += 1000 {
		batch := make([]domain.Issue, min(1000, issues-start))
		for i := range batch {
			n := start + i + 1
			id := fmt.Sprintf("cascade-issue-%05d", n)
			batch[i] = domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Title: id, Team: team, State: f.data.States[0], Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
		}
		personalCheck(t, repo.ImportIssues(ctx, ws.URLKey, batch))
	}
	return cascadeDeleteFixture{f, db}
}

// Recreate the same draft keys between samples and replace any deleted
// project. The other viewer keeps one draft throughout.
func (f cascadeDeleteFixture) seed(t *testing.T, n int, target string, extra func(*domain.Bootstrap)) {
	t.Helper()
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	ws, repo := f.data.Workspace.URLKey, f.repository
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	personalCheck(t, repo.MutateWorkspace(ctx, ws, "draft.created", target, nil, func(d *domain.Bootstrap) error {
		if target != "" && !slices.ContainsFunc(d.Projects, func(p domain.Project) bool { return p.ID == target }) {
			d.Projects = append(d.Projects, domain.Project{ID: target, Name: target, TeamIDs: []string{f.data.Teams[0].ID}, Status: f.data.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at})
		}
		d.Drafts = []domain.Draft{{ID: "keep", Type: "issue", UserID: ws + "-member0", CreatedAt: at, UpdatedAt: at}}
		for i := range n {
			id := fmt.Sprintf("draft-%04d", n-i)
			d.Drafts = append(d.Drafts, domain.Draft{ID: id, Type: "project", ResourceID: target, UserID: f.data.Viewer.ID, Title: id, CreatedAt: at, UpdatedAt: at})
		}
		if extra != nil {
			extra(d)
		}
		return nil
	}))
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.RecordJournalReady() {
		t.Fatalf("fixture coverage: %v ready=%t", err, report.Ready)
	}
	personalCheck(t, repo.RefreshInstalledMetadataSource(ctx, ws))
	if strings.HasPrefix(f.db.config.Driver, "postgres") {
		_, err := f.db.sqlDB(t).ExecContext(ctx, "ANALYZE auth_users, workspace_memberships, team_memberships, workspace_metadata_records, issue_records, record_versions, record_journal_dirty, metadata_catalog, metadata_catalog_relations, metadata_catalog_collections")
		personalCheck(t, err)
	}
}

type cascadeDeleteSample struct {
	wall, held, begin, commit, wait, server time.Duration
	queries                                 map[string]int
	sql                                     map[string]time.Duration
	tx                                      int64
	relationRows                            int
}

// Read the completed SQL duration before the next statement starts. As
// with the invite measurement, uninstrumented work stays in the residual.
func (f cascadeDeleteFixture) measure(t *testing.T, rec *telemetry.Recorder, path string, n int) cascadeDeleteSample {
	t.Helper()
	checkRows := func(deleted int) {
		rows := f.db.query(t, `SELECT v.record_key,v.deleted,m.record_key IS NULL,c.record_key IS NULL
			FROM record_versions v LEFT JOIN workspace_metadata_records m ON m.workspace_key=v.workspace_key AND m.field=v.field AND m.record_key=v.record_key
			LEFT JOIN metadata_catalog c ON c.workspace_key=v.workspace_key AND c.field=v.field AND c.record_key=v.record_key
			WHERE v.workspace_key=? AND v.field='drafts' ORDER BY v.record_key`, f.data.Workspace.URLKey)
		defer rows.Close()
		for i := 1; i <= n+1; i++ {
			want, flag := fmt.Sprintf("draft-%04d", i), deleted
			if i > n {
				want, flag = "keep", 0
			}
			var id string
			var tombstone int
			var missing, retired bool
			if !rows.Next() || rows.Scan(&id, &tombstone, &missing, &retired) != nil || id != want || tombstone != flag || missing != (flag != 0) || retired != missing {
				t.Fatalf("want %s deleted=%d, got %s deleted=%d missing=%t retired=%t: %v", want, flag, id, tombstone, missing, retired, rows.Err())
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("unexpected draft rows: %v", rows.Err())
		}
	}
	checkRows(0)
	relations := func() int {
		rows := f.db.query(t, `SELECT COUNT(*) FROM metadata_catalog_relations WHERE workspace_key=? AND field='drafts' AND record_key<>'keep'`, f.data.Workspace.URLKey)
		defer rows.Close()
		var n int
		if !rows.Next() || rows.Scan(&n) != nil {
			t.Fatalf("draft relations: %v", rows.Err())
		}
		return n
	}
	initialRelations := relations()
	r := draftRequest(t.Context(), f.scalePlatformFixture, f.admin, http.MethodDelete, path, "")
	ctx := r.Context()
	total := func(telemetry.Stage) time.Duration { return 0 }
	if rec != nil {
		ctx = rec.BeginRequest(ctx, path, r.Method)
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		total = func(stage telemetry.Stage) time.Duration {
			return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
		}
	}
	var tx atomic.Int64
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	var mu sync.Mutex
	s := cascadeDeleteSample{queries: map[string]int{}, sql: map[string]time.Duration{}}
	group, previous := "other", time.Duration(0)
	account := func() {
		if rec != nil {
			now := total(telemetry.SQL)
			s.sql[group] += now - previous
			previous = now
		}
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		account()
		group = "other"
		if len(args) > 1 && args[1] == "drafts" {
			switch {
			case strings.HasPrefix(q, "DELETE FROM workspace_metadata_records "):
				group = "parent"
			case strings.HasPrefix(q, "SELECT omitted FROM metadata_catalog "):
				group = "omitted"
			case strings.HasPrefix(q, "DELETE FROM metadata_catalog_relations "):
				group = "relations"
			case strings.HasPrefix(q, "DELETE FROM metadata_catalog "):
				group = "catalog"
			}
		}
		if len(args) == 3 && args[2] == "drafts" && strings.HasPrefix(q, "UPDATE metadata_catalog_collections SET revision=") {
			group = "revision"
		}
		if strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty") {
			group = "dirty"
		}
		s.queries[group]++
	})
	w := httptest.NewRecorder()
	var before, after map[string][3]int64
	var start time.Time
	if rec != nil {
		before = store.WriteLockHoldsSnapshot()
		start = time.Now()
	}
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	if rec != nil {
		s.wall = time.Since(start)
		after = store.WriteLockHoldsSnapshot()
		rec.EndRequest(ctx, w.Code, false, 0)
	}
	if w.Code != 204 {
		t.Fatalf("DELETE %s: HTTP %d", path, w.Code)
	}
	mu.Lock()
	account()
	s.tx = tx.Load()
	for name, stat := range after {
		s.held += time.Duration(stat[1] - before[name][1])
	}
	s.begin, s.commit = total(telemetry.SQLBegin), total(telemetry.CommitSQL)
	s.wait = total(telemetry.WriteWorkWait) + total(telemetry.WriteLockWait) + total(telemetry.ColdSlotWait)
	s.server = s.wall - previous - s.begin - s.commit - s.wait
	mu.Unlock()
	checkRows(1)
	s.relationRows = initialRelations
	if left := relations(); left != 0 {
		t.Fatalf("retained %d draft relations", left)
	}
	return s
}

func TestCascadeDeleteCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("measure with -run '^TestCascadeDeleteCost$'")
	}
	useProductionAggregateLookups(t)
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	personalCheck(t, err)
	rec.Start()
	defer rec.Close(context.Background())
	for _, n := range []int{5, 1000} {
		for _, route := range []string{"drafts", "projects"} {
			t.Run(fmt.Sprintf("%s/%d", route, n), func(t *testing.T) {
				projects := 2500
				if route == "projects" {
					projects--
				}
				f := newCascadeDeleteFixture(t, 20000, projects, 800)
				var samples []cascadeDeleteSample
				var holds []time.Duration
				for i := range 7 {
					target, path := "", "/api/drafts"
					if route == "projects" {
						target = fmt.Sprintf("target-%d", i)
						path = "/api/projects/" + target
					}
					f.seed(t, n, target, nil)
					s := f.measure(t, rec, path, n)
					samples = append(samples, s)
					holds = append(holds, s.held)
				}
				slices.Sort(holds)
				slices.SortFunc(samples, func(a, b cascadeDeleteSample) int { return cmp.Compare(a.wall, b.wall) })
				p := samples[3]
				t.Logf("%s %s issues=20000 projects=2500 members=800 draftRows=%d catalogRows=%d relationRows=%d n=7 p50=%s writeMu=%s writeMuP50=%s tx=%d statements=%v SQL=%v begin=%s commit=%s wait=%s serverResidual=%s", f.db.config.Driver, route, n, n, p.relationRows, p.wall, p.held, holds[3], p.tx, p.queries, p.sql, p.begin, p.commit, p.wait, p.server)
			})
		}
	}
}
