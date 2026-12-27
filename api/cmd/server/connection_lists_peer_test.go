package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestConnectionListsDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		path, want string
		handle     func(*server, http.ResponseWriter, *http.Request)
	}{
		{"/api/integrations", "current-connection", (*server).listIntegrations},
		{"/api/push-subscriptions", "current-endpoint", (*server).listPushSubscriptions},
	} {
		t.Run(tc.path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			installBrowserPrincipals(t, p)
			if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.connections", "", nil, func(data *domain.Bootstrap) error {
				data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "current-connection", Provider: chatPersonalProviders()[0], ConnectedBy: user.ID, Name: "Connected", Channels: []string{}, Scopes: []string{}})
				data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "current-endpoint", UserID: user.ID, Endpoint: "https://example.test/reader", Enabled: true}, domain.PushSubscription{ID: "other-endpoint", UserID: p.data.Viewer.ID, Endpoint: "https://example.test/other", Enabled: true})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, clients[0], tc.path, tc.want, "other-endpoint")
			comparePeerDetails(t, p, handler, clients, tc.path)
			revokeBrowserPeerRead(t, p, clients[0], user, tc.path, tc.path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, tc.want)
		})
	}
}
