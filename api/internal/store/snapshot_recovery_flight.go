package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
)

// A read whose installed generation is behind its SQL snapshot recovers the
// fields it needs from that snapshot (recoverSnapshotSource). Each read ran
// its own recovery, so while one generation stayed stale every concurrent or
// retried bootstrap of the workspace ran another full recovery against the
// same rows: one client's retry loop kept adding recover statements until the
// database ran out of connections (#330).
//
// Recoveries of the same workspace, generation and field set now share one
// flight. The first reader recovers in its own snapshot; readers arriving
// meanwhile wait for its result, each within its own context, and retain the
// recovered source. The stamp pins the generation, so every waiter's snapshot
// reads the same rows the leader's did. When the leader's own context ends
// before it finishes, a waiter takes over in its snapshot; any other error is
// the generation's and is shared.
//
// Recoveries scoped to a request's authorization (a supplied projects
// projection or project-update parent) depend on that request and are not
// shared.
type snapshotRecoveryFlights struct {
	mu      sync.Mutex
	flights map[snapshotRecoveryKey]*snapshotRecoveryFlight
}

var errSnapshotRecoveryAbandoned = errors.New("shared snapshot recovery was abandoned")

// snapshotRecoveryLeading runs when a reader starts a shared recovery (tests).
var snapshotRecoveryLeading atomic.Pointer[func(context.Context)]

type snapshotRecoveryKey struct {
	workspace         string
	stamp             copyStamp
	fields            string
	normalize         bool
	scoped            bool
	deltaOnly         bool
	projectGeneration string
	inlineProjects    bool
}

type snapshotRecoveryFlight struct {
	done chan struct{}
	// Guarded by snapshotRecoveryFlights.mu.
	waiters  int
	finished bool
	source   *metadataLogicalSource
	err      error
	retry    bool
}

// snapshotRecoveryKeyFor reports whether ctx's recovery can be shared.
func snapshotRecoveryKeyFor(ctx context.Context, workspace string, stamp copyStamp, fields []string, normalize bool) (snapshotRecoveryKey, bool) {
	key := snapshotRecoveryKey{workspace: workspace, stamp: stamp, fields: strings.Join(fields, ","), normalize: normalize}
	if scope, ok := ctx.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope); ok {
		key.scoped = true
		if scope.projectHeaders != nil || scope.projectUpdateParent != nil {
			return key, false
		}
	}
	return key, true
}

// join returns key's flight, starting one led by the caller when none runs.
func (f *snapshotRecoveryFlights) join(key snapshotRecoveryKey) (*snapshotRecoveryFlight, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if flight := f.flights[key]; flight != nil {
		flight.waiters++
		return flight, false
	}
	if f.flights == nil {
		f.flights = map[snapshotRecoveryKey]*snapshotRecoveryFlight{}
	}
	flight := &snapshotRecoveryFlight{done: make(chan struct{})}
	f.flights[key] = flight
	return flight, true
}

// finish publishes the leader's result. On success every waiter receives its
// own reference to source; the leader keeps its own. retry tells waiters the
// leader stopped for a reason of its own (its context ended).
func (f *snapshotRecoveryFlights) finish(key snapshotRecoveryKey, flight *snapshotRecoveryFlight, source *metadataLogicalSource, err error, retry bool) {
	f.mu.Lock()
	if f.flights[key] == flight {
		delete(f.flights, key)
	}
	if err == nil {
		for i := 0; i < flight.waiters; i++ {
			if err = source.Retain(); err != nil {
				for ; i > 0; i-- {
					source.Release()
				}
				break
			}
		}
	}
	if err == nil {
		flight.source = source
	}
	flight.err, flight.retry, flight.finished = err, retry, true
	f.mu.Unlock()
	close(flight.done)
}

// wait returns the flight's source, which the caller then owns, or its error.
// retry reports that the caller should recover again itself.
func (f *snapshotRecoveryFlights) wait(ctx context.Context, flight *snapshotRecoveryFlight) (source *metadataLogicalSource, retry bool, err error) {
	select {
	case <-flight.done:
	case <-ctx.Done():
		f.mu.Lock()
		if !flight.finished {
			flight.waiters--
			f.mu.Unlock()
			return nil, false, ctx.Err()
		}
		f.mu.Unlock()
		// The flight finished meanwhile and counted this waiter.
		if flight.source != nil {
			flight.source.Release()
		}
		return nil, false, ctx.Err()
	}
	if flight.err != nil {
		return nil, flight.retry, flight.err
	}
	return flight.source, false, nil
}
