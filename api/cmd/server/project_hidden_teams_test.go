package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// projectTeams returns the stored teams of a project, as the administrator,
// who is in every team, reads them.
func (f initiativeLinkFixture) projectTeams(t *testing.T, id string) []string {
	t.Helper()
	data := f.bootstrap(t)
	project, err := fullProjectByID(&data, id)
	if err != nil {
		t.Fatal(err)
	}
	return project.TeamIDs
}

// An edit of a project's teams changes the teams its caller is shown. The other
// teams stay, each at its place, and the answer does not name them.
func TestProjectEditKeepsUnseenTeams(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	public, private := f.public, f.private
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("teams-member-")+"@example.test", "member", public, second)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{public, second})
	project := func(teams ...string) string {
		t.Helper()
		id := f.project(t, "Shared project", public)
		f.patch(t, "/api/projects/"+id, map[string]any{"teamIds": teams})
		if stored := f.projectTeams(t, id); !slices.Equal(stored, teams) {
			t.Fatalf("the administrator sets the teams %v and stores %v", teams, stored)
		}
		return id
	}

	for _, caller := range []linkEditor{{f, member, ""}, {f, http.DefaultClient, key}} {
		who := "a member"
		if caller.token != "" {
			who = "a limited key"
		}
		for _, edit := range []struct{ before, sent, want []string }{
			{[]string{private, public}, []string{public}, []string{private, public}},
			{[]string{private, public}, []string{public, second}, []string{private, public, second}},
			{[]string{private, public}, []string{second}, []string{private, second}},
			{[]string{public, private, second}, []string{public, second}, []string{public, private, second}},
			{[]string{public, private, second}, []string{second}, []string{second, private}},
			{[]string{public, private}, []string{}, []string{private}},
			{[]string{public, second}, []string{second}, []string{second}},
		} {
			id, name := project(edit.before...), idgen.New("Name ")
			when := fmt.Sprintf("%s sends %v for %v", who, edit.sent, edit.before)
			status, body := caller.send(t, http.MethodPatch, "/api/projects/"+id, map[string]any{"teamIds": edit.sent, "name": name})
			var answer domain.Project
			if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil || answer.Name != name {
				t.Fatalf("%s: %d %s (%v)", when, status, body, err)
			}
			if !slices.Equal(answer.TeamIDs, edit.sent) {
				t.Errorf("%s: answered %v", when, answer.TeamIDs)
			}
			if stored := f.projectTeams(t, id); !slices.Equal(stored, edit.want) {
				t.Errorf("%s: stored %v, want %v", when, stored, edit.want)
			}
		}

		// A team the caller cannot open cannot be named.
		id := project(private, public)
		if status, body := caller.send(t, http.MethodPatch, "/api/projects/"+id, map[string]any{"teamIds": []string{private, public, second}}); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("%s names the private team: %d %s", who, status, body)
		}
		if stored := f.projectTeams(t, id); !slices.Equal(stored, []string{private, public}) {
			t.Errorf("%s names the private team: stored %v", who, stored)
		}

		// Another edit answers with the teams the caller is shown.
		status, body := caller.send(t, http.MethodPatch, "/api/projects/"+id, map[string]any{"summary": idgen.New("Summary ")})
		var answer domain.Project
		if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil || !slices.Equal(answer.TeamIDs, []string{public}) {
			t.Errorf("%s changes the summary: %d, answered the teams %v (%v)", who, status, answer.TeamIDs, err)
		}
	}

	// Who is shown every team can take the project out of each.
	id := project(private, public)
	f.patch(t, "/api/projects/"+id, map[string]any{"teamIds": []string{public}})
	if stored := f.projectTeams(t, id); !slices.Equal(stored, []string{public}) {
		t.Errorf("the administrator removes the private team: stored %v", stored)
	}
}

// An internal call may name no person or no workspace. An edit that sends
// neither teams nor initiatives does not need them, and its answer names none.
func TestProjectEditWithoutAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id, linked := f.project(t, "Shared project", f.public), f.initiative(t, map[string]any{"name": "Shown initiative"})
	f.patch(t, "/api/projects/"+id, map[string]any{"initiatives": []string{linked}})
	edit := func(person bool, workspace string, input map[string]any) (int, domain.Project) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
		if person {
			ctx = context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)
		}
		r := httptest.NewRequest(http.MethodPatch, "/api/projects/"+id, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("X-Workspace-Key", workspace)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		f.peers.servers[0].updateProject(w, r)
		var answer domain.Project
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatal(w.Code, err)
		}
		return w.Code, answer
	}
	for _, input := range []map[string]any{{"teamIds": []string{}}, {"initiatives": []string{}}} {
		if status, _ := edit(false, f.key, input); status != http.StatusForbidden {
			t.Errorf("nobody sends %v: %d", input, status)
		}
	}
	for _, person := range []bool{false, true} {
		name, want, links := idgen.New("Name "), []string{}, []string(nil)
		if person {
			want, links = []string{f.public}, []string{linked}
		}
		if status, answer := edit(person, f.key, map[string]any{"name": name}); status != http.StatusOK || answer.Name != name || !slices.Equal(answer.TeamIDs, want) || !slices.Equal(answer.Initiatives, links) {
			t.Errorf("a new name, with a person %v: %d, answered %q, the teams %v and the initiatives %v", person, status, answer.Name, answer.TeamIDs, answer.Initiatives)
		}
	}
	if stored := f.projectTeams(t, id); !slices.Equal(stored, []string{f.public}) {
		t.Errorf("stored the teams %v", stored)
	}
}

// The web app keeps the answer to an edit and builds the next one from it.
func TestProjectEditFromAnswerKeepsUnseenTeams(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("teams-member-")+"@example.test", "member", f.public, second)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public, second})
	for who, caller := range map[string]linkEditor{"a member": {f, member, ""}, "a limited key": {f, http.DefaultClient, key}} {
		id := f.project(t, "Shared project", f.public)
		f.patch(t, "/api/projects/"+id, map[string]any{"teamIds": []string{f.private, f.public}})
		kept := []string{}
		edit := func(when string, input map[string]any, shown, stored []string) {
			t.Helper()
			status, body := caller.send(t, http.MethodPatch, "/api/projects/"+id, input)
			var answer domain.Project
			if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
				t.Fatalf("%s %s: %d %s (%v)", who, when, status, body, err)
			}
			if !slices.Equal(answer.TeamIDs, shown) {
				t.Errorf("%s %s: answered %v, want %v", who, when, answer.TeamIDs, shown)
			}
			if teams := f.projectTeams(t, id); !slices.Equal(teams, stored) {
				t.Errorf("%s %s: stored %v, want %v", who, when, teams, stored)
			}
			kept = answer.TeamIDs
		}
		edit("changes the summary", map[string]any{"summary": "Changed"}, []string{f.public}, []string{f.private, f.public})
		edit("adds a team", map[string]any{"teamIds": append(slices.Clone(kept), second)}, []string{f.public, second}, []string{f.private, f.public, second})
		without := slices.DeleteFunc(slices.Clone(kept), func(id string) bool { return id == second })
		edit("removes it", map[string]any{"teamIds": without}, []string{f.public}, []string{f.private, f.public})
	}
}

// Access that changes between the decision about a team and the write counts.
func TestProjectEditTeamAccessChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("teams-editor-")+"@example.test", "member", f.public, f.private)
	_, colleague := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other", idgen.New("teams-other-")+"@example.test", "member", f.public)
	peer, workspaceID := f.peers.stores[1], f.data.Workspace.ID
	setMember := func(team, userID string, joins bool) error {
		return peer.SetTeamMembership(t.Context(), workspaceID, team, userID, "member", joins)
	}
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	joins := false
	for _, test := range []struct {
		when   string
		writes int
		change func() error
		want   []string
	}{
		{"unrelated changes", 2, func() error {
			err := setMember(f.public, colleague.ID, joins)
			joins = !joins
			return err
		}, []string{f.public}},
		{"access lost", 1, func() error { return setMember(f.private, user.ID, false) }, []string{f.private, f.public}},
	} {
		id := f.project(t, "Shared project", f.public)
		f.patch(t, "/api/projects/"+id, map[string]any{"teamIds": []string{f.private, f.public}})
		hook.writes, hook.change, hook.err = test.writes, test.change, nil
		status, body := f.request(t, member, "", http.MethodPatch, f.host.URL+"/api/projects/"+id, `{"teamIds":["`+f.public+`"]}`)
		if hook.err != nil || hook.writes != 0 {
			t.Fatalf("%s: %d changes left, %v", test.when, hook.writes, hook.err)
		}
		if status != http.StatusOK {
			t.Errorf("%s: answered %d %s", test.when, status, body)
		}
		if stored := f.projectTeams(t, id); !slices.Equal(stored, test.want) {
			t.Errorf("%s: stored %v, want %v", test.when, stored, test.want)
		}
	}
}
