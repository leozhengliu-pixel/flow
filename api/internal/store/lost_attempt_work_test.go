package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A write that lost a conflict runs its callback again. The first attempt's
// memory must be back in the budget by then, not kept beside the second one.
func TestLostAttemptReturnsWork(t *testing.T) {
	check := func(t *testing.T, view *SQLiteStore, write func(func() error) error) {
		t.Helper()
		before := view.MetadataWorkUsedForTesting()
		var held []int
		if err := write(func() error {
			held = append(held, view.MetadataWorkUsedForTesting()-before)
			if len(held) == 1 {
				return ErrConcurrentWrite
			}
			return ErrNoMutation
		}); err != nil {
			t.Fatal(err)
		}
		// Every attempt reserves at least 128 KiB before its callback.
		if len(held) != 2 || held[0] < 128<<10 || held[1] >= held[0]+64<<10 {
			t.Fatalf("work held at each callback: %v", held)
		}
	}
	t.Run("scoped", func(t *testing.T) {
		_, view, workspace := coldIncrementalFixture(t)
		check(t, view, func(attempt func() error) error {
			return view.mutateBoundedScopedImage(lostAttemptCycleContext(t), workspace, "cycle.updated", nil, cycleScheduleImageProfile{}, func(*domain.Bootstrap) (string, error) {
				return "", attempt()
			})
		})
	})
	t.Run("discussion", func(t *testing.T) {
		f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
		view := scaleIssuePersistenceView(t, f, true, false)
		ctx := ContextWithActor(withMutationAggregateID(scaleResourceOutputContext(t), issue.ID), f.data.Viewer)
		check(t, view, func(attempt func() error) error {
			return view.mutateBoundedLegacyDiscussion(ctx, f.data.Workspace.URLKey, "comment.updated", nil, func(*domain.Bootstrap) (string, error) {
				return issue.ID, attempt()
			})
		})
	})
}

func lostAttemptCycleContext(t *testing.T) context.Context {
	t.Helper()
	ctx := ContextWithCycleScheduleMaintenance(scaleResourceOutputContext(t), time.Now().UTC())
	return WithMutationScope(ctx, MutationScope{Resolve: func(domain.Bootstrap) MutationScope { return MutationScope{} }})
}

// The budget has room for one attempt, but not for a second one beside it.
// A refused write that waits for room must not be what fills the budget.
func TestLostAttemptLeavesRoomForRetry(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	defer SetMetadataWorkRetryWaitForTesting(2 * time.Second)()
	budget := view.metadataResidency.work
	var releases []func() // other work, in pieces smaller than one attempt
	var piece, callbacks int
	var pending sync.WaitGroup
	observe := func(_ context.Context, bytes int, refused bool) {
		if !refused || callbacks != 1 {
			return
		}
		// Other work ends: return just what this attempt was missing.
		missing := bytes - (budget.limit - budget.used)
		count := max(0, min(len(releases), (missing+piece-1)/piece))
		ended := releases[:count]
		releases = releases[count:]
		pending.Go(func() {
			for _, release := range ended {
				release()
			}
		})
	}
	budget.mu.Lock()
	budget.limit = 96 << 20 // too small to keep a reserve for writes
	budget.observeAdmission = &observe
	budget.mu.Unlock()
	before := view.MetadataWorkUsedForTesting()
	err := view.mutateBoundedScopedImage(lostAttemptCycleContext(t), workspace, "cycle.updated", nil, cycleScheduleImageProfile{}, func(*domain.Bootstrap) (string, error) {
		if callbacks++; callbacks > 1 {
			return "", ErrNoMutation
		}
		used := view.MetadataWorkUsedForTesting()
		if piece = (used - before) / 4; piece < 32<<10 {
			t.Errorf("attempt holds %d bytes at its callback", used-before)
			return "", ErrIssueQuery
		}
		for room := view.MetadataWorkLimitForTesting() - used; room > 0; room -= piece {
			release, err := view.HoldMetadataWorkForTesting(min(piece, room))
			if err != nil {
				t.Error(err)
				break
			}
			releases = append(releases, release)
		}
		return "", nil
	})
	pending.Wait()
	budget.mu.Lock()
	budget.observeAdmission = nil
	budget.mu.Unlock()
	for _, release := range releases {
		release()
	}
	if err != nil || callbacks != 2 {
		t.Fatalf("the retry waited for room its own lost attempt held: callbacks=%d err=%v", callbacks, err)
	}
}
