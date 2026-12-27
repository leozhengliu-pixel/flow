package main

import (
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func seedInitiativePanel(t *testing.T, p syncChangesPair, author domain.User) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.initiative", "panel-initiative", nil, func(data *domain.Bootstrap) error {
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: "panel-initiative", Name: "Current initiative", LeadTeamID: p.data.Teams[0].ID, Creator: data.Viewer,
			Comments: []domain.Comment{{ID: "current-comment", Body: "Current discussion", User: author, CreatedAt: time.Now().UTC()}},
		})
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		if data.InitiativeUpdates == nil {
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		}
		const id = "panel-initiative"
		now := time.Now().UTC()
		for i := range 31 {
			at := now.Add(-time.Duration(i) * time.Hour)
			update := domain.InitiativeUpdate{ID: fmt.Sprintf("panel-update-%02d", i), InitiativeID: id, Body: "Progress", User: author, CreatedAt: at,
				Comments: []domain.Comment{{ID: fmt.Sprintf("reply-%02d", i), Body: "Current reply", User: author, CreatedAt: at}}}
			data.InitiativeUpdates[id] = append(data.InitiativeUpdates[id], update)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInitiativeDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedInitiativePanel(t, p, user)
	handler := holdBrowserPeer(t, p)
	const path = "/api/initiatives/panel-initiative"
	detail := decodeRecorder[domain.Initiative](t, checkBrowserPeerPage(t, p, handler, clients[0], path, "Current initiative"), 200)
	if len(detail.Comments) != 1 || detail.Comments[0].ID != "current-comment" {
		t.Fatal("missing initiative discussion")
	}
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/initiatives/{id}", path, p.peer.getInitiativeRecord, "Current initiative")
}

func TestPulseFeedDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedInitiativePanel(t, p, user)
	handler := holdBrowserPeer(t, p)
	for _, view := range []string{"all", "created"} {
		path := "/api/pulse/feed?view=" + view
		first := decodeRecorder[pulseFeedResponse](t, checkBrowserPeerPage(t, p, handler, clients[0], path+"&limit=30", "panel-update-00", "panel-update-30"), 200)
		if len(first.Items) != 30 || first.NextCursor == "" {
			t.Fatal("missing feed continuation")
		}
		next := path + "&cursor=" + first.NextCursor + "&limit=30"
		checkBrowserPeerPage(t, p, handler, clients[0], next, "panel-update-30", "panel-update-00")
		comparePeerDetails(t, p, handler, clients, path+"&limit=30")
	}
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/pulse/feed", "/api/pulse/feed?view=created&limit=30", p.peer.getPulseFeed, "panel-update-00")
}

func TestInitiativeUpdatesDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedInitiativePanel(t, p, user)
	handler := holdBrowserPeer(t, p)
	const path = "/api/initiatives/panel-initiative/updates"
	const window = path + "?window=1&limit=20"
	checkBrowserPeerPage(t, p, handler, clients[0], path, "reply-30")
	comparePeerDetails(t, p, handler, clients, path)
	first := decodeRecorder[scaleUpdatePage](t, checkBrowserPeerPage(t, p, handler, clients[0], window, "reply-00", "reply-20"), 200)
	if first.Total != 31 || !first.HasMore || first.NextCursor == "" {
		t.Fatal("missing initiative continuation")
	}
	checkBrowserPeerPage(t, p, handler, clients[0], window+"&cursor="+first.NextCursor, "reply-30", "reply-00")
	checkBrowserPeerPage(t, p, handler, clients[0], path+"?window=1&update=panel-update-00", "base64-json")
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/initiatives/{id}/updates", window, p.peer.listInitiativeUpdates, "reply-00")
}
