package main

import (
	"flow/api/internal/domain"
	"testing"
)

func seedInitiativePanel(t *testing.T, p syncChangesPair) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.initiative", "panel-initiative", nil, func(data *domain.Bootstrap) error {
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "panel-initiative", Name: "Current initiative", LeadTeamID: p.data.Teams[0].ID, Creator: data.Viewer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInitiativeDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedInitiativePanel(t, p)
	handler := holdBrowserPeer(t, p)
	const path = "/api/initiatives/panel-initiative"
	checkBrowserPeerPage(t, p, handler, clients[0], path, "Current initiative")
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/initiatives/{id}", path, p.peer.getInitiativeRecord, "Current initiative")
}
