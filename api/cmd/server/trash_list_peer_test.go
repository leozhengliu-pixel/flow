package main

import (
	"encoding/json"
	"fmt"
	"net/http"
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

func TestTrashWindowBudgetDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	key := p.data.Workspace.URLKey
	newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	// The backing slice alone crosses the window allowance before any
	// entry is projected. Use the identical generation for both reads.
	rowWork := 3*int(reflect.TypeFor[domain.TrashEntry]().Size()) + 256
	count := (128<<20)/rowWork + 1
	if err := p.peer.store.EditInstalledMetadataFixtureForTesting(t.Context(), key, []string{"trash"}, func(data *domain.Bootstrap) {
		data.Trash = make([]domain.TrashEntry, count)
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/resource-windows/trash?collection=trash&limit=50"
	installed, pinned := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/resource-windows/trash", func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(issueReadSnapshotKey{}) != nil {
			pinned++
		} else {
			installed++
		}
		p.peer.scaleTrash(w, r)
	})
	handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
	base := browserPeerGET(t, p, handler, p.admin, path)
	defer holdRouteRefresh(t, p.peer, key)()
	got := browserPeerGET(t, p, handler, p.admin, path)
	if installed != 1 || pinned != 1 || base.Code != http.StatusNotFound || got.Code != base.Code ||
		got.Body.String() != base.Body.String() || got.Header().Get("Retry-After") != "" {
		t.Fatalf("rows=%d installed=%d pinned=%d statuses=%d/%d", count, installed, pinned, base.Code, got.Code)
	}
}
