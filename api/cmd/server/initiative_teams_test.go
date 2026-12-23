package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// contributingTeams returns the stored contributing teams of an initiative, as
// the administrator, who is in every team, reads them.
func (f initiativeLinkFixture) contributingTeams(t *testing.T, id string) []string {
	t.Helper()
	data := f.bootstrap(t)
	initiative, err := initiativeByID(&data, id)
	if err != nil {
		t.Fatal(err)
	}
	return initiative.ContributingTeamIDs
}

// An edit of an initiative's contributing teams changes the teams its caller is
// shown. The other teams stay, each at its place, and the answer does not name
// them.
func TestInitiativeEditKeepsUnseenTeams(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	public, private := f.public, f.private
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("teams-member-")+"@example.test", "member", public, second)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{public, second})
	initiative := func(teams ...string) string {
		t.Helper()
		id := f.initiative(t, map[string]any{"name": "Shared initiative", "contributingTeamIds": teams})
		if stored := f.contributingTeams(t, id); !slices.Equal(stored, teams) {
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
			{[]string{public, private, second}, []string{second}, []string{second, private}},
			{[]string{public, private}, []string{}, []string{private}},
			{[]string{public, second}, []string{second}, []string{second}},
		} {
			id, name := initiative(edit.before...), idgen.New("Name ")
			when := fmt.Sprintf("%s sends %v for %v", who, edit.sent, edit.before)
			status, body := caller.send(t, http.MethodPatch, "/api/initiatives/"+id, map[string]any{"contributingTeamIds": edit.sent, "name": name})
			var answer domain.Initiative
			if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil || answer.Name != name {
				t.Fatalf("%s: %d %s (%v)", when, status, body, err)
			}
			if !slices.Equal(answer.ContributingTeamIDs, edit.sent) {
				t.Errorf("%s: answered %v", when, answer.ContributingTeamIDs)
			}
			if stored := f.contributingTeams(t, id); !slices.Equal(stored, edit.want) {
				t.Errorf("%s: stored %v, want %v", when, stored, edit.want)
			}
		}

		// The web app keeps the answer to an edit and builds the next one from it.
		id := initiative(private, public)
		kept := []string{}
		edit := func(when string, input map[string]any, shown, stored []string) {
			t.Helper()
			status, body := caller.send(t, http.MethodPatch, "/api/initiatives/"+id, input)
			var answer domain.Initiative
			if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
				t.Fatalf("%s %s: %d %s (%v)", who, when, status, body, err)
			}
			if !slices.Equal(answer.ContributingTeamIDs, shown) {
				t.Errorf("%s %s: answered %v, want %v", who, when, answer.ContributingTeamIDs, shown)
			}
			if teams := f.contributingTeams(t, id); !slices.Equal(teams, stored) {
				t.Errorf("%s %s: stored %v, want %v", who, when, teams, stored)
			}
			kept = answer.ContributingTeamIDs
		}
		edit("changes the summary", map[string]any{"summary": "Changed"}, []string{public}, []string{private, public})
		edit("adds a team", map[string]any{"contributingTeamIds": append(slices.Clone(kept), second)}, []string{public, second}, []string{private, public, second})
		without := slices.DeleteFunc(slices.Clone(kept), func(id string) bool { return id == second })
		edit("removes it", map[string]any{"contributingTeamIds": without}, []string{public}, []string{private, public})

		// A team the caller cannot open cannot be named.
		if status, body := caller.send(t, http.MethodPatch, "/api/initiatives/"+id, map[string]any{"contributingTeamIds": []string{private, public, second}}); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("%s names the private team: %d %s", who, status, body)
		}
		if stored := f.contributingTeams(t, id); !slices.Equal(stored, []string{private, public}) {
			t.Errorf("%s names the private team: stored %v", who, stored)
		}
	}

	// Who is shown every team can take each away.
	id := initiative(private, public)
	f.patch(t, "/api/initiatives/"+id, map[string]any{"contributingTeamIds": []string{public}})
	if stored := f.contributingTeams(t, id); !slices.Equal(stored, []string{public}) {
		t.Errorf("the administrator removes the private team: stored %v", stored)
	}
}

// Access that changes between the decision about a team or a parent and the write
// counts.
func TestInitiativeEditTeamAccessChange(t *testing.T) {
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
	for _, list := range []struct {
		name          string
		public, other string
		stored        func(id string) []string
	}{
		{"contributingTeamIds", f.public, f.private, func(id string) []string { return f.contributingTeams(t, id) }},
		{"parentInitiativeIds",
			f.initiative(t, map[string]any{"name": "Shown parent", "leadTeamId": f.public}),
			f.initiative(t, map[string]any{"name": "Private parent", "leadTeamId": f.private}),
			func(id string) []string { return f.storedInitiative(t, id).ParentInitiativeIDs }},
	} {
		if err := setMember(f.private, user.ID, true); err != nil {
			t.Fatal(err)
		}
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
			}, []string{list.public}},
			{"access lost", 1, func() error { return setMember(f.private, user.ID, false) }, []string{list.other, list.public}},
		} {
			when := list.name + ", " + test.when
			id := f.initiative(t, map[string]any{"name": "Shared initiative", list.name: []string{list.other, list.public}})
			hook.writes, hook.change, hook.err = test.writes, test.change, nil
			status, body := f.request(t, member, "", http.MethodPatch, f.host.URL+"/api/initiatives/"+id, `{"`+list.name+`":["`+list.public+`"]}`)
			if hook.err != nil || hook.writes != 0 {
				t.Fatalf("%s: %d changes left, %v", when, hook.writes, hook.err)
			}
			if status != http.StatusOK {
				t.Errorf("%s: answered %d %s", when, status, body)
			}
			if stored := list.stored(id); !slices.Equal(stored, test.want) {
				t.Errorf("%s: stored %v, want %v", when, stored, test.want)
			}
		}
	}
}
