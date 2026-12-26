package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/telemetry"
)

// Prefer the attempt over the enclosing request so a sibling preparing
// another write keeps its own priority. Some writers have only an
// interactive admission or a mutation trace.
func sqliteWriterCount(ctx context.Context) *atomic.Int32 {
	if demand := metadataWorkDemandFrom(ctx); demand != nil {
		return &demand.sqliteWriters
	}
	if admission := WriteAdmissionFrom(ctx); admission != nil {
		return &admission.sqliteWriters
	}
	if trace := mutationTraceFrom(ctx); trace != nil {
		return &trace.sqliteWriters
	}
	return nil
}

func discardSQLiteConnection(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// The single writer serves interactive requests before queued workers. Return
// its turn with the connection, before installation or event delivery. An
// explicitly wider pool can admit concurrent transactions.
func (d *sqlDatabase) beginSQLiteWrite(ctx context.Context, options *sql.TxOptions, pool *sql.DB) (*sql.Tx, *sql.Conn, func(), error) {
	standalone := pool == d.DB && !d.sqliteCoordinated.Load()
	var admission *WriteAdmission
	if standalone {
		admission = WriteAdmissionFrom(ctx)
	}
	wait := ctx
	class := writeLockBackground
	var deadline time.Time
	if admission != nil {
		class = writeLockInteractive
		var cancel context.CancelFunc
		deadline = admission.lockDeadline()
		wait, cancel = context.WithDeadlineCause(ctx, deadline, ErrWriteLockBusy)
		defer cancel()
	}
	refused := func(err error) (*sql.Tx, *sql.Conn, func(), error) {
		if !standalone {
			return nil, nil, nil, err
		}
		if admission != nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(wait), ErrWriteLockBusy) {
			admission.Refuse(telemetry.WriteLockWait, "write_lock_busy")
			return nil, nil, nil, ErrWriteLockBusy
		}
		return nil, nil, nil, PreWriteDatabaseError(err)
	}
	release := func() {}
	single := standalone && pool.Stats().MaxOpenConnections == 1
	if single {
		if !d.sqliteWriter.tryLock() {
			start := time.Now()
			timing := telemetry.Begin(ctx, telemetry.WriteLockWait)
			err := d.sqliteWriter.lock(wait.Done(), wait.Err, nil, class, nil)
			timing.EndKind(class.String())
			admission.noteLockWait(time.Since(start))
			if err != nil {
				return refused(err)
			}
		}
		release = d.sqliteWriter.unlock
	}
	// A late wall-clock request can still use a spare connection. Keep
	// the queue deadline through acquisition, never through the transaction.
	stats := pool.Stats()
	if admission != nil && !admission.QueueWaitOnly() && time.Now().After(deadline) && (stats.MaxOpenConnections == 0 || stats.InUse < stats.MaxOpenConnections) {
		wait = ctx
	}
	start := time.Now()
	conn, err := pool.Conn(wait)
	if admission != nil && pool.Stats().WaitCount != stats.WaitCount {
		admission.NoteQueueWait(start)
	}
	if err != nil {
		release()
		return refused(err)
	}
	tx, err := conn.BeginTx(ctx, options)
	if err != nil {
		_ = conn.Close()
		release()
		if !standalone {
			return nil, nil, nil, err
		}
		return nil, nil, nil, PreWriteDatabaseError(err)
	}
	// Grant commit work only after BeginTx succeeds. Drop the grant
	// before passing the writer to the next request on commit or rollback.
	var active *atomic.Int32
	if single && (options == nil || !options.ReadOnly) {
		active = sqliteWriterCount(ctx)
		if active != nil {
			active.Add(1)
		}
	}
	return tx, conn, sync.OnceFunc(func() {
		if active != nil {
			active.Add(-1)
		}
		_ = conn.Close()
		release()
	}), nil
}
