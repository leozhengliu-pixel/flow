package main

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestReviewToolMembers(t *testing.T) {
	f := newCommentToolFixture(t)
	for _, caller := range []string{"guest", "author", "admin", "app", "for guest", "for author", "for admin"} {
		person, delegated := strings.CutPrefix(caller, "for ")
		user := f.people[caller]
		if caller == "app" || delegated {
			user = f.app
		}
		id, event := idgen.New("review_"), idgen.New("event_")
		f.change(t, func(data *domain.Bootstrap) {
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: id, Title: "Review", Status: "open", IssueIDs: []string{f.issue}, Events: []domain.ReviewEvent{{ID: event, Type: "comment", Actor: user}, {ID: event + "reply", ParentID: event, Type: "comment", Actor: f.people["colleague"]}}})
		})
		call := func(tool string, args map[string]any, allowed bool) {
			t.Helper()
			var refusal string
			if delegated {
				if err := f.toolFor(t, person, tool, args); err != nil {
					refusal = err.Error()
				}
			} else {
				_, refusal = f.tool(t, caller, tool, args)
			}
			if (refusal == "") != allowed {
				t.Errorf("%s %s: want allowed=%v, refusal %q", caller, tool, allowed, refusal)
			}
		}
		member := caller != "guest" && caller != "for guest"
		call("submit_diff_review", map[string]any{"urlOrId": id, "decision": "commented", "body": "Note"}, true)
		call("submit_diff_review", map[string]any{"urlOrId": id, "decision": "approved"}, member)
		call("resolve_diff_thread", map[string]any{"threadId": event}, member)
		call("delete_diff_comment", map[string]any{"commentId": event + "reply"}, false)
		call("delete_diff_comment", map[string]any{"commentId": event}, member)
		call("merge_diff", map[string]any{"urlOrId": id}, member)
	}
}

func TestReviewToolStoredLinks(t *testing.T) {
	f := newCommentToolFixture(t)
	team, private := f.privateIssue(t)
	actor := mcpActor{WorkspaceKey: f.key, User: f.people["author"]}
	review := domain.CodeReview{ID: idgen.New("review_"), Status: "open", IssueIDs: []string{f.issue}}
	ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
	defer finish()
	ctx, err := f.service.reviewToolContext(ctx, actor, domain.Bootstrap{ViewerRole: "member"}, review, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx = withToolWriteAccess(ctx, actor, domain.Bootstrap{Viewer: actor.User, ViewerRole: "member", Teams: f.data.Teams})
	changed := domain.Bootstrap{Issues: []domain.Issue{{ID: f.issue, Team: domain.Team{ID: team, Private: true}}}}
	if f.service.checkStoredReview(ctx, &changed, review) == nil {
		t.Error("linked issue moved to a private team")
	}
	review.IssueIDs = []string{private}
	if f.service.checkStoredReview(ctx, &domain.Bootstrap{}, review) == nil {
		t.Error("review moved to a private issue")
	}
	review.IssueIDs = append(review.IssueIDs, f.issue)
	if err := f.service.checkStoredReview(ctx, &domain.Bootstrap{}, review); err != nil {
		t.Error(err)
	}
}
