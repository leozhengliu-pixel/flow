package store

import (
	"context"
	"fmt"
	"reflect"

	"flow/api/internal/domain"
)

// CommentActionProposal declares the two discussion writes of comment action
// generation on one issue comment: the claim (comment.actions_started, no
// Proposed) and the proposal append (comment.actions_updated) of exactly the
// inert proposals the callback may add, in order.
type CommentActionProposal struct {
	IssueID, CommentID string
	Proposed           []domain.CommentAction
}

type commentActionProposalKey struct{}

// ContextWithCommentActionProposal routes the bounded claim and append, both
// on WithIssueDiscussionMutation(issue, comment), to their closed writer.
func ContextWithCommentActionProposal(ctx context.Context, proposal CommentActionProposal) context.Context {
	return context.WithValue(ctx, commentActionProposalKey{}, proposal)
}

func commentActionProposalFromContext(ctx context.Context) (CommentActionProposal, bool) {
	proposal, ok := ctx.Value(commentActionProposalKey{}).(CommentActionProposal)
	return proposal, ok && proposal.IssueID != "" && proposal.CommentID != ""
}

func commentActionProposalEvent(ctx context.Context, event string) bool {
	proposal, ok := commentActionProposalFromContext(ctx)
	return ok && (event == "comment.actions_started" && len(proposal.Proposed) == 0 || event == "comment.actions_updated" && len(proposal.Proposed) != 0)
}

// validateCommentActionProposal accepts the claim's single ActionsGeneratedAt
// stamp, or the append of declared proposals after every selected action.
func validateCommentActionProposal(before, after domain.Bootstrap, proposal CommentActionProposal, appending bool) error {
	refuse := func(what string) error {
		return fmt.Errorf("%w: comment action callback changed %s", ErrBoundedMetadataCoverage, what)
	}
	if !reflect.DeepEqual(before.Issues, after.Issues) || !reflect.DeepEqual(before.Activities, after.Activities) ||
		!reflect.DeepEqual(before.Notifications, after.Notifications) || !reflect.DeepEqual(before.NotificationDeliveries, after.NotificationDeliveries) {
		return refuse("issue content")
	}
	if appending {
		if !reflect.DeepEqual(before.Comments, after.Comments) {
			return refuse("comments")
		}
	} else {
		if len(before.Comments) != len(after.Comments) {
			return refuse("comments")
		}
		for key, comments := range before.Comments {
			next, found := after.Comments[key]
			if !found || len(next) != len(comments) {
				return refuse("comments")
			}
			for index, comment := range comments {
				if reflect.DeepEqual(comment, next[index]) {
					continue
				}
				stamped := comment
				stamped.ActionsGeneratedAt = next[index].ActionsGeneratedAt
				if key != proposal.IssueID || comment.ID != proposal.CommentID || comment.ActionsGeneratedAt != nil ||
					next[index].ActionsGeneratedAt == nil || !reflect.DeepEqual(stamped, next[index]) {
					return refuse("a comment")
				}
			}
		}
	}
	left, right := collectionMetadata(before), collectionMetadata(after)
	leftActions, rightActions := left.CommentActions, right.CommentActions
	left.CommentActions, right.CommentActions = nil, nil
	if len(changedMetadataFields(left, right)) != 0 || !reflect.DeepEqual(before.Viewer, after.Viewer) ||
		before.ViewerRole != after.ViewerRole || !reflect.DeepEqual(before.ViewerTeamIDs, after.ViewerTeamIDs) {
		return refuse("metadata")
	}
	if !appending {
		if !reflect.DeepEqual(leftActions, rightActions) {
			return refuse("comment actions")
		}
		return nil
	}
	if len(rightActions) < len(leftActions) {
		return refuse("existing comment actions")
	}
	for index, action := range leftActions {
		if !reflect.DeepEqual(action, rightActions[index]) {
			return refuse("existing comment actions")
		}
	}
	next := 0
	for _, action := range rightActions[len(leftActions):] {
		for next < len(proposal.Proposed) && !reflect.DeepEqual(proposal.Proposed[next], action) {
			next++
		}
		if next == len(proposal.Proposed) {
			return refuse("an undeclared comment action")
		}
		next++
	}
	return nil
}
