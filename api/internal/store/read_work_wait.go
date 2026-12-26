package store

import (
	"context"
	"time"
)

// MetadataReadDemand records what one attempt of a read request holds of the
// process metadata work budget and, at a refusal, how much it needed. With
// it, an admission refused because concurrent work held the room is a
// contention refusal (MetadataWorkContended), told apart from work no budget
// admits. The server holds such a read's 503 back, waits outside every read
// for room (AwaitMetadataRead) and runs the request once more.
type MetadataReadDemand struct {
	demand *metadataWorkDemand
}

// WithMetadataReadDemand starts one read attempt's demand. It is nil when the
// store has no work budget.
func (s *SQLiteStore) WithMetadataReadDemand(ctx context.Context) (context.Context, *MetadataReadDemand) {
	if s == nil || s.metadataResidency == nil {
		return ctx, nil
	}
	ctx, demand := withMetadataWorkDemand(ctx)
	return ctx, &MetadataReadDemand{demand: demand}
}

// Contended reports whether the attempt was refused room that the budget
// could give it once concurrent work releases it.
func (d *MetadataReadDemand) Contended() bool {
	if d == nil {
		return false
	}
	d.demand.mu.Lock()
	defer d.demand.mu.Unlock()
	return d.demand.need > 0
}

// MetadataReadWait bounds how long a read waits for room in the work budget,
// as it bounds a writer's wait.
func MetadataReadWait() time.Duration {
	return time.Duration(metadataWorkRetryWait.Load())
}

// AwaitMetadataRead waits, holding no work, until the budget has room for the
// refused attempt (everything it held at the refusal plus the refused
// admission) and reports whether the read may run once more. It answers false
// when the attempt was not refused for room, needs more than a read may use,
// or when ctx ends or deadline passes first.
func (s *SQLiteStore) AwaitMetadataRead(ctx context.Context, d *MetadataReadDemand, deadline time.Time) bool {
	if d == nil {
		return false
	}
	return s.awaitMetadataWork(ctx, d.demand, deadline)
}

// MetadataReadRoom lets the event dispatcher wait for several ordinary
// reads on one budget. A nil channel means ready. A demand that cannot
// fit even alone has no reason to wait.
func (s *SQLiteStore) MetadataReadRoom(d *MetadataReadDemand) (changed <-chan struct{}, possible bool) {
	if d == nil || s == nil || s.metadataResidency == nil {
		return nil, false
	}
	d.demand.mu.Lock()
	need, readNeed, split := d.demand.need, d.demand.readNeed, d.demand.split
	d.demand.mu.Unlock()
	b := s.metadataResidency.work
	b.mu.Lock()
	defer b.mu.Unlock()
	// A parser and its snapshot must fit together without the solo exception.
	if need <= 0 || need > b.limit || split && readNeed > b.limit-b.reserve() {
		return nil, false
	}
	if fit, _ := b.admits(readNeed, workRead); fit && need <= b.limit-b.used && (!split || readNeed <= b.readRoom()) {
		return nil, true
	}
	return b.changed, true
}
