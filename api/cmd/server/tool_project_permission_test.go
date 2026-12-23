package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// manager adds an administrator of the workspace who is in the public team only.
func (f commentToolFixture) manager(t *testing.T) {
	t.Helper()
	_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "manager", idgen.New("comment-manager-")+"@example.test", "admin", f.data.Teams[0].ID)
	f.people["manager"], f.secrets["manager"] = user, idgen.New("comment-token-")
	key := domain.APIKey{ID: idgen.New("comment-key-"), Name: "manager", CreatorID: user.ID, Actor: "user", SecretHash: secretHash(f.secrets["manager"]), Scopes: []string{"read", "write"}}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.manager_key", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Projects and initiatives need access to every team that the write names, and
// to the project or initiative as it is, with the tools as over the API.
func TestProjectToolsNeedAccessToEveryTeam(t *testing.T) {
	f := newCommentToolFixture(t)
	f.manager(t)
	public := f.data.Teams[0].ID
	private, _ := f.privateIssue(t)
	f.addApplication(t, private)
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	f.addApplication(t, second)
	type object = map[string]any
	add := func(path string, input object) string {
		t.Helper()
		return authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+path, input, f.key, http.StatusCreated).ID
	}
	project := func(teams ...string) string {
		return add("/api/projects", object{"name": idgen.New("Subject "), "teamIds": teams})
	}
	initiative := func(team string) string {
		return add("/api/initiatives", object{"name": idgen.New("Subject "), "leadTeamId": team})
	}
	type write struct {
		method, path string
		input        object
		tool         string
		args         object
		// id and teams are the edited project and its teams afterwards.
		id    string
		teams []string
	}
	tests := []struct {
		when string
		// refused are the callers besides those who do not see the subject.
		refused []string
		write   func(mark string) write
	}{
		{"create a project in the public team", nil, func(mark string) write {
			return write{http.MethodPost, "/api/projects", object{"name": mark, "teamIds": []string{public}}, "save_project", object{"name": mark, "setTeams": []string{public}}, "", nil}
		}},
		{"create a project in the private team", []string{"manager"}, func(mark string) write {
			return write{http.MethodPost, "/api/projects", object{"name": mark, "teamIds": []string{private}}, "save_project", object{"name": mark, "setTeams": []string{private}}, "", nil}
		}},
		{"create a project in both teams", []string{"manager"}, func(mark string) write {
			return write{http.MethodPost, "/api/projects", object{"name": mark, "teamIds": []string{public, private}}, "save_project", object{"name": mark, "setTeams": []string{public, private}}, "", nil}
		}},
		{"rename a project of the private team", []string{"manager"}, func(mark string) write {
			id := project(private)
			return write{http.MethodPatch, "/api/projects/" + id, object{"name": mark}, "save_project", object{"id": id, "name": mark}, "", nil}
		}},
		{"take a project out of the private team", []string{"manager"}, func(mark string) write {
			id := project(private)
			return write{http.MethodPatch, "/api/projects/" + id, object{"teamIds": []string{public}}, "save_project", object{"id": id, "setTeams": []string{public}}, id, []string{public}}
		}},
		{"rename a project of both teams", nil, func(mark string) write {
			id := project(public, private)
			return write{http.MethodPatch, "/api/projects/" + id, object{"name": mark}, "save_project", object{"id": id, "name": mark}, "", nil}
		}},
		{"add the private team", []string{"manager"}, func(mark string) write {
			id := project(public)
			return write{http.MethodPatch, "/api/projects/" + id, object{"teamIds": []string{public, private}}, "save_project", object{"id": id, "addTeams": []string{private}}, id, []string{public, private}}
		}},
		{"add a second public team", nil, func(mark string) write {
			id := project(public)
			return write{http.MethodPatch, "/api/projects/" + id, object{"teamIds": []string{public, second}}, "save_project", object{"id": id, "addTeams": []string{second}}, id, []string{public, second}}
		}},
		{"link in a project of the private team", []string{"manager"}, func(mark string) write {
			id := project(private)
			return write{http.MethodPost, "/api/projects/" + id + "/resources", object{"type": "link", "title": mark, "url": "https://example.test/"}, "save_project", object{"id": id, "links": []object{{"title": mark, "url": "https://example.test/"}}}, "", nil}
		}},
		{"create an initiative", []string{"guest"}, func(mark string) write {
			return write{http.MethodPost, "/api/initiatives", object{"name": mark}, "save_initiative", object{"name": mark}, "", nil}
		}},
		{"create an initiative of the public team", []string{"guest"}, func(mark string) write {
			return write{http.MethodPost, "/api/initiatives", object{"name": mark, "leadTeamId": public}, "save_initiative", object{"name": mark, "leadTeam": public}, "", nil}
		}},
		{"create an initiative of the private team", []string{"guest", "manager"}, func(mark string) write {
			return write{http.MethodPost, "/api/initiatives", object{"name": mark, "leadTeamId": private}, "save_initiative", object{"name": mark, "leadTeam": private}, "", nil}
		}},
		{"rename an initiative of the private team", []string{"manager"}, func(mark string) write {
			id := initiative(private)
			return write{http.MethodPatch, "/api/initiatives/" + id, object{"name": mark}, "save_initiative", object{"id": id, "name": mark}, "", nil}
		}},
		{"give an initiative to the private team", []string{"manager"}, func(mark string) write {
			id := initiative(public)
			return write{http.MethodPatch, "/api/initiatives/" + id, object{"name": mark, "leadTeamId": private}, "save_initiative", object{"id": id, "name": mark, "leadTeam": private}, "", nil}
		}},
	}
	type outcome struct {
		when, mark string
		write      write
		allowed    bool
	}
	outcomes := []outcome{}
	for _, test := range tests {
		for _, caller := range []string{"admin", "manager", "colleague", "guest", "outsider", "app"} {
			mark := idgen.New("mark_")
			w := test.write(mark)
			status, answer := f.send(t, caller, w.method, w.path, w.input)
			var refused struct{ Error string }
			if err := json.Unmarshal([]byte(answer), &refused); err != nil || (status < http.StatusBadRequest) != (refused.Error == "") {
				t.Fatalf("%s: %s over the API: %d %s", caller, test.when, status, answer)
			}
			allowed := refused.Error == ""
			if slices.Contains(test.refused, caller) && allowed || (caller == "admin" || caller == "manager" && !slices.Contains(test.refused, caller)) && !allowed {
				t.Errorf("%s: %s over the API: %d %q", caller, test.when, status, refused.Error)
			}
			outcomes = append(outcomes, outcome{caller + ": " + test.when + " over the API", mark, w, allowed})
			mark = idgen.New("mark_")
			w = test.write(mark)
			_, said := f.tool(t, caller, w.tool, w.args)
			// The tool does not find what the caller cannot see.
			if said != refused.Error && (allowed || !strings.Contains(said, "not found")) {
				t.Errorf("%s: %s: the tool says %q and the API %q", caller, test.when, said, refused.Error)
			}
			outcomes = append(outcomes, outcome{caller + ": " + test.when + " with the tool", mark, w, allowed})
		}
	}
	// An application that acts for a person does what the person may.
	for _, test := range tests {
		for _, person := range []string{"admin", "manager", "guest"} {
			if person == "guest" && !slices.Contains(test.refused, person) {
				continue
			}
			mark, allowed := idgen.New("mark_"), !slices.Contains(test.refused, person)
			w := test.write(mark)
			if err := f.toolFor(t, person, w.tool, w.args); (err == nil) != allowed {
				t.Errorf("for the %s: %s: %v", person, test.when, err)
			}
			outcomes = append(outcomes, outcome{"for the " + person + ": " + test.when, mark, w, allowed})
		}
	}

	// An edit leaves the project in the team that the caller does not see.
	kept := map[string][]string{}
	for _, caller := range []string{"manager", "colleague"} {
		for _, edit := range []struct {
			args  object
			teams []string
		}{
			{object{"name": "Renamed"}, []string{private, public}},
			{object{"addTeams": []string{second}}, []string{private, public, second}},
			{object{"setTeams": []string{second}}, []string{private, second}},
			{object{"addTeams": []string{second}, "removeTeams": []string{public}}, []string{private, second}},
		} {
			id := project(private, public)
			edit.args["id"] = id
			answer, said := f.tool(t, caller, "save_project", edit.args)
			var saved struct{ TeamIDs []string }
			if err := json.Unmarshal([]byte(answer), &saved); said != "" || err != nil || slices.Contains(saved.TeamIDs, private) {
				t.Errorf("%s edits a project of both teams, %v: %q, answered teams %v, %v", caller, edit.args, said, saved.TeamIDs, err)
			}
			kept[id] = edit.teams
		}
	}

	text, teams := "", map[string][]string{}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.read", "", nil, func(data *domain.Bootstrap) error {
		all, err := json.Marshal([]any{data.Projects, data.Initiatives})
		if err != nil {
			return err
		}
		text = string(all)
		for _, item := range data.Projects {
			teams[item.ID] = item.TeamIDs
		}
		return store.ErrNoMutation
	})
	if err != nil && !errors.Is(err, store.ErrNoMutation) {
		t.Fatal(err)
	}
	for id, want := range kept {
		if !slices.Equal(teams[id], want) {
			t.Errorf("an edited project is in the teams %v, want %v", teams[id], want)
		}
	}
	for _, o := range outcomes {
		done := strings.Contains(text, o.mark)
		if o.write.id != "" {
			done = slices.Equal(teams[o.write.id], o.write.teams)
		}
		if done != o.allowed {
			t.Errorf("%s: stored=%t", o.when, done)
		}
	}
}
