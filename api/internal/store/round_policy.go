package store

import (
	"context"
	"reflect"
	"sync"

	"flow/api/internal/domain"
)

type roundPolicyKey struct{}

// roundPolicy holds the part of an access decision that is the same for every
// member of a workspace: its teams, their privacy and their parents. A round
// that judges many recipients reads it once.
//
// Each ResolveAccess of the round reads the access epoch first and uses the
// held part only under the epoch it was read in. Every write that changes one
// of its fields moves that epoch in its own transaction, whether triggers or
// the application capture it. Without a journal there is no epoch, and the
// metadata revision from the same statement has to match instead. The
// recipient's account, role and team memberships are never held.
type roundPolicy struct {
	mu        sync.Mutex
	store     *SQLiteStore
	workspace string
	stamp     copyStamp
	epoch     string
	data      domain.Bootstrap
	release   func()
	ended     bool
}

// WithRoundPolicy lets the access checks of one round over one workspace share
// that part until end.
func (s *SQLiteStore) WithRoundPolicy(ctx context.Context, workspace string) (context.Context, func()) {
	round := &roundPolicy{store: s, workspace: workspace}
	return context.WithValue(ctx, roundPolicyKey{}, round), func() {
		round.mu.Lock()
		defer round.mu.Unlock()
		round.dropLocked()
		round.ended = true
	}
}

func roundPolicyFor(ctx context.Context, s *SQLiteStore, workspace string) *roundPolicy {
	if round, ok := ctx.Value(roundPolicyKey{}).(*roundPolicy); ok && round.store == s && round.workspace == workspace {
		return round
	}
	return nil
}

func (r *roundPolicy) dropLocked() {
	if r.release != nil {
		r.release()
	}
	r.release, r.data = nil, domain.Bootstrap{}
}

func (r *roundPolicy) lookup(stamp copyStamp, epoch string) (domain.Bootstrap, bool) {
	if r == nil {
		return domain.Bootstrap{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.release == nil || r.stamp.workspaceID != stamp.workspaceID || r.epoch != epoch || epoch == "" && r.stamp != stamp {
		return domain.Bootstrap{}, false
	}
	return r.data, true
}

// remember replaces what the round holds. Without room for it in the work
// budget the round reads the part again for the next recipient.
func (r *roundPolicy) remember(ctx context.Context, stamp copyStamp, epoch string, data domain.Bootstrap) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropLocked()
	if r.ended {
		return
	}
	cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(data), 0)
	if err != nil || cost > uint64(metadataWorkBytes())-(64<<10) {
		return
	}
	_, release, err := r.store.tryAdmitAdditionalMetadataWork(ctx, int(cost)+(64<<10))
	if err != nil {
		return
	}
	r.stamp, r.epoch, r.data, r.release = stamp, epoch, data, release
}
