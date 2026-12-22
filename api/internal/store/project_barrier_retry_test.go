package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

// A retry after another writer wins must not take credit for the peer's event.
func TestProjectBarrierSummaryRetry(t *testing.T) {
	for _, noop := range []bool{true, false} {
		name := "committed"
		if noop {
			name = "already-applied"
		}
		t.Run(name, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, ws)
			actor := f.data.Viewer
			ctx, plan := WithPostCommitPlan(WithScopedSelectionWrite(ContextWithActor(t.Context(), actor)), "project.updated")
			plan.RequestProjectBarrier(summaryProjectID, actor.ID)
			const summary = "my edit"
			var events []domain.RealtimeEvent
			view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
			calls := 0
			err := editSummary(ctx, view, ws, summary, func(*domain.Bootstrap) error {
				plan.Reset()
				calls++
				if calls != 1 {
					return nil
				}
				other := "peer edit"
				if noop {
					other = summary
				}
				return editSummary(summaryEditContext(t.Context(), actor), peer, ws, other, nil)
			})
			if err != nil || calls != 2 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			proof, err := view.ProjectJournalBarrier(ctx, ws, plan)
			if noop {
				if len(events) != 0 || !errors.Is(err, ErrRecordJournalUnavailable) || proof.Head != "" {
					t.Fatalf("no-op replayed another writer's receipt: events=%d err=%v", len(events), err)
				}
				return
			}
			if len(events) != 1 || err != nil || proof.Head == "" || plan.projectBarrier.eventID != events[0].ID {
				t.Fatalf("wrong receipt after retry: events=%d err=%v", len(events), err)
			}
		})
	}
}
