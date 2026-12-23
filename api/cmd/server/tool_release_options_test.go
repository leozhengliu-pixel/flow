package main

import (
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestIssueToolEmptyOptions(t *testing.T) {
	f := newCommentToolFixture(t)
	f.secrets["create"] = idgen.New("test_")
	f.change(t, func(data *domain.Bootstrap) {
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("key_"), Actor: "user", CreatorID: f.data.Viewer.ID, SecretHash: secretHash(f.secrets["create"]), Scopes: []string{"read", "create_issues"}})
	})
	options := map[string]any{"team": f.data.Teams[0].ID, "title": "Empty options", "links": []any{}, "blocks": []string{}, "removeBlocks": []string{}, "relatedTo": []string{}, "addReleases": []string{}, "removeReleases": []string{}}
	if _, refusal := f.tool(t, "create", "save_issue", options); refusal != "" {
		t.Errorf("empty lists with create scope: %s", refusal)
	}
	f.feature(t, "releases", false)
	for _, field := range []string{"addReleases", "removeReleases", "setReleases"} {
		args := map[string]any{"id": f.issue, "title": field, field: []string{}}
		_, refusal := f.tool(t, "admin", "save_issue", args)
		if (refusal == "") != (field != "setReleases") {
			t.Errorf("disabled %s: %s", field, refusal)
		}
	}
	issue, err := f.repository.IssueRecord(workspaceFixtureContext(t.Context()), f.key, f.issue)
	if err != nil || issue.Title != "removeReleases" {
		t.Errorf("saved title %q: %v", issue.Title, err)
	}
}
