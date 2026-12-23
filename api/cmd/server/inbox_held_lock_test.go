package main

import (
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A browser opens the Inbox on servers that share Redis while a write holds the
// workspace. The second server has not heard of the last change.
func TestInboxListWhileAWriteHoldsTheWorkspace(t *testing.T) {
	p := newNoticePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Inbox reader", idgen.New("inbox-held-")+"@example.com", "member")
	_, _, other := p.inboxNotices(t, user)
	list := func(when, host string) {
		t.Helper()
		page := authRequest[store.NotificationPage](t, client, http.MethodGet, host+"/api/notifications?limit=100", nil, p.workspace, http.StatusOK)
		if len(page.Notifications) != 1 || page.Notifications[0].ID != other || page.UnreadCount != 1 {
			t.Errorf("%s: %d notifications, %d unread, want only %s", when, len(page.Notifications), page.UnreadCount, other)
		}
	}
	list("free workspace", p.peers.first.URL)

	p.peers.deafen[1]()
	p.seed(t, func(data *domain.Bootstrap) { data.Workspace.Name += " (renamed)" })
	if state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace); err != nil || state.Current {
		t.Fatalf("the second server must be behind: %+v %v", state, err)
	}
	held, release, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		written <- p.peers.servers[0].coordinator.WithWorkspaceLock(t.Context(), p.workspace, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-written:
		t.Fatalf("the write did not get the workspace: %v", err)
	}
	list("held workspace", p.peers.first.URL)
	list("held workspace, server that was behind", p.peers.second.URL)
	close(release)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
}
