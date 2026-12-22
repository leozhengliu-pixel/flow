package store

import (
	"context"
	"errors"
)

// A write can commit and then fail to reach this server's installed copy, for
// example when the work budget refuses both the incremental publication and
// the reload. The request already succeeded, so readers must be told instead:
// without a coordinator nothing else compares the copy with SQL, and the
// legacy version counter already includes this server's own event.
type unpublishedWrite struct{ _ byte }

// markUnpublished records that a write to workspace committed but did not reach
// the installed copy. Every writer that keeps its success response in that case
// calls it after the commit; the next reader refreshes the copy or is refused.
func (s *SQLiteStore) markUnpublished(workspace string) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	if r := s.metadataResidency; r != nil {
		r.unpublished.Store(workspace, &unpublishedWrite{})
	}
}

// markCommitted passes on the error of committing tx and installing its result.
// Once COMMIT began, the write is or may be stored: the next reader compares
// the installed copy with SQL.
func (s *SQLiteStore) markCommitted(tx *sqlTx, workspace string, err error) error {
	if err != nil && tx.commitStarted {
		s.markUnpublished(workspace)
	}
	return err
}

// DefaultWorkspaceKey is the workspace a request without a key reads when
// authentication is disabled.
func (s *SQLiteStore) DefaultWorkspaceKey() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastWorkspaceKey
}

// WorkspaceUnpublished reports whether the installed copy of workspace may
// lack a write this server committed.
func (s *SQLiteStore) WorkspaceUnpublished(workspace string) bool {
	r := s.metadataResidency
	if r == nil {
		return false
	}
	if _, marked := r.unpublished.Load(workspace); marked {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.lacksOwnCommit()
}

// lacksOwnCommit reports that a commit of this server failed to replace an
// exact source and left it behind. A source with an unknown stamp can also be
// behind, but it contains the write that produced it and only may miss others:
// concurrent writes leave that state routinely, and peer sync resolves it.
func (s *metadataLogicalSource) lacksOwnCommit() bool {
	return s.behind.Load() && s.Stamp().revision >= 0
}

// RefreshUnpublishedWorkspace brings the installed copy of workspace up to SQL
// after such a write. An error leaves the mark, and the copy must not be
// served as current.
func (s *SQLiteStore) RefreshUnpublishedWorkspace(ctx context.Context, workspace string) error {
	r := s.metadataResidency
	if r == nil {
		return nil
	}
	mark, marked := r.unpublished.Load(workspace)
	for range 3 {
		err := s.checkResidentMutationCopy(ctx, workspace)
		if errors.Is(err, errMutationCopyStale) {
			if err = s.ReloadWorkspace(ctx, workspace); err == nil && s.installedBehind(workspace) {
				// Another write displaced or refused the reloaded image.
				continue
			}
		}
		if err == nil && marked {
			// A write that failed to publish meanwhile left its own mark.
			r.unpublished.CompareAndDelete(workspace, mark)
		}
		return err
	}
	return errors.Join(ErrDatabaseWriteBusy, errMutationCopyStale)
}

func (s *SQLiteStore) installedBehind(workspace string) bool {
	r := s.metadataResidency
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.behind.Load()
}
