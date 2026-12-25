package store

import (
	"context"
	"errors"

	"flow/api/internal/domain"
)

// A schedule attempt owns one feed through the end of the callback. Retry
// preparation, including empty windows, if the locked cursor has moved.
type pulseScheduleKey struct{}
type pulseScheduleSnapshot struct {
	stamp copyStamp
	epoch string
	read  *PulseRead
}

var errPulseScheduleChanged = errors.New("Pulse schedule needs a new window")

// PulseSchedulePinned reports whether RunPulseSchedule has already verified
// the workspace snapshot for this tick.
func (s *SQLiteStore) PulseSchedulePinned(ctx context.Context) bool {
	batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot)
	return batch != nil
}

func (s *SQLiteStore) RunPulseSchedule(ctx context.Context, workspace string, run func(context.Context) error) error {
	if s.coordinator == nil || !s.SmallRecordWritesEnabled() || !s.RecordJournalReady() {
		return run(ctx)
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	var result error
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		var gaps int
		stamp, epoch, err := s.readAccessStamp(ctx, s.db, workspace, &gaps)
		if err != nil {
			return PreWriteDatabaseError(err)
		}
		if gaps != 0 || s.metadataResidency.checkInstalledStamp(workspace, stamp) != nil {
			if err := s.refreshCoordinatedSource(ctx, workspace); err != nil {
				return err
			}
			// A refresh can include a later policy change. Bind the new epoch
			// to the generation used for membership and visibility decisions.
			stamp, epoch, err = s.readAccessStamp(ctx, s.db, workspace, &gaps)
			if err != nil {
				return PreWriteDatabaseError(err)
			}
			if gaps != 0 {
				return ErrRecordJournalCoverage
			}
		}
		batch := &pulseScheduleSnapshot{stamp: stamp, epoch: epoch}
		result = run(context.WithValue(ctx, pulseScheduleKey{}, batch))
		if errors.Is(result, errPulseScheduleChanged) {
			return ErrConcurrentWrite
		}
		// The writer handles its own SQL retries and uncertain COMMIT replies.
		return nil
	}, nil)
	if errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	if err != nil {
		return err
	}
	return result
}

func (b *pulseScheduleSnapshot) checkCursor(w *pulseSummaryWork, tx *sqlTx, raw []byte, found bool) error {
	if b == nil {
		return nil
	}
	if b.read == nil || b.read.Snapshot == nil {
		return ErrMetadataRecordQuery
	}
	value, present := b.read.Snapshot.Settings["pulseDeliveryCursors"]
	if present != found {
		return errPulseScheduleChanged
	}
	if !found {
		return nil
	}
	owner := &ResourceRead{store: w.store}
	defer owner.Close()
	prior, err := encodeOwnedMetadataValue(w.ctx, owner, value)
	if err != nil {
		return err
	}
	if !storedRecordEqual(tx, newIssueReferences(domain.Bootstrap{}), "settings", raw, prior) {
		return errPulseScheduleChanged
	}
	return nil
}
