package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// A write can commit and then fail to reach this server's installed copy, for
// example when the work budget refuses both the incremental publication and
// the reload. The request already succeeded, so readers must be told instead:
// without a coordinator nothing else compares the copy with SQL, and the
// legacy version counter already includes this server's own event.
type unpublishedWrite struct {
	keyOnly bool
	passive bool // The commit outcome is unknown. Leave the check to a reader.
}

type saveCatchUpSink struct {
	wake         func(string)
	followsPeers func() bool
}

// Record the mark under the same lock that removes the installed source.
// A first load can still be preparing its copy when a write commits.
// Each missed write gets its own identity for CompareAndDelete.
func (r *metadataResidency) markUnpublishedLocked(workspace string, mark unpublishedWrite) {
	if old, ok := r.unpublished.Load(workspace); ok {
		prior := old.(*unpublishedWrite)
		mark.keyOnly = mark.keyOnly && prior.keyOnly
		mark.passive = mark.passive || prior.passive
	}
	r.unpublished.Store(workspace, &mark)
}

// noteMissedInstall records that a committed write could not replace the
// installed copy of workspace, so the next reader refreshes it from SQL.
func (s *SQLiteStore) noteMissedInstall(ctx context.Context, workspace string, err error) {
	slog.ErrorContext(ctx, "committed metadata installation failed", "workspace", workspace, "error", err)
	s.markUnpublishedState(workspace, true)
}

// markUnpublished records that a write to workspace committed but did not reach
// the installed copy. Every writer that keeps its success response in that case
// calls it after the commit; the next reader refreshes the copy or is refused.
func (s *SQLiteStore) markUnpublished(workspace string) { s.markUnpublishedState(workspace, false) }

func (s *SQLiteStore) markUnpublishedState(workspace string, behind bool) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	if r := s.metadataResidency; r != nil {
		r.mu.Lock()
		if behind {
			if current := r.logical[workspace]; current != nil {
				current.behind.Store(true)
			}
		}
		r.markUnpublishedLocked(workspace, unpublishedWrite{})
		r.mu.Unlock()
	}
}

// SetSaveCatchUpSink connects missed save and key-use installs to the
// server that owns the workspace refresh workers.
func (s *SQLiteStore) SetSaveCatchUpSink(sink func(string), followsPeers func() bool) {
	if r := s.metadataResidency; r != nil {
		if sink == nil {
			r.saveCatchUp.Store(nil)
		} else {
			r.saveCatchUp.Store(&saveCatchUpSink{sink, followsPeers})
		}
	}
}

func (s *SQLiteStore) markSaveUnpublished(workspace, keyWorkspaceID string, passive bool) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	r := s.metadataResidency
	if r == nil {
		return
	}
	sink := r.saveCatchUp.Load()
	keyOnly := keyWorkspaceID != ""
	if keyOnly && sink != nil && sink.followsPeers != nil && sink.followsPeers() {
		return
	}
	r.mu.Lock()
	source := r.logical[workspace]
	if keyOnly && (source == nil || source.Stamp().workspaceID != keyWorkspaceID) {
		r.mu.Unlock()
		return
	}
	r.markUnpublishedLocked(workspace, unpublishedWrite{keyOnly: keyOnly && !source.lacksOwnCommit(), passive: passive})
	r.mu.Unlock()
	if !passive && r.requireCoverage && sink != nil {
		sink.wake(workspace)
	}
}

// OnlyKeyUsePending checks the mark without waking the optional worker.
func (s *SQLiteStore) OnlyKeyUsePending(workspace string) bool {
	if s.metadataResidency == nil {
		return false
	}
	mark, ok := s.metadataResidency.unpublished.Load(workspace)
	return ok && mark.(*unpublishedWrite).keyOnly
}

// TrySaveCatchUp makes one incremental attempt. A journal gap requires
// normal repair even if key activity triggered the attempt.
func (s *SQLiteStore) TrySaveCatchUp(ctx context.Context, workspace string) bool {
	r := s.metadataResidency
	if r == nil || !r.requireCoverage || workspaceReadPinned(ctx) {
		return false
	}
	mark, marked := r.unpublished.Load(workspace)
	if !marked || mark.(*unpublishedWrite).passive {
		return true
	}
	ctx = context.WithValue(ctx, documentSaveCatchUpKey{}, workspace)
	err := s.tryRefreshKnownMetadataSourceNow(ctx, workspace)
	if err == nil || errors.Is(err, sql.ErrNoRows) || errors.Is(err, errColdPublishInexact) {
		// Confirm the workspace row itself and the installed source.
		err = s.checkResidentMutationCopy(ctx, workspace)
	}
	if errors.Is(err, ErrRecordJournalCoverage) && mark.(*unpublishedWrite).keyOnly {
		r.mu.Lock()
		r.unpublished.CompareAndSwap(workspace, mark, &unpublishedWrite{})
		r.mu.Unlock()
	}
	if ctx.Err() != nil || err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	r.unpublished.CompareAndDelete(workspace, mark)
	return true
}

// commitOrMark commits tx. When the database does not answer, the write may be
// stored: the error stays, and the next reader refreshes the copy.
func (s *SQLiteStore) commitOrMark(tx *sqlTx, workspace string) error {
	err := tx.Commit()
	// commitChecked already marked the owning store for every capture.
	if err != nil && tx.commitStarted && (tx.metadataCommitStamps[workspace] == nil || tx.database == nil || tx.database.store != s) {
		s.markUnpublished(workspace)
	}
	return err
}

// A checked commit can cover several workspaces, including writes without
// an install callback. Mark each affected serving copy on an unknown outcome
// or missed post-commit installation.
func (tx *sqlTx) markUnpublishedWorkspaces(s *SQLiteStore, revisions map[cacheRevisionKey]bool, passive bool) {
	for workspace, capture := range tx.metadataCommitStamps {
		if target := capture.saveCatchUp; target != nil {
			target.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, passive)
			if target.metadataResidency != s.metadataResidency {
				s.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, passive)
			}
			continue
		}
		s.markUnpublishedState(workspace, !passive)
	}
	for key := range revisions {
		if key.kind == cacheKindMetadata && tx.metadataCommitStamps[key.workspace] == nil {
			s.markUnpublishedState(key.workspace, !passive)
		}
	}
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
	return s.workspaceUnpublished(workspace, false)
}

// WorkspaceNeedsRefresh wakes the optional worker for key activity.
// Only other missed commits require the reader to join a refresh.
func (s *SQLiteStore) WorkspaceNeedsRefresh(workspace string) bool {
	return s.workspaceUnpublished(workspace, true)
}

func (s *SQLiteStore) workspaceUnpublished(workspace string, reader bool) bool {
	r := s.metadataResidency
	if r == nil {
		return false
	}
	if mark, ok := r.unpublished.Load(workspace); ok {
		return !reader || !r.deferKeyUse(workspace, mark.(*unpublishedWrite))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.lacksOwnCommit()
}

func (r *metadataResidency) deferKeyUse(workspace string, mark *unpublishedWrite) bool {
	if !mark.keyOnly {
		return false
	}
	r.mu.Lock()
	source := r.logical[workspace]
	optional := source != nil && !source.lacksOwnCommit()
	if optional && mark.passive {
		r.unpublished.CompareAndSwap(workspace, mark, &unpublishedWrite{keyOnly: true})
	}
	r.mu.Unlock()
	if optional && r.requireCoverage {
		if sink := r.saveCatchUp.Load(); sink != nil {
			sink.wake(workspace)
		}
	}
	return optional
}

// lacksOwnCommit reports that a commit of this server failed to replace an
// exact source and left it behind. A source with an unknown stamp can also be
// behind, but it contains the write that produced it and only may miss others:
// concurrent writes leave that state routinely, and peer sync resolves it.
func (s *metadataLogicalSource) lacksOwnCommit() bool {
	return s.behind.Load() && s.Stamp().revision >= 0
}

// RefreshUnpublishedWorkspace brings the installed copy of workspace up to SQL
// after a missed write. Key activity can wait for the worker. A missing
// workspace has no remaining copy to refresh.
func (s *SQLiteStore) RefreshUnpublishedWorkspace(ctx context.Context, workspace string) error {
	r := s.metadataResidency
	if r == nil {
		return nil
	}
	mark, marked := r.unpublished.Load(workspace)
	if marked && r.deferKeyUse(workspace, mark.(*unpublishedWrite)) {
		return nil
	}
	failed, hadFailure := r.journalRepairFailed.Load(workspace)
	for range 3 {
		err := s.checkResidentMutationCopy(ctx, workspace)
		gap := errors.Is(err, ErrRecordJournalCoverage)
		if gap && r.journalRepairPaused(workspace) {
			return err
		}
		// A server that predates the journal can write during a rolling
		// restart. The reload repairs that gap; nothing else would, because
		// every request is refused until this refresh succeeds.
		if gap || errors.Is(err, errMutationCopyStale) {
			err = s.ReloadWorkspace(ctx, workspace)
			if (marked || hadFailure) && errors.Is(err, sql.ErrNoRows) {
				// A reload reads other rows too. Confirm the workspace itself is gone.
				if _, probe := readMetadataStamp(ctx, s.db, workspace); !errors.Is(probe, sql.ErrNoRows) {
					return err
				}
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) && (gap || errors.Is(err, ErrRecordJournalCoverage)) {
				// A removal during the reload also retires its retry state.
				r.mu.Lock()
				if _, pending := r.unpublished.Load(workspace); pending || r.logical[workspace] != nil {
					r.journalRepairFailed.Store(workspace, time.Now())
				}
				r.mu.Unlock()
			}
			if err == nil && s.installedBehind(workspace) {
				// Another write displaced or refused the reloaded image.
				continue
			}
		}
		if hadFailure && (err == nil || errors.Is(err, sql.ErrNoRows)) {
			r.journalRepairFailed.CompareAndDelete(workspace, failed)
		}
		if marked && (err == nil || errors.Is(err, sql.ErrNoRows)) {
			// A write that failed to publish meanwhile left its own mark.
			r.unpublished.CompareAndDelete(workspace, mark)
		}
		return err
	}
	return errors.Join(ErrDatabaseWriteBusy, errMutationCopyStale)
}

// journalRepairPause follows a failed repair, so requests to a workspace that
// cannot be repaired do not run one repair each. Refused requests are told to
// retry after the same time.
const journalRepairPause = time.Second

func (r *metadataResidency) journalRepairPaused(workspace string) bool {
	failed, ok := r.journalRepairFailed.Load(workspace)
	if ok && time.Since(failed.(time.Time)) >= journalRepairPause {
		r.journalRepairFailed.CompareAndDelete(workspace, failed)
		return false
	}
	return ok
}

func (s *SQLiteStore) installedBehind(workspace string) bool {
	r := s.metadataResidency
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.behind.Load()
}
