package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// A size rejection for the first parent is the only reason to take the
// separate spool path. A decode or work admission error must stop the pass.
var errProjectSplitLargeParent = fmt.Errorf("project requires streaming: %w", ErrMetadataWorkBudget)

type projectSplitPass struct {
	batches, completed, written int
	exhausted                   bool
}

// Run only after the deployment has established dual writes. The caller
// schedules another bounded pass as needed. A partial parent consumes a
// batch too. Only the durable checkpoint and child rows govern resumption.
// Exhausting the scan does not grant permission to change the read phase.
func (s *SQLiteStore) runProjectSplitPass(ctx context.Context, workspace, workspaceID string, maxBatches int, pause time.Duration) (projectSplitPass, error) {
	var result projectSplitPass
	if maxBatches < 1 || pause <= 0 {
		return result, ErrMetadataRecordQuery
	}
	for result.batches < maxBatches {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if result.batches > 0 {
			if err := sleepContext(ctx, pause); err != nil {
				return result, err
			}
		}
		batch, err := s.backfillProjectSplit(ctx, workspace, workspaceID, projectSplitBatchParents)
		if errors.Is(err, errProjectSplitLargeParent) {
			batch, err = s.backfillLargeProjectSplit(ctx, workspace, workspaceID)
		}
		if err != nil {
			return result, err
		}
		result.batches++
		result.completed += batch.completed
		result.written += batch.written
		if batch.exhausted {
			result.exhausted = true
			break
		}
		if batch.completed == 0 && batch.written == 0 {
			return result, errProjectSplitMismatch
		}
	}
	return result, nil
}
