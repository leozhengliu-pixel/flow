package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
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

type labelDeletionSize struct{ projects, issues, members, samples int }

var labelDeletionSizes = []labelDeletionSize{{10, 1000, 10, 20}, {2500, 20000, 800, 7}}

func labelDeletionSeed(t *testing.T, size labelDeletionSize) (scalePlatformFixture, *scaleDatabase, []string) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0]
	db := &scaleDatabase{repo: repo, config: cfg, key: ws.URLKey, workspaceID: ws.ID}
	reader := db.sqlDB(t)
	t.Cleanup(func() { _ = reader.Close() })
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, size.members-1)
	members, err := repo.ListMembers(ctx, ws.ID)
	personalCheck(t, err)
	if len(members) != size.members || !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatalf("expected bounded journal fixture with %d members, got %d", size.members, len(members))
	}
	// Each request removes one distinct label from the same projects and
	// 1,000 issues. No worker drains the queued issue cascades during sampling.
	var labels []domain.IssueLabel
	var ids []string
	for i := range size.samples {
		id := fmt.Sprintf("delete-cost-%02d", i)
		labels = append(labels, domain.IssueLabel{ID: id, Name: id, Scope: "Workspace", ResourceType: "issue"})
		ids = append(ids, id)
	}
	at := time.Now().UTC()
	personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.labels", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		d.Labels = append(d.Labels, labels...)
		for i := range size.projects {
			id := fmt.Sprintf("cost-project-%04d", i)
			d.Projects = append(d.Projects, domain.Project{ID: id, SlugID: id, Name: id, TeamIDs: []string{team.ID}, Status: f.data.ProjectStatuses[0], LabelIDs: slices.Clone(ids), CreatedAt: at, UpdatedAt: at})
		}
		return nil
	}))
	state := statesForTeam(&f.data, team.ID)[0]
	for offset := 0; offset < size.issues; offset += 1000 {
		batch := make([]domain.Issue, min(1000, size.issues-offset))
		for i := range batch {
			n := offset + i + 1
			id := fmt.Sprintf("cost-issue-%05d", n)
			batch[i] = domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Team: team, State: state, Title: id, Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
			if offset == 0 {
				batch[i].Labels = slices.Clone(labels)
			}
		}
		personalCheck(t, repo.ImportIssues(store.WithColdTool(ctx), db.key, batch))
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare label fixture: %+v, %v", report, err)
	}
	personalCheck(t, repo.RefreshInstalledMetadataSource(ctx, db.key))
	if cfg.Driver == "postgres" || cfg.Driver == "postgresql" {
		metadataReloadSourceExec(t, db, "ANALYZE workspace_metadata_records, metadata_catalog_relations, metadata_catalog, record_versions, issue_records, issue_label_records, workspace_memberships")
	}
	counts := db.query(t, "SELECT label_id,COUNT(*) FROM issue_label_records WHERE workspace_key=? GROUP BY label_id ORDER BY label_id", db.key)
	defer counts.Close()
	var got []string
	for counts.Next() {
		var id string
		var n int
		personalCheck(t, counts.Scan(&id, &n))
		if n != 1000 {
			t.Fatalf("%s references %d issues", id, n)
		}
		got = append(got, id)
	}
	personalCheck(t, counts.Err())
	if !slices.Equal(got, ids) {
		t.Fatal("unexpected issue labels")
	}
	return f, db, ids
}

type labelDeletionSample struct {
	wall, held, acquire, wait, outsideSQL time.Duration
	sql                                   map[string]time.Duration
	statements, rows                      map[string]int
	transactions                          int64
}

// Count canonical project keys and catalog tuples separately. The postimage
// check below verifies every affected ID outside SQL timing.
func labelDeletionShape(q string, args []any) (string, int) {
	if len(args) >= 3 && args[1] == "projects" {
		switch {
		case strings.HasPrefix(q, "INSERT INTO metadata_catalog("):
			return "catalog", len(args) / 11
		case strings.HasPrefix(q, "DELETE FROM metadata_catalog_relations "):
			return "clearRelations", len(args) - 2
		case strings.HasPrefix(q, "INSERT INTO metadata_catalog_relations("):
			return "relations", len(args) / 6
		}
	}
	if !strings.Contains(q, "workspace_metadata_records") {
		return "other", 0
	}
	shape := "other"
	switch {
	case strings.HasPrefix(q, "SELECT octet_length(data) FROM "), strings.HasPrefix(q, "SELECT length(data) FROM "):
		shape = "length"
	case strings.HasPrefix(q, "SELECT collection_order,data FROM "), strings.HasPrefix(q, "SELECT field,record_key,collection_order,data FROM "):
		shape = "body"
	case strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data="):
		shape = "update"
		// Count the selected keys once, excluding CASE operands.
		if set, _, ok := strings.Cut(q, " WHERE "); ok {
			args = args[strings.Count(set, "?"):]
		}
	default:
		return "other", 0
	}
	// PostgreSQL can append a recheck containing the same keys.
	if base, _, ok := strings.Cut(q, " AND NOT EXISTS ("); ok {
		args = args[:strings.Count(base, "?")]
	}
	count := 0
	for _, arg := range args {
		if id, ok := arg.(string); ok && strings.HasPrefix(id, "cost-project-") {
			count++
		}
	}
	if count == 0 {
		return "other", 0
	}
	return shape, count
}

func measureLabelDeletion(t *testing.T, f scalePlatformFixture, db *scaleDatabase, rec *telemetry.Recorder, id string, remaining []string, projects int) labelDeletionSample {
	t.Helper()
	path := "/api/labels/" + id
	ctx := rec.BeginRequest(t.Context(), "/api/labels/{id}", "DELETE")
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	s := labelDeletionSample{sql: map[string]time.Duration{}, statements: map[string]int{}, rows: map[string]int{}}
	var tx atomic.Int64
	var mu sync.Mutex
	var previous time.Duration
	var locked, committed time.Time
	shape := "other"
	finish := func() {
		total := elapsed(telemetry.SQL)
		s.sql[shape] += total - previous
		previous = total
	}
	// SQLite has no row-lock stage. Measure from the return of the first
	// directory DELETE to its commit reply, while the writer owns the database.
	sqlite := db.config.Driver == "sqlite"
	if sqlite {
		defer f.repository.SetObservedCommitAnswerForTesting(func() error {
			mu.Lock()
			defer mu.Unlock()
			if !locked.IsZero() && committed.IsZero() {
				committed = time.Now()
			}
			return nil
		})()
	}
	deleting := false
	ctx = store.WithSQLStatementArgsObserverForTesting(store.WithSQLTransactionCountForTesting(ctx, &tx), func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		if deleting && locked.IsZero() {
			locked = time.Now()
		}
		deleting = strings.HasPrefix(q, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labels'")
		finish()
		var n int
		shape, n = labelDeletionShape(q, args)
		s.statements[shape]++
		s.rows[shape] += n
	})
	r, w := draftRequest(ctx, f, f.admin, "DELETE", path, ""), httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	s.wall = time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	finish()
	s.transactions = tx.Load()
	s.held, s.acquire = elapsed(telemetry.SQLWriteLockHold), elapsed(telemetry.SQLWriteLockAcquire)
	if sqlite && !locked.IsZero() && committed.After(locked) {
		s.held = committed.Sub(locked)
	}
	s.wait = elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait)
	s.outsideSQL = s.wall - previous
	if w.Code != 204 || s.transactions == 0 || s.held <= 0 || previous <= 0 {
		t.Fatalf("DELETE %s HTTP %d %s sample %+v", id, w.Code, w.Body, &s)
	}
	rows := db.query(t, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' ORDER BY record_key", db.key)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var key string
		var raw []byte
		var p domain.Project
		personalCheck(t, rows.Scan(&key, &raw))
		personalCheck(t, json.Unmarshal(raw, &p))
		if key != fmt.Sprintf("cost-project-%04d", n) || p.ID != key || !slices.Equal(p.LabelIDs, remaining) {
			t.Fatalf("unexpected project %s after deleting %s", key, id)
		}
		n++
	}
	personalCheck(t, rows.Err())
	if n != projects {
		t.Fatalf("checked %d of %d projects", n, projects)
	}
	return s
}

func labelDeletionRecorder(t *testing.T) *telemetry.Recorder {
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	personalCheck(t, err)
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

func TestLabelDeletionCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("opt in by exact name")
	}
	useProductionAggregateLookups(t)
	rec := labelDeletionRecorder(t)
	for _, size := range labelDeletionSizes {
		t.Run(fmt.Sprint(size.projects), func(t *testing.T) {
			f, db, ids := labelDeletionSeed(t, size)
			var samples []labelDeletionSample
			for i, id := range ids {
				samples = append(samples, measureLabelDeletion(t, f, db, rec, id, ids[i+1:], size.projects))
			}
			// Keep the breakdown paired with the median request.
			slices.SortFunc(samples, func(a, b labelDeletionSample) int { return cmp.Compare(a.wall, b.wall) })
			m := samples[(len(samples)-1)/2]
			t.Logf("%s projects=%d issues=%d labeled=1000 members=%d n=%d p50=%s held=%s lockSQL=%s admissionWait=%s driverSQL=%v wallLessDriverSQL=%s tx=%d statements=%v rows=%v", db.config.Driver, size.projects, size.issues, size.members, len(samples), m.wall, m.held, m.acquire, m.wait, m.sql, m.outsideSQL, m.transactions, m.statements, m.rows)
		})
	}
}
