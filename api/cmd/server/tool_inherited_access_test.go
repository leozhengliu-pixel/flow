package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

func TestToolCommentParentRoles(t *testing.T) {
	f := newCommentToolFixture(t)
	team, parent := f.privateIssue(t)
	outer := f.data.Teams[0].ID
	_, f.people["manager"] = resourceAccessScaleJoin(t, f.scalePlatformFixture, "Manager", idgen.New("manager-")+"@example.test", "admin", outer)
	f.secrets["manager"] = idgen.New("test_")
	f.change(t, func(data *domain.Bootstrap) {
		settings := data.TeamSettings[team]
		settings.ParentTeamID = outer
		data.TeamSettings[team] = settings
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("key_"), Actor: "user", CreatorID: f.people["manager"].ID, SecretHash: secretHash(f.secrets["manager"]), Scopes: []string{"read", "write"}})
	})
	member := func(id, name, role string, join bool) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+id+"/members/"+f.people[name].ID, map[string]any{"member": join, "role": role}, "", http.StatusNoContent)
	}
	member(outer, "colleague", "owner", true)
	member(team, "author", "member", true)
	status, body := f.send(t, "author", http.MethodPost, "/api/issue-records", map[string]string{"teamId": team, "title": "Child", "parentId": parent})
	var child domain.Issue
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &child) != nil || child.Creator.ID != f.people["author"].ID || optionalID(child.ParentID) != parent {
		t.Fatalf("create child: status %d", status)
	}
	member(team, "author", "member", false)
	roles := map[string]string{"author": "commenter", "colleague": "commenter", "manager": "commenter"}
	for _, name := range []string{"manager", "author", "colleague"} {
		t.Run(name, func(t *testing.T) {
			f.share(t, parent, roles)
			args := map[string]any{"issueId": child.ID, "body": "Question"}
			actor := mcpActor{User: f.people[name], WorkspaceKey: f.key}
			ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
			defer finish()
			ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})
			view, err := f.service.mcpWorkspaceDataForTool(ctx, actor, "save_comment", args)
			if err != nil {
				t.Fatal(err)
			}
			view.Issues = []domain.Issue{child}
			ctx = store.WithIssueDiscussionMutation(withToolWriteAccess(ctx, actor, view), child.ID, "")
			if _, err := f.service.authorizeCommentTool(ctx, actor, view, domain.Comment{}, "comment.created", child.ID, "", http.MethodPost, args); err != nil {
				t.Fatal(err)
			}
			if _, refusal := f.tool(t, name, "save_comment", args); refusal != "" {
				t.Fatal(refusal)
			}
			for _, shared := range []bool{true, false} {
				if !shared {
					f.share(t, parent, map[string]string{})
				}
				status, _ := f.send(t, name, http.MethodPost, "/api/issue-records/"+child.ID+"/comments", args)
				if shared && status != 201 || !shared && status != 403 && status != 404 {
					t.Fatalf("shared=%t: POST %d", shared, status)
				}
				current, err := f.repository.IssueRecord(ctx, f.key, parent)
				if err != nil {
					t.Fatal(err)
				}
				stored := domain.Bootstrap{Issues: []domain.Issue{child, current}}
				if got := toolAccess(ctx).comment(f.service, &stored, "comment.created", child.ID); got != (status == 201) {
					t.Errorf("shared=%t: POST %d, write allowed=%t", shared, status, got)
				}
			}
		})
	}
}
