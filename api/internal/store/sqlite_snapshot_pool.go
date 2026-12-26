package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"flow/api/internal/telemetry"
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
	if s.dialect == "sqlite" && s.db.snapshots != nil && !s.db.sqliteCoordinated.Load() {
		return sqliteWriteSnapshot
	}
	return metadataReadOptions(s.dialect)
}

// Only standalone WAL stores with the default pool layout can borrow
// the point reader when long searches occupy both snapshot connections.
func (s *SQLiteStore) standaloneSQLite() bool {
	d := s.db
	return s.dialect == "sqlite" && !d.sqliteCoordinated.Load() &&
		d.useSQLiteSnapshots && d.snapshots != nil && d.sqliteReads != nil &&
		d.Stats().MaxOpenConnections == 1 && d.snapshots.Stats().MaxOpenConnections == 2 && d.sqliteReads.Stats().MaxOpenConnections == 1
}

var sqlitePreparation = metadataReadOptions("sqlite")

func (s *SQLiteStore) preparationOptions() *sql.TxOptions {
	if s.standaloneSQLite() {
		return sqlitePreparation
	}
	return s.writeSnapshotOptions()
}

// A preparation uses its own reader for all SQL and ends before requesting
// the writer. Never promote this WAL snapshot. Stats is only a hint: bound
// checkout if a search races us for the last connection. The deadline does
// not apply to the transaction itself.
func (d *sqlDatabase) beginSQLitePreparation(ctx context.Context) (*sql.Tx, func(), error) {
	admission := WriteAdmissionFrom(ctx)
	wait := ctx
	class := writeLockBackground
	if admission != nil {
		class = writeLockInteractive
		var cancel context.CancelFunc
		wait, cancel = context.WithDeadlineCause(ctx, admission.lockDeadline(), ErrWriteLockBusy)
		defer cancel()
	}
	refused := func(err error) (*sql.Tx, func(), error) {
		if admission != nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(wait), ErrWriteLockBusy) {
			admission.Refuse(telemetry.WriteLockWait, "write_lock_busy")
			return nil, nil, ErrWriteLockBusy
		}
		return nil, nil, err
	}
	begin := func(conn *sql.Conn, release func()) (*sql.Tx, func(), error) {
		done := sync.OnceFunc(func() {
			_ = conn.Close()
			if release != nil {
				release()
			}
		})
		tx, err := conn.BeginTx(ctx, sqlitePreparation)
		if err != nil {
			done()
			return nil, nil, err
		}
		return tx, done, nil
	}
	if pool := d.snapshots.Stats(); pool.InUse < pool.MaxOpenConnections {
		start := time.Now()
		checkout, cancel := context.WithTimeout(wait, time.Millisecond)
		conn, err := d.snapshots.Conn(checkout)
		cancel()
		if admission != nil && pool.WaitCount != d.snapshots.Stats().WaitCount {
			admission.NoteQueueWait(start)
		}
		if err == nil {
			return begin(conn, nil)
		}
		if !errors.Is(err, context.DeadlineExceeded) || wait.Err() != nil {
			return refused(err)
		}
	}
	// Ordinary point reads still go directly to the pool. If one held
	// the connection while a worker waited, yield before starting its tx.
	q := &d.sqlitePreparer
	release := func() { q.release(true) }
	for {
		if !q.tryLock() {
			start := time.Now()
			err := q.lock(wait.Done(), wait.Err, nil, class, nil)
			if admission != nil {
				admission.NoteQueueWait(start)
			}
			if err != nil {
				return refused(err)
			}
		}
		pool := d.sqliteReads.Stats()
		start := time.Now()
		conn, err := d.sqliteReads.Conn(wait)
		if admission != nil && pool.WaitCount != d.sqliteReads.Stats().WaitCount {
			admission.NoteQueueWait(start)
		}
		if err != nil {
			release()
			return refused(err)
		}
		if admission == nil && q.frontWaiting() {
			_ = conn.Close()
			release()
			continue
		}
		return begin(conn, release)
	}
}
