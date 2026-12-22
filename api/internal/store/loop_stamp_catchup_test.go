package store

import (
	"context"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLoopStampWriterBehindPeerReloadsOffLock(t *testing.T) {
	for _, tc := range []struct {
		name       string
		race, next bool
	}{
		{"start-before", false, false},
		{"start-after-preflight", true, false},
		{"schedule-before", false, true},
		{"schedule-after-preflight", true, true},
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
			callback := func(data *domain.Bootstrap) error {
				callbacks++
				if len(data.Loops) != 1 || data.Loops[0].ID != "ci-loop-0" {
					t.Fatal("did not load the selected loop")
				}
				return ErrNoMutation
			}
			var err error
			if tc.next {
				err = view.MutateLoopNextRun(ctx, workspace, "ci-loop-0", callback)
			} else {
				err = view.MutateLoopRunStart(ctx, workspace, "ci-loop-0", nil, callback)
			}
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
