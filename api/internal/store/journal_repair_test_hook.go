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

// LoseSaveCommitAnswerForTesting returns cause after a real document commit
// and its inner deadline, before publication.
func (s *SQLiteStore) LoseSaveCommitAnswerForTesting(workspace string, cause error) func() {
	if !testing.Testing() {
		return func() {}
	}
	prior := s.db.commitHooks.Swap(&commitHooks{commitAnswer: func(tx *sqlTx) error {
		capture := tx.metadataCommitStamps[workspace]
		if _, timed := tx.context().Deadline(); timed && capture != nil && capture.recordFenced {
			<-tx.context().Done()
			return cause
		}
		return nil
	}})
	return func() { s.db.commitHooks.Store(prior) }
}

// SetObservedCommitAnswerForTesting exposes the commit reply hook for
// request tests that mark their writes with WithSQLStatementObserver.
func (s *SQLiteStore) SetObservedCommitAnswerForTesting(answer func() error) func() {
	if !testing.Testing() {
		return func() {}
	}
	prior := s.db.commitHooks.Swap(&commitHooks{commitAnswer: func(tx *sqlTx) error {
		if !tx.readOnly && tx.context().Value(sqlStatementObserverKey{}) != nil {
			return answer()
		}
		return nil
	}})
	return func() { s.db.commitHooks.Store(prior) }
}
