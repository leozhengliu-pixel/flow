package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestTeamPanelsDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		tail, want string
		handle     func(*server, http.ResponseWriter, *http.Request)
	}{
		{"settings", "Current description", (*server).getTeamSettings},
		{"recurring-issues", "Weekly report", (*server).listTeamRecurringIssues},
	} {
		t.Run(tc.tail, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			installBrowserPrincipals(t, p)
			team, key := p.data.Teams[0].ID, p.data.Workspace.URLKey
			path := "/api/teams/" + team + "/" + tc.tail
			if tc.tail == "settings" {
				if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.teams", team, nil, func(data *domain.Bootstrap) error {
					if data.TeamSettings == nil {
						data.TeamSettings = map[string]domain.TeamSettings{}
					}
					settings := data.TeamSettings[team]
					settings.TeamID, settings.Description = team, tc.want
					data.TeamSettings[team] = settings
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				authRequest[recurringIssueCreateResponse](t, p.admin, "POST", p.host.URL+path, map[string]any{"title": tc.want, "dueDate": "2030-10-10", "recurrence": "FREQ=WEEKLY"}, key, 201)
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, clients[0], path, tc.want)
			comparePeerDetails(t, p, handler, clients, path, "/api/teams/"+p.private+"/"+tc.tail, "/api/teams/"+p.data.Teams[0].Key+"/"+tc.tail)
			revokeBrowserPeerRead(t, p, clients[0], user, "/api/teams/{id}/"+tc.tail, path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, tc.want)
		})
	}
}
