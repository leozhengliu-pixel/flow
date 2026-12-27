package main

import (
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
