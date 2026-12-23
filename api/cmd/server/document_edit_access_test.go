package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// documentStrangers are people whose role or team no longer opens a document of
// a private team: an admin outside the team, and a member of an archived team
// that may edit the document.
func documentStrangers(t *testing.T, f initiativeLinkFixture) map[string]struct {
	client   *http.Client
	user     domain.User
	document string
} {
	t.Helper()
	admin, adminUser := f.join(t, "Admin outside", "admin", f.public)
	former, formerUser := f.join(t, "Archived member", "member", f.public)
	ofTeam := func() string {
		return f.document(t, map[string]any{"title": "Kept", "content": "Kept text", "teamIds": []string{f.private}})
	}
	granted := ofTeam()
	archived := f.newTeam(t, map[string]any{"private": true})
	if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, archived, formerUser.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+granted+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "team", "subjectId": archived, "role": "editor"}}}, f.key, http.StatusOK)
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+archived, nil, "", http.StatusNoContent)
	return map[string]struct {
		client   *http.Client
		user     domain.User
		document string
	}{
		"an admin outside the team":    {admin, adminUser, ofTeam()},
		"a member of an archived team": {former, formerUser, granted},
	}
}

// Moving, archiving or marking a document asks for the access that reading it
// asks for, and so does a text that is saved while the document is open.
func TestDocumentEditOutsideItsTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	for name, stranger := range documentStrangers(t, f) {
		t.Run(name, func(t *testing.T) {
			path := "/api/documents/" + stranger.document
			before := f.storedDocument(t, stranger.document)
			bodies := []string{`{"teamIds":[]}`, `{"archived":true}`, `{"icon":"Document"}`, `{"title":"Changed","icon":"Document"}`}
			if name == "an admin outside the team" {
				bodies = append(bodies, `{"title":"Changed"}`, `{"content":"Changed text"}`)
			}
			for _, body := range bodies {
				if w := f.serve(t.Context(), stranger.client, "", http.MethodPatch, path, body); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "Kept") {
					t.Errorf("%s: %d %s", body, w.Code, w.Body)
				}
			}
			_, seed := encodeBodyTestState(t, "Kept text")
			collaboration := firstNonEmpty(before.CollaborationID, before.ID)
			if err := f.peers.stores[0].RegisterDocumentBodyGeneration(t.Context(), f.key, before.ID, collaboration, seed); err != nil {
				t.Fatal(err)
			}
			if w := f.serve(t.Context(), stranger.client, "", http.MethodPatch, path, `{"content":"Changed text"}`); w.Code != http.StatusForbidden {
				t.Errorf("text of the open document: %d %s", w.Code, w.Body)
			}
			if after := f.storedDocument(t, stranger.document); after.Version != before.Version || after.Title != "Kept" || after.Content != before.Content || len(after.TeamIDs) != 1 {
				t.Errorf("stored version %d after %d: %q %q %v", after.Version, before.Version, after.Title, after.Content, after.TeamIDs)
			}
		})
	}
	id := f.document(t, map[string]any{"title": "Moves", "teamIds": []string{f.private}})
	if w := f.serve(t.Context(), f.admin, "", http.MethodPatch, "/api/documents/"+id, `{"teamIds":[],"icon":"Document"}`); w.Code != http.StatusOK {
		t.Errorf("an admin in the team: %d %s", w.Code, w.Body)
	}
}

// An editor socket checks a person's role again when the policy moves. It
// refuses whom it would not have let join.
func TestDocumentSocketRoleOutsideItsTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	for name, stranger := range documentStrangers(t, f) {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/realtime/socket", nil)
			joins, _, err := s.socketDocumentRole(r.WithContext(context.WithValue(t.Context(), authUserContextKey{}, stranger.user)), f.key, stranger.document)
			if joins != "" && joins != "none" {
				t.Errorf("joins with the role %q (%v)", joins, err)
			}
			head, err := s.documentBodyHead(t.Context(), f.key, stranger.document, stranger.user.ID, nil)
			if err != nil || head.collaboration != "" || head.role != "" {
				t.Errorf("stays with the role %q (%v)", head.role, err)
			}
		})
	}
	id := f.document(t, map[string]any{"teamIds": []string{f.private}})
	if head, err := s.documentBodyHead(t.Context(), f.key, id, f.data.Viewer.ID, nil); err != nil || !canEditDocument(head.role) {
		t.Errorf("an admin in the team has the role %q (%v)", head.role, err)
	}
}
