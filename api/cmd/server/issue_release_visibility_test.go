package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestIssueReleaseRouteVisibility(t *testing.T) {
	f := newCommentToolFixture(t)
	private, _ := f.privateIssue(t)
	makeRelease := func(team string) domain.Release {
		pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", map[string]any{"name": idgen.New("Pipeline "), "teamIds": []string{team}}, f.key, http.StatusCreated)
		return authRequest[domain.Release](t, f.admin, http.MethodPost, f.host.URL+"/api/releases", map[string]string{"name": idgen.New("Release "), "pipelineId": pipeline.ID}, f.key, http.StatusCreated)
	}
	hidden, visible := makeRelease(private), makeRelease(f.data.Teams[0].ID)
	linked := func(id string) bool {
		data, ok := f.repository.WorkspaceMetadataFields(f.key, "releases")
		if !ok {
			t.Fatal("missing releases")
		}
		return slices.ContainsFunc(data.Releases, func(r domain.Release) bool { return r.ID == id && slices.Contains(r.IssueIDs, f.issue) })
	}
	// Give the installed application release access, keeping its key on
	// just the public team.
	f.appKey.Scopes = append(f.appKey.Scopes, "release:read")
	installation := f
	installation.addApplication(t, private)
	f.secrets["app"] = idgen.New("test_")
	f.appKey.ID, f.appKey.SecretHash = idgen.New("key_"), secretHash(f.secrets["app"])
	f.secrets["selected"] = idgen.New("test_")
	f.change(t, func(data *domain.Bootstrap) {
		data.APIKeys = append(data.APIKeys, f.appKey, domain.APIKey{ID: idgen.New("key_"), Actor: "user", CreatorID: f.data.Viewer.ID, SecretHash: secretHash(f.secrets["selected"]), Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.data.Teams[0].ID}})
	})
	for _, kind := range []string{"issue-records", "issues"} {
		path := "/api/" + kind + "/" + f.issue + "/releases"
		put := func(caller string, ids []string, allowed bool) string {
			t.Helper()
			status, body := f.send(t, caller, http.MethodPut, path, map[string]any{"releaseIds": ids})
			if (status == http.StatusOK) != allowed || status >= 500 {
				t.Errorf("%s %s: status %d", kind, caller, status)
			}
			if caller != "admin" && (strings.Contains(body, hidden.ID) || strings.Contains(body, hidden.Name)) {
				t.Error("response included a private release")
			}
			return body
		}
		put("admin", []string{hidden.ID, visible.ID}, true)
		for _, caller := range []string{"author", "selected", "app"} {
			put(caller, []string{}, true)
			if !linked(hidden.ID) || linked(visible.ID) {
				t.Errorf("%s: expected only private release", kind)
			}
			if !strings.Contains(put(caller, []string{visible.ID}, true), visible.ID) || !linked(hidden.ID) || !linked(visible.ID) {
				t.Errorf("%s: expected both links and a visible response", kind)
			}
			put(caller, []string{hidden.ID}, false)
		}
		put("admin", []string{}, true)
		if linked(hidden.ID) || linked(visible.ID) {
			t.Error("admin clear")
		}
	}
}
