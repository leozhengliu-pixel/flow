package main

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueToolConcurrentReleaseAdds(t *testing.T) {
	f := newCommentToolFixture(t)
	pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", map[string]any{"name": "Visible", "teamIds": []string{f.data.Teams[0].ID}}, f.key, http.StatusCreated)
	var ids []string
	for _, name := range []string{"One", "Two"} {
		ids = append(ids, authRequest[domain.Release](t, f.admin, http.MethodPost, f.host.URL+"/api/releases", map[string]string{"name": name, "pipelineId": pipeline.ID}, f.key, http.StatusCreated).ID)
	}
	// Both callers have resolved their arguments before either write starts.
	start := make(chan struct{})
	results := make(chan error, 2)
	var calls []func() error
	for i, name := range []string{"author", "colleague"} {
		actor := mcpActor{User: f.people[name], WorkspaceKey: f.key}
		ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
		defer finish()
		ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})
		ctx = store.WithIssueRecordMutations(ctx, f.issue)
		args := map[string]any{"id": f.issue, "addReleases": []any{ids[i]}}
		data, err := f.service.mcpWorkspaceDataForTool(ctx, actor, "save_issue", args)
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, func() error { return f.service.updateMCPIssueReleases(ctx, actor, data, f.issue, args) })
	}
	for _, call := range calls {
		go func() { <-start; results <- call() }()
	}
	close(start)
	for range calls {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	data, ok := f.repository.WorkspaceMetadataFields(f.key, "releases")
	if !ok {
		t.Fatal("missing releases")
	}
	for _, id := range ids {
		if !slices.ContainsFunc(data.Releases, func(r domain.Release) bool { return r.ID == id && slices.Contains(r.IssueIDs, f.issue) }) {
			t.Errorf("missing release %s", id)
		}
	}
}
