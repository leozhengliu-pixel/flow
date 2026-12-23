package store

import (
	"sync/atomic"
	"testing"
)

// FailJournalRepairForTesting makes every record journal repair end with
// cause instead of its COMMIT, and counts them, until restore runs.
func (s *SQLiteStore) FailJournalRepairForTesting(cause error) (repairs *atomic.Int64, restore func()) {
	repairs = new(atomic.Int64)
	if !testing.Testing() {
		return repairs, func() {}
	}
	prior := s.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.journalRepair {
			repairs.Add(1)
			tx.writeErr = cause
		}
	}})
	return repairs, func() { s.db.commitHooks.Store(prior) }
}
