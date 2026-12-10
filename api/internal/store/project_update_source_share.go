package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// projectUpdateSourceShares lets concurrent cold authorizations of one
// project's updates share the recovered and normalized update source. The
// source holds the workspace identity, the selected project header and that
// project's updates. Every input is read from SQL at one metadata revision,
// and none depends on the principal: each request still decides its own
// access in its own snapshot before it joins. An entry lives while a request
// that built or joined it holds its read, so a burst after a write recovers
// the project's updates once instead of once per request.
type projectUpdateSourceShares struct {
	mu      sync.Mutex
	entries map[projectUpdateSourceKey]*projectUpdateSourceShare
	builds  atomic.Int64
}

// ProjectUpdateSourceBuildsForTesting counts cold project update sources this
// store has recovered for route authorization.
func (s *SQLiteStore) ProjectUpdateSourceBuildsForTesting() int64 {
	if !testing.Testing() {
		return 0
	}
	return s.projectUpdateSourceOwner().projectUpdateSources.builds.Load()
}

type projectUpdateSourceKey struct {
	workspace string
	stamp     copyStamp
	ref       string
	// headers fingerprints the supplied project headers; "inline" when the
	// root holds the projects collection.
	headers string
}

type projectUpdateSourceShare struct {
	done   chan struct{}
	source *metadataLogicalSource
	err    error
	users  int
}

func (s *SQLiteStore) projectUpdateSourceOwner() *SQLiteStore {
	for s.coldParent != nil {
		s = s.coldParent
	}
	return s
}

// readSharedProjectUpdateSource is readDirectorySource(parser, tx, workspace,
// fields, true, nil) for a project route's update source. A request at the
// same revision, reference and headers as a running or retained build takes
// that build's source. If the build fails (for example, its request was
// canceled), a waiting request runs the read itself.
func (r *ResourceRead) readSharedProjectUpdateSource(parser context.Context, tx *sqlTx, workspace string, fields []string, ref string, scope authorizationSnapshotScope) error {
	stamp, err := readMetadataStamp(parser, tx, workspace)
	if err != nil {
		return err
	}
	key := projectUpdateSourceKey{workspace: workspace, stamp: stamp, ref: ref, headers: "inline"}
	if scope.projectHeaders != nil {
		raw, err := json.Marshal(scope.projectHeaders)
		if err != nil {
			return err
		}
		key.headers = metadataFingerprint(raw)
	}
	shares := &r.store.projectUpdateSourceOwner().projectUpdateSources
	shares.mu.Lock()
	if shares.entries == nil {
		shares.entries = make(map[projectUpdateSourceKey]*projectUpdateSourceShare)
	}
	share, found := shares.entries[key]
	if !found {
		share = &projectUpdateSourceShare{done: make(chan struct{})}
		shares.entries[key] = share
	}
	share.users++
	shares.mu.Unlock()
	if !found {
		shares.builds.Add(1)
		return r.buildSharedProjectUpdateSource(parser, tx, workspace, fields, shares, key, share)
	}
	select {
	case <-share.done:
	case <-parser.Done():
		shares.leave(key, share)
		return parser.Err()
	}
	// The build finished: done orders its result before these reads.
	if share.err == nil && share.source.Stamp() == stamp && share.source.Retain() == nil {
		if r.source != nil {
			r.source.Release()
		}
		r.source = share.source
		r.release = append(r.release, func() { shares.leave(key, share) })
		return nil
	}
	shares.leave(key, share)
	shares.builds.Add(1)
	return r.readDirectorySource(parser, tx, workspace, fields, true, nil)
}

// buildSharedProjectUpdateSource publishes the build's source, or its failure,
// to the requests waiting on share. A build that panics is published as a
// failure, so its waiters run their own reads instead of waiting until their
// requests end.
func (r *ResourceRead) buildSharedProjectUpdateSource(parser context.Context, tx *sqlTx, workspace string, fields []string, shares *projectUpdateSourceShares, key projectUpdateSourceKey, share *projectUpdateSourceShare) (err error) {
	built := false
	defer func() {
		shares.mu.Lock()
		if built {
			share.source = r.source
		} else {
			share.err = errors.Join(errProjectUpdateSourceShare, err)
		}
		shares.mu.Unlock()
		close(share.done)
		if built {
			r.release = append(r.release, func() { shares.leave(key, share) })
		} else {
			shares.leave(key, share)
		}
	}()
	if err = r.readDirectorySource(parser, tx, workspace, fields, true, nil); err != nil {
		return err
	}
	if err = r.source.Retain(); err != nil {
		return err
	}
	built = true
	return nil
}

var errProjectUpdateSourceShare = errors.New("shared project update source failed")

// leave drops one user. The last user removes the entry and its reference.
// A failed build leaves its entry at once so that later requests run again.
func (shares *projectUpdateSourceShares) leave(key projectUpdateSourceKey, share *projectUpdateSourceShare) {
	shares.mu.Lock()
	share.users--
	last, source := share.users == 0, share.source
	if (last || share.err != nil) && shares.entries[key] == share {
		delete(shares.entries, key)
	}
	shares.mu.Unlock()
	if last && source != nil {
		source.Release()
	}
}
