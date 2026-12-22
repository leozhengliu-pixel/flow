package store

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"flow/api/internal/telemetry"
)

// Session and account reads (signing a request in, GET /api/auth/session,
// GET /api/account/bootstrap) are a few small statements, but every page
// load and every confirmed write in the browser waits for them. On MySQL and
// PostgreSQL they shared the one connection pool with metadata reads, which
// hold a connection for a whole snapshot, and with writers' transactions:
// under load they queued for a connection behind that work for tens of
// seconds. Their standalone statements now run on a small pool of their own
// (criticalConnections), separate from long snapshots and business writes.
// The MySQL sequencer can borrow at most one of these connections for an
// initial numbering transaction after the business commit. It releases the
// connection before any retry. SQLite serves standalone SELECTs from a
// connection of their own (sqliteReads).
//
// The statements are the same and run outside any transaction, so they read
// exactly what they read before.

// criticalConnections is the size of the session and account pool.
const criticalConnections = 8

type criticalReadKey struct{}

type criticalAdmissionKey struct{}
type pollingCredentialKey struct{}

func (s *SQLiteStore) PollingCredentialContext(ctx context.Context) context.Context {
	return context.WithValue(s.db.withCriticalReads(ctx), pollingCredentialKey{}, true)
}

func (d *sqlDatabase) scanCredentialRow(ctx context.Context, query string, args []any, dest ...any) error {
	if telemetry.PresenceHeartbeat(ctx) {
		return scanPresenceRow(ctx, d, telemetry.PresenceAPIKey, query, args, dest...)
	}
	if ctx.Value(pollingCredentialKey{}) != true {
		return d.QueryRowContext(ctx, query, args...).Scan(dest...)
	}
	wait := telemetry.Begin(ctx, telemetry.CredentialConnection)
	conn, err := d.queryPool(ctx, query).Conn(ctx)
	wait.End()
	if err != nil {
		return err
	}
	defer conn.Close()
	defer telemetry.Begin(ctx, telemetry.CredentialRow).End()
	defer telemetry.BeginSQL(ctx, query).End()
	observeSQLStatement(ctx, query)
	return conn.QueryRowContext(ctx, rewriteSQL(query, d.dialect), textArgs(d.dialect, args)...).Scan(dest...)
}

// withCriticalAdmission marks a small check every request makes (the
// sign-in policy): its metadata work may use the budget's write reserve
// (metadataWorkPriority), so reads that fill their share do not stall every
// request behind them.
func withCriticalAdmission(ctx context.Context) context.Context {
	return context.WithValue(ctx, criticalAdmissionKey{}, true)
}

func criticalAdmission(ctx context.Context) bool {
	critical, _ := ctx.Value(criticalAdmissionKey{}).(bool)
	return critical
}

// openCriticalPool opens the session and account pool (MySQL, PostgreSQL).
func (d *sqlDatabase) openCriticalPool(sqlDriver, dsn string, lifetime time.Duration) error {
	if d.dialect == "sqlite" {
		return nil
	}
	pool, err := openDatabasePool(sqlDriver, dsn)
	if err != nil {
		return err
	}
	pool.SetMaxOpenConns(criticalConnections)
	pool.SetMaxIdleConns(2)
	if lifetime > 0 {
		pool.SetConnMaxLifetime(lifetime)
	}
	d.critical = pool
	return nil
}

// withCriticalReads routes ctx's standalone statements on d to the session
// and account pool, when d has one. Transactions and workspace read
// snapshots are unaffected.
func (d *sqlDatabase) withCriticalReads(ctx context.Context) context.Context {
	if d == nil || d.critical == nil {
		return ctx
	}
	return context.WithValue(ctx, criticalReadKey{}, d)
}

func (d *sqlDatabase) criticalPool(ctx context.Context) *sql.DB {
	if d.critical != nil && ctx.Value(criticalReadKey{}) == d {
		return d.critical
	}
	return nil
}

// databasePools lists the open databases for the pool statistics of the
// periodic bounded metadata log.
var databasePools sync.Map // *sqlDatabase -> struct{}

// databasePoolStats sums the connection waits of the open databases' main
// pools and of their session and account pools.
func databasePoolStats() (main, critical sql.DBStats) {
	databasePools.Range(func(key, _ any) bool {
		d := key.(*sqlDatabase)
		stats := d.DB.Stats()
		main.WaitCount += stats.WaitCount
		main.WaitDuration += stats.WaitDuration
		main.InUse += stats.InUse
		main.MaxOpenConnections += stats.MaxOpenConnections
		if d.critical != nil {
			stats = d.critical.Stats()
			critical.WaitCount += stats.WaitCount
			critical.WaitDuration += stats.WaitDuration
			critical.InUse += stats.InUse
			critical.MaxOpenConnections += stats.MaxOpenConnections
		}
		return true
	})
	return main, critical
}
