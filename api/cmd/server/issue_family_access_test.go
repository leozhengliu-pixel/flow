package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// trashed gives the caller's trash entry of a resource, from the start answer
// and from the trash window.
func (f parentRelationFixture) trashed(t *testing.T, caller linkEditor, resource string) (start, window *domain.TrashEntry) {
	t.Helper()
	find := func(entries []domain.TrashEntry) *domain.TrashEntry {
		if index := slices.IndexFunc(entries, func(entry domain.TrashEntry) bool { return entry.ResourceID == resource }); index >= 0 {
			return &entries[index]
		}
		return nil
	}
	var data domain.Bootstrap
	if status, body := caller.send(t, http.MethodGet, "/api/bootstrap", nil); status != http.StatusOK || json.Unmarshal([]byte(body), &data) != nil {
		t.Fatalf("start answer %d", status)
	}
	var page struct {
		Items []struct {
			Data domain.TrashEntry `json:"data"`
		} `json:"items"`
	}
	enableConnectorSecrets(t)
	status, body := caller.send(t, http.MethodGet, "/api/resource-windows/trash", nil)
	if status != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil {
		t.Fatalf("trash window %d %.300s", status, body)
	}
	entries := make([]domain.TrashEntry, len(page.Items))
	for index, item := range page.Items {
		entries[index] = item.Data
	}
	return find(data.Trash), find(entries)
}

func (f parentRelationFixture) exists(t *testing.T, issue string) bool {
	t.Helper()
	status, _ := linkEditor{f.initiativeLinkFixture, f.admin, ""}.send(t, http.MethodGet, "/api/issue-records/"+issue, nil)
	return status == http.StatusOK
}

// Deleting an issue does not delete the sub-issues its caller may not edit.
func TestDeletedIssueLeavesSubIssuesOfOthers(t *testing.T) {
	f := newParentRelationFixture(t)
	for _, target := range []struct {
		name, team, role string
	}{
		{"not visible", f.private, ""},
		{"of an open team", f.open, ""},
		{"shared to read", f.private, "viewer"},
	} {
		for _, path := range []string{"/api/issues/", "/api/issue-records/"} {
			t.Run(target.name+path, func(t *testing.T) {
				parent := f.issue(t, f.person.client, "Parent", nil)
				own := f.issue(t, f.person.client, "Own part", map[string]any{"parentId": parent})
				other := f.issue(t, f.admin, "Part of others", map[string]any{"teamId": target.team, "parentId": parent, "description": "Text of others"})
				below := f.issue(t, f.admin, "Below", map[string]any{"teamId": target.team, "parentId": other})
				if target.role != "" {
					f.share(t, other, target.role)
				}
				if status, _ := f.person.send(t, http.MethodDelete, path+other, nil); status == http.StatusNoContent {
					t.Fatal("deletes the sub-issue itself")
				}
				if status, body := f.person.send(t, http.MethodDelete, path+parent, nil); status != http.StatusNoContent {
					t.Fatalf("deletes the own issue: %d %s", status, body)
				}
				if f.exists(t, parent) || f.exists(t, own) {
					t.Error("the own issues were kept")
				}
				if !f.exists(t, other) {
					t.Error("the sub-issue of others was deleted")
				}
				if !f.exists(t, below) {
					t.Error("the issue below the sub-issue of others was deleted")
				}
				for name, id := range map[string]string{"sub-issue": other, "issue below": below} {
					start, window := f.trashed(t, f.person, id)
					if start != nil {
						t.Errorf("the start answer lists the %s: %q, with its text %t", name, start.Title, strings.Contains(string(start.Payload), "Text of others"))
					}
					if window != nil {
						t.Errorf("the trash window lists the %s: %q, with its text %t", name, window.Title, strings.Contains(string(window.Payload), "Text of others"))
					}
				}
			})
		}
	}
}

// The trash asks for present access: an entry is listed, restored and removed
// for good only by someone who would still read the record if it were not deleted.
func TestTrashAsksForPresentTeam(t *testing.T) {
	f := newParentRelationFixture(t)
	for _, creator := range []string{"another person", "the caller"} {
		for _, kind := range []string{"issue", "project", "document"} {
			if kind == "document" && creator == "another person" {
				continue // Only its owner deletes a document.
			}
			t.Run(kind+" of "+creator, func(t *testing.T) {
				client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Former", idgen.New("former-")+"@example.test", "member", f.public, f.private)
				former := linkEditor{f.initiativeLinkFixture, client, ""}
				author := former
				if creator == "another person" {
					author = linkEditor{f.initiativeLinkFixture, f.admin, ""}
				}
				path := map[string]string{"issue": "/api/issue-records/", "project": "/api/projects/", "document": "/api/documents/"}[kind]
				create := func() string {
					t.Helper()
					input := map[string]any{"title": "Kept in the team", "teamId": f.private, "description": "Text of the team"}
					switch kind {
					case "project":
						input = map[string]any{"name": "Kept in the team", "teamIds": []string{f.private}, "description": "Text of the team"}
					case "document":
						input = map[string]any{"title": "Kept in the team", "teamIds": []string{f.private}, "content": "Text of the team"}
					}
					var created struct{ ID string }
					status, body := author.send(t, http.MethodPost, strings.TrimSuffix(path, "/"), input)
					if status != http.StatusCreated || json.Unmarshal([]byte(body), &created) != nil {
						t.Fatalf("creates no %s: %d %.200s", kind, status, body)
					}
					return created.ID
				}
				entry := func(id string) string {
					t.Helper()
					data := f.bootstrap(t)
					index := slices.IndexFunc(data.Trash, func(item domain.TrashEntry) bool { return item.ResourceID == id })
					if index < 0 {
						t.Fatal("no trash entry is stored")
					}
					return data.Trash[index].ID
				}
				live, present, restore, purge := create(), create(), create(), create()
				for _, id := range []string{present, restore, purge} {
					if status, body := former.send(t, http.MethodDelete, path+id, nil); status != http.StatusNoContent && status != http.StatusOK {
						t.Fatalf("deletes no %s: %d %.200s", kind, status, body)
					}
				}
				if start, window := f.trashed(t, former, present); start == nil || window == nil {
					t.Errorf("a member of the team does not see the entry: start answer %t, window %t", start != nil, window != nil)
				}
				status, body := former.send(t, http.MethodPost, "/api/trash/"+entry(present)+"/restore", nil)
				if status != http.StatusOK {
					t.Fatalf("restore as member: %d %.100s", status, body)
				}
				authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+f.private+"/members/"+user.ID, map[string]any{"member": false}, "", http.StatusNoContent)
				status, _ = former.send(t, http.MethodGet, path+live, nil)
				start, window := f.trashed(t, former, restore)
				restored, _ := former.send(t, http.MethodPost, "/api/trash/"+entry(restore)+"/restore", nil)
				removed, _ := former.send(t, http.MethodDelete, "/api/trash/"+entry(purge), nil)
				if status == http.StatusOK {
					if start == nil || window == nil || restored != http.StatusOK || removed != http.StatusNoContent {
						t.Errorf("readable after leaving: start %t, window %t, restore %d, purge %d", start != nil, window != nil, restored, removed)
					}
				} else if start != nil || window != nil || restored != http.StatusForbidden || removed != http.StatusForbidden {
					t.Errorf("unreadable after leaving: GET %d, start %t, window %t, restore %d, purge %d", status, start != nil, window != nil, restored, removed)
				}
			})
		}
	}
}

func TestIssueDeletePartialUndo(t *testing.T) {
	f := newParentRelationFixture(t)
	parent := f.issue(t, f.person.client, "Parent", nil)
	mine := f.issue(t, f.person.client, "Mine", map[string]any{"parentId": parent})
	child := func(team, above string) string {
		return f.issue(t, f.admin, "Child", map[string]any{"teamId": team, "parentId": above})
	}
	kept, moved := child(f.private, parent), child(f.open, parent)
	deeper := child(f.private, mine)
	below := child(f.public, kept)
	if status, body := f.person.send(t, http.MethodDelete, "/api/issue-records/"+parent, nil); status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", status, body)
	}
	check := func(id, want string) {
		t.Helper()
		if got := optionalID(f.stored(t, id).ParentID); got != want {
			t.Errorf("%s has parent %q, want %q", id, got, want)
		}
	}
	if f.exists(t, mine) {
		t.Error("editable child remains")
	}
	check(kept, "")
	check(deeper, "")
	check(moved, "")
	check(below, kept)
	next := f.issue(t, f.admin, "New parent", nil)
	f.patch(t, "/api/issue-records/"+moved, map[string]any{"parentId": next})
	entry, _ := f.trashed(t, f.person, parent)
	if entry == nil {
		t.Fatal("missing parent entry")
	}
	if status, body := f.person.send(t, http.MethodPost, "/api/trash/"+entry.ID+"/restore", nil); status != http.StatusOK {
		t.Fatalf("restore: %d %s", status, body)
	}
	check(mine, parent)
	check(kept, parent)
	check(deeper, mine)
	check(moved, next)
	check(below, kept)
}

func TestIssueDeleteFamilyWithLimitedKey(t *testing.T) {
	f := newParentRelationFixture(t)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	limited := linkEditor{f.initiativeLinkFixture, http.DefaultClient, key}
	admin := linkEditor{f.initiativeLinkFixture, f.admin, ""}
	for _, caller := range []linkEditor{limited, admin} {
		parent := f.issue(t, f.admin, "Parent", nil)
		other := f.issue(t, f.admin, "Other", map[string]any{"teamId": f.private, "parentId": parent})
		if status, body := caller.send(t, http.MethodDelete, "/api/issues/"+parent, nil); status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", status, body)
		}
		if f.exists(t, other) != (caller.token != "") {
			t.Error("deletion did not follow the key's teams")
		}
		entry, _ := f.trashed(t, admin, parent)
		if entry == nil {
			t.Fatal("missing parent entry")
		}
		if status, body := limited.send(t, http.MethodPost, "/api/trash/"+entry.ID+"/restore", nil); status != http.StatusOK {
			t.Fatalf("restore: %d %s", status, body)
		}
		if caller.token != "" {
			if optionalID(f.stored(t, other).ParentID) != parent {
				t.Error("undo did not put back the detached link")
			}
			continue
		}
		child, _ := f.trashed(t, admin, other)
		if child == nil || f.exists(t, other) {
			t.Fatal("the child outside the key's teams must stay in the trash")
		}
		if status, _ := limited.send(t, http.MethodDelete, "/api/trash/"+child.ID, nil); status != http.StatusForbidden {
			t.Errorf("limited purge: %d", status)
		}
		if status, _ := admin.send(t, http.MethodDelete, "/api/trash/"+child.ID, nil); status != http.StatusNoContent {
			t.Errorf("purge: %d", status)
		}
	}
}

func TestTrashKeepsDirectIssueShare(t *testing.T) {
	for _, role := range []string{"editor", "viewer"} {
		t.Run(role, func(t *testing.T) {
			f := newParentRelationFixture(t)
			author := f.admin
			membership := func(join bool) {
				authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+f.private+"/members/"+f.user.ID, map[string]any{"member": join}, "", http.StatusNoContent)
			}
			if role == "viewer" {
				// The creator deletes while still a member. Only the direct share remains after leaving.
				membership(true)
				author = f.person.client
			}
			trash := func() string {
				id := f.issue(t, author, "Shared", map[string]any{"teamId": f.private})
				f.share(t, id, role)
				if status, body := f.person.send(t, http.MethodDelete, "/api/issue-records/"+id, nil); status != http.StatusNoContent {
					t.Fatalf("delete shared issue: %d %s", status, body)
				}
				return id
			}
			restore, purge := trash(), trash()
			if role == "viewer" {
				membership(false)
			}
			for _, id := range []string{restore, purge} {
				start, window := f.trashed(t, f.person, id)
				if start == nil || window == nil || start.ID != window.ID {
					t.Fatalf("shared issue: start %t, window %t", start != nil, window != nil)
				}
				if strings.Contains(string(window.Payload), "permissions") {
					t.Error("the trash window returned the issue permissions")
				}
				path := "/api/trash/" + start.ID
				if id == restore {
					if status, body := f.person.send(t, http.MethodPost, path+"/restore", nil); status != http.StatusOK || !f.exists(t, id) {
						t.Fatalf("restore shared issue: %d %.200s", status, body)
					}
				} else if status, body := f.person.send(t, http.MethodDelete, path, nil); status != http.StatusNoContent {
					t.Fatalf("purge shared issue: %d %.200s", status, body)
				}
				if start, window := f.trashed(t, f.person, id); start != nil || window != nil {
					t.Error("entry still listed after restore or purge")
				}
			}
		})
	}
}

func TestTrashUndoUsesRecordedChildren(t *testing.T) {
	for _, links := range []*domain.TrashLinks{nil, {ChildIssueIDs: []string{"detached"}}} {
		team := domain.Team{ID: "open"}
		viewer := domain.User{ID: "viewer"}
		data := domain.Bootstrap{
			Viewer: viewer, ViewerRole: "member", Teams: []domain.Team{team},
			Issues: []domain.Issue{
				{ID: "restored", SubIssueIDs: []string{"stale", "editable"}},
				{ID: "detached", Team: team},
				{ID: "stale", Team: team},
				{ID: "editable", Team: team, Creator: viewer},
			},
		}
		edit := (&server{}).familyEditor(httptest.NewRequest(http.MethodPost, "/", nil))
		restoreIssueLinks(&data, "restored", links, edit)
		want := []string{"editable"}
		if links != nil {
			want = append(want, "detached")
		}
		for _, issue := range data.Issues[1:] {
			if (optionalID(issue.ParentID) == "restored") != slices.Contains(want, issue.ID) {
				t.Errorf("links %v, child %s has parent %q", links, issue.ID, optionalID(issue.ParentID))
			}
		}
		if got := data.Issues[0].SubIssueIDs; len(got) != len(want) || slices.Contains(got, "stale") {
			t.Errorf("children %v, want %v", got, want)
		}
	}
}

func TestTrashAdminTeamAccess(t *testing.T) {
	f := newParentRelationFixture(t)
	client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Administrator", idgen.New("trash-admin-")+"@example.test", "admin", f.public)
	admin := linkEditor{f.initiativeLinkFixture, client, ""}
	now := time.Now().UTC()
	retired := domain.Team{ID: idgen.New("team-"), Key: "RET", Name: "Retired", RetiredAt: &now}
	archived := domain.Team{ID: idgen.New("team-"), Key: "ARC", Name: "Archived", ArchivedAt: &now}
	for _, test := range []struct {
		name    string
		teams   []string
		visible bool
	}{
		{"deleted team", []string{idgen.New("gone-")}, true},
		{"retired team", []string{retired.ID}, true},
		{"archived team", []string{archived.ID}, true},
		{"own deletion in a private team", []string{f.private}, false},
		{"private and open teams", []string{f.private, f.public}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var restore, purge domain.TrashEntry
			err := f.peers.stores[0].MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.trash_teams", "", nil, func(data *domain.Bootstrap) error {
				for _, team := range []domain.Team{retired, archived} {
					if !slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return item.ID == team.ID }) {
						data.Teams = append(data.Teams, team)
					}
				}
				for _, entry := range []*domain.TrashEntry{&restore, &purge} {
					project := domain.Project{ID: idgen.New("project-"), Name: test.name, TeamIDs: test.teams}
					if err := appendTrash(data, "project", project.ID, project.Name, deletedProjectPayload{Project: project}); err != nil {
						return err
					}
					data.Trash[0].DeletedBy = user
					*entry = data.Trash[0]
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			start, window := f.trashed(t, admin, restore.ResourceID)
			if (start != nil) != test.visible || (window != nil) != test.visible {
				t.Errorf("listed at start %t, in window %t, want %t", start != nil, window != nil, test.visible)
			}
			wantRestore, wantPurge := http.StatusOK, http.StatusNoContent
			if !test.visible {
				wantRestore, wantPurge = http.StatusForbidden, http.StatusForbidden
			}
			if status, body := admin.send(t, http.MethodPost, "/api/trash/"+restore.ID+"/restore", nil); status != wantRestore {
				t.Errorf("restore %d, want %d: %.200s", status, wantRestore, body)
			}
			if status, body := admin.send(t, http.MethodDelete, "/api/trash/"+purge.ID, nil); status != wantPurge {
				t.Errorf("purge %d, want %d: %.200s", status, wantPurge, body)
			}
		})
	}
}
