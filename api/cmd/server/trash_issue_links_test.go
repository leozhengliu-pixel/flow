package main

import (
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func (f parentRelationFixture) trashKeepingChildren(t *testing.T, id string) func() {
	t.Helper()
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+id+"?subIssues=keep", nil, f.key, http.StatusNoContent)
	for _, entry := range f.bootstrap(t).Trash {
		if entry.ResourceType == "issue" && entry.ResourceID == id {
			return func() {
				t.Helper()
				authRequest[any](t, f.admin, http.MethodPost, f.host.URL+"/api/trash/"+entry.ID+"/restore", nil, f.key, http.StatusOK)
			}
		}
	}
	t.Fatal("missing issue in trash")
	return nil
}

func TestTrashRestoreCustomerRequestTargets(t *testing.T) {
	f := parentRelationFixture{initiativeLinkFixture: newInitiativeLinkFixture(t)}
	issue := f.issue(t, f.admin, "Original", nil)
	other := f.issue(t, f.admin, "Other", nil)
	project := f.project(t, "Destination", f.public)
	request := func(body string) string {
		t.Helper()
		return authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, f.host.URL+"/api/customer-requests",
			map[string]any{"body": body, "issueId": issue}, f.key, http.StatusCreated).ID
	}
	moved, linked, free := request("Project"), request("Other issue"), request("Unassigned")
	restore := f.trashKeepingChildren(t, issue)
	f.patch(t, "/api/customer-requests/"+moved, map[string]any{"projectId": project})
	f.patch(t, "/api/customer-requests/"+linked, map[string]any{"issueId": other})
	restore()
	data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.key)
	if !ok {
		t.Fatal("missing workspace")
	}
	check := func(id, issueID, projectID string) {
		t.Helper()
		for _, item := range data.CustomerRequests {
			if item.ID == id {
				if item.IssueID != issueID || item.ProjectID != projectID {
					t.Errorf("request %s has issue %q and project %q, want %q and %q", id, item.IssueID, item.ProjectID, issueID, projectID)
				}
				return
			}
		}
		t.Errorf("missing request %s", id)
	}
	check(moved, "", project)
	check(linked, other, "")
	check(free, issue, "")
}

func TestTrashRestoreParentRelations(t *testing.T) {
	f := parentRelationFixture{initiativeLinkFixture: newInitiativeLinkFixture(t)}
	above := f.issue(t, f.admin, "Above", nil)
	parent := f.issue(t, f.admin, "Parent", map[string]any{"parentId": above})
	moved := f.issue(t, f.admin, "Moved", nil)
	cycle := f.issue(t, f.admin, "Ancestor", nil)
	kept := f.issue(t, f.admin, "Kept", nil)
	next := f.issue(t, f.admin, "New parent", nil)
	f.relate(t, parent, "parent_of", moved)
	f.relate(t, cycle, "sub_issue_of", parent)
	valid := f.relate(t, kept, "sub_issue_of", parent)
	restore := f.trashKeepingChildren(t, parent)
	f.patch(t, "/api/issue-records/"+moved, map[string]any{"parentId": next})
	f.patch(t, "/api/issue-records/"+above, map[string]any{"parentId": cycle})
	restore()
	for id, want := range map[string]string{parent: above, moved: next, cycle: "", kept: parent} {
		got := f.stored(t, id)
		if optionalID(got.ParentID) != want {
			t.Errorf("%s parent = %q, want %q", id, optionalID(got.ParentID), want)
		}
		if id == parent && !slices.Equal(got.SubIssueIDs, []string{kept}) {
			t.Errorf("restored children = %v", got.SubIssueIDs)
		}
		if id == parent || id == kept {
			if len(got.Relations) != 1 || got.Relations[0].ID != valid {
				t.Errorf("%s relations = %v, want only %s", id, got.Relations, valid)
			}
		} else if len(got.Relations) != 0 {
			t.Errorf("%s relations = %v, want none", id, got.Relations)
		}
	}
}

func TestDeleteRelationPreservesCurrentParent(t *testing.T) {
	f := parentRelationFixture{initiativeLinkFixture: newInitiativeLinkFixture(t)}
	for _, side := range []string{"parent", "child"} {
		t.Run(side, func(t *testing.T) {
			old := f.issue(t, f.admin, "Old", nil)
			child := f.issue(t, f.admin, "Child", nil)
			next := f.issue(t, f.admin, "Current", nil)
			link := f.relate(t, old, "parent_of", child)
			f.patch(t, "/api/issue-records/"+child, map[string]any{"parentId": next})
			id := old
			if side == "child" {
				id = child
			}
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+id+"/relations/"+link, nil, f.key, http.StatusNoContent)
			got := f.stored(t, child)
			if optionalID(got.ParentID) != next || !slices.Contains(f.stored(t, next).SubIssueIDs, child) {
				t.Error("current parent link changed")
			}
			if len(got.Relations) != 0 || len(f.stored(t, old).Relations) != 0 {
				t.Error("removed relation still present")
			}
		})
	}
}

func TestTrashRelationEndpointEdit(t *testing.T) {
	for _, mode := range []string{"single", "family", "selection"} {
		t.Run(mode, func(t *testing.T) {
			f := selectionFixture(t)
			root := f.issue(t, f.admin, "Root", nil)
			other := f.issue(t, f.admin, "Other", nil)
			f.relate(t, root, "blocks", other)
			ids := []string{root}
			if mode != "single" {
				var fields map[string]any
				if mode == "family" {
					fields = map[string]any{"parentId": root}
				}
				second := f.issue(t, f.admin, "Second", fields)
				f.relate(t, second, "related", other)
				ids = append(ids, second)
			}
			before := f.stored(t, other)
			if mode == "selection" {
				authRequest[any](t, f.admin, http.MethodPost, f.host.URL+deleteSelectionPath, map[string]any{"issueIds": ids}, f.key, http.StatusNoContent)
			} else {
				authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+root, nil, f.key, http.StatusNoContent)
			}
			edit := func(version int64, title string, links int) domain.Issue {
				t.Helper()
				got := authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+other,
					map[string]any{"expectedVersion": version, "title": title}, f.key, http.StatusOK)
				if got.Title != title || len(got.Relations) != links {
					t.Fatalf("title %q, links %d", got.Title, len(got.Relations))
				}
				return got
			}
			changed := edit(before.Version, "During", 0)
			for _, entry := range f.bootstrap(t).Trash {
				if entry.ResourceType == "issue" && (entry.ResourceID == root || mode == "selection" && slices.Contains(ids, entry.ResourceID)) {
					authRequest[any](t, f.admin, http.MethodPost, f.host.URL+"/api/trash/"+entry.ID+"/restore", nil, f.key, http.StatusOK)
				}
			}
			edit(changed.Version, "After", len(ids))
		})
	}
}
