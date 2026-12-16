package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
)

// Flow's PostgreSQL connections plan without JIT unless the DSN chooses it:
// with jit_above_cost at 0 every plan qualifies, so a JIT section in EXPLAIN
// means the connection would compile its statements.
func TestPostgresConnectionsPlanWithoutJIT(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "postgres" || os.Getenv("FLOW_TEST_DATABASE_URL") == "" {
		t.Skip("PostgreSQL not configured")
	}
	dsn := os.Getenv("FLOW_TEST_DATABASE_URL")
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("jit", "on")
	parsed.RawQuery = query.Encode()
	chosen := parsed.String()
	// pg_jit_available is false whenever jit is off, so ask a connection
	// whose DSN turns it on.
	jit := func(t *testing.T, dsn string, probe bool) bool {
		t.Helper()
		db, err := openDatabasePool("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ctx := context.Background()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if probe {
			var available bool
			if err := conn.QueryRowContext(ctx, `SELECT pg_jit_available()`).Scan(&available); err != nil {
				t.Fatal(err)
			}
			if !available {
				t.Skip("server has no JIT provider")
			}
		}
		if _, err := conn.ExecContext(ctx, `SET jit_above_cost = 0`); err != nil {
			t.Fatal(err)
		}
		return explainUsesJIT(t, ctx, conn)
	}
	if !jit(t, chosen, true) {
		t.Fatal("a DSN that turns JIT on was overridden")
	}
	if jit(t, dsn, false) {
		t.Fatal("a Flow connection planned with JIT")
	}
}

func explainUsesJIT(t *testing.T, ctx context.Context, conn *sql.Conn) bool {
	t.Helper()
	var plan string
	if err := conn.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) SELECT sum(n) FROM generate_series(1, 10) n`).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	return strings.Contains(plan, `"JIT"`)
}
