package store

import "context"

// A predecessor can leave the directory current. Only try a live statement
// when matching the installed boundary would make the transaction a no-op.
// Never advance the source, a policy cursor, or the journal on this path.
func (s *SQLiteStore) queuedProjectBoundary(ctx context.Context, b *coldPublishBase, stamp copyStamp, head int64) *coldPublishState {
	if !s.RecordJournalReady() || !s.db.projectSplitReads.Load() || s.db.critical == nil ||
		!ordinaryWriterProbe(ctx) || ctx.Value(refreshWithoutWaitKey{}) != nil ||
		ctx.Value(archiveCheckpointKey{}) != nil || ctx.Value(documentCheckpointKey{}) != nil ||
		ctx.Value(authorizationSnapshotKey{}) != nil || ctx.Value(metadataRecordScopeKey{}) != nil {
		return nil
	}
	state := b.state
	if !b.exactProjectBase() || state.projectPhase != projectSplitComplete ||
		state.stamp != stamp || b.source.committedStamp() != stamp || !validProjectSplitWorkspace(stamp.workspaceID) ||
		!state.settledProjectJournal(state.journal.head) {
		return nil
	}
	k := b.source.projectBoundary.Load()
	if k == nil || k.workspace != b.workspace || k.stamp != stamp || k.generation != state.generation ||
		k.projectPhase != state.projectPhase || !k.settledProjectJournal(head) || k.journal.head != head ||
		head < state.journal.head || k.journal.epoch < state.journal.epoch {
		return nil
	}
	// Only peers normally start from the separately verified policy cursor.
	// Writers and editors must still scan any intervening journal entries.
	if !b.peerPolicy && (head != state.journal.head || k.journal.epoch != state.journal.epoch) {
		return nil
	}
	return k
}

func (s *SQLiteStore) queuedProjectStillInstalled(b *coldPublishBase, k *coldPublishState) bool {
	r := s.metadataResidency
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logical[b.workspace] == b.source && r.stamps[b.workspace] == k.stamp &&
		r.applied[b.workspace] == k.journal.head && b.source.projectBoundary.Load() == k && b.exactProjectBase()
}

func (d *sqlDatabase) probeQueuedBoundary(ctx context.Context, boundary *coldPublishState) error {
	ctx, finish := d.queuedProbeContext(ctx)
	defer finish()
	return boundary.checkProjectBoundary(ctx, d, boundary.journal.head)
}

// Keep the read-only transaction's server-side deadline and cancellation
// protection for the single MySQL SELECT. Scope the prefix to this read.
func (d *sqlDatabase) queuedProbeContext(ctx context.Context) (context.Context, func()) {
	ctx = d.withCriticalReads(ctx)
	if d.dialect != "mysql" {
		return ctx, func() {}
	}
	read := &sqlTx{database: d, dialect: d.dialect, ctx: ctx}
	read.watchMySQLRead(metadataReadOptions(d.dialect))
	prefix := read.mysqlReadSQL(ctx, "SELECT ")
	return context.WithValue(ctx, authorizationStatementPrefixKey{}, prefix), read.endMySQLRead
}
