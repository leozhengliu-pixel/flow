package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow/api/internal/store"
)

// Install on this test's idle pools before starting the server. Keep the
// store's connectors (including session options) and its pool limits.
// Only the isolated caller captures carry a trace. Timed replays go
// straight through to the same drivers without the per-row timers.
func candidatePools(repo *store.SQLiteStore, dialect string) (scaleDB, *sql.DB, []*sql.DB) {
	db := reflect.ValueOf(repo).Elem().FieldByName("db").Elem()
	var pools []*sql.DB
	var main, search *sql.DB
	for _, name := range []string{"DB", "critical", "snapshots", "sqliteReads"} {
		pool := (*sql.DB)(db.FieldByName(name).UnsafePointer())
		if pool == nil || slices.Contains(pools, pool) {
			continue
		}
		if name == "DB" {
			main, search = pool, pool
		}
		if name == "snapshots" && dialect == "sqlite" {
			search = pool
		}
		pools = append(pools, pool)
		value := reflect.ValueOf(pool).Elem()
		idle := int(value.FieldByName("maxIdleCount").Int())
		pool.SetMaxIdleConns(0)
		field := value.FieldByName("connector")
		connector := reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Interface().(*driver.Connector)
		*connector = candidateConnector{*connector}
		pool.SetMaxIdleConns(idle)
	}
	return scaleDB{main, dialect}, search, pools
}

func candidatePoolWait(pools []*sql.DB) time.Duration {
	var elapsed time.Duration
	for _, pool := range pools {
		elapsed += pool.Stats().WaitDuration
	}
	return elapsed
}

type candidateStatement struct {
	query string
	args  []any
}

type candidateTraceKey struct{}
type candidateTrace struct {
	orderedKeys          func(driver.Rows) driver.Rows
	omitSearchCatalog    bool
	nullDocumentKeyAt    int
	mu                   sync.Mutex
	candidate, other     time.Duration
	statements, captures int
	statement            candidateStatement
	// Optional scalar reference for ordering comparisons on the same pools.
	rewrite func(string) string
	// Only retain binds for the requested page, including a timed-out execution.
	capture func(query string) bool
	// Optional request breakdown. Keep bound values out of the observer.
	observe func(query string, elapsed time.Duration, statements, rows int)
	project *projectRosterRows
}

type candidateConnector struct{ driver.Connector }
type candidateConn struct{ driver.Conn }
type candidateStmt struct {
	driver.Stmt
	query string
}
type candidateRows struct {
	driver.Rows
	trace   *candidateTrace
	elapsed time.Duration
	match   bool
	query   string
	count   int
}

func (c candidateConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &candidateConn{conn}, nil
}

func (c *candidateConn) CheckNamedValue(v *driver.NamedValue) error {
	if check, ok := c.Conn.(driver.NamedValueChecker); ok {
		return check.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

func (c *candidateConn) ResetSession(ctx context.Context) error {
	if reset, ok := c.Conn.(driver.SessionResetter); ok {
		return reset.ResetSession(ctx)
	}
	return nil
}

func (c *candidateConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *candidateConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *candidateConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	start := time.Now()
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil || trace == nil || trace.observe == nil {
		return tx, err
	}
	trace.observe("BEGIN", time.Since(start), 0, 0)
	return &candidateTx{tx, trace}, nil
}

type candidateTx struct {
	driver.Tx
	trace *candidateTrace
}

func (tx *candidateTx) Rollback() error {
	start := time.Now()
	err := tx.Tx.Rollback()
	tx.trace.observe("ROLLBACK", time.Since(start), 0, 0)
	return err
}

func (tx *candidateTx) Commit() error {
	start := time.Now()
	err := tx.Tx.Commit()
	tx.trace.observe("COMMIT", time.Since(start), 0, 0)
	return err
}

func (c *candidateConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	exec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	if trace == nil || trace.observe == nil {
		return exec.ExecContext(ctx, q, args)
	}
	start := time.Now()
	result, err := exec.ExecContext(ctx, q, args)
	if err != driver.ErrSkip {
		trace.observe(q, time.Since(start), 1, 0)
	}
	return result, err
}

func (c *candidateConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if check, ok := ctx.Value(projectCountCheckKey{}).(func(string) error); ok && projectPageCount(q) {
		if err := check(q); err != nil {
			return nil, err
		}
	}
	query, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	// Limit just this request's session lookup without changing the shared server.
	if strings.HasSuffix(q, "@@SESSION.max_allowed_packet") {
		if limit, ok := ctx.Value(issueGroupPacketKey{}).(int); ok {
			q = "SELECT LEAST(@@SESSION.max_allowed_packet," + strconv.Itoa(limit) + ")"
		}
	}
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	if trace == nil {
		return query.QueryContext(ctx, q, args)
	}
	if trace.rewrite != nil {
		q = trace.rewrite(q)
	}
	start := time.Now()
	rows, err := query.QueryContext(ctx, q, args)
	return trace.rows(q, args, start, rows, err)
}

// MySQL can return ErrSkip for bound queries and use a prepared statement.
func (c *candidateConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	if trace != nil && trace.rewrite != nil {
		q = trace.rewrite(q)
	}
	start := time.Now()
	var stmt driver.Stmt
	var err error
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, q)
	} else {
		stmt, err = c.Conn.Prepare(q)
	}
	if err != nil || trace == nil {
		if err != nil && trace != nil && trace.observe != nil {
			trace.observe(q, time.Since(start), 0, 0)
		}
		return stmt, err
	}
	if trace.observe != nil {
		trace.observe(q, time.Since(start), 0, 0)
	} else {
		trace.add(candidateProjection(q), time.Since(start))
	}
	return &candidateStmt{stmt, q}, nil
}

func (s *candidateStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	result, err := s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	if trace != nil && trace.observe != nil {
		trace.observe(s.query, time.Since(start), 1, 0)
	}
	return result, err
}

func (s *candidateStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, err := s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	trace, _ := ctx.Value(candidateTraceKey{}).(*candidateTrace)
	return trace.rows(s.query, args, start, rows, err)
}

func candidateProjection(q string) bool {
	return strings.Contains(q, "SELECT output.list_data,NULL,") && strings.Contains(q, "issue_search_documents")
}

func (m *candidateTrace) rows(q string, args []driver.NamedValue, start time.Time, rows driver.Rows, err error) (driver.Rows, error) {
	elapsed := time.Since(start)
	if m == nil || err == driver.ErrSkip {
		return rows, err
	}
	if err == nil && m.orderedKeys != nil && strings.Contains(q, "metadata_catalog) matching_records") && strings.HasSuffix(q, " LIMIT 4096") {
		return m.orderedKeys(rows), nil
	}
	match := m.observe == nil && err == nil && candidateProjection(q)
	if match || m.capture != nil && m.capture(q) {
		m.mu.Lock()
		m.captures++
		m.statement = candidateStatement{query: q, args: make([]any, len(args))}
		for i, arg := range args {
			m.statement.args[i] = arg.Value
		}
		m.mu.Unlock()
	}
	if err != nil {
		if m.observe != nil {
			m.observe(q, elapsed, 1, 0)
		}
		return rows, err
	}
	if m.observe != nil || m.nullDocumentKeyAt > 0 || m.omitSearchCatalog {
		return &candidateRows{Rows: rows, trace: m, elapsed: elapsed, query: q}, nil
	}
	m.mu.Lock()
	m.statements++
	if m.project != nil {
		rows = m.project.observe(q, rows)
	}
	m.mu.Unlock()
	return &candidateRows{Rows: rows, trace: m, elapsed: elapsed, match: match}, nil
}

func (m *candidateTrace) add(match bool, elapsed time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if match {
		m.candidate += elapsed
	} else {
		m.other += elapsed
	}
}

func (r *candidateRows) Next(dest []driver.Value) error {
	start := time.Now()
	err := r.Rows.Next(dest)
	r.elapsed += time.Since(start)
	if err == nil {
		r.count++
		if r.trace.omitSearchCatalog && strings.Contains(r.query, "field FROM metadata_catalog_collections WHERE workspace_key=") {
			dest[0] = "incomplete"
		}
		if r.trace.nullDocumentKeyAt > 0 && strings.Contains(r.query, "metadata_catalog) matching_records") && strings.Contains(r.query, " AS sort_value") {
			r.trace.nullDocumentKeyAt--
			if r.trace.nullDocumentKeyAt == 0 {
				dest[0] = nil
			}
		}
	}
	return err
}

func (r *candidateRows) Close() error {
	start := time.Now()
	err := r.Rows.Close()
	r.elapsed += time.Since(start)
	if r.trace.observe != nil {
		r.trace.observe(r.query, r.elapsed, 1, r.count)
	} else {
		r.trace.add(r.match, r.elapsed)
	}
	return err
}
