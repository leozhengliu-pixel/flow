package main

import (
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func seedDocumentPanels(t *testing.T, p syncChangesPair, viewer string) {
	t.Helper()
	seedHistoryDocument(t, p, viewer, true)
}

func seedHistoryDocument(t *testing.T, p syncChangesPair, viewer string, restricted bool) {
	t.Helper()
	const id = "panel-doc"
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.document", id, nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Documents = append(data.Documents, domain.Document{ID: id, Title: "Panel", Creator: data.Viewer, Restricted: restricted, TeamIDs: []string{p.data.Teams[0].ID}, CreatedAt: now, UpdatedAt: now,
			Revisions:   []domain.DocumentRevision{{ID: "panel-revision", DocumentID: id, Title: "Earlier", Content: "Earlier content", Author: data.Viewer, CreatedAt: now}},
			Permissions: []domain.DocumentPermission{{ID: "panel-grant", DocumentID: id, SubjectType: "user", SubjectID: viewer, Role: "viewer", CreatedAt: now, UpdatedAt: now}},
		})
		if !restricted {
			data.Documents[len(data.Documents)-1].Permissions = nil
		}
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		data.Comments[id] = []domain.Comment{{ID: "panel-comment", Body: "Current discussion", User: data.Viewer, CreatedAt: now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDocumentPanelsDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		tail, want string
		handle     func(*server, http.ResponseWriter, *http.Request)
	}{
		{"comments", "panel-comment", (*server).listDocumentComments},
		{"permissions", "panel-grant", (*server).listDocumentPermissions},
	} {
		t.Run(tc.tail, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			installBrowserPrincipals(t, p)
			seedDocumentPanels(t, p, user.ID)
			handler := holdBrowserPeer(t, p)
			path := "/api/documents/panel-doc/" + tc.tail
			checkBrowserPeerPage(t, p, handler, clients[0], path, tc.want)
			comparePeerDetails(t, p, handler, clients, path)
			revokeBrowserPeerRead(t, p, clients[0], user, "/api/documents/{id}/"+tc.tail, path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, tc.want)
		})
	}
}

func TestDocumentPanelsWaitForInstallation(t *testing.T) {
	for tail, want := range map[string]string{"comments": "panel-comment", "permissions": "panel-grant"} {
		t.Run(tail, func(t *testing.T) {
			checkBrowserInstall(t, "/api/documents/panel-doc/"+tail, want)
		})
	}
}
