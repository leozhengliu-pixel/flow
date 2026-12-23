package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
			p := newNoticePeers(t)
			peers, host := p.peers, p.peers.first.URL
			team := p.issue(t, "Team", "public", p.data.Viewer).Team.ID
			member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Editor", idgen.New("editor")+"@example.com", "member", team)
			issue := authRequest[domain.Issue](t, p.admin, http.MethodPost, host+"/api/issues", map[string]any{"title": "Shared description", "teamId": team}, p.workspace, http.StatusCreated)
			socket, _, err := websocket.Dial(t.Context(), strings.Replace(host, "http://", "ws://", 1)+"/api/realtime/socket?workspace="+p.workspace+"&clientId=member", &websocket.DialOptions{HTTPClient: member})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { socket.CloseNow() })
			fixture := issueAccessFixture{issue: issue, documentID: "document_content_" + issue.ID, socket: socket}
			if issue.DocumentContent != nil && issue.DocumentContent.ID != "" {
				fixture.documentID = issue.DocumentContent.ID
			}
			joinIssueDescription(t, socket, issue.ID, fixture.documentID)
			origin, _ := url.Parse(host)
			token := ""
			for _, cookie := range member.Jar.Cookies(origin) {
				if cookie.Name == sessionCookieName {
					token = cookie.Value
				}
			}
			test.steps(func() {
				if err := peers.stores[1].MutateWorkspace(workspaceFixtureContext(t.Context()), p.workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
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
			if valid, err := peers.stores[0].SessionValid(t.Context(), token, user.ID); err != nil || !valid {
				t.Errorf("the check of this workspace's sockets ended the session: valid=%v err=%v", valid, err)
			}
			if status := authRequestStatus(t, member, http.MethodGet, host+"/api/issue-records", nil, p.workspace); status != http.StatusForbidden && status != http.StatusUnauthorized {
				t.Errorf("the session's own request: %d", status)
			}
		})
	}
}
