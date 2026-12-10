package store

import (
	"context"
	"testing"
)

// A build that panics must not leave its waiters blocked or its entry shared.
func TestProjectUpdateSourceSharePanickingBuildReleasesWaiters(t *testing.T) {
	shares := &projectUpdateSourceShares{entries: map[projectUpdateSourceKey]*projectUpdateSourceShare{}}
	key := projectUpdateSourceKey{workspace: "panic-workspace", ref: "project"}
	share := &projectUpdateSourceShare{done: make(chan struct{}), users: 2}
	shares.entries[key] = share
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("a read without a store did not panic")
			}
		}()
		// A ResourceRead without a store panics inside readDirectorySource.
		_ = (&ResourceRead{}).buildSharedProjectUpdateSource(context.Background(), nil, key.workspace, nil, shares, key, share)
	}()
	select {
	case <-share.done:
	default:
		t.Fatal("waiters are still blocked after the build panicked")
	}
	if share.err == nil || share.source != nil {
		t.Fatalf("panicked build published source %v, error %v", share.source, share.err)
	}
	if _, kept := shares.entries[key]; kept || share.users != 1 {
		t.Fatalf("panicked build kept its entry (%v) or its user (%d users)", kept, share.users)
	}
}
