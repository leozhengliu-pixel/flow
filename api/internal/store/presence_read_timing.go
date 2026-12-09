package store

import (
	"context"
	"database/sql"

	"flow/api/internal/telemetry"
)

// presenceStatement times acquisition from the same pool the read normally
// uses. Reads inside a snapshot keep its transaction and time only the statement.
func presenceStatement(ctx context.Context, reader any, stage telemetry.Stage, query string, args []any, run func(*sql.Conn, string, []any) error) error {
	if !telemetry.PresenceHeartbeat(ctx) {
		return run(nil, query, args)
	}
	if db, ok := reader.(*sqlDatabase); ok {
		snapshot, pinned := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if !pinned || snapshot.database != db {
			wait := telemetry.Begin(ctx, telemetry.PresenceConnection)
			conn, err := db.queryPool(ctx, query).Conn(ctx)
			wait.End()
			if err != nil {
				return err
			}
			defer conn.Close()
			defer telemetry.Begin(ctx, stage).End()
			defer telemetry.BeginSQL(ctx, query).End()
			observeSQLStatement(ctx, query)
			return run(conn, mysqlAuthorizationSQL(ctx, db.dialect, rewriteSQL(query, db.dialect)), textArgs(db.dialect, args))
		}
	}
	defer telemetry.Begin(ctx, stage).End()
	return run(nil, query, args)
}

func scanPresenceRow(ctx context.Context, reader metadataRowReader, stage telemetry.Stage, query string, args []any, dest ...any) error {
	return presenceStatement(ctx, reader, stage, query, args, func(conn *sql.Conn, query string, args []any) error {
		if conn != nil {
			reader = conn
		}
		return reader.QueryRowContext(ctx, query, args...).Scan(dest...)
	})
}

func visitPresenceRows(ctx context.Context, reader metadataReader, stage telemetry.Stage, query string, args []any, visit func(*sql.Rows) error) error {
	return presenceStatement(ctx, reader, stage, query, args, func(conn *sql.Conn, query string, args []any) error {
		if conn != nil {
			reader = conn
		}
		rows, err := reader.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return visit(rows)
	})
}
