package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

func panelSnapshot(t *testing.T, p scalePlatformFixture, owner string) domain.CodingEnvironmentSnapshot {
	t.Helper()
	key := p.data.Workspace.URLKey
	env, err := p.repository.CreateCodingEnvironment(t.Context(), domain.CodingEnvironment{
		WorkspaceKey: key, Name: "Build", Repository: "example/build", OwnerIDs: []string{owner},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := domain.CodingEnvironmentSnapshot{ID: idgen.New("build_"), EnvironmentID: env.ID, Status: domain.CodingSnapshotBuilding}
	if err := p.repository.CreateCodingSnapshot(t.Context(), key, snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestCodingSnapshotsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	snapshot := panelSnapshot(t, p.scalePlatformFixture, p.data.Viewer.ID)
	path := "/api/coding/environments/" + snapshot.EnvironmentID + "/snapshots"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, snapshot.ID)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/coding/environments/{id}/snapshots", path, p.peer.listCodingSnapshots, snapshot.ID)
}

func TestCodingSnapshotLogsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, owner := peerReaders(t, p)
	admin, operator := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", p.data.Teams[0].ID)
	key := p.data.Workspace.URLKey
	snapshot := panelSnapshot(t, p.scalePlatformFixture, owner.ID)
	const line = "Preparing dependencies"
	if err := p.repository.AppendCodingSnapshotLog(t.Context(), key, snapshot.ID, []byte(line)); err != nil {
		t.Fatal(err)
	}
	const pattern = "/api/coding/snapshots/{id}/logs"
	path := "/api/coding/snapshots/" + snapshot.ID + "/logs"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, line)
	checkBrowserPeerPage(t, p, handler, admin, path, line)
	comparePeerDetails(t, p, handler, clients, path)
	changeBrowserPeerRead(t, p, admin, pattern, path, p.peer.getCodingSnapshotLogs, line, func() error {
		return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, operator.ID, "member")
	})
	changeBrowserPeerRead(t, p, clients[0], pattern, path, p.peer.getCodingSnapshotLogs, line, func() error {
		_, err := p.repository.UpdateCodingEnvironment(t.Context(), key, snapshot.EnvironmentID, 0, func(env *domain.CodingEnvironment) error {
			env.OwnerIDs = nil
			return nil
		})
		return err
	})
	// The former owner is now a plain workspace member on both servers.
	member := clients[0]
	installed := browserPeerGET(t, p, p.host.Config.Handler, member, path)
	pinned := browserPeerGET(t, p, handler, member, path)
	if pinned.Code != http.StatusForbidden || installed.Code != pinned.Code || !sameBrowserPeerBody(t, installed, pinned) ||
		!strings.Contains(pinned.Body.String(), codingSnapshotAccessDenied) || strings.Contains(pinned.Body.String(), line) {
		t.Fatalf("non-owner log access differs from the expected denial: installed %d, snapshot %d", installed.Code, pinned.Code)
	}
	p.assertBehind(t)
}

func TestCodingEnvironmentDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	snapshot := panelSnapshot(t, p.scalePlatformFixture, p.data.Viewer.ID)
	handler := holdBrowserPeer(t, p)
	proposal := &domain.CodingEnvironmentProposal{SessionID: idgen.New("proposal-"), Explanation: "Install dependencies"}
	if _, err := p.repository.SetCodingEnvironmentProposal(t.Context(), p.data.Workspace.URLKey, snapshot.EnvironmentID, proposal); err != nil {
		t.Fatal(err)
	}
	path := "/api/coding/environments/" + snapshot.EnvironmentID
	checkBrowserPeerPage(t, p, handler, clients[0], path, proposal.SessionID)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/coding/environments/{id}", path, p.peer.getCodingEnvironment, proposal.SessionID)
}

func TestResourcePreferencesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	reader := clients[0]
	key := p.data.Workspace.URLKey
	if err := p.repository.SetTeamMembership(t.Context(), p.data.Workspace.ID, p.private, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	project := authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": "Build", "teamIds": []string{p.private}}, key, 201)
	doc := authRequest[domain.Document](t, reader, "POST", p.host.URL+"/api/documents", map[string]string{"title": "Plans"}, key, 201)
	issue := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Task", "teamId": p.data.Teams[0].ID}, key, 201)
	folder := authRequest[domain.FavoriteFolder](t, reader, "POST", p.host.URL+"/api/favorite-folders", map[string]string{"name": "Build"}, key, 201)
	favorite := authRequest[domain.Favorite](t, reader, "PUT", p.host.URL+"/api/favorites/project/"+project.ID, nil, key, 200)
	sub := authRequest[domain.Subscription](t, reader, "PUT", p.host.URL+"/api/subscriptions/issue/"+issue.ID, map[string]any{"events": []string{"updated"}}, key, 200)
	const path = "/api/resource-preferences"
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.assertBehind(t)
	waited := browserInstallGET(t, p, handler, reader, path)
	if waited.Code != http.StatusOK || !strings.Contains(waited.Body.String(), favorite.ID) || !strings.Contains(waited.Body.String(), sub.ID) {
		t.Fatalf("preferences after joining installation: status %d", waited.Code)
	}
	// The subscription map includes non-favorites, even when the document
	// headers alone would fill the manifest projection budget.
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.preferences", "", nil, func(data *domain.Bootstrap) error {
		for i := range 4096 {
			id := fmt.Sprintf("plans-%04d", i)
			d := domain.Document{ID: id, SlugID: id, Title: id, Creator: user, TeamIDs: []string{p.data.Teams[0].ID}}
			if i == 0 {
				d.SubscriberIDs = []string{user.ID}
			}
			data.Documents = append(data.Documents, d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	// Keep the refresh registered as the new copy becomes available.
	release := holdRouteRefresh(t, p.peer, key)
	page := browserPeerGET(t, p, handler, reader, path)
	release()
	if page.Code != http.StatusOK {
		t.Fatalf("preferences with many documents: status %d", page.Code)
	}
	for _, id := range []string{favorite.ID, folder.ID, sub.ID, doc.ID, `"plans-0000":true`, `"plans-4095":false`} {
		if !strings.Contains(page.Body.String(), id) {
			t.Fatalf("missing preference %q", id)
		}
	}
	comparePeerDetails(t, p, handler, clients, path)
	readAfterChange := func(err error, status int, hidden string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.peer.coordinator.CacheIncr(t.Context(), p.peer.workspaceVersionKey(key)); err != nil {
			t.Fatal(err)
		}
		w := browserPeerGET(t, p, handler, reader, path)
		if w.Code != status || strings.Contains(w.Body.String(), hidden) {
			t.Fatalf("preferences after membership change: status %d, want %d without %q", w.Code, status, hidden)
		}
	}
	readAfterChange(p.repository.SetTeamMembership(t.Context(), p.data.Workspace.ID, p.private, user.ID, "member", false), http.StatusOK, favorite.ID)
	comparePeerDetails(t, p, handler, clients[:1], path)
	readAfterChange(p.repository.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID), http.StatusForbidden, folder.ID)
}
