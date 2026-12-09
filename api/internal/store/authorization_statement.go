package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"

	"github.com/go-sql-driver/mysql"
)

const defaultAuthorizationStatementTimeout = 2 * time.Second

type authorizationStatementPrefixKey struct{}

func (d *sqlDatabase) authorizationStatement(ctx context.Context, stage telemetry.Stage, run func(context.Context) (int64, error)) error {
	timing := telemetry.Begin(ctx, stage)
	started := time.Now()
	limit := d.authorizationStatementTimeout
	if limit <= 0 {
		limit = defaultAuthorizationStatementTimeout
	}
	statement, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var prefix string
	if d.dialect == "mysql" {
		deadline, _ := statement.Deadline()
		prefix = "SELECT /*+ MAX_EXECUTION_TIME(" + strconv.FormatInt(max(time.Until(deadline).Milliseconds(), 1), 10) + ") */ " +
			"/* " + stage.String() + " " + idgen.Stamp() + " */ "
		statement = context.WithValue(statement, authorizationStatementPrefixKey{}, prefix)
	}
	rows, err := run(statement)
	elapsed := time.Since(started)
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 3024 {
		err = errors.Join(context.DeadlineExceeded, err)
	} else if err != nil && statement.Err() != nil && prefix != "" && d.authorizationControl != nil {
		d.interruptMySQLAuthorization(prefix)
	}
	timing.EndAuthorizationRows(rows, elapsed, func() (int64, bool) { return d.mysqlAuthorizationRowsExamined(ctx, prefix) })
	return err
}

func mysqlAuthorizationSQL(ctx context.Context, dialect, query string) string {
	if dialect == "mysql" {
		if prefix, ok := ctx.Value(authorizationStatementPrefixKey{}).(string); ok && strings.HasPrefix(query, "SELECT ") {
			return prefix + query[len("SELECT "):]
		}
	}
	return query
}

// The driver discards the socket on cancellation. A running MySQL SELECT
// can survive that disconnect. Match this statement's tag on a separate
// connection so cleanup can run even when the serving pool is exhausted.
func (d *sqlDatabase) interruptMySQLAuthorization(prefix string) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	conn, err := d.authorizationControl.Conn(ctx)
	if err != nil {
		return // The engine deadline still bounds the statement.
	}
	defer conn.Close()
	var id uint64
	if err := conn.QueryRowContext(ctx, `SELECT ID FROM information_schema.PROCESSLIST
		WHERE ID<>CONNECTION_ID() AND LEFT(INFO,?)=?`, len(prefix), prefix).Scan(&id); err == nil {
		_, _ = conn.ExecContext(ctx, "KILL QUERY "+strconv.FormatUint(id, 10))
	}
}

func (d *sqlDatabase) mysqlAuthorizationRowsExamined(ctx context.Context, prefix string) (int64, bool) {
	if prefix == "" || d.authorizationControl == nil {
		return 0, false
	}
	// Performance Schema history is optional. Keep diagnostics bounded and
	// allow the operation to report its application-side count on its own.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	var rows int64
	err := d.authorizationControl.QueryRowContext(ctx, `SELECT ROWS_EXAMINED FROM performance_schema.events_statements_history_long
		WHERE LEFT(SQL_TEXT,?)=? LIMIT 1`, len(prefix), prefix).Scan(&rows)
	return rows, err == nil
}

func (d *sqlDatabase) scanAuthorizationRow(ctx context.Context, reader metadataRowReader, stage, presence telemetry.Stage, query string, args []any, dest ...any) error {
	return d.scanAuthorizationRowCount(ctx, reader, stage, presence, query, args, nil, dest...)
}

func (d *sqlDatabase) scanAuthorizationRowCount(ctx context.Context, reader metadataRowReader, stage, presence telemetry.Stage, query string, args []any, count *int64, dest ...any) error {
	return d.authorizationStatement(ctx, stage, func(ctx context.Context) (int64, error) {
		if err := scanPresenceRow(ctx, reader, presence, query, args, dest...); err != nil {
			return 0, err
		}
		if count != nil {
			return *count, nil
		}
		return 1, nil
	})
}

func (d *sqlDatabase) visitAuthorizationRows(ctx context.Context, stage, presence telemetry.Stage, query string, args []any, visit func(*sql.Rows) error) error {
	return d.visitAuthorizationRowsFrom(ctx, d, stage, presence, query, args, visit)
}

func (d *sqlDatabase) visitAuthorizationRowsFrom(ctx context.Context, reader metadataReader, stage, presence telemetry.Stage, query string, args []any, visit func(*sql.Rows) error) error {
	return d.authorizationStatement(ctx, stage, func(ctx context.Context) (int64, error) {
		var scanned int64
		err := visitPresenceRows(ctx, reader, presence, query, args, func(rows *sql.Rows) error {
			for rows.Next() {
				scanned++
				if err := visit(rows); err != nil {
					return err
				}
			}
			return rows.Err()
		})
		return scanned, err
	})
}
