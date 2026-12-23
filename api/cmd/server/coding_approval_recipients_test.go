package main

import (
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A request to approve a coding session reaches the people who may approve it
// and can open its issue, or its team's content when it has no issue. Without
// either it reaches everybody with a coding role. It never reaches the
// applications that work in the team.
func TestCodingApprovalReachesOnlyPeopleWithAccess(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newIssueRecipientsFixture(t, repo)
			_, member := f.join(t, f.url, f.admin, "Member", "member", f.open.ID, f.closed.ID)
			_, removed := f.join(t, f.url, f.admin, "Removed", "member", f.open.ID, f.closed.ID)
			_, outsider := f.join(t, f.url, f.admin, "Outsider", "member", f.open.ID)
			_, guest := f.join(t, f.url, f.admin, "Guest", "guest", f.closed.ID)
			authRequest[any](t, f.admin, http.MethodPut, f.url+"/api/workspaces/test-workspace/teams/"+f.closed.ID+"/members/"+removed.ID, map[string]any{"member": false}, "", http.StatusNoContent)
			app, err := repo.InstallApplication(store.WithColdWork(t.Context(), "fixture"), f.key, domain.ApplicationInstallation{ClientID: "approvals-" + f.key, Name: "Approvals", InstalledBy: f.users[0].ID, Active: true, TeamIDs: []string{f.closed.ID}, Scopes: []string{"read", "write"}}, "")
			if err != nil {
				t.Fatal(err)
			}
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Needs code", "teamId": f.closed.ID}, "", http.StatusCreated)

			people := []struct {
				name string
				user domain.User
			}{{"member", member}, {"removed", removed}, {"outsider", outsider}, {"guest", guest}, {"application", app.User()}}
			notifier := &codingTriggerNotifier{s: &server{store: repo, uploadPath: t.TempDir()}}
			for _, test := range []struct {
				name, issue, team string
				want              []string
			}{
				{"issue and team", issue.ID, f.closed.ID, []string{"member"}},
				{"team without an issue", "", f.closed.ID, []string{"member"}},
				{"issue without a team", issue.ID, "", []string{"member"}},
				{"neither", "", "", []string{"member", "removed", "outsider"}},
			} {
				session := domain.CodingSession{ID: "session " + test.name + f.key, WorkspaceKey: f.key, IssueID: test.issue}
				request := coding.TriggerStartRequest{WorkspaceKey: f.key, IssueID: test.issue, TeamID: test.team, Title: "Needs code", Prompt: "Do it"}
				for range 2 { // A retry tells nobody twice.
					if err := notifier.notifyApprovers(t.Context(), session, request, "an external source"); err != nil {
						t.Fatal(err)
					}
				}
				for _, person := range people {
					page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: f.key, UserID: person.user.ID, Limit: 100})
					if err != nil {
						t.Fatal(err)
					}
					told := 0
					for _, item := range page.Notifications {
						if item.ID == "notification_coding_approval_"+session.ID+"_"+person.user.ID {
							told++
						}
					}
					want := 0
					if slices.Contains(test.want, person.name) {
						want = 1
					}
					if told != want {
						t.Errorf("%s: %s got %d requests, want %d", test.name, person.name, told, want)
					}
				}
			}
		})
	}
}
