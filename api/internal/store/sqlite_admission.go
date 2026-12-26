package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"flow/api/internal/telemetry"
)

// The single writer serves interactive requests before queued workers. Return
// its turn with the connection, before installation or event delivery. An
// explicitly wider pool can admit concurrent transactions.
func (d *sqlDatabase) beginSQLiteWrite(ctx context.Context, options *sql.TxOptions) (*sql.Tx, func(), error) {
	admission := WriteAdmissionFrom(ctx)
	pool := d.Stats()
	wait := ctx
	class := writeLockBackground
	var deadline, started time.Time
	if admission != nil {
		class = writeLockInteractive
		var cancel context.CancelFunc
		deadline = admission.lockDeadline()
		if pool.MaxOpenConnections == 1 {
			// Charge only acquisition, sharing the budget across transactions
			// and retries on this request. Uploads and SQL do not spend it.
			started = time.Now()
			deadline = started.Add(admission.sqliteBudget - time.Duration(admission.sqliteWait.Load()))
		}
		wait, cancel = context.WithDeadlineCause(ctx, deadline, ErrWriteLockBusy)
		defer cancel()
	}
	refused := func(err error) (*sql.Tx, func(), error) {
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(wait), ErrWriteLockBusy) {
			admission.Refuse(telemetry.WriteLockWait, "write_lock_busy")
			return nil, nil, ErrWriteLockBusy
		}
		return nil, nil, PreWriteDatabaseError(err)
	}
	release := func() {}
	if pool.MaxOpenConnections == 1 {
		if !d.sqliteWriter.tryLock() {
			start := time.Now()
			timing := telemetry.Begin(ctx, telemetry.WriteLockWait)
			err := d.sqliteWriter.lock(wait.Done(), wait.Err, nil, class, nil)
			timing.EndKind(class.String())
			admission.noteLockWait(time.Since(start))
			if err != nil {
				if admission != nil {
					admission.sqliteWait.Add(time.Since(started).Nanoseconds())
				}
				return refused(err)
			}
		}
		release = d.sqliteWriter.unlock
	}
	if admission == nil {
		tx, err := beginBuildPoolTx(ctx, d.DB, options)
		if err != nil {
			release()
			return nil, nil, PreWriteDatabaseError(err)
		}
		return tx, sync.OnceFunc(release), nil
	}
	// Like the store lock, the admission deadline only limits waits. A
	// completed transfer can use spare capacity in a wider pool too.
	if pool.MaxOpenConnections != 1 && time.Now().After(deadline) && (pool.MaxOpenConnections == 0 || pool.InUse < pool.MaxOpenConnections) {
		wait = ctx
	}
	// The admission deadline bounds acquisition only. The transaction
	// itself must retain the original request's lifetime.
	conn, err := d.DB.Conn(wait)
	if !started.IsZero() {
		admission.sqliteWait.Add(time.Since(started).Nanoseconds())
	}
	if err != nil {
		release()
		return refused(err)
	}
	done := sync.OnceFunc(func() {
		_ = conn.Close()
		release()
	})
	tx, err := conn.BeginTx(ctx, options)
	if err != nil {
		done()
		return nil, nil, PreWriteDatabaseError(err)
	}
	return tx, done, nil
}
