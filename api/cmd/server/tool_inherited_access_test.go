package main

import (
	"context"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestToolInheritedIssueAccess(t *testing.T) {
	f := newCommentToolFixture(t)
	team, parent := f.privateIssue(t)
	child := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]string{"teamId": team, "title": "Child", "parentId": parent}, f.key, http.StatusCreated)
	if child.ParentID == nil || *child.ParentID != parent {
		t.Fatal("missing parent")
	}
	f.share(t, parent, map[string]string{"guest": "commenter", "author": "editor"})
	f.addApplication(t, team)
	comment := map[string]any{"issueId": child.ID, "body": "Question"}
	try := func(caller string, allow bool) {
		t.Helper()
		status, _ := f.send(t, caller, http.MethodPost, "/api/issue-records/"+child.ID+"/comments", map[string]string{"body": "Question"})
		if (status == http.StatusCreated) != allow || status >= 500 {
			t.Errorf("%s API: status %d", caller, status)
		}
		if err := f.toolFor(t, caller, "save_comment", comment); (err == nil) != allow {
			t.Errorf("%s delegated comment want allowed=%t, got %v", caller, allow, err)
		}
		if _, refusal := f.tool(t, caller, "save_comment", comment); (refusal == "") != allow {
			t.Errorf("%s save_comment want allowed=%t, got %q", caller, allow, refusal)
		}
	}
	try("guest", true)
	try("author", true)

	actor := mcpActor{User: f.people["guest"], WorkspaceKey: f.key}
	ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
	defer finish()
	ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})
	view, err := f.service.mcpWorkspaceDataForTool(ctx, actor, "save_comment", comment)
	if err != nil {
		t.Fatal(err)
	}
	view.Issues = []domain.Issue{child}
	ctx = withToolWriteAccess(ctx, actor, view)
	ctx = store.WithIssueDiscussionMutation(ctx, child.ID, "")
	if _, err := f.service.authorizeCommentTool(ctx, actor, view, domain.Comment{}, "comment.created", child.ID, "", http.MethodPost, map[string]any{"body": "Question"}); err != nil {
		t.Fatal(err)
	}
	storedParent, err := f.repository.IssueRecord(ctx, f.key, parent)
	if err != nil {
		t.Fatal(err)
	}
	check := func(target, ancestor domain.Issue, want bool) {
		t.Helper()
		stored := domain.Bootstrap{Issues: []domain.Issue{target, ancestor}}
		if toolAccess(ctx).comment(f.service, &stored, "comment.created", child.ID) != want {
			t.Errorf("team %s parent %s: want comment=%t", target.Team.ID, optionalID(target.ParentID), want)
		}
	}
	check(child, storedParent, true)
	changed := child
	changed.ParentID = nil
	check(changed, storedParent, false)
	changed = child
	changed.Team.ID = "another-private-team"
	check(changed, storedParent, false)
	f.share(t, parent, map[string]string{"guest": "viewer", "author": "viewer"})
	revoked, err := f.repository.IssueRecord(ctx, f.key, parent)
	if err != nil {
		t.Fatal(err)
	}
	check(child, revoked, false)
	try("guest", false)
	try("author", false)
}
