package main

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// An open description ends when its session is older than the workspace
// allows, as the same session's requests are refused from then on. Only a
// request ends the session itself.
func TestCollaborationSocketFollowsSessionDuration(t *testing.T) {
	const age = 10 * 24 * time.Hour
	for _, test := range []struct {
		name string
		// shorten sets the workspace's duration, grow makes the session older.
		steps func(shorten, grow, sweep func())
	}{
		{"the duration is shortened", func(shorten, grow, _ func()) { grow(); shorten() }},
		{"the session grows older", func(shorten, grow, sweep func()) { shorten(); grow(); sweep() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			peers := newPeerServers(t)
			fixture := newIssueAccessFixture(t, peers.first.URL, peers.second.URL, issueAccessSetup{role: "member", inTeam: true})
			origin, _ := url.Parse(peers.first.URL)
			token := ""
			for _, cookie := range fixture.member.Jar.Cookies(origin) {
				if cookie.Name == sessionCookieName {
					token = cookie.Value
				}
			}
			test.steps(func() {
				if err := peers.stores[1].MutateWorkspace(workspaceFixtureContext(t.Context()), "test-workspace", "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.SessionDurationDays = 7
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}, func() {
				if err := peers.stores[0].BackdateSessionForTesting(t.Context(), token, age); err != nil {
					t.Fatal(err)
				}
			}, func() { peers.servers[0].queueAllSocketAccessChecks() })
			expectDocumentRevoked(t, fixture.socket, fixture.documentID)
			expectNoEditsAccepted(t, fixture)
			// The session is the account's: other workspaces go on with it.
			if valid, err := peers.stores[0].SessionValid(t.Context(), token, fixture.memberUser.ID); err != nil || !valid {
				t.Errorf("the check of this workspace's sockets ended the session: valid=%v err=%v", valid, err)
			}
			if status := authRequestStatus(t, fixture.member, http.MethodGet, peers.first.URL+"/api/issue-records", nil, "test-workspace"); status != http.StatusForbidden && status != http.StatusUnauthorized {
				t.Errorf("the session's own request: %d", status)
			}
		})
	}
}
