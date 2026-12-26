package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// openTeam makes a public team that the caller has not joined.
func (f initiativeLinkFixture) openTeam(t *testing.T, settings map[string]any) string {
	t.Helper()
	stamp := idgen.New("")
	team := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Open " + stamp, "key": "O" + stamp[len(stamp)-4:]}, "", http.StatusCreated).ID
	if settings != nil {
		f.patch(t, "/api/teams/"+team+"/settings", settings)
	}
	return team
}

// Who cannot read a document cannot edit it: reading, the settings of the
// document, its title and text, and the editor's connection agree for every
// caller, and a refused edit leaves nothing behind.
func TestDocumentEditAsksForPresentTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	const text = "Text of the team"
	join := func(name, role string, teams ...string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("edits-")+"@example.test", role, teams...)
	}
	outside, outsideUser := join("Admin outside", "admin", f.public)
	inside, insideUser := join("Admin inside", "admin", f.public, f.private)
	former, formerUser := join("Archived member", "member", f.public)
	keyOf := func(client *http.Client) linkEditor {
		return linkEditor{f, http.DefaultClient, authRequest[struct{ Secret string }](t, client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Key", "scopes": []string{"read", "write"}}, f.key, http.StatusCreated).Secret}
	}
	outsideCaller, outsideByKey := linkEditor{f, outside, ""}, keyOf(outside)
	insideCaller, insideByKey := linkEditor{f, inside, ""}, keyOf(inside)
	formerCaller, formerByKey := linkEditor{f, former, ""}, keyOf(former)
	document := func(t *testing.T, client *http.Client, input map[string]any) string {
		t.Helper()
		input["title"], input["content"] = "Title of the team", text
		return authRequest[domain.Document](t, client, http.MethodPost, f.host.URL+"/api/documents", input, f.key, http.StatusCreated).ID
	}
	grant := func(t *testing.T, id, subject, subjectID string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+id+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": subject, "subjectId": subjectID, "role": "editor"}}}, f.key, http.StatusOK)
	}
	ofTeam := func(t *testing.T, team string) string {
		t.Helper()
		return document(t, f.admin, map[string]any{"teamIds": []string{team}})
	}
	ofProject := func(t *testing.T, team string) string {
		t.Helper()
		return document(t, f.admin, map[string]any{"projectIds": []string{f.project(t, "Project of the team", team)}})
	}
	ofIssue := func(t *testing.T, team string) string {
		t.Helper()
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Issue of the team", "teamId": team}, f.key, http.StatusCreated)
		return document(t, f.admin, map[string]any{"issueId": issue.ID})
	}
	// ofArchived creates the document for a private team with the member, if
	// one is given, and then archives the team.
	ofArchived := func(t *testing.T, member string, create func(t *testing.T, team string) string) string {
		t.Helper()
		stamp := idgen.New("")
		teams := f.host.URL + "/api/workspaces/" + f.key + "/teams"
		team := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Archived " + stamp, "key": "A" + stamp[len(stamp)-4:], "private": true}, "", http.StatusCreated).ID
		if member != "" {
			if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, team, member, "member", true); err != nil {
				t.Fatal(err)
			}
		}
		id := create(t, team)
		authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+team, nil, "", http.StatusNoContent)
		return id
	}
	granted := func(t *testing.T, team string) string {
		t.Helper()
		id := ofTeam(t, f.private)
		grant(t, id, "team", team)
		return id
	}
	private := func(create func(t *testing.T, team string) string) func(*testing.T) string {
		return func(t *testing.T) string { return create(t, f.private) }
	}
	archived := func(member string, create func(t *testing.T, team string) string) func(*testing.T) string {
		return func(t *testing.T) string { return ofArchived(t, member, create) }
	}
	for _, test := range []struct {
		name   string
		caller linkEditor
		user   domain.User
		edits  bool
		create func(t *testing.T) string
	}{
		{"an admin outside the team", outsideCaller, outsideUser, false, private(ofTeam)},
		{"the key of an admin outside the team", outsideByKey, outsideUser, false, private(ofTeam)},
		{"an admin outside the team of the project", outsideCaller, outsideUser, false, private(ofProject)},
		{"the key of an admin outside the team of the project", outsideByKey, outsideUser, false, private(ofProject)},
		{"an admin outside the team of the issue", outsideCaller, outsideUser, false, private(ofIssue)},
		{"a member of an archived team with a grant", formerCaller, formerUser, false, archived(formerUser.ID, granted)},
		{"the key of a member of an archived team with a grant", formerByKey, formerUser, false, archived(formerUser.ID, granted)},
		{"a member of the document's archived team", formerCaller, formerUser, false, archived(formerUser.ID, ofTeam)},
		{"an admin in the archived team of the project", outsideCaller, outsideUser, false, archived(outsideUser.ID, ofProject)},
		{"an admin in the team", insideCaller, insideUser, true, private(ofTeam)},
		{"the key of an admin in the team", insideByKey, insideUser, true, private(ofTeam)},
		{"an admin in the team of the project", insideCaller, insideUser, true, private(ofProject)},
		{"an admin in the team of the issue", insideCaller, insideUser, true, private(ofIssue)},
		{"an admin outside the team with a grant", outsideCaller, outsideUser, true, func(t *testing.T) string {
			id := ofTeam(t, f.private)
			grant(t, id, "user", outsideUser.ID)
			return id
		}},
		{"an admin outside the team who created the document", outsideCaller, outsideUser, true, func(t *testing.T) string {
			id := document(t, outside, map[string]any{"teamIds": []string{f.public}})
			f.patch(t, "/api/documents/"+id, map[string]any{"teamIds": []string{f.private}})
			return id
		}},
		{"an admin and a document of an open team", outsideCaller, outsideUser, true, func(t *testing.T) string { return ofTeam(t, f.public) }},
		{"an admin and a document of an archived team", outsideCaller, outsideUser, false, archived("", ofTeam)},
		{"an admin and a project of a team that members join by invitation", outsideCaller, outsideUser, true, func(t *testing.T) string {
			return ofProject(t, f.openTeam(t, map[string]any{"membershipRestriction": "members"}))
		}},
		{"an admin outside one of the document's two teams", outsideCaller, outsideUser, true, func(t *testing.T) string {
			return document(t, f.admin, map[string]any{"teamIds": []string{f.public, f.private}})
		}},
		{"an admin outside the team with a grant for an open team", outsideCaller, outsideUser, true, func(t *testing.T) string {
			return granted(t, f.openTeam(t, nil))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := test.create(t)
			path := "/api/documents/" + id
			type record struct {
				document domain.Document
				history  string
				events   []domain.DomainEvent
			}
			stored := func() (value record) {
				t.Helper()
				value.document = authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+path, nil, f.key, http.StatusOK)
				_, value.history = linkEditor{f, f.admin, ""}.send(t, http.MethodGet, path+"/history", nil)
				events, err := f.peers.stores[0].Events(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				value.events = events
				return value
			}
			before := stored()
			if len(before.events) == 0 {
				t.Fatal("the document has no events to compare")
			}
			r := httptest.NewRequest(http.MethodGet, "/api/realtime/ws", nil)
			ctx := context.WithValue(t.Context(), authUserContextKey{}, test.user)
			role, _, socketErr := f.peers.servers[0].socketDocumentRole(r.WithContext(ctx), f.key, id)
			reads, _ := test.caller.send(t, http.MethodGet, path, nil)
			got := map[string]bool{"reads the document": reads == http.StatusOK, "the editor's connection edits": socketErr == nil && canEditDocument(role)}
			for field, value := range map[string]string{"icon": "Document", "title": "Changed title", "content": "Changed text"} {
				status, body := test.caller.send(t, http.MethodPatch, path, map[string]any{field: value})
				got["changes the "+field] = status == http.StatusOK
				if !test.edits && (status != http.StatusForbidden || strings.Contains(body, text) || strings.Contains(body, before.document.Title)) {
					t.Errorf("the refused change of the %s answers %d %.200s", field, status, body)
				}
			}
			// Who cannot read the document gets no change of it, but is told,
			// without its name, that something left their reach.
			for payload, signal := range map[string]bool{`{"title":"Later"}`: false, `{"teamIds":["later"]}`: true} {
				r := httptest.NewRequest(http.MethodGet, "/api/realtime/events?workspace="+f.key, nil)
				event := domain.RealtimeEvent{ID: idgen.New("event-"), Type: "document.updated", AggregateID: id, ActorID: f.data.Viewer.ID, Payload: json.RawMessage(payload)}
				event, visible, err := f.peers.servers[0].pagedRealtimeEvent(r.WithContext(ctx), event)
				if err != nil {
					t.Fatal(err)
				}
				named := visible && event.AggregateID != ""
				got["gets the event of "+payload] = named
				if !test.edits && !named && (visible != signal || event.ActorID != "" && visible || len(event.Payload) != 0 && visible) {
					t.Errorf("the event of %s: visible %t, %+v", payload, visible, event)
				}
			}
			for name, allowed := range got {
				if allowed != test.edits {
					t.Errorf("%s: %t, want %t", name, allowed, test.edits)
				}
			}
			after := stored()
			if test.edits {
				if after.document.Icon != "Document" || after.document.Title != "Changed title" || !strings.Contains(after.document.Content, "Changed text") {
					t.Errorf("the edits are not stored: %+v", after.document)
				}
			} else if !reflect.DeepEqual(before, after) {
				t.Errorf("the refused edits were stored:\n%+v\nwas\n%+v", after, before)
			}
		})
	}
}

func TestDocumentFavoriteWithSelectedTeamKey(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	if !f.peers.stores[0].BoundedMetadataEnabled() {
		t.Fatal("document edit check requires bounded metadata")
	}
	project := f.project(t, "Private project", f.private)
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{
		"title": "Shared document", "teamIds": []string{f.public}, "projectIds": []string{project},
	}, f.key, http.StatusCreated)
	path := "/api/documents/" + doc.ID
	// Both editors rely on the workspace grant through the private project.
	authRequest[any](t, f.admin, http.MethodPut, f.host.URL+path+"/permissions", map[string]any{
		"permissions": []map[string]string{{"subjectType": "workspace", "role": "editor"}},
	}, f.key, http.StatusOK)
	keyFor := func(t *testing.T, client *http.Client, team string) linkEditor {
		t.Helper()
		token := createAPIKey(t, f.host, client, f.key, map[string]any{
			"name": "Favorites", "scopes": []string{"read", "write"}, "teamRestriction": "selected", "teamIds": []string{team},
		})
		return linkEditor{f, http.DefaultClient, token}
	}
	for _, role := range []string{"admin", "member"} {
		t.Run(role, func(t *testing.T) {
			client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, role, idgen.New("favorite-")+"@example.test", role, f.public, f.private)
			editor := keyFor(t, client, f.public)
			if status, _ := editor.send(t, http.MethodGet, path, nil); status != http.StatusOK {
				t.Fatalf("GET returned %d, want 200", status)
			}
			if status, _ := editor.send(t, http.MethodPatch, path, map[string]any{"favorite": true}); status != http.StatusOK {
				t.Errorf("favorite PATCH returned %d, want 200", status)
			}
		})
	}
	other := keyFor(t, f.admin, f.openTeam(t, nil))
	if status, _ := other.send(t, http.MethodPatch, path, map[string]any{"favorite": true}); status != http.StatusForbidden {
		t.Errorf("favorite PATCH with an unrelated team returned %d, want 403", status)
	}
}

// Restoring a deleted document asks for the same access, by both routes. A
// document whose team was removed can still be restored by an admin.
func TestDocumentRestoreAsksForPresentTeam(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	const text = "Text of the team"
	join := func(name, role string, teams ...string) (linkEditor, domain.User) {
		client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("restores-")+"@example.test", role, teams...)
		return linkEditor{f, client, ""}, user
	}
	outside, outsideUser := join("Admin outside", "admin", f.public)
	inside, _ := join("Admin inside", "admin", f.public, f.private)
	outsideKey := linkEditor{f, http.DefaultClient, authRequest[struct{ Secret string }](t, outside.client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Key", "scopes": []string{"read", "write"}}, f.key, http.StatusCreated).Secret}
	document := func(t *testing.T, client *http.Client, input map[string]any) string {
		t.Helper()
		input["title"], input["content"] = "Deleted", text
		return authRequest[domain.Document](t, client, http.MethodPost, f.host.URL+"/api/documents", input, f.key, http.StatusCreated).ID
	}
	grant := func(t *testing.T, id, role string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+id+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": outsideUser.ID, "role": role}}}, f.key, http.StatusOK)
	}
	ofTeam := func(t *testing.T) string {
		return document(t, f.admin, map[string]any{"teamIds": []string{f.private}})
	}
	teams := f.host.URL + "/api/workspaces/" + f.key + "/teams"
	newTeam := func(t *testing.T) string {
		t.Helper()
		stamp := idgen.New("")
		return authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Gone " + stamp, "key": "G" + stamp[len(stamp)-4:], "private": true}, "", http.StatusCreated).ID
	}
	// gone makes a document of a private team, or of its project, that is
	// archived, and removed for good if purged, after the document was deleted.
	gone := func(linked, purged bool) (func(t *testing.T) string, func(t *testing.T)) {
		var team string
		return func(t *testing.T) string {
				team = newTeam(t)
				if !linked {
					return document(t, f.admin, map[string]any{"teamIds": []string{team}})
				}
				return document(t, f.admin, map[string]any{"projectIds": []string{f.project(t, "Project of the team", team)}})
			}, func(t *testing.T) {
				authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+team, nil, "", http.StatusNoContent)
				if purged {
					if err := f.peers.servers[0].purgeTeam(t.Context(), f.key, team); err != nil {
						t.Fatal(err)
					}
				}
			}
	}
	type restoreTest struct {
		name     string
		caller   linkEditor
		restores bool
		create   func(t *testing.T) string
		after    func(t *testing.T)
	}
	tests := []restoreTest{
		{"an admin outside the team", outside, false, ofTeam, nil},
		{"the key of an admin outside the team", outsideKey, false, ofTeam, nil},
		{"an admin outside the team of the document's project", outside, false, func(t *testing.T) string {
			return document(t, f.admin, map[string]any{"projectIds": []string{f.project(t, "Private project", f.private)}})
		}, nil},
		{"an admin outside the team with a grant to read", outside, false, func(t *testing.T) string {
			id := ofTeam(t)
			grant(t, id, "viewer")
			return id
		}, nil},
		{"an admin in the team", inside, true, ofTeam, nil},
		{"an admin outside the team with a grant to edit", outside, true, func(t *testing.T) string {
			id := ofTeam(t)
			grant(t, id, "editor")
			return id
		}, nil},
		{"an admin outside the team who created the document", outside, true, func(t *testing.T) string {
			id := document(t, outside.client, map[string]any{"teamIds": []string{f.public}})
			f.patch(t, "/api/documents/"+id, map[string]any{"teamIds": []string{f.private}})
			return id
		}, nil},
		{"an admin and a project of a team that members join by invitation", outside, true, func(t *testing.T) string {
			team := f.openTeam(t, map[string]any{"membershipRestriction": "members"})
			return document(t, f.admin, map[string]any{"projectIds": []string{f.project(t, "Project of the team", team)}})
		}, nil},
		{"an admin outside one of the document's two teams", outside, true, func(t *testing.T) string {
			return document(t, f.admin, map[string]any{"teamIds": []string{f.public, f.private}})
		}, nil},
	}
	for _, linked := range []bool{false, true} {
		for _, purged := range []bool{false, true} {
			name := "an admin and a document of an archived team"
			if purged {
				name = "an admin and a document of a removed team"
			}
			if linked {
				// It takes the way of TestDocumentOfArchivedTeamComesBack.
				name += "'s project"
			}
			create, after := gone(linked, purged)
			tests = append(tests, restoreTest{name, outside, purged, create, after})
		}
	}
	for _, test := range tests {
		for _, route := range []string{"document", "trash"} {
			t.Run(test.name+"/"+route, func(t *testing.T) {
				id := test.create(t)
				authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
				if test.after != nil {
					test.after(t)
				}
				trashed := func() (entry string, item any) {
					for _, item := range f.bootstrap(t).Trash {
						if item.ResourceID == id {
							return item.ID, item
						}
					}
					return "", nil
				}
				entry, before := trashed()
				if test.after != nil {
					want := http.StatusNotFound
					if test.restores {
						want = http.StatusOK
					}
					if code, _ := test.caller.send(t, http.MethodGet, "/api/documents/"+id, nil); code != want {
						t.Errorf("read before restore returned %d, want %d", code, want)
					}
					if code, _ := test.caller.send(t, http.MethodGet, "/api/documents/"+id+"/history", nil); code != http.StatusForbidden {
						t.Errorf("history before restore returned %d, want 403", code)
					}
				}
				if entry == "" {
					t.Fatal("no trash entry is stored")
				}
				path := "/api/documents/" + id + "/restore"
				if route == "trash" {
					path = "/api/trash/" + entry + "/restore"
				}
				status, body := test.caller.send(t, http.MethodPost, path, nil)
				live, _ := f.request(t, f.admin, "", http.MethodGet, f.host.URL+"/api/documents/"+id, "")
				read, _ := test.caller.send(t, http.MethodGet, "/api/documents/"+id, nil)
				_, after := trashed()
				t.Logf("MEASURED restores %d, then reads %d, creator reads %d, answer with the text %t", status, read, live, strings.Contains(body, text))
				if test.restores && (status != http.StatusOK || after != nil) {
					t.Errorf("does not restore: %d %.200s", status, body)
				}
				if !test.restores {
					if status != http.StatusForbidden || strings.Contains(body, text) {
						t.Errorf("restores a document that it may not edit: %d %.200s", status, body)
					}
					if !reflect.DeepEqual(before, after) {
						t.Errorf("the entry in the trash changed: %+v, was %+v", after, before)
					}
				}
			})
		}
	}
	// Whoever created a document gets it back also when somebody else deleted
	// it. The trash gives a member only the entries of their own deletions.
	t.Run("a member who created the document", func(t *testing.T) {
		member, _ := join("Member", "member", f.public)
		id := document(t, member.client, map[string]any{"teamIds": []string{f.public}})
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
		index := slices.IndexFunc(f.bootstrap(t).Trash, func(item domain.TrashEntry) bool { return item.ResourceID == id })
		if index < 0 {
			t.Fatal("no trash entry is stored")
		}
		if status, body := member.send(t, http.MethodPost, "/api/trash/"+f.bootstrap(t).Trash[index].ID+"/restore", nil); status != http.StatusForbidden {
			t.Errorf("trash: %d, want 403: %.200s", status, body)
		}
		if status, body := member.send(t, http.MethodPost, "/api/documents/"+id+"/restore", nil); status != http.StatusOK || !strings.Contains(body, text) {
			t.Errorf("document: %d, want 200: %.200s", status, body)
		}
	})
}

// A listed project document follows the restored team's current access.
func TestDocumentOfArchivedTeamComesBack(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Admin outside", idgen.New("comes-back-")+"@example.test", "admin", f.public)
	admin := linkEditor{f, client, ""}
	workspace := "/api/workspaces/" + f.key
	teams := f.host.URL + workspace + "/teams"
	for index, route := range []string{"document", "trash"} {
		for _, test := range []struct {
			name, key       string
			private, detach bool
		}{
			{"public", "PUB", false, false},
			{"private", "BCK", true, false},
			{"archived parent", "SUB", false, true},
		} {
			t.Run(route+"/"+test.name, func(t *testing.T) {
				suffix := string(rune('A' + index))
				parent := ""
				if test.detach {
					parent = authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Parent " + route, "key": "PAR" + suffix, "private": true}, "", http.StatusCreated).ID
				}
				team := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": test.name + " " + route, "key": test.key + suffix, "private": test.private, "parentTeamId": parent}, "", http.StatusCreated)
				if team.Private != test.private || test.detach && f.bootstrap(t).TeamSettings[team.ID].ParentTeamID != parent {
					t.Fatal("unexpected project team policy")
				}
				project := f.project(t, "Project of the team", team.ID)
				create := func(title string) string {
					t.Helper()
					doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": title, "projectIds": []string{project}}, f.key, http.StatusCreated)
					if len(doc.TeamIDs) != 0 || !slices.Equal(doc.InheritedTeamIDs, []string{team.ID}) {
						t.Fatal("expected only the project team")
					}
					return doc.ID
				}
				live := "/api/documents/" + create("Live")
				id := create("Deleted")
				path := "/api/documents/" + id
				authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+path, nil, f.key, http.StatusNoContent)
				authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+team.ID, nil, "", http.StatusNoContent)
				if test.detach {
					authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+parent, nil, "", http.StatusNoContent)
				}
				entries := authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.key, http.StatusOK).Trash
				entry := slices.IndexFunc(entries, func(e domain.TrashEntry) bool { return e.ResourceID == id })
				if entry < 0 {
					t.Fatal("missing document in administrator's trash")
				}
				restore := path + "/restore"
				if route == "trash" {
					restore = "/api/trash/" + entries[entry].ID + "/restore"
				}
				check := func(method, path string, input map[string]any, want int) {
					t.Helper()
					if status, body := admin.send(t, method, path, input); status != want {
						t.Fatalf("%s %s: %d, want %d: %.200s", method, path, status, want, body)
					}
				}
				check(http.MethodGet, live, nil, http.StatusNotFound)
				check(http.MethodPatch, live, map[string]any{"title": "Updated"}, http.StatusForbidden)
				check(http.MethodGet, path, nil, http.StatusNotFound)
				check(http.MethodPost, restore, nil, http.StatusForbidden)
				check(http.MethodPost, workspace+"/deleted-teams/"+team.ID+"/restore", nil, http.StatusOK)
				if test.private {
					check(http.MethodPost, restore, nil, http.StatusForbidden)
					check(http.MethodPut, workspace+"/teams/"+team.ID+"/members/"+user.ID, map[string]any{"member": true}, http.StatusNoContent)
				}
				check(http.MethodPost, restore, nil, http.StatusOK)
				check(http.MethodGet, path, nil, http.StatusOK)
			})
		}
	}
}

// Whoever may change a stored document can also read it, whatever teams and
// grants the document has and whoever asks. An admin has a role exactly when
// reading opens the document to them. A view grant alone never permits edits.
func TestDocumentRoleFollowsReading(t *testing.T) {
	archivedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const viewer = "viewer"
	s := &server{}
	rows := func(user domain.User, role, joined string) domain.Bootstrap {
		data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "workspace"}, Viewer: user, ViewerRole: role}
		data.Teams = []domain.Team{{ID: "open"}, {ID: "invited"}, {ID: "private", Private: true}, {ID: "below"}, {ID: "archived", ArchivedAt: &archivedAt}, {ID: "archived private", Private: true, ArchivedAt: &archivedAt}, {ID: "archived child", ArchivedAt: &archivedAt}}
		data.TeamSettings = map[string]domain.TeamSettings{
			"open":             {Access: "public"},
			"invited":          {Access: "public", MembershipRestriction: "members"},
			"private":          {Access: "private"},
			"below":            {Access: "public", ParentTeamID: "private"},
			"archived":         {Access: "public"},
			"archived private": {Access: "private"},
			"archived child":   {Access: "public", ParentTeamID: "private"},
		}
		if joined != "" {
			data.TeamMembers = []domain.TeamMember{{TeamID: joined, UserID: viewer, Role: "member"}}
		}
		return data
	}
	// shown is how a document is read: the projection judges the stored rows,
	// then the key's filter and the handler what the projection left.
	shown := func(data domain.Bootstrap, document domain.Document, r *http.Request) bool {
		if reads, _ := store.DocumentReading(data, document); !reads {
			return false
		}
		data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return team.ArchivedAt != nil })
		// The key projection trims these slices in place. Each read needs
		// its own copy, including when both links use the same team list.
		document.TeamIDs = slices.Clone(document.TeamIDs)
		document.InheritedTeamIDs = slices.Clone(document.InheritedTeamIDs)
		document.Permissions = slices.Clone(document.Permissions)
		data.Documents = []domain.Document{document}
		filterBootstrapForAPIKey(&data, r)
		return len(data.Documents) == 1 && s.projectedDocumentVisible(data, data.Documents[0]) && !apiKeyDocumentOutsideScope(r, data, data.Documents[0])
	}
	t.Run("current memberships replace the snapshot", func(t *testing.T) {
		data := rows(domain.User{ID: viewer, Active: true}, "member", "private")
		data.ViewerTeamIDs = []string{}
		document := domain.Document{TeamIDs: []string{"private"}, Permissions: []domain.DocumentPermission{{SubjectType: "team", SubjectID: "private", Role: "editor"}}}
		if role := documentRole(s, data, document); role != "none" {
			t.Errorf("former member has role %q", role)
		}
		document.Permissions = nil
		document.Creator = data.Viewer
		for _, doc := range []domain.Document{document, {Creator: data.Viewer, InheritedTeamIDs: document.TeamIDs}} {
			live := documentRole(s, data, doc)
			deleted := documentRole(s, data, deletedDocumentPolicy(data, doc))
			if live != "none" || deleted != live {
				t.Errorf("creator without a grant after leaving the team: live %q, deleted %q", live, deleted)
			}
		}
	})
	session := httptest.NewRequest(http.MethodGet, "/api/documents/document", nil)
	limited := func(actor string, teams ...string) *http.Request {
		key := domain.APIKey{ID: "key", Actor: actor, CreatorID: viewer, Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: teams}
		return session.WithContext(context.WithValue(session.Context(), apiKeyContextKey{}, key))
	}
	person, application := domain.User{ID: viewer, Active: true}, domain.User{ID: viewer, Active: true, App: true}
	t.Run("administrator on retired teams", func(t *testing.T) {
		restored := rows(person, "admin", "")
		for i := range restored.Teams {
			if restored.Teams[i].ID == "archived" {
				restored.Teams[i].ArchivedAt = nil
			}
		}
		workspace := []domain.DocumentPermission{{SubjectType: "user", SubjectID: "other", Role: "owner"}, {SubjectType: "workspace", Role: "editor"}}
		for _, inherited := range [][]string{{"archived"}, {"archived", "private"}, {"archived", "archived private"}, {"archived child"}} {
			data := rows(person, "admin", "")
			for _, permissions := range [][]domain.DocumentPermission{nil, workspace} {
				doc := domain.Document{Creator: domain.User{ID: "other"}, InheritedTeamIDs: inherited, Permissions: permissions}
				read, _ := store.DocumentReading(data, doc)
				if role := store.DocumentRole(data, doc, nil); read || role != "none" || adminMayRestoreDocument(s, session, data, doc) {
					t.Errorf("inherited %v with %d grants: read %t, role %q, want no access", inherited, len(permissions), read, role)
				}
				if adminMayRestoreDocument(s, session, restored, doc) != slices.Equal(inherited, []string{"archived"}) {
					t.Errorf("unexpected restore decision for %v after restoring the public team", inherited)
				}
			}
			shared := domain.Document{InheritedTeamIDs: inherited, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: viewer, Role: "editor"}}}
			if role := store.DocumentRole(data, shared, nil); role != "editor" || !adminMayRestoreDocument(s, session, data, shared) {
				t.Errorf("inherited %v with a personal grant: got %q, want editor and restore", inherited, role)
			}
		}
		// Direct links retain the administrator's team privacy decision.
		for _, test := range []struct{ team, joined, want string }{
			{"archived", "", "owner"},
			{"archived private", "", "none"},
			{"archived private", "archived private", "owner"},
			{"archived child", "", "none"},
			{"archived child", "private", "owner"},
			{"removed", "", "owner"},
		} {
			data := rows(person, "admin", test.joined)
			doc := domain.Document{ID: "doc", TeamIDs: []string{test.team}}
			prepared := store.NewDocumentRoleEvaluator(data, nil)
			read, _ := store.DocumentReading(data, doc)
			single, batch := store.DocumentRole(data, doc, nil), prepared.Role(doc)
			if single != test.want || batch != test.want || read != (test.want != "none") {
				t.Errorf("team %q, joined %q: read %t, single %q, prepared %q, want %q", test.team, test.joined, read, single, batch, test.want)
			}
		}
	})
	grant := func(subject, id, role string) domain.DocumentPermission {
		return domain.DocumentPermission{SubjectType: subject, SubjectID: id, Role: role}
	}
	links := [][]string{nil, {"open"}, {"invited"}, {"private"}, {"below"}, {"archived"}, {"archived private"}, {"archived child"}, {"removed"}, {"open", "private"}, {"invited", "private"}, {"open", "archived"}}
	grants := [][]domain.DocumentPermission{
		nil, {grant("user", viewer, "viewer")}, {grant("user", viewer, "editor")}, {grant("workspace", "", "editor")},
		{grant("team", "open", "editor")}, {grant("team", "private", "editor")}, {grant("team", "archived", "editor")},
		{grant("user", viewer, "viewer"), grant("team", "open", "editor")}, {grant("user", viewer, "owner")},
	}
	// The original grant check used every team, including archived parents.
	// Administrators and creators had owner.
	lower := map[string]int{}
	compareRole := func(t *testing.T, data domain.Bootstrap) func(domain.Document, string) {
		unprojected := store.NewDocumentGrantEvaluator(data)
		return func(doc domain.Document, got string) {
			before := "owner"
			if !workspaceAdminRole(data.ViewerRole) && data.Viewer.ID != doc.Creator.ID {
				before = unprojected.Role(doc)
			}
			if documentRoleRank(got) > documentRoleRank(before) {
				t.Fatalf("%s memberships %v ids %v teams %v inherited %v grants %v restricted %t: role %q exceeds %q",
					data.ViewerRole, data.TeamMembers, data.ViewerTeamIDs, doc.TeamIDs, doc.InheritedTeamIDs, doc.Permissions, doc.Restricted, got, before)
			}
			if got != before {
				source := "legacy"
				if len(doc.Permissions) > 0 {
					source = doc.Permissions[0].SubjectType
				}
				lower[data.ViewerRole+" "+source+" "+before+" -> "+got]++
			}
		}
	}
	t.Run("single document memberships", func(t *testing.T) {
		data := rows(person, "member", "private")
		data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: "open", UserID: viewer}, domain.TeamMember{TeamID: "private", UserID: "other"})
		doc := domain.Document{InheritedTeamIDs: []string{"below"}}
		policy := store.DocumentRolePolicy(data, doc)
		if policy.ViewerTeamIDs != nil || !slices.Equal(policy.TeamMembers, data.TeamMembers[:1]) {
			t.Fatalf("single document retained %d membership rows, want only the viewer's parent", len(policy.TeamMembers))
		}
		for _, tc := range []struct{ ids, want []string }{
			{[]string{}, []string{}},
			{[]string{"open"}, []string{}},
			{[]string{"open", "private"}, []string{"private"}},
		} {
			data.ViewerTeamIDs = tc.ids
			policy = store.DocumentRolePolicy(data, doc)
			if !reflect.DeepEqual(policy.ViewerTeamIDs, tc.want) || len(policy.TeamMembers) != 0 {
				t.Fatalf("live IDs %#v gave %#v and %d snapshot rows", tc.ids, policy.ViewerTeamIDs, len(policy.TeamMembers))
			}
		}
	})
	t.Run("recipient memberships", func(t *testing.T) {
		actor := domain.User{ID: "actor", Active: true}
		data := rows(actor, "member", "")
		data.ViewerTeamIDs = []string{"private"}
		data.TeamSettings["removed"] = domain.TeamSettings{ParentTeamID: "private"}
		data.Teams = append(data.Teams, domain.Team{ID: "leaf"}, domain.Team{ID: "retired", RetiredAt: &archivedAt},
			domain.Team{ID: "hidden", ExternalSource: "hr:org:node:example"}, domain.Team{ID: "child"})
		data.TeamSettings["leaf"] = domain.TeamSettings{ParentTeamID: "below"}
		data.TeamSettings["child"] = domain.TeamSettings{ParentTeamID: "open"}
		memberships := []string{"open", "private", "below", "archived", "archived private", "removed", "child", "retired", "hidden", ""}
		linkSets := [][]string{{"open"}, {"retired"}, {"hidden"}, {"child", "private"}}
		for _, parent := range []string{"archived", "archived private", "invited", "retired"} {
			child := "child of " + parent
			data.Teams = append(data.Teams, domain.Team{ID: child})
			data.TeamSettings[child] = domain.TeamSettings{ParentTeamID: parent}
			memberships = append(memberships, child)
			linkSets = append(linkSets, []string{child}, []string{child, "private"})
		}
		recipientGrants := append(slices.Clone(grants), []domain.DocumentPermission{grant("team", "removed", "editor")}, []domain.DocumentPermission{grant("team", "", "editor")})
		check := func(user domain.User, role, joined string, ids []string, loaded bool) {
			data.TeamMembers = []domain.TeamMember{{TeamID: joined, UserID: user.ID, Role: "member"}}
			directory := memberDirectory{
				loaded: loaded,
				users:  map[string]domain.User{viewer: user, actor.ID: actor},
				roles:  map[string]string{viewer: role, actor.ID: data.ViewerRole},
				teams:  map[string][]string{viewer: ids},
			}
			view := data
			view.Viewer, view.ViewerRole, view.ViewerTeamIDs = user, role, ids
			if loaded {
				view.TeamMembers = nil
			}
			key := &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"open", "leaf", "removed", ""}}
			if user.App {
				key.Actor = "app"
			}
			// The reference keeps the entire directory and all viewer memberships.
			full := store.NewDocumentRoleEvaluator(view, nil)
			selected := store.NewDocumentRoleEvaluator(view, key)
			actorRoles := store.NewDocumentRoleEvaluator(data, nil)
			compare := compareRole(t, view)
			compareActor := compareRole(t, data)
			for _, inherited := range linkSets {
				doc := domain.Document{ID: "linked", Creator: actor, TeamIDs: []string{"open"}, InheritedTeamIDs: inherited,
					Permissions: []domain.DocumentPermission{grant("workspace", "", "editor"), grant("user", viewer, "viewer")}}
				want := full.Role(doc)
				compare(doc, want)
				if point, recipient := store.DocumentRole(view, doc, nil), documentRecipientRoles(s, &data, directory, doc)(viewer); point != want || recipient != want {
					t.Fatalf("%s joined %q ids %#v inherited %v: point %q, recipient %q, full %q", role, joined, ids, inherited, point, recipient, want)
				}
				payload, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				live, trash := view, view
				live.Documents = []domain.Document{doc}
				trash.Trash = []domain.TrashEntry{{ResourceType: "document", ResourceID: doc.ID, Payload: payload}}
				filterKeyDocuments(&live, *key, apiKeyTeamSet(*key))
				filterKeyDocuments(&trash, *key, apiKeyTeamSet(*key))
				want = selected.Role(doc)
				compare(doc, want)
				if len(live.Documents) != 1 || len(trash.Trash) != 1 || live.Documents[0].ProjectedRole != want || trash.Trash[0].ProjectedDocumentRole != want {
					t.Fatalf("%s joined %q ids %#v inherited %v: expected both single-row key projections to give %q", role, joined, ids, inherited, want)
				}
			}
			for _, teams := range append(slices.Clone(links), []string{""}) {
				for _, inherited := range [][]string{nil, {"below"}, {"removed"}, {"archived private"}, {"leaf"}} {
					for _, permissions := range recipientGrants {
						for _, restricted := range []bool{false, true} {
							doc := domain.Document{Creator: actor, TeamIDs: teams, InheritedTeamIDs: inherited, Permissions: permissions, Restricted: restricted}
							for _, credential := range []*domain.APIKey{nil, key} {
								reference := full
								if credential != nil {
									reference = selected
								}
								want := reference.Role(doc)
								compare(doc, want)
								if got := store.DocumentRole(view, doc, credential); got != want {
									t.Fatalf("%s joined %q ids %#v selected %t teams %v inherited %v grants %v restricted %t: single %q, full %q", role, joined, ids, credential != nil, teams, inherited, permissions, restricted, got, want)
								}
							}
							roleFor := documentRecipientRoles(s, &data, directory, doc)
							if got, want := roleFor(viewer), full.Role(doc); got != want {
								t.Fatalf("%s joined %q ids %#v loaded %t teams %v inherited %v grants %v restricted %t: got %q, want %q", role, joined, ids, loaded, teams, inherited, permissions, restricted, got, want)
							}
							data.Notifications = append(data.Notifications[:0], domain.Notification{RecipientID: viewer})
							actorRole := actorRoles.Role(doc)
							compareActor(doc, actorRole)
							if got := roleFor(actor.ID); got != actorRole {
								t.Fatalf("actor after %s: got %q, want %q for %+v", role, got, actorRole, doc)
							}
						}
					}
				}
			}
		}
		for _, role := range []string{"member", "guest", "admin", "owner", "app"} {
			for _, joined := range memberships {
				user := person
				if role == "app" {
					user = application
					user.AppTeamIDs = []string{joined}
				}
				// Only a nil list without a loaded directory uses the snapshot.
				check(user, role, joined, nil, false)
				check(user, role, joined, nil, true)
				check(user, role, joined, []string{}, false)
				check(user, role, joined, []string{"unrelated"}, false)
				check(user, role, joined, []string{"unrelated", joined}, true)
			}
		}
	})
	t.Run("an application key keeps explicit and legacy grants distinct", func(t *testing.T) {
		app := application
		app.AppTeamIDs = []string{"open"}
		data := rows(app, "app", "")
		ctx := limited("app", "open").Context()
		for _, doc := range []domain.Document{{TeamIDs: []string{"open"}}, {InheritedTeamIDs: []string{"open"}}} {
			if got := s.requestDocumentRole(ctx, data, doc); got != "viewer" {
				t.Errorf("legacy role %q, want viewer", got)
			}
			doc.Permissions = []domain.DocumentPermission{grant("team", "private", "editor")}
			if got := s.requestDocumentRole(ctx, data, doc); got != "none" {
				t.Errorf("explicit role %q, want none", got)
			}
		}
	})
	t.Run("a key keeps the grant on a document with a private link", func(t *testing.T) {
		data := rows(person, "admin", "open")
		doc := domain.Document{ID: "test", TeamIDs: []string{"open"}, InheritedTeamIDs: []string{"private"}, Permissions: []domain.DocumentPermission{grant("user", viewer, "viewer")}}
		data.Documents = []domain.Document{doc}
		r := limited("", "open")
		filterBootstrapForAPIKey(&data, r)
		if len(data.Documents) != 1 || s.requestDocumentRole(r.Context(), data, data.Documents[0]) != "viewer" {
			t.Error("the team filter must preserve the viewer grant")
		}
	})
	t.Run("a key keeps only roles for retained documents and trash", func(t *testing.T) {
		data := rows(person, "admin", "open")
		r := limited("", "open")
		key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		kept := domain.Document{ID: "kept", TeamIDs: []string{"open"}, InheritedTeamIDs: []string{"below"}, Restricted: true, Permissions: []domain.DocumentPermission{grant("user", viewer, "viewer")}}
		dropped := domain.Document{ID: "dropped", TeamIDs: []string{"private"}, Permissions: []domain.DocumentPermission{grant("user", viewer, "editor")}}
		want := store.DocumentRole(data, deletedDocumentPolicy(data, kept), &key)
		for _, doc := range []domain.Document{kept, dropped} {
			payload, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			data.Trash = append(data.Trash, domain.TrashEntry{ResourceType: "document", ResourceID: doc.ID, Payload: payload})
		}
		data.Documents = []domain.Document{dropped}
		filterBootstrapForAPIKey(&data, r)
		if len(data.Documents) != 0 || len(data.Trash) != 1 || !data.DocumentRolesProjected || data.Trash[0].ProjectedDocumentRole != want || want != "viewer" {
			t.Fatalf("kept %d documents, %d trash, want the deleted copy to retain %q", len(data.Documents), len(data.Trash), want)
		}
		dropped.TeamIDs = []string{"open"}
		if documentRole(s, data, dropped) != "none" || s.requestDocumentRole(r.Context(), data, dropped) != "none" {
			t.Error("a dropped ID must stay outside the projection")
		}
	})
	t.Run("directory rows match the key projection", func(t *testing.T) {
		for _, actor := range []string{"", "app"} {
			r := limited(actor, "open")
			key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
			policy := rows(person, "admin", "open")
			policy.Projects = []domain.Project{{ID: "visible", TeamIDs: []string{"open"}}}
			policy.Issues = []domain.Issue{{ID: "issue", Team: domain.Team{ID: "open"}}}
			filterBootstrapForAPIKey(&policy, r)
			project := directoryDocumentProjection(policy, key)
			for _, teams := range links {
				for _, inherited := range links {
					doc := domain.Document{ID: "doc", Creator: domain.User{ID: "creator", AppTeamIDs: []string{"private", "open"}},
						TeamIDs: slices.Clone(teams), InheritedTeamIDs: slices.Clone(inherited), ProjectIDs: []string{"visible", "other"},
						IssueID: "issue", IssueTeamID: "open", Permissions: []domain.DocumentPermission{grant("team", "private", "editor"), grant("user", viewer, "viewer")}}
					got, ok := project(doc)
					// Directory responses only project the row. Check the bootstrap's
					// additional private decision against the original point policy.
					if got.ProjectedRole != "" {
						t.Fatal("directory retained a role")
					}
					if ok {
						got.ProjectedRole = store.DocumentRole(policy, doc, &key)
					}
					view := policy
					view.Documents = []domain.Document{doc}
					filterBootstrapForAPIKey(&view, r)
					if ok != (len(view.Documents) == 1) || ok && !reflect.DeepEqual(got, view.Documents[0]) {
						t.Fatalf("directory differs for actor %q teams %v inherited %v", actor, teams, inherited)
					}
				}
			}
		}
	})
	t.Run("an application acting for a viewer", func(t *testing.T) {
		personData := rows(person, "member", "open")
		app := domain.User{ID: "app", App: true, Active: true, AppTeamIDs: []string{"open"}}
		data := rows(app, "app", "")
		doc := domain.Document{TeamIDs: []string{"open"}, Permissions: []domain.DocumentPermission{grant("user", "app", "editor"), grant("user", viewer, "viewer")}}
		auth := internalRequesterAuthorization{actor: mcpActor{AuthorizationUserID: viewer, requester: &personData}}
		ctx := context.WithValue(limited("app", "open").Context(), internalRequesterAuthorizationKey{}, auth)
		if role := s.requestDocumentRole(ctx, data, doc); role != "viewer" {
			t.Errorf("role %q, want viewer", role)
		}
		var batch documentRoleBatch
		for _, teams := range links {
			doc.InheritedTeamIDs = teams
			if got, want := s.resolveDocumentRole(ctx, data, doc, &batch), s.requestDocumentRole(ctx, data, doc); got != want {
				t.Fatalf("delegated role for inherited teams %v = %q, want %q", teams, got, want)
			}
		}
	})
	for _, caller := range []struct {
		name, role string
		user       domain.User
		request    *http.Request
	}{
		{"admin", "admin", person, session},
		{"member", "member", person, session},
		{"guest", "guest", person, session},
		{"application", "app", application, limited("app", "open", "private", "archived")},
		{"admin's key for one team", "admin", person, limited("", "open")},
		{"admin's key for a private team", "admin", person, limited("", "private")},
		{"member's key for one team", "member", person, limited("", "open")},
	} {
		t.Run(caller.name, func(t *testing.T) {
			changes, refused, failures := 0, 0, 0
			for _, joined := range []string{"", "open", "private", "archived", "archived private"} {
				user := caller.user
				if user.App && joined != "" {
					user.AppTeamIDs = []string{joined}
				}
				key, _ := caller.request.Context().Value(apiKeyContextKey{}).(domain.APIKey)
				original := rows(user, caller.role, joined)
				batch := store.NewDocumentRoleEvaluator(original, &key)
				compare := compareRole(t, original)
				original.Trash = make([]domain.TrashEntry, 2)
				deleted := deletedDocumentPolicies(original)
				for _, teams := range links {
					for _, inherited := range links {
						for _, permissions := range grants {
							for _, restricted := range []bool{false, true} {
								document := domain.Document{ID: "document", Creator: domain.User{ID: "somebody"}, TeamIDs: teams, InheritedTeamIDs: inherited, Permissions: permissions, Restricted: restricted}
								if len(permissions) == 1 && permissions[0].Role == "owner" {
									document.Creator.ID = viewer
								}
								data := rows(user, caller.role, joined)
								role := s.requestDocumentRole(caller.request.Context(), data, document)
								compare(document, role)
								if got := batch.Role(document); got != role {
									t.Fatalf("member of %q, teams %v, inherited %v, grants %+v, restricted %t: batch %q, single %q", joined, teams, inherited, permissions, restricted, got, role)
								}
								if slices.Contains(teams, "removed") || slices.Contains(inherited, "removed") {
									want := store.DocumentRole(original, deletedDocumentPolicy(original, document), &key)
									if got := batch.Role(deleted(document)); got != want {
										t.Fatalf("deleted teams %v, inherited %v: batch %q, single %q", teams, inherited, got, want)
									}
								}
								allowed := canEditDocument(role) && !apiKeyDocumentOutsideScope(caller.request, data, document)
								reads := shown(rows(user, caller.role, joined), document, caller.request)
								problem := ""
								if allowed && !reads {
									problem = "changes what is not shown"
								}
								if caller.role == "admin" && caller.request == session && reads != (role != "none") {
									problem = "reading and the role differ"
								}
								ungranted := document
								ungranted.Permissions = nil
								if len(permissions) == 1 && permissions[0].Role == "viewer" && !shown(rows(user, caller.role, joined), ungranted, session) && canEditDocument(role) {
									problem = "a grant to read edits"
								}
								if problem != "" {
									if failures++; failures <= 10 {
										t.Errorf("%s: member of %q, teams %v, inherited %v, grants %+v, restricted %t: shown %t, role %q", problem, joined, teams, inherited, permissions, restricted, reads, role)
									}
								}
								if allowed {
									changes++
								} else {
									refused++
								}
							}
						}
					}
				}
			}
			if changes == 0 || refused == 0 {
				t.Errorf("%d documents can be changed and %d cannot", changes, refused)
			}
			t.Logf("%d documents can be changed, %d cannot, %d failures", changes, refused, failures)
		})
	}
	t.Logf("Lower roles by viewer, first grant and transition: %v", lower)
}

func TestDocumentKeyRolesBelongToEachCopy(t *testing.T) {
	key := domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"open"}}
	r := httptest.NewRequest(http.MethodGet, "/api/documents/old", nil)
	r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))
	s := &server{}
	for _, id := range []string{"shared", ""} {
		for _, liveRestricted := range []bool{false, true} {
			live := domain.Document{ID: id, SlugID: "current", TeamIDs: []string{"open"}, Restricted: liveRestricted}
			deleted := domain.Document{ID: id, SlugID: "old", TeamIDs: []string{"open"}, Restricted: !liveRestricted}
			raw, err := json.Marshal(deleted)
			if err != nil {
				t.Fatal(err)
			}
			data := domain.Bootstrap{Viewer: domain.User{ID: "reader"}, ViewerRole: "member", ViewerTeamIDs: []string{"open"}, Teams: []domain.Team{{ID: "open"}},
				Documents: []domain.Document{live}, Trash: []domain.TrashEntry{{ID: "removed", ResourceType: "document", Payload: raw}}}
			if id == "" {
				other := deleted
				other.SlugID = "second"
				data.Documents = append(data.Documents, other)
			}
			filterBootstrapForAPIKey(&data, r)
			for _, doc := range data.Documents {
				if role := s.requestDocumentRole(r.Context(), data, doc); (role == "none") != doc.Restricted {
					t.Errorf("live id=%q slug=%q restricted=%t role=%q", id, doc.SlugID, doc.Restricted, role)
				}
			}
			w := httptest.NewRecorder()
			_, _, shown := s.selectScaleDocument(w, r, data, "old", true)
			if shown == deleted.Restricted {
				t.Errorf("trash id=%q restricted=%t shown=%t", id, deleted.Restricted, shown)
			}
		}
	}
}

func TestDocumentKeyProjectionOwnsRows(t *testing.T) {
	key := domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"open"}}
	r := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))
	for _, drop := range []bool{false, true} {
		fixture := func() domain.Bootstrap {
			data := domain.Bootstrap{Viewer: domain.User{ID: "viewer"}, ViewerRole: "admin", Teams: []domain.Team{{ID: "open"}}}
			if drop {
				data.Documents = append(data.Documents, domain.Document{ID: "other", TeamIDs: []string{"other"}})
				data.Trash = append(data.Trash, domain.TrashEntry{ID: "other", TeamIDs: []string{"other"}})
			}
			doc := domain.Document{ID: "live", TeamIDs: []string{"open", "other"}, InheritedTeamIDs: []string{"other"},
				ProjectIDs: []string{"hidden"}, Permissions: []domain.DocumentPermission{{SubjectType: "team", SubjectID: "other", Role: "editor"}}}
			data.Documents = append(data.Documents, doc)
			data.Trash = append(data.Trash, domain.TrashEntry{ID: "deleted", ResourceType: "document", TeamIDs: []string{"open"},
				Payload: json.RawMessage(`{"id":"deleted","teamIds":["open"]}`)})
			return data
		}
		source, want := fixture(), fixture()
		view := source
		unchanged := func() bool {
			return reflect.DeepEqual(source.Documents, want.Documents) && reflect.DeepEqual(source.Trash, want.Trash)
		}
		// The metadata handoff can read its original rows during projection.
		reader := make(chan bool)
		go func() { reader <- unchanged() }()
		filterBootstrapForAPIKey(&view, r)
		if !<-reader || !unchanged() || source.DocumentRolesProjected {
			t.Errorf("drop=%t: projection changed source documents or trash", drop)
		}
		if !view.DocumentRolesProjected || len(view.Documents) != 1 || len(view.Trash) != 1 ||
			view.Documents[0].ProjectedRole == "" || view.Trash[0].ProjectedDocumentRole != "owner" {
			t.Fatalf("drop=%t: expected one live and one deleted decision", drop)
		}
		doc := view.Documents[0]
		if !slices.Equal(doc.TeamIDs, key.TeamIDs) || len(doc.InheritedTeamIDs)+len(doc.ProjectIDs)+len(doc.Permissions) != 0 {
			t.Errorf("drop=%t: expected only references in the selected team", drop)
		}
	}
}

func TestDocumentVisibilityUsesKeyRole(t *testing.T) {
	key := domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"open", "child"}}
	r := httptest.NewRequest(http.MethodGet, "/api/documents/doc", nil)
	r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))
	grant := []domain.DocumentPermission{{SubjectType: "workspace", Role: "editor"}}
	data := domain.Bootstrap{Viewer: domain.User{ID: "reader"}, ViewerRole: "member",
		Teams:        []domain.Team{{ID: "open"}, {ID: "child"}, {ID: "parent", Private: true}},
		TeamSettings: map[string]domain.TeamSettings{"child": {Access: "restricted", ParentTeamID: "parent"}},
		TeamMembers:  []domain.TeamMember{{TeamID: "parent", UserID: "reader", Role: "member"}},
		Documents: []domain.Document{
			{ID: "doc", TeamIDs: []string{"open"}, InheritedTeamIDs: []string{"other"}, Permissions: grant},
			{ID: "shared", TeamIDs: []string{"open"}, InheritedTeamIDs: []string{"child"}, Permissions: grant},
		}}
	filterBootstrapForAPIKey(&data, r)
	if len(data.Documents) != 2 || data.Documents[0].ProjectedRole != "none" || data.Documents[1].ProjectedRole != "editor" {
		t.Fatal("expected both decisions on the selected rows")
	}
	s := &server{}
	for i, doc := range data.Documents {
		want := i == 1
		if s.projectedDocumentVisible(data, doc) != want {
			t.Errorf("visibility of %s disagrees with %q", doc.ID, doc.ProjectedRole)
		}
		_, _, ok := s.selectScaleDocument(httptest.NewRecorder(), r, data, doc.ID, false)
		if ok != want {
			t.Errorf("detail of %s disagrees with %q", doc.ID, doc.ProjectedRole)
		}
	}
}

func TestDocumentKeyRestrictedLinks(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	key := domain.APIKey{CreatorID: f.data.Viewer.ID, TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read"}}
	r := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	ctx := context.WithValue(t.Context(), apiKeyContextKey{}, key)
	fixture := func() domain.Bootstrap {
		return domain.Bootstrap{Workspace: f.data.Workspace, Viewer: f.data.Viewer, ViewerRole: "owner",
			Teams: []domain.Team{{ID: f.public}, {ID: f.private, Private: true}},
			Documents: []domain.Document{
				{ID: "outside", Creator: f.data.Viewer, Restricted: true, TeamIDs: []string{f.private}},
				{ID: "inside", Creator: f.data.Viewer, Restricted: true, TeamIDs: []string{f.public}},
			},
			Projects: []domain.Project{{ID: "project", TeamIDs: []string{f.public, f.private}, Resources: []domain.ProjectResource{
				{Type: "document", ID: "outside"}, {Type: "document", ID: "inside"},
			}}},
			Initiatives: []domain.Initiative{{ID: "initiative", ProjectIDs: []string{"project"}, Resources: []domain.InitiativeResource{
				{Type: "document", ID: "link", DocumentID: "outside"}, {Type: "document", ID: "inside"},
			}}},
		}
	}
	check := func(path string, data domain.Bootstrap) {
		if len(data.Documents) != 1 || data.Documents[0].ID != "inside" ||
			len(data.Projects) != 1 || len(data.Projects[0].Resources) != 1 || data.Projects[0].Resources[0].ID != "inside" ||
			len(data.Initiatives) != 1 || len(data.Initiatives[0].Resources) != 1 || data.Initiatives[0].Resources[0].ID != "inside" {
			t.Errorf("%s: expected the selected document and both of its links", path)
		}
	}
	data := fixture()
	filterBootstrapForAPIKey(&data, r.WithContext(ctx))
	check("bootstrap", data)
	actor := mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: key}
	ctx, finish := beginMetadataOutputReads(workspaceFixtureContext(ctx))
	defer finish()
	view, err := f.peers.servers[0].mcpWorkspaceDataFrom(ctx, actor, func(context.Context, string, string) (domain.Bootstrap, error) { return fixture(), nil })
	if err != nil {
		t.Fatal(err)
	}
	check("tools", view)
}
