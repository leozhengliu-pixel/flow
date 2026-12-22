package store

import "context"

// retainRacedProjectPrefix runs before LockInstall, after a local publisher
// has displaced the original installation. Only the private derivation base
// can still advance. The visible policy and applied head belong to the winner.
func (s *SQLiteStore) retainRacedProjectPrefix(ctx context.Context, key coldLabelCacheKey, known coldPublishKnown, p *preparedColdPublication) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := key.residency
	prefix := coldPublishBase{workspace: key.workspace, source: p.source, state: p.state}
	if !r.requireCoverage || !prefix.exactProjectBase() || p.state.journal.head != p.head {
		return errResidentReloadRace
	}
	// A partial local patch can carry a newer commit without covering it.
	// Treat that receipt only as a reason to check SQL, never as authority.
	captured := p.state.stamp
	r.mu.Lock()
	local := r.logical[key.workspace]
	ahead := local != nil && metadataStampPrecedes(captured, local.committedStamp())
	r.mu.Unlock()
	if !ahead {
		return errResidentReloadRace
	}
	// A concurrent eviction or another known publication makes even the
	// probe unnecessary. The swap below repeats this comparison atomically.
	coldPublishKnownMu.Lock()
	unchanged := coldPublishKnownStates[key] == known
	coldPublishKnownMu.Unlock()
	if !unchanged {
		return errResidentReloadRace
	}
	stamp, head, generation, err := s.readResidentPublicationStamp(ctx, key.workspace, captured.workspaceID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// On a failed probe preserve the original race outcome. A later attempt
	// must still prove the interval from p.head, including child changes.
	if err == nil && generation != "" && generation == p.state.generation && head >= p.head && metadataStampPrecedes(captured, stamp) {
		advanceColdBuildBase(key, known, p)
	}
	return errResidentReloadRace
}
