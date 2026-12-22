package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer write between preflight and coordination must abort the first
// attempt before the callback. Reload from SQL to check the actual event
// and row, not just the source that the writer installed.
func TestLoopStampWriterCommitsOnceAfterCatchUp(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	const target = "ci-loop-0"
	var locks, callbacks int
	view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		if locks == 1 {
			writerPeerChange(t, peer, workspace, 731)
		}
		return apply()
	})
	count := func() int {
		t.Helper()
		var n int
		err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='loop.scheduled'", peer.data.Workspace.ID, target).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	next := time.Date(2027, 1, 7, 12, 34, 56, 0, time.UTC)
	err := view.MutateLoopNextRun(t.Context(), workspace, target, func(data *domain.Bootstrap) error {
		callbacks++
		if len(data.Loops) != 1 || data.Loops[0].ID != target {
			t.Fatal("missing selected loop")
		}
		data.Loops[0].NextRunAt = &next
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := count() - before; n != 1 || callbacks != 1 || locks != 2 {
		t.Fatalf("events=%d callbacks=%d locks=%d", n, callbacks, locks)
	}
	got := coldIncrementalAssertExact(t, peer, view, workspace, "scheduled after peer")
	if len(got.APIKeys) == 0 || got.APIKeys[0].Name != "Peer 731" {
		t.Fatal("lost peer change")
	}
	for _, loop := range got.Loops {
		if loop.ID == target {
			if loop.NextRunAt == nil || !loop.NextRunAt.Equal(next) {
				t.Fatal("lost schedule change")
			}
			return
		}
	}
	t.Fatal("scheduled loop missing")
}
