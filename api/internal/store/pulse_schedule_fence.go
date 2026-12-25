package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"flow/api/internal/domain"
)

// A schedule attempt owns one feed through the end of the callback. Retry
// preparation, including empty windows, if the locked cursor has moved.
type pulseScheduleKey struct{}
type pulseScheduleSnapshot struct {
	stamp copyStamp
	epoch string
	read  *PulseRead
	owner *ResourceRead
}

var errPulseScheduleChanged = errors.New("Pulse schedule needs a new window")

// PulseScheduleNeedsSnapshot lets idle ticks finish on installed settings.
func (s *SQLiteStore) PulseScheduleNeedsSnapshot(ctx context.Context) bool {
	batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot)
	return batch != nil && batch.owner.source == nil
}

// PinPulseSchedule selects the due feed and its epoch in one SQL snapshot.
// A peer may advance the workspace while the scheduler uses that generation.
func (s *SQLiteStore) PinPulseSchedule(ctx context.Context, workspace string) error {
	batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot)
	if batch == nil || batch.owner.store != s {
		return ErrMetadataRecordQuery
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gaps int
	batch.stamp, batch.epoch, err = s.readAccessStamp(ctx, tx, workspace, &gaps)
	if err != nil {
		return err
	}
	if gaps != 0 {
		return ErrRecordJournalCoverage
	}
	fields := strings.Fields("workspace workspaceSettings settings userSettings teamSettings users teams projects initiatives initiativeRelations subscriptions savedViews projectUpdates initiativeUpdates")
	return batch.owner.recoverSnapshotSource(ctx, tx, workspace, batch.stamp, fields)
}

func (s *SQLiteStore) RunPulseSchedule(ctx context.Context, workspace string, run func(context.Context) error) error {
	if s.coordinator == nil || !s.SmallRecordWritesEnabled() || !s.RecordJournalReady() {
		return run(ctx)
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	var result error
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		batch := &pulseScheduleSnapshot{owner: &ResourceRead{store: s}}
		defer batch.owner.Close()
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
	if (errors.Is(result, sql.ErrNoRows) || errors.Is(result, ErrResourceAccessChanged)) && !errors.Is(result, ErrCommitOutcomeUnknown) {
		if _, err := readMetadataStamp(ctx, s.db, workspace); errors.Is(err, sql.ErrNoRows) {
			return nil
		}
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
