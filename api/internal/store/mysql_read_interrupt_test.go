package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestMySQLReadSQLTagsAndBoundsSelects(t *testing.T) {
	tx := &sqlTx{dialect: "mysql", readTag: "/* flow-read t-1 */"}
	plain := tx.mysqlReadSQL(t.Context(), "SELECT a FROM t")
	if plain != "SELECT /* flow-read t-1 */ a FROM t" {
		t.Fatalf("untimed select: %q", plain)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	timed := tx.mysqlReadSQL(ctx, "SELECT a FROM t")
	if !strings.HasPrefix(timed, "SELECT /*+ MAX_EXECUTION_TIME(") || !strings.HasSuffix(timed, ") */ /* flow-read t-1 */ a FROM t") {
		t.Fatalf("timed select: %q", timed)
	}
	hinted := tx.mysqlReadSQL(ctx, "SELECT /*+ NO_MERGE(g) */ g.k FROM g")
	if !strings.HasPrefix(hinted, "SELECT /*+ MAX_EXECUTION_TIME(") || !strings.HasSuffix(hinted, " NO_MERGE(g) */ /* flow-read t-1 */ g.k FROM g") {
		t.Fatalf("existing hints were not kept in the one hint block: %q", hinted)
	}
	if got := tx.mysqlReadSQL(t.Context(), "SELECT\n\t\tCASE WHEN 1 THEN 1 END"); got != "SELECT /* flow-read t-1 */ CASE WHEN 1 THEN 1 END" {
		t.Fatalf("multi-line select: %q", got)
	}
	store := &SQLiteStore{dialect: "mysql"}
	q := IssueRecordQuery{Sort: "customerRevenue", TeamIDs: []string{"private"}}
	cte, from, where, _, score := store.customerOrderSource(q, "", "issue_records i", "i.team_id=?", nil)
	page := "SELECT i.data," + score + " FROM " + from + " WHERE " + where
	tagged := "WITH " + tx.readTag + cte[4:]
	if got := tx.mysqlReadSQL(t.Context(), cte+page); got != tagged+page {
		t.Fatalf("untimed customer page: %q", got)
	}
	if got := tx.mysqlReadSQL(ctx, cte+page); !strings.HasPrefix(got, tagged+"SELECT /*+ MAX_EXECUTION_TIME(") || !strings.HasSuffix(got, ") */ "+page[len("SELECT "):]) {
		t.Fatalf("timed customer page: %q", got)
	}
	for _, query := range []string{
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"WITH RECURSIVE x(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM x WHERE n<3) SELECT * FROM x",
		"WITH\n\tRECURSIVE x AS (\nSELECT 1" + strings.Repeat(" ", 512) + ")\nSELECT * FROM x",
		"with\tx AS (SELECT 1) SELECT * FROM x",
	} {
		want := query[:4] + " " + tx.readTag + query[4:]
		for _, read := range []context.Context{t.Context(), ctx} {
			if got := tx.mysqlReadSQL(read, query); got != want {
				t.Fatalf("tag after WITH: got %q, want %q", got, want)
			}
		}
	}
	for _, unchanged := range []string{
		"SELECTED",
		"SELECT /*+ MAX_EXECUTION_TIME(5) */ /* authorization */ 1",
		"WITHIN x",
		"WITH",
		"UPDATE t SET a=1",
	} {
		if got := tx.mysqlReadSQL(ctx, unchanged); got != unchanged {
			t.Fatalf("%q was rewritten to %q", unchanged, got)
		}
	}
	for _, other := range []*sqlTx{{dialect: "postgres"}, {dialect: "sqlite"}, {dialect: "mysql"}} {
		other.watchMySQLRead(metadataReadOptions(other.dialect))
		for _, statement := range []string{"SELECT 1", "WITH x AS (SELECT 1) SELECT * FROM x"} {
			if got := other.mysqlReadSQL(ctx, statement); got != statement {
				t.Fatalf("%s statement without a watched read transaction was rewritten: %q", other.dialect, got)
			}
		}
	}
	writer := &sqlTx{dialect: "mysql", database: &sqlDatabase{}}
	writer.watchMySQLRead(&sql.TxOptions{})
	for _, statement := range []string{
		"WITH x AS (SELECT 1 AS id) DELETE FROM t WHERE id IN (SELECT id FROM x)",
		"WITH x AS (SELECT 1 AS id) UPDATE t SET a=1 WHERE id IN (SELECT id FROM x)",
	} {
		if got := writer.mysqlReadSQL(ctx, statement); got != statement {
			t.Fatalf("write transaction statement changed: %q", got)
		}
	}
}

// A cancelled read must not leave its statement executing on the MySQL
// server (#330). The driver closes the socket on cancellation; the server
// keeps executing a statement that writes nothing until it ends.
func TestScaleMySQLCancelledReadLeavesNoStatement(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("requires MySQL")
	}
	f, scope := projectCustomerScopeFixture(t)
	db := f.db
	interrupted := make(chan int, 4)
	hook := func(_ string, killed int, err error) {
		if err != nil {
			t.Errorf("interrupt: %v", err)
		}
		interrupted <- killed
	}
	mysqlReadInterrupted.Store(&hook)
	t.Cleanup(func() { mysqlReadInterrupted.Store(nil) })

	// running finds the thread executing the statement marked fixture.
	running := func(ctx context.Context, fixture string) (uint64, error) {
		var id uint64
		err := db.DB.QueryRowContext(ctx, `SELECT ID FROM information_schema.PROCESSLIST
			WHERE ID<>CONNECTION_ID() AND COMMAND='Query' AND INFO LIKE CONCAT('%',?,'%') AND INFO NOT LIKE '%PROCESSLIST%'`, fixture).Scan(&id)
		return id, err
	}
	awaitRunning := func(t *testing.T, fixture string) uint64 {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			id, err := running(t.Context(), fixture)
			if err == nil {
				return id
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatal("statement never started")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	threadGone := func(t *testing.T, id uint64, within time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for {
			var count int
			if err := db.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID=? AND COMMAND='Query'`, id).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count == 0 {
				return time.Since(start)
			}
			if time.Since(start) > within {
				t.Fatalf("MySQL thread %d is still executing %s after cancellation", id, within)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// About a minute of CPU on the server, interruptible only by KILL or the
	// engine deadline: the server never writes to the closed socket.
	slow := func(fixture string) string {
		return "SELECT BENCHMARK(2000000000, SHA2('" + fixture + "',256))"
	}

	t.Run("premise", func(t *testing.T) {
		// Outside a watched transaction a cancelled statement keeps running.
		fixture := idgen.New("read-cancel-premise-")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			var value int
			done <- db.DB.QueryRowContext(ctx, slow(fixture)).Scan(&value)
		}()
		id := awaitRunning(t, fixture)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled statement: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		still, err := running(t.Context(), fixture)
		if _, killErr := db.authorizationControl.ExecContext(t.Context(), "KILL QUERY "+strconv.FormatUint(id, 10)); killErr != nil {
			t.Log(killErr)
		}
		if err != nil || still != id {
			t.Fatalf("expected the server to keep executing thread %d after the client cancelled: %d %v", id, still, err)
		}
		threadGone(t, id, 5*time.Second)
	})

	checkCancellation := func(t *testing.T, fixture, statement string, args ...any) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		done := make(chan error, 1)
		go func() {
			if len(args) == 0 {
				var value int
				done <- tx.QueryRowContext(ctx, statement).Scan(&value)
				return
			}
			rows, err := tx.QueryContext(ctx, statement, args...)
			if err == nil {
				rows.Next()
				err = rows.Err()
				rows.Close()
			}
			done <- err
		}()
		id := awaitRunning(t, fixture)
		defer func() {
			if still, err := running(t.Context(), fixture); err == nil && still == id {
				_, _ = db.authorizationControl.ExecContext(t.Context(), "KILL QUERY "+strconv.FormatUint(id, 10))
			}
		}()
		tag, tagErr := running(t.Context(), tx.readTag)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled statement: %v", err)
		}
		select {
		case killed := <-interrupted:
			if killed != 1 {
				t.Fatalf("interrupt stopped %d statements, want 1", killed)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancellation did not interrupt the statement")
		}
		if tagErr != nil || tag != id {
			t.Fatalf("statement does not carry the transaction tag: %d %v", tag, tagErr)
		}
		t.Logf("MySQL thread %d stopped %s after the interrupt", id, threadGone(t, id, 2*time.Second))
	}
	t.Run("cancelled", func(t *testing.T) {
		fixture := idgen.New("read-cancel-")
		checkCancellation(t, fixture, slow(fixture))
	})

	t.Run("filtered-customer-revenue", func(t *testing.T) {
		q := scope
		q.Access, q.TeamIDs = nil, []string{"private"}
		q.Sort, q.Summary, q.Limit = "customerRevenue", true, 100
		var statement string
		var args []any
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, values []any) {
			statement, args = query, slices.Clone(values)
		})
		page, err := f.queryIssueRecordsSQL(ctx, q)
		if err != nil || len(page.Items) != 3 || !strings.HasPrefix(statement, "WITH RECURSIVE order_issues") || strings.Count(statement, "SUM(c.revenue)") != 1 {
			t.Fatalf("filtered revenue page: rows=%d err=%v", len(page.Items), err)
		}
		// Keep the captured page and binds. Slow the aggregate before its first row.
		fixture := idgen.New("revenue-cancel-")
		work := strings.TrimPrefix(slow(fixture), "SELECT ")
		checkCancellation(t, fixture, strings.Replace(statement, "SUM(c.revenue)", "SUM(c.revenue+"+work+")", 1), args...)
	})

	t.Run("filtered-deadline-without-control-pool", func(t *testing.T) {
		q := scope
		q.Access, q.TeamIDs = nil, []string{"private"}
		q.Sort, q.Summary, q.Limit = "customerRevenue", true, 100
		var statement string
		var args []any
		capture := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, values []any) {
			if strings.Contains(query, "SUM(c.revenue)") {
				statement, args = query, slices.Clone(values)
			}
		})
		page, err := f.queryIssueRecordsSQL(capture, q)
		if err != nil || len(page.Items) != 3 || len(args) == 0 {
			t.Fatalf("filtered revenue page rows=%d args=%d err=%v", len(page.Items), len(args), err)
		}
		fixture := idgen.New("revenue-deadline-")
		work := strings.TrimPrefix(slow(fixture), "SELECT ")
		statement = strings.ReplaceAll(statement, "SUM(c.revenue)", "SUM(c.revenue+"+work+")")

		control := db.authorizationControl
		db.authorizationControl = nil
		defer func() { db.authorizationControl = control }()
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		done := make(chan error, 1)
		go func() {
			rows, err := tx.QueryContext(ctx, statement, args...)
			if err == nil {
				rows.Next()
				err = rows.Err()
				rows.Close()
			}
			done <- err
		}()
		id := awaitRunning(t, fixture)
		defer func() {
			if still, err := running(t.Context(), fixture); err == nil && still == id {
				_, _ = control.ExecContext(t.Context(), "KILL QUERY "+strconv.FormatUint(id, 10))
			}
		}()
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired page: %v", err)
		}
		threadGone(t, id, mysqlReadDeadlineGrace+3*time.Second)
	})

	t.Run("deadline-without-control-pool", func(t *testing.T) {
		// The engine deadline stops the statement when no control connection
		// is available.
		control := db.authorizationControl
		db.authorizationControl = nil
		defer func() { db.authorizationControl = control }()
		fixture := idgen.New("read-deadline-")
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		done := make(chan error, 1)
		go func() {
			var value int
			done <- tx.QueryRowContext(ctx, slow(fixture)).Scan(&value)
		}()
		id := awaitRunning(t, fixture)
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired statement: %v", err)
		}
		t.Logf("MySQL thread %d stopped %s after the client deadline", id, threadGone(t, id, mysqlReadDeadlineGrace+3*time.Second))
	})

	t.Run("finished-transaction", func(t *testing.T) {
		// A transaction that ended disarms its interrupt: a later
		// cancellation of its context runs no control query.
		ctx, cancel := context.WithCancel(t.Context())
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		var one int
		if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		cancel()
		select {
		case killed := <-interrupted:
			t.Fatalf("an ended transaction was interrupted (%d)", killed)
		case <-time.After(200 * time.Millisecond):
		}
	})
}
