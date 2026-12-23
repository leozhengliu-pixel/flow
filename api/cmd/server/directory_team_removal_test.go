package main

import (
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A person the directory takes out of a team gives up its issues as after a
// removal by hand. Who stays in the team, by hand or through another group,
// keeps them, and issues of other teams are not touched.
func TestDirectoryRemovalClearsTheTeamsIssues(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newIssueRecipientsFixture(t, repo)
			_, leaves := f.join(t, f.url, f.admin, "Leaves", "member", f.open.ID)
			_, byHand := f.join(t, f.url, f.admin, "By hand", "member", f.closed.ID)
			_, twice := f.join(t, f.url, f.admin, "In two groups", "member", f.open.ID)
			for _, user := range []domain.User{leaves, byHand, twice} {
				if _, err := repo.CreateSCIMUser(t.Context(), f.workspaceID, store.SCIMUserInput{UserName: user.Email, DisplayName: user.Name, Email: user.Email, Active: true}); err != nil {
					t.Fatal(err)
				}
			}
			groups := map[string]string{}
			sync := func(name string, members ...string) []domain.TeamMemberChange {
				t.Helper()
				if groups[name] == "" {
					group, err := repo.CreateSCIMGroup(t.Context(), f.workspaceID, name+f.key, name, "")
					if err != nil {
						t.Fatal(err)
					}
					groups[name] = group.ID
				}
				if _, err := repo.ReplaceSCIMGroupMembers(t.Context(), f.workspaceID, groups[name], members); err != nil {
					t.Fatal(err)
				}
				changes, err := repo.SyncSCIMGroupTeamChanges(t.Context(), f.workspaceID, groups[name], f.closed.ID)
				if err != nil {
					t.Fatal(err)
				}
				return changes
			}
			sync("first", leaves.ID, byHand.ID, twice.ID)
			sync("second", twice.ID)

			people := []string{leaves.ID, byHand.ID, twice.ID}
			create := func(team domain.Team, assignee string) string {
				t.Helper()
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Held", "teamId": team.ID, "assigneeId": assignee}, "", http.StatusCreated)
				authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": people}, "", http.StatusOK)
				return issue.ID
			}
			held, kept, elsewhere := create(f.closed, leaves.ID), create(f.closed, byHand.ID), create(f.open, leaves.ID)

			changes := sync("first")
			if len(changes) != 1 || changes[0].UserID != leaves.ID || changes[0].Action != domain.TeamMemberRemoved {
				t.Fatalf("directory changes %+v, want only the person without another way into the team", changes)
			}
			for _, want := range []struct {
				name, issue, assignee string
				followers             []string
			}{
				{"their issue", held, "", people[1:]},
				{"another member's issue", kept, byHand.ID, people[1:]},
				{"their issue in another team", elsewhere, leaves.ID, people},
			} {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.url+"/api/issue-records/"+want.issue, nil, "", http.StatusOK)
				assignee := ""
				if issue.Assignee != nil {
					assignee = issue.Assignee.ID
				}
				if assignee != want.assignee {
					t.Errorf("%s: assignee %q, want %q", want.name, assignee, want.assignee)
				}
				for _, id := range people {
					if slices.Contains(issue.SubscriberIDs, id) != slices.Contains(want.followers, id) {
						t.Errorf("%s: followers %v, want %v among %v", want.name, issue.SubscriberIDs, want.followers, people)
						break
					}
				}
			}
		})
	}
}
