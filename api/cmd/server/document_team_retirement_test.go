package main

import (
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Archive a team with both a live and a deleted document. The administrator
// who deleted the second document leaves before we check the two accounts.
func TestDocumentRetiredTeamAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	join := func(name string) (linkEditor, domain.User) {
		client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("retired-")+"@example.test", "admin", f.public)
		return linkEditor{f, client, ""}, user
	}
	outside, _ := join("Outside")
	deleter, user := join("Deleted it")
	teams := f.host.URL + "/api/workspaces/" + f.key + "/teams"
	for _, test := range []struct {
		name, key        string
		private, removed bool
	}{
		{"Public", "PUB", false, false}, {"Private", "SEC", true, false}, {"Removed", "GON", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			team := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"key": test.key, "name": test.name + " group", "private": test.private}, "", http.StatusCreated)
			membership := func(joined bool) {
				if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, team.ID, user.ID, "member", joined); err != nil {
					t.Fatal(err)
				}
			}
			membership(true)
			create := func(title string) string {
				return authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"teamIds": []string{team.ID}, "title": title, "content": "First"}, f.key, http.StatusCreated).ID
			}
			title := "Retirement" + test.name
			live := create(title)
			f.patch(t, "/api/documents/"+live, map[string]any{"content": "Second"})
			deleted := []string{create("One"), create("Two"), create("Restore one"), create("Restore two")}
			if test.removed {
				project := f.project(t, "Project of the removed team", team.ID)
				for _, title := range []string{"Linked one", "Linked two"} {
					doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": title, "projectIds": []string{project}}, f.key, http.StatusCreated)
					deleted = append(deleted, doc.ID)
				}
			}
			for _, id := range deleted {
				authRequest[any](t, deleter.client, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
			}
			entries := map[string]string{}
			for _, item := range f.bootstrap(t).Trash {
				entries[item.ResourceID] = item.ID
			}
			membership(false)
			authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+team.ID, nil, "", http.StatusNoContent)
			if test.removed {
				if err := f.peers.servers[0].purgeTeam(t.Context(), f.key, team.ID); err != nil {
					t.Fatal(err)
				}
			}
			visible := !test.private || test.removed
			for i, caller := range []linkEditor{outside, deleter} {
				t.Run([]string{"administrator", "deleter"}[i], func(t *testing.T) {
					path := "/api/documents/" + live
					for _, route := range []string{path, path + "/history", "/api/documents", "/api/search?q=" + title + "&types=document"} {
						code, body := caller.send(t, http.MethodGet, route, nil)
						point := strings.HasPrefix(route, path)
						found := code == http.StatusOK && (point || strings.Contains(body, live))
						t.Logf("CHECK %s status=%d visible=%t", route, code, found)
						want := visible && !strings.HasPrefix(route, "/api/search")
						if found != want || !point && code != http.StatusOK || point && !want && code != http.StatusNotFound && code != http.StatusForbidden {
							t.Errorf("%s status %d, visible %t, want visible %t", route, code, found, want)
						}
					}
					id := deleted[i]
					entry := entries[id]
					if entry == "" {
						t.Fatal("missing entry before archive")
					}
					list := func() bool {
						data := authRequest[domain.Bootstrap](t, caller.client, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.key, http.StatusOK)
						for _, item := range data.Trash {
							if item.ID == entry {
								return true
							}
						}
						return false
					}
					listed := list()
					t.Logf("CHECK listed=%t", listed)
					if listed != (visible || i == 1) {
						t.Errorf("trash list contains entry: %t", listed)
					}
					code, _ := caller.send(t, http.MethodDelete, "/api/trash/"+entry, nil)
					t.Logf("CHECK purge=%d", code)
					if visible && code != http.StatusNoContent || !visible && code != http.StatusForbidden && code != http.StatusNotFound {
						t.Errorf("permanent deletion returned %d", code)
					}
					if list() != (listed && !visible) {
						t.Error("unexpected trash after permanent deletion")
					}
					if test.removed {
						entry := entries[deleted[i+4]]
						if code, _ := caller.send(t, http.MethodDelete, "/api/trash/"+entry, nil); code != http.StatusNoContent {
							t.Errorf("permanent deletion of project document returned %d", code)
						}
					}
					restore := deleted[i+2]
					code, _ = caller.send(t, http.MethodPost, "/api/documents/"+restore+"/restore", nil)
					if visible && code != http.StatusOK || !visible && code != http.StatusForbidden {
						t.Errorf("restore returned %d", code)
					}
				})
			}
		})
	}
}
