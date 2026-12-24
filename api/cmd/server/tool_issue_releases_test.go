package main

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueToolReleaseAccess(t *testing.T) {
	f := newCommentToolFixture(t)
	private, _ := f.privateIssue(t)
	f.appKey.Scopes = append(f.appKey.Scopes, "release:read")
	installation := f
	installation.addApplication(t, private)
	f.secrets["app"] = idgen.New("test_")
	f.appKey.ID, f.appKey.SecretHash = idgen.New("key_"), secretHash(f.secrets["app"])
	f.change(t, func(data *domain.Bootstrap) { data.APIKeys = append(data.APIKeys, f.appKey) })
	add := func(path string, input map[string]any) string {
		return authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+"/api/"+path, input, f.key, http.StatusCreated).ID
	}
	release := func(team string) string {
		pipeline := add("release-pipelines", map[string]any{"name": idgen.New("Pipeline "), "teamIds": []string{team}})
		return add("releases", map[string]any{"name": idgen.New("Release "), "pipelineId": pipeline})
	}
	hidden, first, second := release(private), release(f.data.Teams[0].ID), release(f.data.Teams[0].ID)
	seed := func() {
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issue-records/"+f.issue+"/releases", map[string]any{"releaseIds": []string{hidden, first}}, f.key, http.StatusOK)
	}
	check := func(when string, want ...string) {
		t.Helper()
		data, ok := f.repository.WorkspaceMetadataFields(f.key, "releases")
		if !ok {
			t.Fatal("missing releases")
		}
		var got []string
		for _, r := range data.Releases {
			if slices.Contains(r.IssueIDs, f.issue) {
				got = append(got, r.ID)
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v want %v", when, got, want)
		}
	}
	// Exercise the release handler with its single issue scope and the
	// visible releases, independently of save_issue's other writes.
	seed()
	actor := mcpActor{WorkspaceKey: f.key, User: f.people["author"]}
	ctx, finish := beginMetadataOutputReads(mcpRouteContext(workspaceFixtureContext(t.Context()), actor))
	defer finish()
	ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: f.service, actor: actor})
	ctx = store.WithIssueRecordMutations(ctx, f.issue)
	view, err := f.service.mcpWorkspaceData(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.updateMCPIssueReleases(ctx, actor, view, f.issue, map[string]any{"setReleases": []string{}}); err != nil {
		t.Error(err)
	}
	check("visible replacement", hidden)
	tool, _ := flowToolByName("save_issue")
	for _, empty := range []any{[]string{}, []any{}} {
		if mcpToolAllowed(tool, domain.APIKey{Scopes: []string{"read", "create_issues"}}, false, map[string]any{"setReleases": empty}) {
			t.Error("empty replacement needs write scope")
		}
	}
	for _, caller := range []string{"author", "app", "delegated"} {
		seed()
		call := func(field string, ids []string, allowed bool) {
			t.Helper()
			args := map[string]any{"id": f.issue, field: ids}
			var refusal string
			if caller == "delegated" {
				if err := f.toolFor(t, "author", "save_issue", args); err != nil {
					refusal = err.Error()
				}
			} else {
				_, refusal = f.tool(t, caller, "save_issue", args)
			}
			if (refusal == "") != allowed {
				t.Errorf("%s %s: want allowed=%v, refusal %q", caller, field, allowed, refusal)
			}
		}
		call("addReleases", []string{second}, true)
		check(caller+" add", hidden, first, second)
		call("removeReleases", []string{first}, true)
		check(caller+" remove", hidden, second)
		call("setReleases", []string{}, true)
		check(caller+" clear visible", hidden)
		call("removeReleases", []string{hidden}, false)
		check(caller+" private", hidden)
	}
	seed()
	f.secrets["create"] = idgen.New("test_")
	f.change(t, func(data *domain.Bootstrap) {
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("key_"), Actor: "user", CreatorID: f.data.Viewer.ID, SecretHash: secretHash(f.secrets["create"]), Scopes: []string{"read", "create_issues"}})
	})
	if _, err := f.tool(t, "create", "save_issue", map[string]any{"id": f.issue, "title": "New title"}); err != "" {
		t.Errorf("plain edit: %s", err)
	}
	clearVisible := map[string]any{"id": f.issue, "setReleases": []string{}}
	if _, err := f.tool(t, "create", "save_issue", clearVisible); err == "" {
		t.Error("create scope allowed release change")
	}
	check("scope", hidden, first)
	seed()
	f.feature(t, "releases", false)
	if err := f.service.updateMCPIssueReleases(ctx, actor, view, f.issue, clearVisible); err == nil {
		t.Error("release route accepted a change while disabled")
	}
	if _, err := f.tool(t, "admin", "save_issue", clearVisible); err == "" {
		t.Error("disabled releases")
	}
	check("disabled", hidden, first)
	f.feature(t, "releases", true)
	if _, err := f.tool(t, "admin", "save_issue", clearVisible); err != "" {
		t.Error(err)
	}
	check("admin")
}
