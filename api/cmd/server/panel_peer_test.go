package main

import (
	"testing"
	"time"
)

func TestAccountExportsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	item, _, err := p.repository.CreatePersonalDataExport(t.Context(), user.ID, time.Now().UTC(), personalDataExportWindow, personalDataExportLimit)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/account/data-exports"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, item.ID)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listPersonalDataExports, item.ID)
}
