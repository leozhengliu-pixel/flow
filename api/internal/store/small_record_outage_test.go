package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
)

// Only a failure before COMMIT is sent is known to have stored nothing.
func TestSmallRecordOutageBeforeCommit(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	for _, item := range []struct {
		name        string
		commit      bool
		err         error
		unavailable bool
	}{
		{"deadline", false, context.DeadlineExceeded, true},
		{"lost connection", false, driver.ErrBadConn, true},
		{"client left", false, context.Canceled, false},
		{"refused", false, ErrAuthForbidden, false},
		{"deadline after COMMIT", true, context.DeadlineExceeded, false},
		{"lost connection after COMMIT", true, driver.ErrBadConn, false},
	} {
		t.Run(item.name, func(t *testing.T) {
			runs := 0
			err := view.smallRecordWrite(t.Context(), workspace, false, func(_ context.Context, a *smallRecordAttempt) error {
				runs++
				if item.commit {
					if err := a.tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				return item.err
			})
			if runs != 1 || !errors.Is(err, item.err) || errors.Is(err, ErrDatabaseUnavailable) != item.unavailable {
				t.Fatalf("runs=%d: %v", runs, err)
			}
			// Only a write that may be stored makes this server read SQL again.
			if view.WorkspaceUnpublished(workspace) != item.commit {
				t.Fatalf("unpublished=%v", !item.commit)
			}
			if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil || view.WorkspaceUnpublished(workspace) {
				t.Fatal("the workspace stayed unpublished", err)
			}
		})
	}
}
