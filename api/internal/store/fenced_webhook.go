package store

import "context"

// A partial installation can be missing a peer's receiver changes. Keep
// the warm predicate for an exact source, otherwise recover only the fields
// it examines. This projection stays private to the current attempt.
func (a *smallRecordAttempt) fencedWebhookNeeded(ctx context.Context) (bool, error) {
	return a.receiverDecision(ctx, false)
}

// The callback can outlive its input revision. After journal flush, verify
// the decision against the transaction that will persist the event. A peer
// that changed other records must not cause the business callback to rerun.
// Chat integrations have their own storage and cannot use the metadata stamp.
func (a *smallRecordAttempt) checkRecipients(ctx context.Context, prepared bool) error {
	stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
	if err != nil {
		return err
	}
	if stamp.workspaceID != a.base.workspaceID {
		return ErrResourceAccessChanged
	}
	capture := a.tx.captureMetadataCommitStamp(a.workspace)
	var current bool
	if stamp.revision != a.base.revision+capture.ownAdvance {
		current, err = a.receiverDecision(ctx, true)
		if err != nil {
			return err
		}
		after, err := readMetadataStamp(ctx, a.tx, a.workspace)
		if err != nil {
			return err
		}
		if after != stamp {
			return ErrConcurrentWrite
		}
	} else if a.metadataRecipients {
		current = true
	} else {
		current, err = a.chatRecipients(ctx)
		if err != nil {
			return err
		}
	}
	if current != prepared {
		return ErrConcurrentWrite
	}
	return nil
}

func (a *smallRecordAttempt) receiverDecision(ctx context.Context, refresh bool) (bool, error) {
	source := a.source
	if refresh || source.Stamp() != a.base || source.behind.Load() {
		parser, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return false, err
		}
		defer release()
		// The writer checks journal coverage both before preparation and
		// under the target lock. Avoid a workspace-wide catalog audit.
		parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		read := &ResourceRead{store: a.store}
		defer read.Close()
		read.source, err = a.readReceiverSource(parser, "webhooks", "loops", "integrationConnections")
		if err != nil {
			return false, err
		}
		if read.source.Stamp().workspaceID != a.base.workspaceID {
			return false, ErrResourceAccessChanged
		}
		source = read.source
	} else {
		if err := a.owner.reserve(ctx, 128<<10); err != nil {
			return false, err
		}
	}
	needed, err := logicalWebhookRecipients(ctx, source)
	a.metadataRecipients = needed
	if err != nil || needed {
		return needed, err
	}
	return a.chatRecipients(ctx)
}

func (a *smallRecordAttempt) chatRecipients(ctx context.Context) (bool, error) {
	// Chat changes need not advance the workspace metadata revision. Bypass
	// the replica's cached flag even for an exact source, using the connection
	// already occupied by this write rather than taking a second pool slot.
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	return a.store.chatSnapshotsNeeded(snapshot, a.workspace)
}
