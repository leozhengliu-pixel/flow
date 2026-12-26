package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// An issue of a closed team that is shared with an open team stays closed to
// the workspace's other people: they take no part in its discussion.
func TestDiscussionOutsideAClosedTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	open := f.newTeam(t, map[string]any{})
	child, members, archived := f.newTeam(t, map[string]any{}), f.newTeam(t, map[string]any{}), f.newTeam(t, map[string]any{"private": true})
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.closed_teams", "", nil, func(data *domain.Bootstrap) error {
		below := data.TeamSettings[child]
		below.ParentTeamID = f.private
		data.TeamSettings[child] = below
		settings := data.TeamSettings[members]
		settings.MembershipRestriction = "members"
		data.TeamSettings[members] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stranger, person := f.join(t, "Stranger", "member", f.public)
	if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, archived, person.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	issue := func(t *testing.T, team string, share map[string]string) (path, comment string) {
		t.Helper()
		id := f.issueOf(t, team)
		comment = f.commentOn(t, id)
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+id+"/permissions", map[string]any{"permissions": []map[string]string{share}}, f.key, http.StatusOK)
		return "/api/issue-records/" + id, "/comments/" + comment
	}
	check := func(t *testing.T, path, comment string, want func(status int) bool) {
		t.Helper()
		for _, request := range []struct{ method, path, body string }{
			{http.MethodPost, "/reactions", `{"emoji":"+1"}`},
			{http.MethodPost, "/comments", `{"body":"From outside"}`},
			{http.MethodPost, comment + "/reactions", `{"emoji":"+1"}`},
			{http.MethodPut, comment + "/subscription", `{"state":"muted"}`},
		} {
			if w := f.serve(t.Context(), stranger, "", request.method, path+request.path, request.body); !want(w.Code) {
				t.Errorf("%s %s: %d %s", request.method, request.path, w.Code, w.Body)
			}
		}
	}
	allowed := func(status int) bool { return status < 300 }
	refused := func(status int) bool { return status == http.StatusForbidden }
	toOpen := map[string]string{"subjectType": "team", "subjectId": open, "role": "viewer"}
	closed := map[string]string{"a private team": f.private, "a team below a private one": child, "a team for its members": members}
	for name, team := range closed {
		t.Run(name, func(t *testing.T) {
			path, comment := issue(t, team, toOpen)
			check(t, path, comment, refused)
		})
	}
	t.Run("a member of an archived team", func(t *testing.T) {
		path, comment := issue(t, archived, toOpen)
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+archived, nil, "", http.StatusNoContent)
		check(t, path, comment, refused)
	})
	t.Run("with a share of their own", func(t *testing.T) {
		path, comment := issue(t, f.private, map[string]string{"subjectType": "user", "subjectId": person.ID, "role": "commenter"})
		check(t, path, comment, allowed)
	})
	t.Run("an open team", func(t *testing.T) {
		path, comment := issue(t, open, toOpen)
		check(t, path, comment, allowed)
	})
}

// The projected policy keeps nothing of a hidden team and leaves its source.
func TestIssuePolicyProjectionLeavesItsSource(t *testing.T) {
	data := domain.Bootstrap{
		Viewer: domain.User{ID: "viewer"}, ViewerRole: "member",
		Teams:        []domain.Team{{ID: "hidden", Private: true}, {ID: "open"}},
		TeamSettings: map[string]domain.TeamSettings{"hidden": {TeamID: "hidden"}, "open": {TeamID: "open"}},
		TeamMembers:  []domain.TeamMember{{TeamID: "hidden", UserID: "other"}, {TeamID: "open", UserID: "viewer"}},
	}
	projected := store.ProjectIssuePolicy(data)
	if len(projected.Teams) != 1 || projected.Teams[0].ID != "open" || len(projected.TeamSettings) != 1 || len(projected.TeamMembers) != 1 {
		t.Errorf("projected %+v", projected)
	}
	if len(data.Teams) != 2 || data.Teams[0].ID != "hidden" || len(data.TeamSettings) != 2 || data.TeamMembers[0].TeamID != "hidden" {
		t.Errorf("the source changed: %+v", data)
	}
}

// Changing a team between public and private through its settings leaves the
// stored team copy inside older issue rows behind. Comment and reaction
// admission must still follow the team's live access.
func TestDiscussionFollowsTeamAccessSettingsChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	viewer, person := f.join(t, "Viewer", "member", f.public)
	t.Run("made private through settings", func(t *testing.T) {
		team := f.newTeam(t, map[string]any{})
		issue := f.issueOf(t, team)
		comment := f.commentOn(t, issue)
		f.patch(t, "/api/teams/"+team+"/settings", map[string]any{"access": "private"})
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+issue+"/permissions", map[string]any{
			"permissions": []map[string]string{{"subjectType": "user", "subjectId": person.ID, "role": "viewer"}},
		}, f.key, http.StatusOK)
		for _, request := range []struct{ path, body string }{
			{"/api/issue-records/" + issue + "/comments", `{"body":"Blocked"}`},
			{"/api/issues/" + issue + "/comments", `{"body":"Blocked"}`},
			{"/api/issue-records/" + issue + "/comments/" + comment + "/reactions", `{"emoji":"+1"}`},
			{"/api/issues/" + issue + "/comments/" + comment + "/reactions", `{"emoji":"+1"}`},
		} {
			if w := f.serve(t.Context(), viewer, "", http.MethodPost, request.path, request.body); w.Code != http.StatusForbidden {
				t.Errorf("POST %s: status=%d want=403 body=%s", request.path, w.Code, w.Body)
			}
		}
	})
	t.Run("made public through settings", func(t *testing.T) {
		team := f.newTeam(t, map[string]any{"private": true})
		issue := f.issueOf(t, team)
		comment := f.commentOn(t, issue)
		f.patch(t, "/api/teams/"+team+"/settings", map[string]any{"access": "public"})
		for _, request := range []struct {
			path, body string
			want       int
		}{
			{"/api/issue-records/" + issue + "/comments", `{"body":"Allowed"}`, http.StatusCreated},
			{"/api/issue-records/" + issue + "/comments/" + comment + "/reactions", `{"emoji":"+1"}`, http.StatusOK},
		} {
			if w := f.serve(t.Context(), viewer, "", http.MethodPost, request.path, request.body); w.Code != request.want {
				t.Errorf("POST %s: status=%d want=%d body=%s", request.path, w.Code, request.want, w.Body)
			}
		}
	})
}
