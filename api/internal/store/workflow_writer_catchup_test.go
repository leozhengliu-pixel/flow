package store

import (
	"context"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestWorkflowWriterBehindPeerReloadsOffLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		race bool
	}{
		{"before", false},
		{"after-preflight", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, view, workspace := coldIncrementalFixture(t)
			wantLocks := 1
			if tc.race {
				wantLocks = 2
			} else {
				writerPeerChange(t, peer, workspace, 1)
			}
			var trace WorkspaceReloadTrace
			var coordinated bool
			var locks, scans, lockedScans, callbacks int
			before := residentReloadFulls.Load()
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if tc.race && locks == 1 {
					writerPeerChange(t, peer, workspace, 1)
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			})
			ctx := scaleResourceOutputContext(t)
			ctx = WithWorkspaceReloadTrace(ctx, &trace)
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					lockedScans++
					return
				}
				view.writeMu.Unlock()
			})
			err := view.MutateWorkflowRun(ctx, workspace, "ci-flow-0", "", "", nil, func(*domain.Bootstrap) error {
				callbacks++
				return ErrNoMutation
			})
			if err != nil {
				t.Fatal(err)
			}
			if callbacks != 1 || locks != wantLocks || scans != 1 || lockedScans != 0 || trace.DeltaAttempts != 1 ||
				trace.LockedReload != 0 || trace.FullAttempts != 0 || residentReloadFulls.Load() != before {
				t.Fatalf("callbacks=%d locks=%d scans=%d locked=%d full=%d trace=%+v", callbacks, locks, scans, lockedScans, residentReloadFulls.Load()-before, trace)
			}
			coldIncrementalAssertExact(t, peer, view, workspace, "writer after peer")
		})
	}
}
