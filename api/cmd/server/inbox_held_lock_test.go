package main

import (
	"net/http"
	"strings"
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

// A stream names a new notification only when its recipient can open what it is
// about, as the Inbox does.
func TestCreatedNotificationFollowsAccess(t *testing.T) {
	p := newNoticePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Inbox reader", idgen.New("inbox-created-")+"@example.com", "member")
	issue, now := p.issue(t, noticeMarker, "private", p.data.Viewer), time.Now().UTC()
	document := domain.Document{ID: idgen.New("notice_document_"), Title: noticeMarker, Creator: p.data.Viewer, TeamIDs: []string{issue.Team.ID}, CreatedAt: now, UpdatedAt: now}
	document.SlugID = document.ID
	p.seed(t, func(data *domain.Bootstrap) { data.Documents = append(data.Documents, document) })
	streams := map[string]*inboxStream{}
	for _, mode := range []string{"", "?sync=2"} {
		streams[mode] = openInboxStream(t, client, p.peers.first.URL, p.workspace, mode)
	}
	// Signals of one write go out in the order of their IDs.
	hiddenIssue, hiddenDocument, open := idgen.New("created_a_"), idgen.New("created_b_"), idgen.New("created_c_")
	p.seed(t, func(data *domain.Bootstrap) {
		for _, notice := range []domain.Notification{
			{ID: hiddenIssue, Type: "comment", Category: "comments", SourceType: "issue", SourceID: issue.ID, IssueID: issue.ID},
			{ID: hiddenDocument, Type: "documentMention", Category: "mentions", SourceType: "document", SourceID: document.ID, Title: noticeMarker},
			{ID: open, Type: "integration", Category: "integrations", SourceType: "integration", SourceID: "connection", Title: "Connected"},
		} {
			notice.RecipientID, notice.Actor, notice.CreatedAt, notice.UpdatedAt = user.ID, data.Viewer, now, now
			data.Notifications = append(data.Notifications, notice)
		}
	})
	for mode, stream := range streams {
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(stream.String(), open); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("stream %q does not name the open notification", mode)
			}
		}
		for name, id := range map[string]string{"issue": hiddenIssue, "document": hiddenDocument} {
			if strings.Contains(stream.String(), id) {
				t.Errorf("stream %q names the notification about a hidden %s", mode, name)
			}
		}
	}
}
