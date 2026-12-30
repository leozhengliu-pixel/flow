package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// TestSharedIssueLookupCost compares captured, uncached SQL. Plan execution
// and answer checks are outside the samples. Timings include fetching all
// columns, including the page's lookahead row, but no application decoding.
func TestSharedIssueLookupCost(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns, config.MaxIdleConns = 8, 8
	fixture := openJournalScaleDatabase(t, config)
	f := fixture.SQLiteStore
	large := lookupWorkspace{data: fixture.data, size: 20000}
	large.seed(t, f, 1)
	large.measure(t, f, 1, false)
	large.measure(t, f, 1, true)

	small := lookupWorkspace{data: selectedExtraWorkspace(t, fixture, idgen.New("lookup-")), size: 300}
	other := lookupWorkspace{data: selectedExtraWorkspace(t, fixture, idgen.New("lookup-")), size: 300}
	small.seed(t, f, 1)
	other.seed(t, f, 1)
	// Separate the effect of adding workspace keys from changing fan-out.
	large.measure(t, f, 1, true)
	large.measure(t, f, 1000, true)
	for _, percent := range []int{5, 30} {
		for _, w := range []*lookupWorkspace{&large, &small, &other} {
			w.seed(t, f, w.size*percent/100)
		}
		for _, w := range []*lookupWorkspace{&small, &large} {
			for _, grants := range []int{1, 20, 1000} {
				w.measure(t, f, grants, true)
			}
		}
	}
	other.checkEdges(t, f)
}

type lookupWorkspace struct {
	data           domain.Bootstrap
	size, children int
}

func (w *lookupWorkspace) id(i int) string {
	return fmt.Sprintf("%s-%05d", w.data.Workspace.URLKey, i)
}

// The first size/3 roots belong to a private team. Child j has
// root j as its parent. Grow the forest by replacing only the new children,
// keeping the issue keys, bodies and sort order fixed across distributions.
func (w *lookupWorkspace) seed(t *testing.T, f *SQLiteStore, children int) {
	ctx, key := t.Context(), w.data.Workspace.URLKey
	start := 0
	if w.children != 0 {
		start = w.size - children
	}
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for end := w.size - w.children; start < end; {
		batch := min(128, end-start)
		var args []any
		for i := start; i < start+batch; i++ {
			root := i
			var parent *string
			if i >= w.size-children {
				root = w.size - 1 - i
				id := w.id(root)
				parent = &id
			}
			team := w.data.Teams[0]
			if root < w.size/3 {
				team = domain.Team{ID: "private", Key: "PVT", Private: true}
			}
			issue := domain.Issue{ID: w.id(i), Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Number: i + 1,
				Title: "Shared issue lookup", Description: strings.Repeat("Issue body. ", 20),
				Team: team, State: w.data.States[i%min(3, len(w.data.States))], Creator: w.data.Viewer,
				ParentID: parent, SortOrder: float64(w.size - i), Version: 1, CreatedAt: stamp, UpdatedAt: stamp}
			values, err := issueRecordValues(key, issue)
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, values...)
		}
		tuples := strings.Repeat(issueRecordValuesSQL+",", batch-1) + issueRecordValuesSQL
		if _, err := f.db.ExecContext(ctx, issueRecordInsert+tuples+issueRecordUpdate, args...); err != nil {
			t.Fatal(err)
		}
		start += batch
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_scope_counts WHERE workspace_key=?", key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO issue_scope_counts(workspace_key,scope_type,scope_id,state_id,state_type,priority,archived,total)
		SELECT workspace_key,'team',team_id,state_id,state_type,priority,archived,COUNT(*) FROM issue_records
		WHERE workspace_key=? GROUP BY workspace_key,team_id,state_id,state_type,priority,archived`, key); err != nil {
		t.Fatal(err)
	}
	w.children = children
}

func (w *lookupWorkspace) grant(ctx context.Context, t *testing.T, f *SQLiteStore, grants int) (*IssueRecordAccess, int) {
	key := w.data.Workspace.URLKey
	access := &IssueRecordAccess{UserID: "member", WorkspaceID: w.data.Workspace.ID, VisibleTeamIDs: []string{w.data.Teams[0].ID}}
	roots := min(grants, w.size-w.children)
	// At 300 issues, 1,000 permission rows necessarily overlap. Give
	// additional grants to visible teams, keeping the UNION's input real.
	if grants > roots {
		access.VisibleTeamIDs = append(access.VisibleTeamIDs, "second", "third", "fourth")
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_permission_records WHERE workspace_key=?", key); err != nil {
		t.Fatal(err)
	}
	var tuples []string
	var args []any
	for i := range grants {
		kind, subject := "user", access.UserID
		if i >= roots {
			kind, subject = "team", access.VisibleTeamIDs[i/roots-1]
		}
		tuples = append(tuples, "(?,?,?,?,?)")
		args = append(args, key, w.id(i%roots), kind, subject, "viewer")
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES "+strings.Join(tuples, ","), args...); err != nil {
		t.Fatal(err)
	}
	return access, roots
}

func (w *lookupWorkspace) measure(t *testing.T, f *SQLiteStore, grants int, analyze bool) {
	ctx, key := t.Context(), w.data.Workspace.URLKey
	w.lookupCases(ctx, t, f, grants, analyze, func(label, kind, product string, values []any, roots int) {
		statements := sharedLookupStatements(t, f, product)
		var plans [2]string
		for i, statement := range statements {
			plans[i] = sharedLookupPlan(t, f, statement, values, roots)
		}
		if f.dialect == "mysql" && w.size == 20000 && w.children == 1 {
			requireIndexLookup(t, f, statements[0], values, "child", "issue_records_parent_idx", "parent_id", "parent.id")
		}
		if raceDetector {
			return // Speed means nothing here, and sampling it takes over ten minutes.
		}
		control := ""
		if kind == "count" && grants == 1 && f.dialect != "sqlite" {
			// Same table, alias and keys. Compare a known parent with a
			// recursive one, then vary only the join spelling/order.
			probe := "SELECT child.id FROM issue_records child WHERE child.workspace_key=? AND child.parent_id=?"
			control = fmt.Sprintf(" stats=%q probe=%q", sharedLookupStats(t, f), sharedLookupPlan(t, f, probe, []any{key, w.id(0)}, 0))
			inner := strings.Replace(product, sharedLookupStep, "INNER JOIN issue_records child ON child.workspace_key=? AND child.parent_id=parent.id", 1)
			control += fmt.Sprintf(" inner=%q", sharedLookupPlan(t, f, inner, values, roots))
			if f.dialect == "mysql" {
				ordered := strings.Replace(product, "parent CROSS JOIN", "parent STRAIGHT_JOIN", 1)
				control += fmt.Sprintf(" ordered=%q", sharedLookupPlan(t, f, ordered, values, roots))
			}
		}
		for _, readers := range []int{1, 8} {
			timing := sharedLookupSamples(t, f, statements, values, readers)
			fmt.Printf("shared-lookup %s query=%s readers=%d %s product=%q candidate=%q%s\n", label, kind, readers, timing, plans[0], plans[1], control)
		}
	})
}

func (w *lookupWorkspace) lookupCases(ctx context.Context, t *testing.T, f *SQLiteStore, grants int, analyze bool, visit func(string, string, string, []any, int)) {
	key := w.data.Workspace.URLKey
	access, roots := w.grant(ctx, t, f, grants)
	if analyze {
		for _, table := range []string{"issue_records", "issue_permission_records", "issue_scope_counts"} {
			if f.dialect == "mysql" {
				// ANALYZE TABLE can report an error in its result set.
				status, err := sharedLookupRows(ctx, f, "ANALYZE TABLE "+table, nil)
				if err != nil || len(status) < 4 || status[len(status)-2] != "status" || slices.Contains(status, "error") {
					t.Fatalf("analyze %s: %v %v", table, status, err)
				}
			} else if _, err := f.db.ExecContext(ctx, "ANALYZE "+table); err != nil {
				t.Fatal(err)
			}
		}
	}
	var spaces, rows, empty, distinct int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT workspace_key),COUNT(*),SUM(CASE WHEN parent_id='' THEN 1 ELSE 0 END),COUNT(DISTINCT parent_id) FROM issue_records`).Scan(&spaces, &rows, &empty, &distinct); err != nil {
		t.Fatal(err)
	}
	label := fmt.Sprintf("db=%s issues=%d children=%d grants=%d roots=%d inherited=%d analyze=%t workspaces=%d table_rows=%d empty=%d distinct_parent=%d",
		f.dialect, w.size, w.children, grants, roots, min(roots, w.children), analyze, spaces, rows, empty, distinct)
	q := IssueRecordQuery{Workspace: key, Access: access, Archived: "false", Summary: true, Limit: 100}
	want := int64(w.size - w.size/3 - w.children + min(roots, w.size/3) + min(roots, w.children))
	for _, kind := range []string{"count", "groups", "page"} {
		var product string
		var values []any
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(statement string, params []any) {
			if strings.Contains(statement, "FROM shared_issues parent") {
				if product != "" {
					t.Fatalf("%s: multiple %s statements", label, kind)
				}
				product, values = statement, slices.Clone(params)
			}
		})
		switch kind {
		case "count":
			total, err := f.countIssueRecordsSQL(observed, q)
			if err != nil || total != want {
				t.Fatalf("%s count=%d want=%d: %v", label, total, want, err)
			}
		case "groups":
			grouped := q
			grouped.GroupBy = "status"
			groups, err := f.countIssueGroups(observed, grouped)
			var total int64
			for _, group := range groups {
				total += group.Count
			}
			if err != nil || total != want {
				t.Fatalf("%s groups=%d want=%d: %v", label, total, want, err)
			}
		case "page":
			page, err := f.queryIssueRecordsSQL(observed, q)
			if err != nil || len(page.Items) != q.Limit || !page.HasMore {
				t.Fatalf("%s page=%d more=%t: %v", label, len(page.Items), page.HasMore, err)
			}
		}
		visit(label, kind, product, values, roots)
	}
}

const sharedLookupStep = "CROSS JOIN issue_records child WHERE child.workspace_key=? AND child.parent_id=parent.id"

func sharedLookupLateral(t *testing.T, product string) string {
	t.Helper()
	if strings.Count(product, sharedLookupStep) != 1 {
		t.Fatalf("expected one shared child lookup in %s", product)
	}
	const lateral = `CROSS JOIN LATERAL (SELECT child.id FROM issue_records child
		WHERE child.workspace_key=? AND child.parent_id=parent.id AND child.parent_id>'' OFFSET 0) child`
	return strings.Replace(product, sharedLookupStep, lateral, 1)
}

func TestSharedIssueLookupStatement(t *testing.T) {
	prefix, args := issueAccessCTE(IssueRecordQuery{
		Workspace: "key",
		Access:    &IssueRecordAccess{UserID: "member", WorkspaceID: "workspace", VisibleTeamIDs: []string{"a", "b"}},
	})
	want := `WITH RECURSIVE shared_issues(id) AS (
	 SELECT p.issue_id FROM issue_permission_records p WHERE p.workspace_key=? AND (
	 (p.subject_type='user' AND p.subject_id=?) OR
	 (p.subject_type='workspace' AND p.subject_id IN ('',?,?)) OR
	 (p.subject_type='team' AND p.subject_id IN (?,?)))
	 UNION SELECT child.id FROM shared_issues parent ` + sharedLookupStep + `
	) SELECT id FROM shared_issues`
	if !slices.Equal(args, []any{"key", "member", "workspace", "key", "a", "b", "key"}) {
		t.Fatalf("shared issue bindings: %v", args)
	}
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		expected := want
		switch dialect {
		case "mysql":
			expected = strings.Replace(expected, "issue_records child", "issue_records child FORCE INDEX (issue_records_parent_idx)", 1)
		case "postgres":
			for i := range args {
				expected = strings.Replace(expected, "?", "$"+strconv.Itoa(i+1), 1)
			}
		}
		if got := rewriteSQL(prefix+"SELECT id FROM shared_issues", dialect); got != expected {
			t.Errorf("%s: got %q, want %q", dialect, got, expected)
		}
	}
}

func TestSharedIssueLookupAnswers(t *testing.T) {
	fixture := journalScaleDatabase(t)
	f, key := fixture.SQLiteStore, fixture.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(fixture.data, 9)
	issues[1].ParentID, issues[2].ParentID = &issues[0].ID, &issues[1].ID
	issues[3].ArchivedAt = &issues[3].CreatedAt
	issues[4].ParentID = &issues[3].ID
	issues[5].ParentID, issues[6].ParentID = &issues[6].ID, &issues[5].ID
	issues[8].ParentID = &issues[7].ID
	insertLookupIssues(t, f, key, issues)
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM issue_records WHERE workspace_key=? AND id=?", key, issues[7].ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		// The first ID is the grant, including when the parent is gone.
		want []int
	}{
		{"no share", nil},
		{"one share", []int{1, 2}},
		{"archived parent", []int{3, 4}},
		{"cycle", []int{5, 6}},
		{"three levels", []int{0, 1, 2}},
		{"deleted parent", []int{7, 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []string
			for _, i := range tc.want {
				want = append(want, issues[i].ID)
			}
			if len(want) != 0 {
				if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,?,?,?)", key, want[0], "user", tc.name, "viewer"); err != nil {
					t.Fatal(err)
				}
			}
			prefix, args := issueAccessCTE(IssueRecordQuery{Workspace: key, Access: &IssueRecordAccess{UserID: tc.name, WorkspaceID: fixture.data.Workspace.ID}})
			query := prefix + "SELECT id FROM shared_issues ORDER BY id"
			pair := sharedLookupStatements(t, f, query)
			statements := pair[:]
			if f.dialect == "postgres" {
				statements = append(statements, sharedLookupLateral(t, query))
			}
			for _, statement := range statements {
				got, err := sharedLookupRows(t.Context(), f, statement, args)
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("%s: got %v, want %v: %v", statement, got, want, err)
				}
			}
		})
	}
}

func sharedLookupStatements(t *testing.T, f *SQLiteStore, product string) [2]string {
	t.Helper()
	if strings.Count(product, sharedLookupStep) != 1 {
		t.Fatalf("expected one shared child lookup in %s", product)
	}
	if f.dialect == "mysql" {
		// The observer captures SQL before dialect rewriting. Keep the
		// unhinted statement as the control for the deployed query.
		return [2]string{rewriteSQL(product, f.dialect), product}
	}
	change := "CROSS JOIN " + f.issueParentIndex("child") + " WHERE child.workspace_key=? AND child.parent_id=parent.id"
	if f.dialect == "postgres" {
		change = sharedLookupStep + " AND child.parent_id<>''"
	}
	return [2]string{product, strings.Replace(product, sharedLookupStep, change, 1)}
}

// Verify the closure itself before the outer visibility and archive filters.
// A missing parent with a retained grant still seeds the walk. The cycle
// includes an archived issue and two keys that differ at character 191.
func (w *lookupWorkspace) checkEdges(t *testing.T, f *SQLiteStore) {
	key := w.data.Workspace.URLKey
	a, b := strings.Repeat("x", 190)+"a", strings.Repeat("x", 190)+"b"
	missing := "absent"
	issues := issueSearchProjectionIssues(w.data, 4)
	issues[0].ID, issues[0].ParentID = a, &b
	issues[1].ID, issues[1].ParentID = b, &a
	issues[1].ArchivedAt = &issues[1].CreatedAt
	issues[2].ParentID, issues[3].ParentID = &b, &missing
	insertLookupIssues(t, f, key, issues)
	for _, id := range []string{a, missing} {
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,?,?,?)", key, id, "user", "member", "viewer"); err != nil {
			t.Fatal(err)
		}
	}
	prefix, args := issueAccessCTE(IssueRecordQuery{Workspace: key, Access: &IssueRecordAccess{WorkspaceID: w.data.Workspace.ID, UserID: "member", VisibleTeamIDs: []string{w.data.Teams[0].ID}}})
	want := []string{a, b, issues[2].ID, issues[3].ID, missing}
	slices.Sort(want)
	for _, statement := range sharedLookupStatements(t, f, prefix+"SELECT id FROM shared_issues") {
		got, err := sharedLookupRows(t.Context(), f, statement, args)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("shared closure: %v, %v", got, err)
		}
	}
}

func insertLookupIssues(t *testing.T, f *SQLiteStore, key string, issues []domain.Issue) {
	t.Helper()
	for _, issue := range issues {
		args, err := issueRecordValues(key, issue)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), issueRecordInsert+issueRecordValuesSQL, args...); err != nil {
			t.Fatal(err)
		}
	}
}

// Read raw ordered columns so the two arms compare every returned value.
func sharedLookupRows(ctx context.Context, f *SQLiteStore, statement string, args []any) ([]string, error) {
	if f.dialect == "mysql" {
		// Run the two forms verbatim so the control stays unhinted.
		return sharedLookupRead(ctx, f.db.DB, statement, args)
	}
	return sharedLookupRead(ctx, f.db, statement, args)
}

func sharedLookupRead(ctx context.Context, db metadataReader, statement string, args []any) ([]string, error) {
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]string, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	var result []string
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		result = append(result, values...)
	}
	return result, rows.Err()
}

// Thirty samples per arm across the readers. Fill the final wave to eight
// but select its six timed slots by position, never by completion order.
func sharedLookupSamples(t *testing.T, f *SQLiteStore, statements [2]string, args []any, readers int) string {
	const count = 30
	ctx := t.Context()
	var reference []string
	var samples [2][]time.Duration
	var waits [2]time.Duration
	for offset := -readers; offset < count; offset += readers {
		for arm, statement := range statements {
			var ready, wg sync.WaitGroup
			ready.Add(readers)
			begin := make(chan struct{})
			elapsed := make([]time.Duration, readers)
			results := make([][]string, readers)
			errs := make([]error, readers)
			for i := range readers {
				wg.Go(func() {
					ready.Done()
					<-begin
					start := time.Now()
					results[i], errs[i] = sharedLookupRows(ctx, f, statement, args)
					elapsed[i] = time.Since(start)
				})
			}
			ready.Wait()
			before := f.db.Stats().WaitDuration
			close(begin)
			wg.Wait()
			wait := f.db.Stats().WaitDuration - before
			for i, result := range results {
				if errs[i] != nil {
					t.Fatal(errs[i])
				}
				if offset < 0 && arm == 0 && i == 0 {
					reference = result
				}
				if len(result) == 0 || !slices.Equal(reference, result) {
					t.Fatalf("lookup answers differ: arm=%d wave=%d reader=%d", arm, offset, i)
				}
			}
			if offset >= 0 {
				waits[arm] += wait
				samples[arm] = append(samples[arm], elapsed[:min(readers, count-offset)]...)
			}
		}
	}
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	var stats [2]string
	for i, values := range samples {
		slices.Sort(values)
		// Nearest ranks for the 30 observations in each arm.
		stats[i] = fmt.Sprintf("%.3f/%.3f", ms(values[14]), ms(values[28]))
	}
	return fmt.Sprintf("samples=%d equal=true p50/p95_ms=%s->%s pool_wait_total_ms=%.3f->%.3f", count, stats[0], stats[1], ms(waits[0]), ms(waits[1]))
}

// Compare the actual population with the planner's recorded distribution.
// A missing row before explicit ANALYZE is itself useful evidence.
func sharedLookupStats(t *testing.T, f *SQLiteStore) string {
	schema := "current_schema()"
	stats := `SELECT n_distinct,COALESCE(most_common_freqs[1],0) FROM pg_stats
		WHERE schemaname=current_schema() AND tablename='issue_records' AND attname='parent_id'`
	label := "n_distinct/top_freq"
	if f.dialect == "mysql" {
		schema = "DATABASE()"
		stats = `SELECT seq_in_index,COALESCE(cardinality,0) FROM information_schema.statistics
			WHERE table_schema=DATABASE() AND table_name='issue_records' AND index_name='issue_records_parent_idx'
			ORDER BY seq_in_index`
		label = "index_prefix/cardinality"
	}
	distribution, err := sharedLookupRows(t.Context(), f, stats, nil)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := sharedLookupRows(t.Context(), f, `SELECT column_name,data_type,character_maximum_length,COALESCE(collation_name,'default')
		FROM information_schema.columns WHERE table_schema=`+schema+` AND
		((table_name='issue_records' AND column_name IN ('id','parent_id')) OR
		 (table_name='issue_permission_records' AND column_name='issue_id')) ORDER BY column_name`, nil)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s=%v keys=%v", label, distribution, columns)
}

var lookupMySQLChild = regexp.MustCompile(`(?i)\bon\s+(?:\w+\.)*child\b`)
var lookupMySQLActual = regexp.MustCompile(`actual time=[^ ]+ rows=([0-9.eE+-]+) loops=([0-9.eE+-]+)`)

func sharedLookupPlan(t *testing.T, f *SQLiteStore, statement string, args []any, roots int) string {
	explain := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN ANALYZE ", "postgres": "EXPLAIN (ANALYZE, FORMAT JSON) "}[f.dialect]
	values, err := sharedLookupRows(t.Context(), f, explain+statement, args)
	if err != nil {
		t.Fatal(err)
	}
	switch f.dialect {
	case "sqlite":
		// QUERY PLAN has no execution counters.
		for _, detail := range values {
			if strings.Contains(detail, "SEARCH child ") || strings.Contains(detail, "SCAN child") {
				return "visits=unavailable " + detail
			}
		}
	case "mysql":
		_, times, _ := strings.Cut(values[0], "actual time=")
		_, times, _ = strings.Cut(times, "..")
		server, _, _ := strings.Cut(times, " ")
		for _, line := range strings.Split(values[0], "\n") {
			if !lookupMySQLChild.MatchString(strings.ReplaceAll(line, "`", "")) {
				continue
			}
			line = strings.TrimSpace(line)
			if strings.Contains(line, "never executed") {
				return "visits=0 " + line
			}
			if m := lookupMySQLActual.FindStringSubmatch(line); m != nil {
				rows, err1 := strconv.ParseFloat(m[1], 64)
				loops, err2 := strconv.ParseFloat(m[2], 64)
				if err1 != nil || err2 != nil {
					t.Fatalf("invalid child counters: %s", line)
				}
				return fmt.Sprintf("visits=%.0f server_ms=%s %s", rows*loops, server, line)
			}
		}
	case "postgres":
		return sharedLookupPostgresPlan(t, values[0], roots)
	}
	t.Fatalf("child operation missing: %v", values)
	return ""
}

type lookupPlanNode struct {
	Kind      string `json:"Node Type"`
	Alias     string
	Index     string `json:"Index Name"`
	Condition string `json:"Index Cond"`
	Filter    string
	Estimate  float64 `json:"Plan Rows"`
	Rows      float64 `json:"Actual Rows"`
	Loops     float64 `json:"Actual Loops"`
	Removed   float64 `json:"Rows Removed by Filter"`
	Recheck   float64 `json:"Rows Removed by Index Recheck"`
	MS        float64 `json:"Actual Total Time"`
	Plans     []lookupPlanNode
}

func sharedLookupPostgresPlan(t *testing.T, raw string, roots int) string {
	var plans []struct {
		Plan      lookupPlanNode
		Execution float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("invalid plan: %v %s", err, raw)
	}
	var child, union lookupPlanNode
	var walk func(lookupPlanNode)
	walk = func(node lookupPlanNode) {
		if node.Kind == "Recursive Union" {
			union = node
		}
		if node.Alias == "child" {
			child = node
			if node.Kind == "Bitmap Heap Scan" && len(node.Plans) == 1 {
				child.Index, child.Condition = node.Plans[0].Index, node.Plans[0].Condition
			}
		}
		for _, sub := range node.Plans {
			walk(sub)
		}
	}
	walk(plans[0].Plan)
	if child.Kind == "" || roots > 0 && union.Kind == "" {
		t.Fatalf("missing recursive child: %s", raw)
	}
	visits := (child.Rows + child.Removed + child.Recheck) * child.Loops
	// Older plans round a half-row per loop to zero. In this forest each
	// child has exactly one parent, no child is a seed, and all IDs are
	// nonempty. For a two-key probe the union thus counts every index hit.
	if roots > 0 && child.Loops > 0 && strings.Contains(child.Condition, "workspace_key") && strings.Contains(child.Condition, "parent_id") && strings.Contains(child.Condition, "parent.id") {
		visits = union.Rows - float64(roots)
	}
	join := ""
	if len(union.Plans) == 2 {
		step := union.Plans[1]
		join = fmt.Sprintf(" join=%s estimate=%g rows=%g loops=%g", step.Kind, step.Estimate, step.Rows, step.Loops)
	}
	return fmt.Sprintf("visits=%.0f %s %s cond=%s filter=%s estimate=%g rows=%g removed=%g loops=%g child_ms=%.3f server_ms=%.3f%s",
		visits, child.Kind, child.Index, child.Condition, child.Filter, child.Estimate, child.Rows, child.Removed, child.Loops, child.MS*child.Loops, plans[0].Execution, join)
}

// TestSharedIssueLookupPlans repeats the high fan-out case. Compare a
// DISTINCT membership check and a per-parent lateral lookup independently.
func TestSharedIssueLookupPlans(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if normalizeDatabaseDriver(config.Driver) != "postgres" {
		t.Skip("PostgreSQL prepared plans")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute+30*time.Second)
	defer cancel()
	config.MaxOpenConns = 20
	fixture := openJournalScaleDatabase(t, config)
	f := fixture.SQLiteStore
	large := lookupWorkspace{data: fixture.data, size: 20000}
	large.seed(t, f, 6000)
	for i := range 2 {
		small := lookupWorkspace{data: selectedExtraWorkspace(t, fixture, idgen.New("lookup-")), size: 300}
		small.seed(t, f, 90)
		if i == 0 {
			small.grant(ctx, t, f, 1000)
		}
	}

	// Discard idle connections so every series starts with an empty cache.
	f.db.SetMaxIdleConns(0)
	for _, grants := range []int{20, 100, 300, 1000} {
		large.lookupCases(ctx, t, f, grants, true, func(label, kind, product string, values []any, _ int) {
			const membership = " OR i.id IN (SELECT id FROM shared_issues)"
			if strings.Count(product, membership) != 1 {
				t.Fatalf("unexpected %s membership: %s", kind, product)
			}
			proposal := strings.Replace(product, membership, " OR i.id IN (SELECT DISTINCT id FROM shared_issues)", 1)
			type lookupArm struct{ name, query string }
			arms := []lookupArm{{"product", product}, {"distinct", proposal}, {"lateral", sharedLookupLateral(t, product)}}
			if kind == "count" && grants == 1000 {
				// Check the original child filter against the same plan history.
				arms = append(arms, lookupArm{"child-filter", sharedLookupStatements(t, f, product)[1]})
			}
			lines := 60 / (3 * len(arms))
			var want []string
			for _, arm := range arms {
				name := label + " query=" + kind + " arm=" + arm.name
				want = sharedLookupSeries(ctx, t, f.db.DB, name, rewriteSQL(arm.query, f.dialect), textArgs(f.dialect, values), want, lines)
			}
		})
	}
}

// Keep EXPLAIN executions off the timed connection. Replay the same plan
// choices on a second connection. Plain EXPLAIN requests a plan for the
// intervening calls without paying for their execution a second time.
func sharedLookupSeries(ctx context.Context, t *testing.T, db *sql.DB, label, query string, args []any, want []string, lines int) []string {
	connect := func() *sql.Conn {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	wait := db.Stats().WaitDuration
	timed := connect()
	defer timed.Close()
	wait = db.Stats().WaitDuration - wait
	replay := connect()
	defer replay.Close()
	stmt, err := replay.PrepareContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()

	// Let the server quote the protocol statement name and fixture values.
	literals := make([]string, len(args))
	for i, arg := range args {
		literals[i] = fmt.Sprint(arg)
	}
	var execute string
	if err := replay.QueryRowContext(ctx, `SELECT format('EXECUTE %I(%s)',name,
		(SELECT string_agg(quote_literal(v),',' ORDER BY n) FROM unnest($2::text[]) WITH ORDINALITY a(v,n)))
		FROM pg_prepared_statements WHERE NOT from_sql AND statement=$1`, query, literals).Scan(&execute); err != nil {
		t.Fatal(err)
	}

	counts := func(conn *sql.Conn, call int) int {
		var custom, generic int
		err := conn.QueryRowContext(ctx, `SELECT custom_plans,generic_plans FROM pg_prepared_statements
			WHERE NOT from_sql AND statement=$1`, query).Scan(&custom, &generic)
		if err != nil || custom+generic != call {
			t.Fatalf("%s call=%d custom=%d generic=%d: %v", label, call, custom, generic, err)
		}
		return generic
	}
	var previous int
	for call := 1; call <= 10; call++ {
		start := time.Now()
		got, err := sharedLookupRead(ctx, timed, query, args)
		elapsed := time.Since(start)
		if err != nil || len(got) == 0 {
			t.Fatalf("%s call=%d: %v", label, call, err)
		}
		if want == nil {
			want = got
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s call=%d: lookup answers differ", label, call)
		}
		generic := counts(timed, call)
		sample := call == 1 || call == 3 || call == 10
		explain := "EXPLAIN "
		if sample {
			explain = "EXPLAIN (ANALYZE, BUFFERS) "
		}
		tree, err := sharedLookupRead(ctx, replay, explain+execute, nil)
		if err != nil || len(tree) == 0 {
			t.Fatalf("%s call=%d: %v", label, call, err)
		}
		// New table statistics between the two calls can lead the connections to
		// different plan choices. Report it with the plan instead of failing.
		replayed := counts(replay, call)
		if sample {
			fmt.Printf("shared-plan %s call=%d elapsed_ms=%.3f series_pool_wait=%s generic=%t custom_calls=%d generic_calls=%d replayed_generic_calls=%d\n",
				label, call, float64(elapsed)/float64(time.Millisecond), wait, generic > previous, call-generic, generic, replayed)
			// Fold the complete tree into the remaining lines for this sample.
			for chunk := range slices.Chunk(tree, (len(tree)+lines-2)/(lines-1)) {
				fmt.Println(strings.Join(chunk, " | "))
			}
		}
		previous = generic
	}
	return want
}

// Replay just the recursive part of the captured lookup. The final result
// has two rows regardless of how many unrelated grants the walk visits.
func TestTextIssueAncestorRows(t *testing.T) {
	f := journalScaleDatabase(t)
	w := lookupWorkspace{data: f.data, size: 512}
	w.seed(t, f.SQLiteStore, 256)
	access, _ := w.grant(t.Context(), t, f.SQLiteStore, 256)
	q := IssueRecordQuery{Workspace: w.data.Workspace.URLKey, Access: access}
	for _, identifiers := range []bool{true, false} {
		keys, column := []string{w.id(511), w.id(510)}, "i.id"
		if identifiers {
			keys, column = []string{"PVT-512", "PVT-511"}, "i.identifier"
		}
		var walk string
		var params []any
		statements := 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
			if !strings.Contains(query, "FROM issue_records ") {
				return
			}
			statements++
			if prefix, _, ok := strings.Cut(query, "SELECT "+column+",i.data FROM issue_records "); ok {
				walk = prefix
				params = slices.Clone(args[:strings.Count(prefix, "?")])
			}
		})
		got := f.TextIssueRecords(ctx, q, keys, identifiers)
		if statements != 1 || walk == "" || len(got) != 2 {
			t.Fatalf("%s: statements=%d matches=%d", column, statements, len(got))
		}
		table := "shared_issues"
		if strings.Contains(walk, "issue_ancestors") {
			table = "issue_ancestors"
		}
		var visited int
		if err := f.db.QueryRowContext(t.Context(), walk+"SELECT COUNT(*) FROM "+table, params...).Scan(&visited); err != nil {
			t.Fatal(err)
		}
		if visited != 4 {
			t.Errorf("%s: walked %d rows, want two children and their parents", column, visited)
		}
		for _, scope := range []IssueRecordQuery{
			q,
			{Workspace: q.Workspace, Access: access, AllowedTeamIDs: access.VisibleTeamIDs},
			{Workspace: q.Workspace, Access: &IssueRecordAccess{UserID: "guest"}},
			{Workspace: q.Workspace, Access: &IssueRecordAccess{UserID: "app", VisibleTeamIDs: []string{"private"}}, AllowedTeamIDs: []string{"private"}},
		} {
			matches := f.TextIssueRecords(t.Context(), scope, keys, identifiers)
			for _, key := range keys {
				want, err := f.AuthorizedIssueRecord(t.Context(), scope, key)
				if err == sql.ErrNoRows && matches[key] == nil {
					continue
				}
				if err != nil || !reflect.DeepEqual(matches[key], &want) {
					t.Fatalf("%s %s: differs from point read: %v", scope.Access.UserID, key, err)
				}
			}
		}
	}
}
