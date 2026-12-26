package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestStandaloneComment(t *testing.T) {
	checkStandaloneWrite(t, 1, 7, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		now := time.Now().UTC()
		actor := f.data.Viewer
		issue := domain.Issue{ID: idgen.New("issue_"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1", Team: f.data.Teams[0], Creator: actor, CreatedAt: now, UpdatedAt: now, SubscriberIDs: []string{actor.ID}}
		if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
			t.Fatal(err)
		}
		view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
		d := &discussionWriteFixture{scaleFixture: f.scaleFixture, view: view, ws: f.ws, actor: actor, session: f.token}
		input := domain.CommentCreateInput{Body: "Comment"}
		return func(ctx context.Context) error {
			ctx = d.native(t, ctx, issue.ID, input, func(*domain.Bootstrap) {})
			id := idgen.New("comment_")
			return view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, input, map[string]string{"body": input.Body, "commentId": id}, func(data *domain.Bootstrap) error {
				data.Comments[issue.ID] = []domain.Comment{{ID: id, Version: 1, Body: input.Body, User: actor, CreatedAt: now}}
				d.activity(data, data.Issues[0], "comment.created", id, now)
				return nil
			})
		}
	})
}
