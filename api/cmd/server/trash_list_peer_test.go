package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTrashListDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	installBrowserPrincipals(t, p)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.trash", "", nil, func(data *domain.Bootstrap) error {
		at := time.Now().UTC()
		data.Trash = nil
		for i := range 52 {
			id := fmt.Sprintf("removed-%02d", i)
			team, actor := p.data.Teams[0].ID, user
			if i == 51 {
				team, actor = p.private, p.data.Viewer
			}
			doc := domain.Document{ID: id, Title: id, TeamIDs: []string{team}, Creator: actor}
			raw, _ := json.Marshal(doc)
			data.Trash = append(data.Trash, domain.TrashEntry{ID: id, ResourceType: "document", ResourceID: id, Title: id, TeamIDs: doc.TeamIDs, Payload: raw, DeletedBy: actor, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30), Links: &domain.TrashLinks{}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	const path = "/api/resource-windows/trash?collection=trash&limit=50"
	first := decodeRecorder[store.RecordPage](t, checkBrowserPeerPage(t, p, handler, clients[0], path, "removed-00", "removed-50", "removed-51"), 200)
	if !first.HasMore || first.Next == "" || len(first.Items) != 50 {
		t.Fatal("missing trash continuation")
	}
	next := path + "&cursor=" + first.Next
	checkBrowserPeerPage(t, p, handler, clients[0], next, "removed-50", "removed-00", "removed-51")
	// Each seal has a fresh nonce. Compare every other field and use
	// the installed continuation on the lagging server as well.
	for i, client := range clients {
		base := decodeRecorder[store.RecordPage](t, browserPeerGET(t, p, p.host.Config.Handler, client, path), 200)
		got := decodeRecorder[store.RecordPage](t, browserPeerGET(t, p, handler, client, path), 200)
		if base.Next != "" {
			comparePeerDetails(t, p, handler, clients[i:i+1], path+"&cursor="+base.Next)
		}
		if (base.Next == "") != (got.Next == "") {
			t.Fatal("different continuations")
		}
		base.Next, got.Next = "", ""
		if !reflect.DeepEqual(base, got) {
			t.Fatalf("trash differs for viewer %d", i)
		}
	}
	comparePeerDetails(t, p, handler, clients[:1], next)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/resource-windows/trash", path, p.peer.scaleTrash, "removed-00")
}
