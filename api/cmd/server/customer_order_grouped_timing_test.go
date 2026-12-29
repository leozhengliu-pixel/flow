package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type customerOrderFixture struct {
	referenceFixture
	ctx   context.Context
	rec   *telemetry.Recorder
	pools []*sql.DB
}

func newCustomerOrderFixture(t *testing.T) customerOrderFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute+30*time.Second)
	t.Cleanup(cancel)
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	cfg := metadataPrepareDatabase(t)
	if cfg.Driver != "mysql" {
		t.Skip("MySQL plans")
	}
	customers := func(i int) int {
		if i%10 != 0 {
			return 0
		}
		return 1 + (i/10)%3
	}

	opts := referenceSeedOptions{config: &cfg, editIssue: func(i int, issue *domain.Issue, _ []domain.User) {
		issue.Priority = customers(i) + 1
	}}
	var pools []*sql.DB
	opts.deadline, _ = ctx.Deadline()
	opts.beforeServe = func(repo *store.SQLiteStore) {
		_, _, pools = candidatePools(repo, cfg.Driver)
	}

	opts.afterProjects = func(d *domain.Bootstrap) {
		at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
		d.Documents = make([]domain.Document, 5000)
		for i := range d.Documents {
			id := fmt.Sprintf("guide-%04d", i)
			d.Documents[i] = domain.Document{
				ID: id, SlugID: id, Title: fmt.Sprintf("Orchard harvest %04d", i),
				Content: "Picking and packing instructions.", Version: 1, Creator: d.Viewer,
				TeamIDs: []string{d.Teams[0].ID}, CreatedAt: at, UpdatedAt: at.Add(time.Duration(i) * time.Minute),
			}
		}
	}
	f := seedReferenceRows(t, 20000, 2500, 800, opts)
	// The entire isolated database is dropped by metadataPrepareDatabase.
	f.resources.users, f.resources.workspaces = nil, nil
	personalCheck(t, f.service.stopDeliveryScheduler(ctx))
	ws := f.data.Workspace.URLKey
	for source, want := range map[string]int{
		"issue_records WHERE workspace_key=?":                                    20000,
		"workspace_metadata_records WHERE workspace_key=? AND field='projects'":  2500,
		"workspace_metadata_records WHERE workspace_key=? AND field='documents'": 5000,
	} {
		var n int
		personalCheck(t, f.db.QueryRowContext(ctx, f.db.rebind("SELECT COUNT(*) FROM "+source), ws).Scan(&n))
		if n != want {
			t.Fatalf("%s rows=%d want=%d", source, n, want)
		}
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	personalCheck(t, err)
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	// The list reads the two filter indexes directly. Populate them in
	// batches after import, outside the measured requests.
	accounts := scaleInserter{t: t, db: f.db, columns: 7, prefix: "INSERT INTO customer_filter_records(workspace_key,customer_id,owner_id,status_value,tier_value,revenue,customer_size)"}
	requests := scaleInserter{t: t, db: f.db, columns: 6, prefix: "INSERT INTO customer_request_filter_records(workspace_key,request_id,issue_id,customer_id,important,project_id)"}
	account := func(n int) string { return fmt.Sprintf("account-%03d", n%200) }
	for i := range 200 {
		accounts.add(ws, account(i), "", "active", "", i%11, 0)
	}
	accounts.flush()
	for i := 0; i < 20000; i += 10 {
		n := customers(i)
		for j := 0; j <= n; j++ {
			requests.add(ws, fmt.Sprintf("request-%05d-%d", i, j), referenceIssue(i), account(i/10+j%n), j%2, "")
		}
	}
	requests.add(ws, "request-extra", referenceIssue(0), account(0), 1, "")
	requests.flush()

	var total int
	personalCheck(t, f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM customer_request_filter_records WHERE workspace_key=?", ws).Scan(&total))
	if total != 6000 {
		t.Fatalf("customer requests=%d want=6000", total)
	}
	t.Log("MySQL issues=20000 requests=6000 customers=200")
	return customerOrderFixture{f, ctx, rec, pools}
}

type customerOrderSample struct {
	wall, pool, admission time.Duration
	statements, rows      map[string]int
	driver                map[string]time.Duration
	status, bytes         int
	ids                   []string
	cursor                string
}

func (s *customerOrderSample) observe(q string, elapsed time.Duration, count, rows int) {
	group := "other"
	switch {
	case strings.Contains(q, "customer_request_filter_records"):
		group = "order"
	case strings.Contains(q, "auth_") || strings.Contains(q, "memberships"):
		group = "access"
	case strings.Contains(q, "metadata_"):
		group = "metadata"
	}
	s.driver[group] += elapsed
	s.statements[group] += count
	s.rows[group] += rows
}

func (f customerOrderFixture) measureRead(t *testing.T, path string, want int, trace *candidateTrace) (customerOrderSample, error) {
	t.Helper()
	r := f.request(t, http.MethodGet, path, nil)
	ctx := f.rec.BeginRequest(f.ctx, r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	s := customerOrderSample{driver: map[string]time.Duration{}, statements: map[string]int{}, rows: map[string]int{}}
	var mu sync.Mutex
	done := false
	trace.observe = func(q string, d time.Duration, count, rows int) {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			s.observe(q, d, count, rows)
		}
	}
	r = r.WithContext(context.WithValue(ctx, candidateTraceKey{}, trace))
	w := httptest.NewRecorder()
	wait := candidatePoolWait(f.pools)
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	s.wall = time.Since(start)
	s.pool = candidatePoolWait(f.pools) - wait
	mu.Lock()
	done = true
	mu.Unlock()
	f.rec.EndRequest(ctx, w.Code, false, int64(w.Body.Len()))
	s.admission = elapsed(telemetry.MetadataReadQueue) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.ColdViewWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.WriteLockWait)

	s.status, s.bytes = w.Code, w.Body.Len()
	if w.Code != http.StatusOK {
		return s, fmt.Errorf("GET %s HTTP %d bytes=%d", r.URL.Path, w.Code, s.bytes)
	}
	type item struct{ ID string }
	var page struct {
		Items      []item
		NextCursor string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		return s, err
	}
	items := page.Items
	if len(items) != want || want == 0 || len(s.driver) == 0 {
		return s, fmt.Errorf("%s got %d items, want %d, statements=%v", r.URL.Path, len(items), want, s.statements)
	}
	for _, item := range items {
		if item.ID == "" || slices.Contains(s.ids, item.ID) {
			return s, fmt.Errorf("missing or repeated result ID")
		}
		s.ids = append(s.ids, item.ID)
	}
	s.cursor = page.NextCursor
	return s, nil
}

func (s customerOrderSample) report(t *testing.T, label string) {
	server := s.wall - s.pool - s.admission
	for _, d := range s.driver {
		server -= d
	}
	t.Logf("%s HTTP=%d wall=%s sql=%v poolWait=%s admissionWait=%s serverLessSQLAndWait=%s statements=%v rows=%v", label, s.status, s.wall, s.driver, s.pool, s.admission, server, s.statements, s.rows)
}

// The priority page has the same access CTE, filter, lookahead, tie and
// arguments. Replace only its two score expressions at the test driver so
// the reference goes through the same handler and pool as the grouped page.
func scalarCustomerOrder(order string) string {
	const from = " FROM customer_request_filter_records r LEFT JOIN customer_filter_records c ON c.workspace_key=r.workspace_key AND c.customer_id=r.customer_id WHERE r.workspace_key=i.workspace_key AND r.issue_id=i.id"
	switch order {
	case "customerCount":
		return "(SELECT COUNT(DISTINCT COALESCE(c.customer_id,''))" + from + ")"
	case "customerImportantCount":
		return "(SELECT COUNT(DISTINCT c.customer_id)" + from + " AND r.important<>0)"
	case "customerRevenue":
		return "(SELECT COALESCE(SUM(c.revenue),0) FROM customer_filter_records c WHERE c.workspace_key=i.workspace_key AND c.customer_id IN (SELECT r.customer_id FROM customer_request_filter_records r WHERE r.workspace_key=i.workspace_key AND r.issue_id=i.id))"
	}
	panic("unknown customer order")
}

func (f customerOrderFixture) sample(t *testing.T, order, filter string, scalar bool) (customerOrderSample, candidateStatement) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 100*time.Second)
	defer cancel()
	f.ctx = ctx
	sort := order
	trace := &candidateTrace{capture: func(q string) bool {
		return strings.Contains(q, "COALESCE(i.list_data,i.data),") && strings.Contains(q, "customer_request_filter_records") && strings.Contains(q, " ORDER BY ")
	}}
	if scalar {
		sort = "priority"
		metric := scalarCustomerOrder(order)
		trace.rewrite = func(sql string) string {
			const priority = "(CASE WHEN i.priority=0 THEN 5 ELSE i.priority END)"
			if strings.Count(sql, priority) == 2 {
				return strings.ReplaceAll(sql, priority, metric)
			}
			return sql
		}
	}
	want, rows := 100, 101
	if filter != "" {
		want, rows = 10, 10
	}
	s, err := f.measureRead(t, "/api/issue-records?limit=100&projection=list&direction=desc&sort="+sort+filter, want, trace)
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if err != nil || trace.captures != 1 || s.statements["order"] != 1 || s.rows["order"] != rows || (s.cursor != "") != (filter == "") {
		s.report(t, order)
		t.Fatalf("scalar=%t captures=%d incomplete page: %v", scalar, trace.captures, err)
	}
	stmt := trace.statement
	if (scalar && strings.Count(stmt.query, scalarCustomerOrder(order)) != 2) ||
		(!scalar && !strings.Contains(stmt.query, "GROUP BY r.workspace_key,r.issue_id")) {
		t.Fatal("unexpected order statement")
	}
	return s, stmt
}

func (f customerOrderFixture) plan(t *testing.T, label string, stmt candidateStatement, scalar bool) {
	t.Helper()
	// Avoid running the slow reference a second time. Retain actual loop
	// and row counts for the grouped plan, including the ten-key lookups.
	prefix := "EXPLAIN ANALYZE "
	if scalar {
		prefix = "EXPLAIN FORMAT=TREE "
	}
	var plan string
	if err := f.pools[0].QueryRowContext(f.ctx, prefix+stmt.query, stmt.args...).Scan(&plan); err != nil {
		t.Fatalf("%s plan failed: %s", label, store.DatabaseErrorCode(err))
	}
	literals := regexp.MustCompile(`'(?:''|[^'])*'|flow_prepare_cmd_[0-9]+`)
	for _, line := range strings.Split(plan, "\n") {
		if strings.Contains(line, " on r ") || strings.Contains(line, "Materialize") || strings.Contains(line, " on scores ") {
			for _, arg := range stmt.args {
				if id, ok := arg.(string); ok && id != "" {
					line = strings.ReplaceAll(line, id, "?")
				}
			}
			t.Logf("%s plan | %s", label, literals.ReplaceAllString(line, "?"))
		}
	}
}

func (f customerOrderFixture) refreshStats(t *testing.T) {
	t.Helper()
	rows, err := f.db.QueryContext(f.ctx, "ANALYZE TABLE issue_records, issue_permission_records, customer_request_filter_records, customer_filter_records")
	personalCheck(t, err)
	defer rows.Close()
	ok := 0
	for rows.Next() {
		var table, op, kind, message string
		personalCheck(t, rows.Scan(&table, &op, &kind, &message))
		if kind == "error" || kind == "status" && message != "OK" {
			t.Fatal("table analysis failed")
		}
		if kind == "status" {
			ok++
		}
	}
	personalCheck(t, rows.Err())
	if ok != 4 {
		t.Fatalf("table statuses=%d", ok)
	}
}

func (f customerOrderFixture) compareOrder(t *testing.T, phase, order, filter string, scalar bool, answers map[string][]string) {
	matches, n := 20000, 5
	if filter != "" {
		matches = 10
	} else if phase == "post-import" && scalar {
		// A single wide reference execution may take most of a minute.
		n = 1
	}
	key := fmt.Sprintf("%s matches=%d", order, matches)
	label := fmt.Sprintf("%s %s scalar=%t", key, phase, scalar)
	var samples []customerOrderSample
	var stmt candidateStatement
	for range n {
		sample, statement := f.sample(t, order, filter, scalar)
		if previous := answers[key]; previous != nil && !slices.Equal(sample.ids, previous) {
			t.Fatalf("%s order changed", label)
		}
		answers[key] = sample.ids
		samples = append(samples, sample)
		stmt = statement
	}
	slices.SortFunc(samples, func(a, b customerOrderSample) int { return cmp.Compare(a.wall, b.wall) })
	samples[n/2].report(t, fmt.Sprintf("%s median n=%d", label, n))
	f.plan(t, label, stmt, scalar)
}

func TestCustomerOrderGroupedTiming(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != t.Name() && run != "^"+t.Name()+"$" {
		t.Skipf("measure with -run '^%s$'", t.Name())
	}
	f := newCustomerOrderFixture(t)
	var ids []string
	// Ten keys have 30 requests including duplicates, out of 6,000 total.
	for i := range 10 {
		ids = append(ids, referenceIssue(i*10))
	}
	narrow := "&filter=" + url.QueryEscape(string(mustJSON(t, store.IssueFilter{Field: "id", Values: ids})))
	answers := map[string][]string{}
	for _, phase := range []string{"post-import", "fresh"} {
		if phase == "fresh" {
			f.refreshStats(t)
		}
		for _, scalar := range []bool{false, true} {
			for _, filter := range []string{"", narrow} {
				for _, order := range []string{"customerCount", "customerImportantCount", "customerRevenue"} {
					name := fmt.Sprintf("%s/%s/scalar=%t/narrow=%t", phase, order, scalar, filter != "")
					t.Run(name, func(t *testing.T) {
						f.compareOrder(t, phase, order, filter, scalar, answers)
					})
				}
			}
		}
	}
}
