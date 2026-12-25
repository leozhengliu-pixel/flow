package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestPinnedSnapshotStampLifetime(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	for _, finish := range []string{"End", "Close"} {
		t.Run(finish, func(t *testing.T) {
			snap, err := view.BeginIssueReadSnapshot(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			ctx, tx := snap.Context(), snap.tx
			defer func() {
				if snap.ctx != nil {
					snap.Close()
				}
			}()
			binding, epoch, err := view.directorySnapshot(ctx, ws, "member")
			if err != nil || binding.reader != tx || epoch == "" {
				t.Fatalf("open directory snapshot: %v", err)
			}
			other := &issueSnapshotState{tx: &sqlTx{}}
			other.open.Store(true)
			mixed := context.WithValue(ctx, issueSnapshotStateKey{binding}, other)
			for _, reader := range []*sqlTx{nil, tx} {
				if stamp, got, ok := view.pinnedSnapshotStamp(ctx, reader, ws); !ok || stamp != binding.stamp || got != epoch {
					t.Fatal("open snapshot did not supply its stamp and epoch")
				}
				if _, _, ok := view.pinnedSnapshotStamp(mixed, reader, ws); ok {
					t.Error("accepted state from another transaction")
				}
			}
			if _, _, ok := view.pinnedSnapshotStamp(ctx, other.tx, ws); ok {
				t.Error("accepted another reader")
			}
			if finish == "End" {
				if _, err := snap.End(); err != nil {
					t.Fatal(err)
				}
			} else {
				snap.Close()
			}
			for _, reader := range []*sqlTx{nil, tx} {
				if _, _, ok := view.pinnedSnapshotStamp(ctx, reader, ws); ok {
					t.Error("accepted a stamp after snapshot completion")
				}
			}
			if _, _, err := view.directorySnapshot(ctx, ws, "member"); !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("ordinary directory read after %s: got %v, want sql.ErrTxDone", finish, err)
			}
		})
	}
}
