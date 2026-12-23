package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A key limited to teams reads and writes the releases of a pipeline with one of
// its teams. A change of the pipeline itself needs all of the pipeline's teams.
func TestReleasesFollowTheTeamsOfAKey(t *testing.T) {
	f := newCommentToolFixture(t)
	public := f.data.Teams[0].ID
	private, _ := f.privateIssue(t)
	_, manager := resourceAccessScaleJoin(t, f.scalePlatformFixture, "manager", idgen.New("comment-manager-")+"@example.test", "admin", public)
	// The application is in both teams, its key in the public one only.
	f.appKey.Scopes = append(slices.Clone(f.appKey.Scopes), "release:read", "release:create", "releaseStage:update")
	appKey := f.appKey
	f.addApplication(t, private)
	keys := []domain.APIKey{}
	addKey := func(name string, key domain.APIKey) {
		f.secrets[name] = idgen.New("comment-token-")
		key.ID, key.Name, key.SecretHash = idgen.New("comment-key-"), name, secretHash(f.secrets[name])
		keys = append(keys, key)
	}
	addKey("limited app", appKey)
	// Ordering the pipelines of a workspace needs the admin scope.
	addKey("full admin", domain.APIKey{CreatorID: f.data.Viewer.ID, Actor: "user", Scopes: []string{"read", "write", "admin"}})
	for name, user := range map[string]domain.User{"limited admin": f.data.Viewer, "limited manager": manager} {
		addKey(name, domain.APIKey{CreatorID: user.ID, Actor: "user", TeamRestriction: "selected", TeamIDs: []string{public}, Scopes: []string{"read", "write", "admin"}})
	}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.limited_keys", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, keys...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	type object = map[string]any
	add := func(path string, input object) string {
		t.Helper()
		return authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+path, input, f.key, http.StatusCreated).ID
	}
	pipelineOf := func(teams []string) string {
		return add("/api/release-pipelines", object{"name": idgen.New("Pipeline "), "teamIds": teams})
	}
	releaseOf := func(pipeline string) string {
		return add("/api/releases", object{"name": idgen.New("Subject "), "pipelineId": pipeline})
	}
	type call struct {
		when, method, path string
		input              any
		// change is a change of the pipeline itself, app what the scopes of the
		// application include.
		change, app bool
	}
	calls := func(teams []string) []call {
		pipeline, trashed, given := pipelineOf(teams), pipelineOf(teams), pipelineOf(teams)
		target, gone, moved := releaseOf(pipeline), releaseOf(pipeline), releaseOf(pipelineOf([]string{public}))
		note := add("/api/releases/"+target+"/notes", object{"title": "Note", "body": "Text"})
		issue := add("/api/issue-records", object{"title": "Subject", "teamId": public})
		release, itself := "/api/releases/"+target, "/api/release-pipelines/"+pipeline
		return []call{
			{"read a release", "GET", release, nil, false, true},
			{"read notes", "GET", release + "/notes", nil, false, true},
			{"read history", "GET", release + "/history", nil, false, true},
			{"read a pipeline", "GET", itself, nil, false, true},
			{"reorder releases", "POST", "/api/releases/reorder", object{"pipelineId": pipeline, "ids": []string{gone, target}}, false, false},
			{"create a release", "POST", "/api/releases", object{"name": "New", "pipelineId": pipeline}, false, true},
			{"rename a release", "PATCH", release, object{"name": "Changed"}, false, false},
			{"change the stage of a release", "PATCH", release, object{"stage": "In Progress"}, false, true},
			{"set the issues of a release", "PATCH", release, object{"issueIds": []string{issue}}, false, false},
			{"move a release in", "PATCH", "/api/releases/" + moved, object{"pipelineId": pipeline}, false, false},
			{"add a note", "POST", release + "/notes", object{"title": "New", "body": "Text"}, false, false},
			{"edit a note", "PATCH", release + "/notes/" + note, object{"body": "Changed"}, false, false},
			{"delete a note", "DELETE", release + "/notes/" + note, nil, false, false},
			{"put an issue in a release", "PUT", "/api/issue-records/" + issue + "/releases", object{"releaseIds": []string{target}}, false, true},
			{"delete a release", "DELETE", "/api/releases/" + gone, nil, false, false},
			{"rename a pipeline", "PATCH", itself, object{"name": idgen.New("Changed ")}, true, false},
			{"change the stages of a pipeline", "PATCH", itself, object{"stages": []string{"Planned", "In Progress", "Released", "Canceled", "Later"}}, true, false},
			{"change the teams of a pipeline", "PATCH", "/api/release-pipelines/" + given, object{"teamIds": []string{public}}, true, false},
			{"create an access key", "POST", itself + "/access-key", object{}, true, false},
			{"revoke an access key", "DELETE", itself + "/access-key", nil, true, false},
			{"delete a pipeline", "DELETE", "/api/release-pipelines/" + trashed, nil, true, false},
		}
	}
	check := func(caller, when, pipeline string, status int, body string, allowed bool) {
		t.Helper()
		refused := status == http.StatusForbidden || status == http.StatusNotFound
		if allowed && status >= http.StatusBadRequest || !allowed && !refused || !allowed && strings.Contains(body, "flow_release_") {
			t.Errorf("%s: %s, pipeline of %s: %d, want allowed=%t", caller, when, pipeline, status, allowed)
		}
	}
	subjects := []struct {
		name  string
		teams []string
		// one and every: a key of the public team names one or every team.
		one, every bool
	}{
		{"the public team", []string{public}, true, true},
		{"both teams", []string{public, private}, true, false},
		{"the private team", []string{private}, false, false},
		{"no team", []string{}, true, true},
	}
	callers := []string{"admin", "limited admin", "limited manager", "colleague", "limited app"}

	// Every list names the same pipelines and releases as the single reads.
	pipelineNames, releaseNames := []string{}, []string{}
	for _, subject := range subjects {
		pipeline, release := idgen.New("Pipeline "), idgen.New("Listed ")
		id := add("/api/release-pipelines", object{"name": pipeline, "teamIds": subject.teams})
		add("/api/releases", object{"name": release, "pipelineId": id})
		pipelineNames, releaseNames = append(pipelineNames, pipeline), append(releaseNames, release)
	}
	for _, list := range []struct {
		name string
		// pipelines and releases are what the list has of what the caller sees.
		pipelines, releases bool
		path, tool          string
	}{
		{"releases", false, true, "/api/releases", ""},
		{"releases in pages", false, true, "/api/releases?first=50", ""},
		{"pipelines", true, false, "/api/release-pipelines", ""},
		{"bootstrap", true, true, "/api/bootstrap", ""},
		{"search", false, true, "/api/search?types=release&limit=100&q=Listed", ""},
		{"release tool", false, true, "", "list_releases"},
		{"pipeline tool", true, false, "", "list_release_pipelines"},
		{"notes tool", false, true, "", "list_release_notes"},
	} {
		for _, caller := range callers {
			body := ""
			if list.tool != "" {
				answer, refused := f.tool(t, caller, list.tool, object{"includeArchived": true})
				if refused != "" {
					t.Errorf("%s: %s: %s", caller, list.name, refused)
				}
				body = answer
			} else {
				status, answer := f.send(t, caller, http.MethodGet, list.path, nil)
				if status != http.StatusOK {
					t.Errorf("%s: %s: %d", caller, list.name, status)
				}
				body = answer
			}
			for i, subject := range subjects {
				visible := caller == "admin" || subject.one
				// Search leaves out what has no team for a key limited to teams.
				complete := list.name != "search" || len(subject.teams) > 0 || !strings.HasPrefix(caller, "limited")
				for _, named := range []struct {
					kind, name string
					has        bool
				}{{"pipeline", pipelineNames[i], list.pipelines}, {"release", releaseNames[i], list.releases}} {
					if found := strings.Contains(body, named.name); found && !visible || !found && visible && named.has && complete {
						t.Errorf("%s: %s: the %s of %s: found=%t, want visible=%t", caller, list.name, named.kind, subject.name, found, visible)
					}
				}
			}
			if list.pipelines && list.name != "bootstrap" && caller != "admin" && strings.Contains(body, private) {
				t.Errorf("%s: %s names the private team", caller, list.name)
			}
		}
	}

	for _, subject := range subjects {
		for _, caller := range callers {
			for _, c := range calls(subject.teams) {
				allowed := subject.one
				switch {
				case caller == "admin":
					allowed = true
				case caller == "limited app" && !c.app:
					// Without the scope the key is refused before its teams count.
					status, _ := f.send(t, caller, c.method, c.path, c.input)
					if status < http.StatusBadRequest {
						t.Errorf("%s: %s, pipeline of %s: %d", caller, c.when, subject.name, status)
					}
					continue
				case c.change && caller == "colleague":
					// A member changes a pipeline only as an owner of its teams.
					allowed = false
				case c.change:
					allowed = subject.every
				}
				status, body := f.send(t, caller, c.method, c.path, c.input)
				check(caller, c.when, subject.name, status, body, allowed)
			}
		}
	}

	// A new team of a pipeline has to be a team of the key as well.
	for caller, allowed := range map[string]bool{"admin": true, "limited admin": false, "limited manager": false} {
		status, body := f.send(t, caller, http.MethodPatch, "/api/release-pipelines/"+pipelineOf([]string{public}), object{"teamIds": []string{public, private}})
		check(caller, "add the private team", "the public team", status, body, allowed)
		status, body = f.send(t, caller, http.MethodPost, "/api/release-pipelines", object{"name": idgen.New("Pipeline "), "teamIds": []string{public, private}})
		check(caller, "create", "both teams", status, body, allowed)
	}
	// Pipelines are ordered all together, those of the private team included.
	ids := []string{}
	for _, item := range authRequest[[]domain.ReleasePipeline](t, f.admin, http.MethodGet, f.host.URL+"/api/release-pipelines", nil, f.key, http.StatusOK) {
		ids = append(ids, item.ID)
	}
	for _, caller := range []string{"limited admin", "full admin"} {
		status, body := f.send(t, caller, http.MethodPost, "/api/release-pipelines/reorder", object{"ids": ids})
		check(caller, "reorder pipelines", "every kind", status, body, caller == "full admin")
	}
}
