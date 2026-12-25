package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// SQLite WAL separates the single writer, short standalone SELECTs, and
// expensive search reads. The search pool also handles read-only transactions
// in bounded metadata mode. Its connection limit bounds concurrent searches
// while leaving the point-read connection free for live authorization.

func (d *sqlDatabase) openSQLiteSnapshotPool(sqlDriver, dsn, path string, mainConns int) error {
	if mainConns != 1 || strings.Contains(path, ":memory:") || strings.Contains(path, "mode=memory") {
		return nil
	}
	conns := envPositiveInt("FLOW_SQLITE_SNAPSHOT_CONNS", 2)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mode string
	if err := d.DB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return nil
	}
	readDSN := dsn + "&_pragma=query_only(1)"
	pool, err := sql.Open(sqlDriver, readDSN)
	if err != nil {
		return err
	}
	pool.SetMaxOpenConns(conns)
	pool.SetMaxIdleConns(conns)
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return err
	}
	reads, err := sql.Open(sqlDriver, readDSN)
	if err != nil {
		pool.Close()
		return err
	}
	reads.SetMaxOpenConns(1)
	reads.SetMaxIdleConns(1)
	if err := reads.PingContext(ctx); err != nil {
		reads.Close()
		pool.Close()
		return err
	}
	d.snapshots = pool
	d.sqliteReads = reads
	return nil
}

type sqliteSearchReadKey struct{}

// Mark only store-owned read paths. A WITH statement can also write, so its
// first keyword alone cannot route it to a read pool.
func (d *sqlDatabase) withSQLiteSearchReads(ctx context.Context) context.Context {
	if d.snapshots == nil {
		return ctx
	}
	return context.WithValue(ctx, sqliteSearchReadKey{}, d)
}

func (d *sqlDatabase) isSQLiteSearchRead(ctx context.Context) bool {
	return d.snapshots != nil && ctx.Value(sqliteSearchReadKey{}) == d
}

// Short snapshots added to prepare a write use the standalone writer's
// admission queue. They finish before the next transaction starts. Keep
// long reads, including calendar feeds and progress scans, on snapshots.
var sqliteWriteSnapshot = metadataReadOptions("sqlite")

func (s *SQLiteStore) writeSnapshotOptions() *sql.TxOptions {
	if s.dialect == "sqlite" && s.coordinator == nil && s.db.snapshots != nil {
		return sqliteWriteSnapshot
	}
	return metadataReadOptions(s.dialect)
}
