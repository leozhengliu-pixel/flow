package store

import (
	"database/sql"
	"testing"
)

// SetWriteCommitForTesting lets handler tests control the database reply
// and withhold the final stamp from the real installation step.
func (s *SQLiteStore) SetWriteCommitForTesting(t testing.TB, metadataOnly bool, before func() error, commit func(*sql.Tx) error, failInstall bool) {
	if !testing.Testing() {
		panic("commit fixture used outside a test")
	}
	match := func(tx *sqlTx) bool {
		return tx.writtenBytes != 0 && (!metadataOnly || len(tx.metadataCommitStamps) != 0)
	}
	hooks := &commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if before != nil && match(tx) {
				tx.writeErr = before()
			}
		},
		commitSQL: func(tx *sqlTx) error {
			if commit != nil && match(tx) {
				return commit(tx.Tx)
			}
			return tx.Tx.Commit()
		},
		afterCommit: func(tx *sqlTx) {
			if failInstall && match(tx) {
				tx.metadataCommitStamps = nil
			}
		},
	}
	old := s.db.commitHooks.Swap(hooks)
	t.Cleanup(func() { s.db.commitHooks.Store(old) })
}
