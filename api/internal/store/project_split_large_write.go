package store

import "context"

// Rebase, merge and the child diff all need the logical preimage. The
// physical parent omits the very fields a concurrent editor may have
// changed. Like the version precondition in Kubernetes GuaranteedUpdate,
// a stale snapshot must fail before merging, even for same-length edits.
//
// The caller already holds the shared phase lock and the parent's write
// lock. Every child replacement must advance the parent version in the
// same transaction. Matching the locking and consistent reads therefore
// admits one complete parent and its children. Keep the next serial only
// with the existing transaction, frame and statement-count proof. A
// rollback, intervening statement or rebuilt frame requires a fresh read.
// For a missing row the only proof is a successful plain INSERT.
func (p *legacyMetadataWritePlan) expandLargeProject(ctx context.Context, id string, out *RecordSpool, serial *uint64) error {
	if p.workspaceID != p.tx.projectSplit.id {
		return ErrConcurrentWrite
	}
	return largeRowPhase(ctx, p.store, func(owner *ResourceRead) error {
		if err := p.tx.checkCompactParentRead(ctx, owner, p.workspace, id); err != nil {
			return err
		}
		return owner.transcodeProjectSplitWithSerial(ctx, p.tx, p.workspace, id, p.tx.projectSplit.phase, false, out, serial, nil)
	})
}

// These exact fields also feed the post-write hooks. The split marker is
// built from their final NUL-stripped values, while ordinary spans point
// directly into the admitted spool.
var largeProjectSplitMembers = []string{"id", "comments", "descriptionRevisions", "milestones", "descriptionOmitted",
	"issueCountHistory", "scopeHistory", "completedScopeHistory", "inProgressScopeHistory", "progressHistory", "_flowProgressCompact"}

func (tx *sqlTx) compactLargeProject(ctx context.Context, owner *ResourceRead, id string, serial uint64, data legacySessionJSONPart) ([]byte, error) {
	if err := owner.reserve(ctx, 256<<10); err != nil {
		return nil, err
	}
	index, err := projectSplitCompactHeader(ctx, data, id, projectSplitCompact)
	if err != nil {
		return nil, err
	}
	if index.compact {
		return nil, errProjectSplitMismatch
	}
	children, err := largeRowMembers(ctx, owner, index.fields, largeProjectSplitMembers)
	if err != nil {
		return nil, err
	}
	return tx.encodeCompactReplacement(ctx, owner, id, serial, index, children)
}
