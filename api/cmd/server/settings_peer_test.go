package main

import (
	"fmt"
	"net/http"
	"testing"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
)

func TestCodingPanelsDuringPeerLag(t *testing.T) {
	for _, path := range []string{"/api/coding/settings", "/api/coding/models", "/api/coding/environments"} {
		t.Run(path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			config := appconfig.CodingConfig{LLM: appconfig.CodingLLMConfig{OpenSourceModels: []string{"panel-model"}}}
			p.service.initCoding(config)
			p.peer.initCoding(config)
			var handle http.HandlerFunc
			want := "panel-model"
			switch path {
			case "/api/coding/settings":
				handle = p.peer.getCodingSettings
				if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.settings", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.CodingAgentSettings.Model = want
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "/api/coding/models":
				handle = p.peer.listCodingModels
			case "/api/coding/environments":
				handle = p.peer.listCodingEnvironments
				want = panelSnapshot(t, p.scalePlatformFixture, user.ID).EnvironmentID
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, clients[0], path, want)
			comparePeerDetails(t, p, handler, clients, path)
			if path == "/api/coding/environments" {
				comparePeerDetails(t, p, handler, clients, path+"?archived=true")
			}
			revokeBrowserPeerRead(t, p, clients[0], user, path, path, handle, want)
		})
	}
}

func TestAgentHistoryDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	id := seedPeerConversation(t, p.repository, p.data.Workspace.URLKey, user.ID)
	const path = "/api/agent/sessions"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, id, "Removed turn", "Earlier answer.")
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listAgentSessions, id)
}

func TestReviewPagesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	key := p.data.Workspace.URLKey
	hidden := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Team review", "teamId": p.private}, key, 201)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.reviews", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = []domain.CodeReview{{ID: "private-review", IssueIDs: []string{hidden.ID}}}
		for i := range 51 {
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: fmt.Sprintf("review-%02d", i)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/reviews"
	handler := holdBrowserPeer(t, p)
	first := checkBrowserPeerPage(t, p, handler, clients[0], path, "review-00", "private-review", "review-50")
	cursor := first.Header().Get("X-Next-Cursor")
	if cursor == "" || cursor != browserPeerGET(t, p, p.host.Config.Handler, clients[0], path).Header().Get("X-Next-Cursor") {
		t.Fatal("review continuation differs from installed page")
	}
	next := path + "?cursor=" + cursor
	checkBrowserPeerPage(t, p, handler, clients[0], next, "review-50")
	comparePeerDetails(t, p, handler, clients, path, next)
	revokeBrowserPeerRead(t, p, clients[0], user, path, next, p.peer.listReviews, "review-50")
}

func TestLoopTemplatesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	const path = "/api/loop-templates"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, loopTemplates[0].ID)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listLoopTemplates, loopTemplates[0].ID)
}
