package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func writeTestCommentAction(ctx context.Context, f *discussionWriteFixture, appending bool, during func()) error {
	id := f.issues[0].ID
	proposal := CommentActionProposal{IssueID: id, CommentID: id + "-root"}
	event := "comment.actions_started"
	var payload any
	if appending {
		priority := 1
		proposal.Proposed = []domain.CommentAction{{
			ID: id + "-action", IssueID: id, CommentID: proposal.CommentID, CommentVersion: 1,
			TargetUserID: f.actor.ID, Status: "pending", Action: "priority",
			Arguments: domain.CommentActionArguments{Priority: &priority}, CreatedAt: time.Now().UTC(),
		}}
		event = "comment.actions_updated"
		payload = map[string]any{"commentId": proposal.CommentID}
	}
	ctx = WithIssueAncestorInputs(WithIssueDiscussionMutation(ContextWithActor(ctx, f.actor), id, proposal.CommentID))
	ctx = ContextWithCommentActionProposal(ctx, proposal)
	return f.view.MutateWorkspace(ctx, f.ws, event, id, payload, func(data *domain.Bootstrap) error {
		for i, comment := range data.Comments[id] {
			if comment.ID != proposal.CommentID {
				continue
			}
			if (comment.ActionsGeneratedAt != nil) != appending || comment.Version != 1 || len(data.CommentActions) != 0 {
				return fmt.Errorf("unexpected comment action preimage for %s", event)
			}
			if during != nil {
				during()
			}
			if appending {
				data.CommentActions = append(data.CommentActions, proposal.Proposed...)
			} else {
				now := time.Now().UTC()
				data.Comments[id][i].ActionsGeneratedAt = &now
			}
			return nil
		}
		return fmt.Errorf("missing comment for %s", event)
	})
}

func TestCommentActionConcurrentIssueEdit(t *testing.T) {
	for _, phase := range []string{"claim", "append"} {
		t.Run(phase, func(t *testing.T) {
			f := newDiscussionWriteFixture(t)
			appending := phase == "append"
			if appending {
				if err := writeTestCommentAction(scaleResourceOutputContext(t), f, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 20*time.Second)
			defer cancel()
			ctx, trace := startMutationTrace(ctx)
			paused, resume := make(chan struct{}), make(chan struct{})
			var stopped time.Duration
			pause := sync.OnceFunc(func() {
				began := time.Now()
				close(paused)
				select {
				case <-resume:
				case <-ctx.Done():
				}
				stopped = time.Since(began)
			})
			// Let SQLite return its single writer before the edit. The commit
			// hook runs before numbering and installation. On row-locking
			// databases the callback still owns the first issue's row.
			during := pause
			if f.dialect == "sqlite" {
				f.view.PauseAfterCommitForTesting(t, func(*sql.Tx) (bool, error) { return true, nil }, pause)
				during = nil
			}
			done := make(chan error, 1)
			go func() { done <- writeTestCommentAction(ctx, f, appending, during) }()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("%s ended before the pause: %v", phase, err)
			case <-ctx.Done():
				close(resume)
				t.Fatalf("%s did not reach the pause: %v", phase, <-done)
			}

			locked := trace.holdsLock()
			const limit = 2 * time.Second
			start := time.Now()
			edit, stop := context.WithTimeout(ContextWithActor(scaleResourceOutputContext(t), f.actor), limit)
			title := "Edited independently"
			other := f.issues[1].ID
			got, err := f.view.UpdateIssueRecord(edit, f.ws, other, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}},
				func(_ *domain.Bootstrap, issue *domain.Issue) error {
					issue.Title = title
					return nil
				})
			elapsed := time.Since(start)
			stop()
			close(resume)
			actionErr := <-done
			t.Logf("%s lock held=%s, controlled pause=%s (included in mutate on row databases, persist on SQLite)", phase, trace.lockHeld, stopped)
			for _, stage := range trace.stages {
				if locked && (stage.name == "load" || stage.name == "mutate" || stage.name == "persist") {
					t.Logf("%s %s=%s (%.1f%% of hold)", phase, stage.name, stage.duration, 100*float64(stage.duration)/float64(trace.lockHeld))
				} else {
					t.Logf("%s %s=%s", phase, stage.name, stage.duration)
				}
			}
			if locked {
				t.Errorf("%s held the workspace write lock during the pause", phase)
			}
			if actionErr != nil {
				t.Errorf("%s failed: %v", phase, actionErr)
			}
			if err != nil || elapsed > limit || got.ID != other || got.Title != title {
				t.Errorf("other issue edit did not finish within %s during %s: elapsed=%s err=%v", limit, phase, elapsed, err)
			}
		})
	}
}
