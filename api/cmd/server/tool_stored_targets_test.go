package main

import (
	"context"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Run the handler after the record has changed since the tool's lookup.
func TestToolStoredTargets(t *testing.T) {
	f := newCommentToolFixture(t)
	other := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Related", "teamId": f.data.Teams[0].ID}, f.key, http.StatusCreated)
	for _, caller := range []string{"author", "admin", "app", "delegated"} {
		call := func(name string, args map[string]any) {
			t.Helper()
			if caller == "delegated" {
				if err := f.toolFor(t, "author", name, args); err != nil {
					t.Errorf("%s %s: %v", caller, name, err)
				}
			} else if _, refusal := f.tool(t, caller, name, args); refusal != "" {
				t.Errorf("%s %s: %s", caller, name, refusal)
			}
		}
		call("save_milestone", map[string]any{"project": f.project, "id": f.milestone, "name": "Next " + caller})
		call("save_issue", map[string]any{"id": f.issue, "links": []any{map[string]any{"title": caller, "url": "https://example.test/" + caller}}})
		call("save_issue", map[string]any{"id": f.issue, "relatedTo": []string{other.ID}})
		call("save_issue", map[string]any{"id": f.issue, "removeRelatedTo": []string{other.ID}})
	}
	private, issue := f.privateIssue(t)
	actor := mcpActor{User: f.people["author"], WorkspaceKey: f.key}
	ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
	defer finish()
	ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})

	f.share(t, issue, map[string]string{"author": "editor"})
	data, err := f.service.mcpWorkspaceData(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mcpFindProject(data, f.project); err != nil {
		t.Fatal(err)
	}
	ctx = withToolWriteAccess(ctx, actor, data)
	f.share(t, issue, map[string]string{})
	stored, err := f.repository.IssueRecord(ctx, f.key, issue)
	if err != nil {
		t.Fatal(err)
	}
	if toolAccess(ctx).comment(f.service, &domain.Bootstrap{Issues: []domain.Issue{stored}}, "comment.created", issue) {
		t.Error("comment accepted changed target")
	}
	authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+f.project, map[string]any{"teamIds": []string{private}}, f.key, http.StatusOK)
	for _, test := range []struct {
		name, id string
		handler  http.HandlerFunc
		input    any
	}{
		{"milestone", f.project, f.service.createProjectMilestone, map[string]string{"name": "Later"}},
		{"link", issue, f.service.createIssueLink, domain.IssueLinkInput{URL: "https://example.test/"}},
		{"relation", f.issue, f.service.createRelation, domain.RelationCreateInput{Type: "related", RelatedIssueID: issue}},
	} {
		writeCtx := ctx
		if test.name != "milestone" {
			writeCtx = store.WithIssueRecordMutations(ctx, issue, f.issue)
		}
		if _, err := invokeJSONHandler(writeCtx, http.MethodPost, map[string]string{"id": test.id}, test.input, test.handler); err == nil {
			t.Errorf("%s accepted changed target", test.name)
		}
	}
}
