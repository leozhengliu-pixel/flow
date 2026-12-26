package store

import (
	"context"
	"database/sql"
	"sync/atomic"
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

// PauseAfterCommitForTesting runs pause once after a transaction selected by
// match has committed and returned its connection and SQLite writer turn.
func (s *SQLiteStore) PauseAfterCommitForTesting(t testing.TB, match func(*sql.Tx) (bool, error), pause func()) {
	if !testing.Testing() {
		panic("commit fixture used outside a test")
	}
	var selected atomic.Pointer[sqlTx]
	hooks := &commitHooks{
		commitSQL: func(tx *sqlTx) error {
			if tx.writtenBytes != 0 && selected.Load() == nil {
				found, err := match(tx.Tx)
				if err != nil {
					_ = tx.Tx.Rollback()
					return err
				}
				if found {
					selected.CompareAndSwap(nil, tx)
				}
			}
			return tx.Tx.Commit()
		},
		afterCommit: func(tx *sqlTx) {
			if selected.Load() == tx {
				pause()
			}
		},
	}
	old := s.db.commitHooks.Swap(hooks)
	t.Cleanup(func() { s.db.commitHooks.Store(old) })
}

type unscopedCommentKey struct{}

// WithUnscopedCommentForTesting keeps the original dispatch for the comment
// tool differential, including full hydration for changes to update comments.
func WithUnscopedCommentForTesting(ctx context.Context) context.Context {
	return context.WithValue(ctx, unscopedCommentKey{}, true)
}

func UnscopedCommentForTesting(ctx context.Context) bool {
	return testing.Testing() && ctx.Value(unscopedCommentKey{}) == true
}
