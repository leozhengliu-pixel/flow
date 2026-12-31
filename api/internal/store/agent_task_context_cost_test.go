package store

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

const measureAgentTaskContext = false

// Measure one authenticated store context through return, before its caller
// consumes and closes the output. Fixture writes and comparisons are untimed.
func TestAgentTaskContextCostSplit(t *testing.T) {
	if !measureAgentTaskContext {
		t.Skip("set measureAgentTaskContext to true to measure task contexts")
	}
	useProductionAggregateLookups(t)
	limit := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(min(limit, 2<<30))
	t.Cleanup(func() { debug.SetMemoryLimit(limit) })
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws, user, team := f.data.Workspace.URLKey, f.data.Viewer.ID, f.data.Teams[0]
	prefix := idgen.New("task-cost-")
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "task.context_fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Issues = nil
		data.Projects = []domain.Project{{ID: prefix + "project", Name: "Selected", TeamIDs: []string{team.ID}}}
		data.Documents = []domain.Document{{ID: prefix + "document", Title: "Selected", Content: "Task details", Creator: data.Viewer, TeamIDs: []string{team.ID}}}
		data.WorkspaceSettings.AgentInstructions = "Check the project."
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	spoolWasOn := metadataLogicalSpoolCounting.Load()
	spool := CountMetadataReadsForTesting()
	defer metadataLogicalSpoolCounting.Store(spoolWasOn)
	now := time.Now().UTC()
	seeded := 0
	for _, n := range []int{300, 5000} {
		for seeded < n {
			batch := make([]domain.Issue, min(500, n-seeded))
			for i := range batch {
				seeded++
				batch[i] = domain.Issue{ID: fmt.Sprintf("%s%d", prefix, seeded), Number: seeded, Identifier: fmt.Sprintf("%s-%d", team.Key, seeded),
					Title: "Task context", Description: strings.Repeat("Issue details. ", 32), Team: team, State: f.data.States[0],
					Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now}
				if seeded%10 == 0 {
					batch[i].Project = &domain.ProjectSummary{ID: prefix + "project"}
				}
			}
			if err := f.ImportIssues(ctx, ws, batch); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprintf("%s/%d", f.dialect, n), func(t *testing.T) {
			db := taskCostDatabase(t, config, f.db)
			var views [2]*SQLiteStore
			for i := range views {
				view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer view.releaseMetadataLogicalSources()
				view.db = db
				views[i] = view
			}
			// Both readers use the same SQL data and installed sources. Only
			// the reference reader streams the workspace's raw issue records.
			for _, kind := range []string{"issue", "project", "document", "codingEnvironment"} {
				req := ApplicationTaskContextRequest{ResourceType: kind, ResourceID: prefix + kind, TeamID: team.ID}
				arms := 2
				if kind == "issue" {
					req.ResourceID = prefix + "1"
					arms = 1
				} else if kind == "project" {
					req.NeedProjectIssueCount = true
				}
				var samples [2][]taskCostSample
				// Warm both arms, then alternate which runs first.
				for round := 0; round <= 20; round++ {
					var reads [2]*ApplicationTaskContextRead
					for step := range arms {
						i := (round + step) % arms
						read, cost := measureTaskContextRead(t, ctx, views[i], ws, user, req, i == 1, spool)
						reads[i] = read
						cost.check(t, kind, i, n)
						if round != 0 {
							samples[i] = append(samples[i], cost)
						}
					}
					if kind == "project" && reads[0].ProjectIssueCount != n/10 {
						t.Fatalf("project count %d, want %d", reads[0].ProjectIssueCount, n/10)
					}
					if arms == 2 && (reads[0].ProjectIssueCount != reads[1].ProjectIssueCount || !reflect.DeepEqual(reads[0].Data, reads[1].Data)) {
						t.Fatalf("%s round %d: task answers differ", kind, round)
					}
					for i, read := range reads[:arms] {
						read.Close()
						if views[i].MetadataWorkUsedForTesting() != 0 {
							t.Fatalf("%s arm=%d retained output work", kind, i)
						}
					}
				}
				if arms == 2 {
					t.Logf("%s current and legacy answers equal for all 20 pairs", kind)
				}
				for i, arm := range []string{"current", "legacy"}[:arms] {
					logTaskContextCosts(t, kind, arm, samples[i])
				}
			}
		})
	}
}

type taskCostSQL struct {
	calls, rows, bytes int
	elapsed            time.Duration
}

type taskCostSample struct {
	referenceSQL                             func(string) string
	projectBodies                            *taskCostSQL
	headers, bodies, point, directory, other taskCostSQL
	tx, wait, wall, raw                      time.Duration
	rawStart                                 time.Time
	allocs, allocated                        uint64
	spool                                    int64
	statements                               int
}

type taskCostKey struct{}

func (c taskCostSample) sql() taskCostSQL {
	var total taskCostSQL
	for _, g := range []taskCostSQL{c.headers, c.bodies, c.point, c.directory, c.other} {
		total.calls += g.calls
		total.rows += g.rows
		total.bytes += g.bytes
		total.elapsed += g.elapsed
	}
	return total
}

func (c taskCostSample) check(t *testing.T, kind string, arm, n int) {
	t.Helper()
	if got := c.sql().calls; got != c.statements {
		t.Fatalf("%s driver counted %d of %d store statements", kind, got, c.statements)
	}
	if kind == "issue" && c.point.rows != 1 {
		t.Fatalf("selected issue rows=%d", c.point.rows)
	}
	if arm == 0 {
		if kind == "project" && (c.point.calls != 1 || c.point.rows != 1) {
			t.Fatalf("project aggregate: %+v", c.point)
		}
		if (kind == "document" || kind == "codingEnvironment") && c.point.calls != 0 {
			t.Fatalf("%s read issues: %+v", kind, c.point)
		}
		if c.headers.calls != 0 || c.bodies.calls != 0 {
			t.Fatalf("%s arm=%d unexpected raw issue queries", kind, arm)
		}
	} else if c.headers.calls != 2 || c.headers.rows != n+1 || c.bodies.rows != n || c.raw < c.headers.elapsed+c.bodies.elapsed {
		t.Fatalf("%s headers=%+v bodies=%+v raw=%s want %d issues", kind, c.headers, c.bodies, c.raw, n)
	}
}

func measureTaskContextRead(t *testing.T, ctx context.Context, view *SQLiteStore, ws, user string, req ApplicationTaskContextRequest, legacy bool, spool func() MetadataReadCounts) (*ApplicationTaskContextRead, taskCostSample) {
	t.Helper()
	var cost taskCostSample
	ctx = context.WithValue(ctx, taskCostKey{}, &cost)
	ctx = WithSQLStatementObserver(ctx, func(string) { cost.statements++ })
	wait := func() time.Duration {
		var d time.Duration
		for _, pool := range []*sql.DB{view.db.DB, view.db.sqliteReads, view.db.snapshots, view.db.critical} {
			if pool != nil {
				d += pool.Stats().WaitDuration
			}
		}
		return d
	}
	var before, after runtime.MemStats
	var read *ApplicationTaskContextRead
	var issueData domain.Bootstrap
	var err error
	w, b := wait(), spool().SpoolBytes
	runtime.ReadMemStats(&before)
	start := time.Now()
	if req.ResourceType == "issue" {
		// agentIssueContext for an unrestricted owner and one issue without
		// a session: no state decoration or extra reference visibility reads.
		data, access, accessErr := view.IssueQueryAccess(ctx, ws, user)
		if accessErr != nil || !access.Admin {
			t.Fatal("issue access", accessErr)
		}
		page, queryErr := view.QueryIssueRecords(ctx, IssueRecordQuery{Workspace: ws, Access: &access,
			Filter: IssueFilter{Field: "id", Values: []string{req.ResourceID}}, Archived: "all", Limit: 25})
		if queryErr != nil || len(page.Items) != 1 || page.Items[0].ID != req.ResourceID {
			t.Fatal("selected issue", queryErr)
		}
		issueData = data
		issueData.Issues = page.Items
	} else if legacy {
		read, err = view.legacyApplicationTaskContextRead(ctx, ws, user, nil, req)
	} else {
		read, err = view.BeginApplicationTaskContextRead(ctx, ws, user, nil, req)
	}
	cost.wall = time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(req.ResourceType, err)
	}
	if req.ResourceType == "issue" {
		read = &ApplicationTaskContextRead{Data: issueData}
	}
	cost.allocs, cost.allocated = after.Mallocs-before.Mallocs, after.TotalAlloc-before.TotalAlloc
	cost.wait, cost.spool = wait()-w, spool().SpoolBytes-b
	if read.Data.Viewer.ID != user || req.ResourceType == "document" && (len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != req.ResourceID) ||
		req.ResourceType == "project" && (len(read.Data.Projects) != 1 || read.Data.Projects[0].ID != req.ResourceID) {
		t.Fatal("missing task context", req.ResourceType)
	}
	return read, cost
}

// Report marginal medians and p95s, then split time for the actual wall
// samples at ranks 10, 11 and 19. The first two bracket the median.
func logTaskContextCosts(t *testing.T, kind, arm string, samples []taskCostSample) {
	pair := func(metric func(taskCostSample) int64) string {
		values := make([]int64, len(samples))
		for i, c := range samples {
			values[i] = metric(c)
		}
		slices.Sort(values)
		return fmt.Sprintf("%.1f/%d", float64(values[9]+values[10])/2, values[18])
	}
	t.Logf("%s %s n=%d median/p95 wall_ns=%s statements=%s rows=%s value_bytes=%s spool_bytes=%s allocs=%s alloc_bytes=%s",
		kind, arm, len(samples), pair(func(c taskCostSample) int64 { return int64(c.wall) }),
		pair(func(c taskCostSample) int64 { return int64(c.statements) }),
		pair(func(c taskCostSample) int64 { return int64(c.sql().rows) }),
		pair(func(c taskCostSample) int64 { return int64(c.sql().bytes) }),
		pair(func(c taskCostSample) int64 { return c.spool }),
		pair(func(c taskCostSample) int64 { return int64(c.allocs) }),
		pair(func(c taskCostSample) int64 { return int64(c.allocated) }))
	slices.SortFunc(samples, func(a, b taskCostSample) int { return cmp.Compare(a.wall, b.wall) })
	for _, rank := range []int{10, 11, 19} {
		c := samples[rank-1]
		issueGroup := "issue"
		if kind == "project" {
			issueGroup = "project_count"
		}
		var groups strings.Builder
		for i, g := range []taskCostSQL{c.headers, c.bodies, c.point, c.directory, c.other} {
			if g.calls != 0 {
				fmt.Fprintf(&groups, " %s=%d/%d/%d/%s", []string{"headers", "bodies", issueGroup, "directory", "other"}[i], g.calls, g.rows, g.bytes, g.elapsed)
			}
		}
		rawServer := c.raw - c.headers.elapsed - c.bodies.elapsed
		// Includes remaining projection, database/sql, GC and scheduling.
		rest := c.wall - c.sql().elapsed - c.tx - c.wait - rawServer
		t.Logf("%s %s rank=%d wall=%s SQL(calls/rows/bytes/time)%s tx=%s pool_wait=%s raw_server=%s unassigned=%s (%.1f%%)",
			kind, arm, rank, c.wall, groups.String(), c.tx, c.wait, rawServer, rest, 100*float64(rest)/float64(c.wall))
	}
}

// Instrument the bounded views' read pools only. Leave the fixture's pools
// and their prepared journal statements alone.
func taskCostDatabase(t *testing.T, config DatabaseConfig, base *sqlDatabase) *sqlDatabase {
	t.Helper()
	_, dsn, _, err := databaseConnection(config, base.dialect)
	if err != nil {
		t.Fatal(err)
	}
	wrap := func(pool *sql.DB) *sql.DB {
		if pool == nil {
			return nil
		}
		path := dsn
		if base.dialect == "sqlite" && pool != base.DB {
			path += "&_pragma=query_only(1)"
		}
		db := sql.OpenDB(taskCostConnector{pool.Driver(), path})
		db.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := &sqlDatabase{DB: wrap(base.DB), dialect: base.dialect, critical: wrap(base.critical),
		sqliteReads: wrap(base.sqliteReads), snapshots: wrap(base.snapshots), useSQLiteSnapshots: base.useSQLiteSnapshots,
		authorizationStatementTimeout: base.authorizationStatementTimeout, authorizationControl: base.authorizationControl}
	db.journalReady.Store(base.journalReady.Load())
	db.appCapture.Store(base.appCapture.Load())
	return db
}

type taskCostConnector struct {
	base driver.Driver
	path string
}

func (c taskCostConnector) Driver() driver.Driver { return c.base }
func (c taskCostConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.path)
	if err != nil {
		return nil, err
	}
	return taskCostConn{conn}, nil
}

type taskCostConn struct{ driver.Conn }

// Keep argument-free commands on the driver's direct path. The store
// observer counts executions, while the row meter below measures queries.
func (c taskCostConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if exec, ok := c.Conn.(driver.ExecerContext); ok && len(args) == 0 {
		return exec.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c taskCostConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	cost := ctx.Value(taskCostKey{}).(*taskCostSample)
	start := time.Now()
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	cost.tx += time.Since(start)
	if err != nil {
		return nil, err
	}
	return taskCostTx{tx, cost}, nil
}

type taskCostTx struct {
	driver.Tx
	cost *taskCostSample
}

func (tx taskCostTx) Rollback() error {
	start := time.Now()
	// rawIssueInputs owns a read transaction on this path. Its interval
	// includes batch construction, scans, typed validation and projection.
	if !tx.cost.rawStart.IsZero() {
		tx.cost.raw = start.Sub(tx.cost.rawStart)
		tx.cost.rawStart = time.Time{}
	}
	err := tx.Tx.Rollback()
	tx.cost.tx += time.Since(start)
	return err
}

func (tx taskCostTx) Commit() error {
	start := time.Now()
	err := tx.Tx.Commit()
	tx.cost.tx += time.Since(start)
	return err
}

func (c taskCostConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	cost := ctx.Value(taskCostKey{}).(*taskCostSample)
	group := &cost.other
	switch {
	case cost.referenceSQL != nil && strings.Contains(q, "FROM workspace_metadata_records"):
		q = cost.referenceSQL(q)
		group = &cost.bodies
	case cost.projectBodies != nil && strings.Contains(q, "FROM workspace_metadata_records") &&
		(strings.Contains(q, "field='projects' ORDER BY collection_order") ||
			len(args) == 4 && captureString(args[2].Value) == "projects" && strings.Contains(q, "AND record_key=")):
		group = cost.projectBodies
	case strings.Contains(q, "FROM issue_records"):
		switch {
		case strings.Contains(q, "COUNT(*),COALESCE(SUM("):
			cost.rawStart = time.Now()
			group = &cost.headers
		case strings.Contains(q, "ORDER BY collection_order,id"):
			group = &cost.headers
		case strings.Contains(q, " AS ordinal,CASE WHEN "):
			group = &cost.bodies
		default:
			group = &cost.point
		}
	case strings.Contains(q, "memberships"), strings.Contains(q, "auth_users"), strings.Contains(q, "workspace_authz_epochs"):
		group = &cost.directory
	}
	start := time.Now()
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	// A driver may ask database/sql to prepare a parameterized SELECT.
	// Keep that execution and its result cursor inside the same meter.
	var stmt driver.Stmt
	if err == driver.ErrSkip {
		stmt, err = c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
		if err == nil {
			rows, err = stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
			if err != nil {
				_ = stmt.Close()
			}
		}
	}
	group.elapsed += time.Since(start)
	if err != nil {
		return nil, err
	}
	group.calls++
	return taskCostRows{rows, group, stmt}, nil
}

type taskCostRows struct {
	driver.Rows
	group *taskCostSQL
	stmt  driver.Stmt
}

func (r taskCostRows) Close() error {
	start := time.Now()
	err := r.Rows.Close()
	if r.stmt != nil {
		if closeErr := r.stmt.Close(); err == nil {
			err = closeErr
		}
	}
	r.group.elapsed += time.Since(start)
	return err
}

// Logical result bytes at the driver boundary, excluding wire framing.
// Count text and blobs by length and fixed-width values by their Go size.
func (r taskCostRows) Next(dest []driver.Value) error {
	start := time.Now()
	err := r.Rows.Next(dest)
	r.group.elapsed += time.Since(start)
	if err == nil {
		r.group.rows++
		for _, v := range dest {
			switch v := v.(type) {
			case nil:
			case string:
				r.group.bytes += len(v)
			case []byte:
				r.group.bytes += len(v)
			default:
				r.group.bytes += int(reflect.TypeOf(v).Size())
			}
		}
	}
	return err
}
