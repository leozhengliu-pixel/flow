package store

import (
	"context"
	"time"

	"flow/api/internal/telemetry"
)

// measureWriteLock times a locking statement's round trip. Held time starts
// when the first measured lock returns and ends at the SQL transaction end.
func (tx *sqlTx) measureWriteLock(ctx context.Context, lock func() error) error {
	if tx.dialect == "sqlite" || telemetry.FromContext(ctx) == nil {
		return lock()
	}
	timing := telemetry.Begin(ctx, telemetry.SQLWriteLockAcquire)
	err := lock()
	timing.End()
	if err == nil && tx.writeLockAcquired.IsZero() {
		tx.writeLockAcquired = time.Now()
	}
	return err
}

func (tx *sqlTx) endMeasuredWriteLock() {
	if start := tx.writeLockAcquired; !start.IsZero() {
		telemetry.Record(tx.context(), telemetry.SQLWriteLockHold, start, time.Since(start))
		tx.writeLockAcquired = time.Time{}
	}
}
