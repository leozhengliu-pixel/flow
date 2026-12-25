package store

import (
	"context"
	"errors"
	"sync/atomic"
)

// Guarded by metadataResidency.mu. A flight is scoped to a single writer
// refresh. No context, snapshot, error or work lease passes to followers.
type writerRefreshFlight struct {
	done      chan struct{}
	followers int
	probe     *writerRefreshProbe
}

// The flight leaves the map before any follower starts this read. A later
// request cannot join a query whose statement snapshot might predate it.
type writerRefreshProbe struct {
	db      *sqlDatabase
	started atomic.Bool
	done    chan struct{}
	stamp   copyStamp
	valid   bool
}

// Only the leader waits for a build slot. Followers recheck the live
// stamp and coverage after it exits, even on success. If the leader was
// cancelled, or a peer has since committed, a follower may take over.
func (s *SQLiteStore) refreshWriterPublication(ctx context.Context, workspace string) error {
	if ctx.Value(refreshWithoutWaitKey{}) != nil {
		return s.reloadPublication(ctx, workspace, true)
	}
	// Share the initial build and at most one takeover. After a second
	// stale recheck, queue normally so a stream of newer writers cannot
	// keep this request following other builds indefinitely.
	for range 2 {
		flight, err := s.shareWriterRefresh(ctx, workspace)
		if flight == nil || err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.checkWriterRefresh(ctx, workspace, flight.probe); !errors.Is(err, errMutationCopyStale) {
			return err
		}
	}
	return s.reloadPublication(ctx, workspace, true)
}

// Only a follower needs to recheck after the shared wait. A leader
// returns its own build result, including any install conflict.
func (s *SQLiteStore) shareWriterRefresh(ctx context.Context, workspace string) (*writerRefreshFlight, error) {
	r := s.metadataResidency
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	flight := r.writerRefresh[workspace]
	if flight == nil {
		if r.writerRefresh == nil {
			r.writerRefresh = make(map[string]*writerRefreshFlight)
		}
		flight = &writerRefreshFlight{done: make(chan struct{})}
		r.writerRefresh[workspace] = flight
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.writerRefresh, workspace)
			close(flight.done)
			r.mu.Unlock()
		}()
		return nil, s.reloadPublication(ctx, workspace, true)
	}
	flight.followers++
	if flight.followers == 2 && r.requireCoverage {
		flight.probe = &writerRefreshProbe{db: s.db, done: make(chan struct{})}
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight, nil
	}
}

// Restrict the short pool to a standalone stamp statement. In particular,
// do not tag the refresh itself: a dedicated caller cannot join a probe.
func (s *SQLiteStore) writerProbeContext(ctx context.Context) context.Context {
	if s.metadataResidency == nil || !s.metadataResidency.requireCoverage || !ordinaryWriterProbe(ctx) {
		return ctx
	}
	return s.db.withCriticalReads(ctx)
}

func ordinaryWriterProbe(ctx context.Context) bool {
	return ctx.Value(workspaceReadKey{}) == nil && !issueRecordSQLSnapshot(ctx) &&
		ctx.Value(criticalReadKey{}) == nil && ctx.Value(sqliteSearchReadKey{}) == nil &&
		ctx.Value(authorizationStatementPrefixKey{}) == nil
}

// Only ordinary live reads can share a successful post-build statement.
// Pinned reads, dedicated pools and request-specific SQL use their own
// connections. No caller holds a build slot or writer lock while waiting.
func (s *SQLiteStore) checkWriterRefresh(ctx context.Context, workspace string, p *writerRefreshProbe) error {
	if p == nil || p.db != s.db || !ordinaryWriterProbe(ctx) {
		return s.checkResidentMutationCopy(s.writerProbeContext(ctx), workspace)
	}
	if p.started.CompareAndSwap(false, true) {
		defer close(p.done)
		stamp, err := readMetadataStampWithCoverage(s.db.withCriticalReads(ctx), s.db, workspace)
		p.stamp, p.valid = stamp, err == nil
		if err != nil {
			return PreWriteDatabaseError(err)
		}
	} else {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !p.valid {
		return s.checkResidentMutationCopy(s.writerProbeContext(ctx), workspace)
	}
	// Sharing a statement cannot certify the installed source, and never
	// changes the independent check inside the subsequent write.
	return s.metadataResidency.checkInstalledStamp(workspace, p.stamp)
}
