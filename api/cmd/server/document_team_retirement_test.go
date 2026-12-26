package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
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

// A retired team takes documents from its members only.
func TestDocumentIntoARetiredTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	client, _ := f.join(t, "Outside", "member", f.public)
	team := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"key": "OLD", "name": "Old group"}, "", http.StatusCreated)
	project := f.project(t, "Old project", team.ID)
	document := authRequest[domain.Document](t, client, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Own", "teamIds": []string{f.public}}, f.key, http.StatusCreated).ID
	if err := f.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), f.key, "test.retire", "", nil, func(data *domain.Bootstrap) error {
		at := time.Now().UTC()
		for i := range data.Teams {
			if data.Teams[i].ID == team.ID {
				data.Teams[i].RetiredAt = &at
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{`"teamIds":["` + team.ID + `"]`, `"projectIds":["` + project + `"]`} {
		if w := f.serve(t.Context(), client, "", http.MethodPost, "/api/documents", `{"title":"New",`+target+`}`); w.Code != http.StatusForbidden {
			t.Errorf("create with %s: status %d %s", target, w.Code, w.Body)
		}
		if w := f.serve(t.Context(), client, "", http.MethodPatch, "/api/documents/"+document, `{`+target+`}`); w.Code != http.StatusForbidden {
			t.Errorf("move with %s: status %d %s", target, w.Code, w.Body)
		}
		if w := f.serve(t.Context(), f.admin, "", http.MethodPost, "/api/documents", `{"title":"Member",`+target+`}`); w.Code != http.StatusCreated {
			t.Errorf("a member's document with %s: status %d %s", target, w.Code, w.Body)
		}
	}
}

// These creators keep the owner grant set at creation or when the sharing
// list is cleared. A co-owner can also lower the stored grant. Deletion
// preserves the grant in effect at that time.
func TestDocumentCreatorTrashAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	root := f.host.URL
	teams := root + "/api/workspaces/" + f.key + "/teams"
	for _, test := range []struct {
		name, key string
		private   bool
	}{
		{"archived public", "PUB", false},
		{"removed", "GON", false},
		{"archived private", "PVT", true},
		{"left private team", "LEFT", true},
		{"demoted administrator", "DEM", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			team := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": test.name, "key": test.key, "private": test.private}, "", http.StatusCreated)
			role := "member"
			if test.key == "DEM" {
				role = "admin"
			}
			client, creator := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Creator", idgen.New("creator-")+"@example.test", role, f.public, team.ID)
			project := f.project(t, "Project "+test.key, team.ID)
			// One live copy, one for each restore route and one for permanent deletion.
			var docs [2][4]string
			for i, link := range []string{"direct", "inherited"} {
				input := map[string]any{"title": "Plan " + link, "teamIds": []string{team.ID}}
				if i == 1 {
					input = map[string]any{"title": "Plan " + link, "projectIds": []string{project}}
				}
				for j := range docs[i] {
					doc := authRequest[domain.Document](t, client, http.MethodPost, root+"/api/documents", input, f.key, http.StatusCreated)
					if doc.Creator.ID != creator.ID || i == 0 && !slices.Contains(doc.TeamIDs, team.ID) || i == 1 && (len(doc.TeamIDs) != 0 || !slices.Contains(doc.InheritedTeamIDs, team.ID)) {
						t.Fatalf("unexpected %s document", link)
					}
					docs[i][j] = doc.ID
					path := root + "/api/documents/" + doc.ID
					if test.key != "LEFT" && test.key != "DEM" {
						authRequest[any](t, client, http.MethodPut, path+"/permissions", map[string]any{"permissions": []domain.DocumentPermission{}}, f.key, http.StatusOK)
					}
					if j != 0 {
						authRequest[any](t, client, http.MethodDelete, path, nil, f.key, http.StatusNoContent)
					}
				}
			}
			switch test.key {
			case "LEFT":
				if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, team.ID, creator.ID, "member", false); err != nil {
					t.Fatal(err)
				}
			case "DEM":
				if err := f.repository.UpdateMemberRole(t.Context(), f.data.Workspace.ID, creator.ID, "member"); err != nil {
					t.Fatal(err)
				}
			default:
				authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+team.ID, nil, "", http.StatusNoContent)
				if test.key == "GON" {
					if err := f.peers.servers[0].purgeTeam(t.Context(), f.key, team.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			data := authRequest[domain.Bootstrap](t, client, http.MethodGet, root+"/api/bootstrap", nil, f.key, http.StatusOK)
			if data.ViewerRole != "member" {
				t.Fatalf("creator role %q", data.ViewerRole)
			}
			if test.key == "LEFT" && slices.ContainsFunc(data.TeamMembers, func(m domain.TeamMember) bool { return m.UserID == creator.ID && m.TeamID == team.ID }) {
				t.Fatal("creator still in team")
			}
			trash := func(t *testing.T, id string) string {
				t.Helper()
				for _, entry := range data.Trash {
					if entry.ResourceID != id {
						continue
					}
					doc := decodeInto[domain.Document](t, entry.Payload)
					if doc.ID != id || doc.Creator.ID != creator.ID || !slices.ContainsFunc(doc.Permissions, func(g domain.DocumentPermission) bool {
						return g.SubjectType == "user" && g.SubjectID == creator.ID && g.Role == "owner"
					}) {
						t.Fatal("missing creator owner grant in trash")
					}
					return root + "/api/trash/" + entry.ID
				}
				t.Fatal("missing deleted document")
				return ""
			}
			for i, link := range []string{"direct", "inherited"} {
				t.Run(link, func(t *testing.T) {
					live := root + "/api/documents/" + docs[i][0]
					authRequest[domain.Document](t, client, http.MethodGet, live, nil, f.key, http.StatusOK)
					authRequest[any](t, client, http.MethodPatch, live, map[string]any{"title": "Revised"}, f.key, http.StatusOK)
					authRequest[any](t, client, http.MethodDelete, live, nil, f.key, http.StatusNoContent)
					authRequest[any](t, client, http.MethodDelete, trash(t, docs[i][3]), nil, f.key, http.StatusNoContent)
					for j, id := range docs[i][1:3] {
						path := root + "/api/documents/" + id
						entry := trash(t, id)
						if doc := authRequest[domain.Document](t, client, http.MethodGet, path, nil, f.key, http.StatusOK); doc.DeletedAt == nil {
							t.Fatal("expected a deleted document")
						}
						restore := path
						if j == 1 {
							restore = entry
						}
						authRequest[any](t, client, http.MethodPost, restore+"/restore", nil, f.key, http.StatusOK)
						if doc := authRequest[domain.Document](t, client, http.MethodGet, path, nil, f.key, http.StatusOK); doc.ID != id || doc.DeletedAt != nil {
							t.Fatal("expected the restored document")
						}
					}
				})
			}
		})
	}
}
