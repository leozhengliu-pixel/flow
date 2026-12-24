package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// parentRelationFixture has a member of one team, and a second team that is open
// to the workspace and that the member is not in.
type parentRelationFixture struct {
	initiativeLinkFixture
	open   string
	person linkEditor
	user   domain.User
	secret string
}

func newParentRelationFixture(t *testing.T) parentRelationFixture {
	t.Helper()
	f := parentRelationFixture{initiativeLinkFixture: newInitiativeLinkFixture(t)}
	f.open = authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Open", "key": "OPN"}, "", http.StatusCreated).ID
	client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("relation-member-")+"@example.test", "member", f.public)
	f.person, f.user = linkEditor{f.initiativeLinkFixture, client, ""}, user
	f.secret = authRequest[struct{ Secret string }](t, client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Member's key", "scopes": []string{"read", "write"}}, f.key, http.StatusCreated).Secret
	return f
}

func (f parentRelationFixture) issue(t *testing.T, client *http.Client, title string, more map[string]any) string {
	t.Helper()
	input := map[string]any{"title": title, "teamId": f.public}
	for name, value := range more {
		input[name] = value
	}
	return authRequest[domain.Issue](t, client, http.MethodPost, f.host.URL+"/api/issue-records", input, f.key, http.StatusCreated).ID
}

func (f parentRelationFixture) share(t *testing.T, issue, role string) {
	t.Helper()
	authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issue-records/"+issue+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": f.user.ID, "role": role}}}, f.key, http.StatusOK)
}

func (f parentRelationFixture) stored(t *testing.T, issue string) domain.Issue {
	t.Helper()
	return authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+issue, nil, f.key, http.StatusOK)
}

func (f parentRelationFixture) relate(t *testing.T, issue, kind, related string) string {
	t.Helper()
	return authRequest[domain.IssueRelation](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+issue+"/relations", map[string]any{"type": kind, "relatedIssueId": related}, f.key, http.StatusCreated).ID
}

func (f parentRelationFixture) saveIssue(t *testing.T, arguments map[string]any) (bool, string) {
	t.Helper()
	_, response := mcpWithToken(t, f.host.Config.Handler, f.secret, "tools/call", map[string]any{"name": "save_issue", "arguments": arguments}, nil)
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	result, _ := response["result"].(map[string]any)
	return result != nil && result["isError"] != true, string(raw)
}

// The parent belongs to the sub-issue: whoever may not edit an issue does not
// change its parent, whichever of the two issues the relation is sent for.
func TestParentRelationNeedsEditorOfSubIssue(t *testing.T) {
	f := newParentRelationFixture(t)
	for _, target := range []struct {
		name, team, role string
	}{
		{"an issue of an open team", f.open, ""},
		{"an issue shared to read", f.private, "viewer"},
		{"an issue shared to comment", f.private, "commenter"},
	} {
		for _, path := range []string{"/api/issues/", "/api/issue-records/"} {
			t.Run(target.name+path, func(t *testing.T) {
				unseen := func(title string) string {
					t.Helper()
					id := f.issue(t, f.admin, title, map[string]any{"teamId": target.team})
					if target.role != "" {
						f.share(t, id, target.role)
					}
					return id
				}
				own := f.issue(t, f.person.client, "Own", nil)
				other := unseen("Other")
				if status, _ := f.person.send(t, http.MethodGet, "/api/issue-records/"+other, nil); status != http.StatusOK {
					t.Fatalf("reads the other issue: %d", status)
				}
				if status, body := f.person.send(t, http.MethodPatch, "/api/issue-records/"+other, map[string]any{"parentId": own}); status == http.StatusOK {
					t.Fatalf("edits the other issue: %s", body)
				}

				if status, body := f.person.send(t, http.MethodPost, path+own+"/relations", map[string]any{"type": "parent_of", "relatedIssueId": other}); status != http.StatusForbidden {
					t.Errorf("adds it below an own issue: %d %s", status, body)
				}
				if parent := optionalID(f.stored(t, other).ParentID); parent != "" {
					t.Errorf("the other issue got the parent %s", parent)
				}
				second := unseen("Second")
				if status, body := f.person.send(t, http.MethodPost, path+second+"/relations", map[string]any{"type": "sub_issue_of", "relatedIssueId": own}); status != http.StatusForbidden {
					t.Errorf("adds it from the other side: %d %s", status, body)
				}
				if parent := optionalID(f.stored(t, second).ParentID); parent != "" {
					t.Errorf("the second issue got the parent %s", parent)
				}

				placed := unseen("Placed")
				relation := f.relate(t, own, "parent_of", placed)
				for _, side := range []string{placed, own} {
					status, body := f.person.send(t, http.MethodDelete, path+side+"/relations/"+relation, nil)
					if stored := f.stored(t, placed); status != http.StatusForbidden || optionalID(stored.ParentID) != own || !slices.ContainsFunc(stored.Relations, func(item domain.IssueRelation) bool { return item.ID == relation }) {
						t.Errorf("removes the parent from the side of %v: %d %s, stored parent %q", map[bool]string{true: "the parent", false: "the sub-issue"}[side == own], status, body, optionalID(stored.ParentID))
					}
				}

				// Its own issue may stand below one that it can only read, and
				// another relation is content of the issue it is sent for.
				mine := f.issue(t, f.person.client, "Mine", nil)
				for _, parent := range []string{own, other} {
					status, body := f.person.send(t, http.MethodPost, path+mine+"/relations", map[string]any{"type": "sub_issue_of", "relatedIssueId": parent})
					var created domain.IssueRelation
					if err := json.Unmarshal([]byte(body), &created); status != http.StatusCreated || err != nil || optionalID(f.stored(t, mine).ParentID) != parent {
						t.Errorf("sets the parent of its own issue: %d %s", status, body)
						continue
					}
					if status, body := f.person.send(t, http.MethodDelete, path+mine+"/relations/"+created.ID, nil); status != http.StatusNoContent || f.stored(t, mine).ParentID != nil {
						t.Errorf("removes the parent of its own issue: %d %s", status, body)
					}
				}
				if status, body := f.person.send(t, http.MethodPost, path+own+"/relations", map[string]any{"type": "parent_of", "relatedIssueId": mine}); status != http.StatusCreated || optionalID(f.stored(t, mine).ParentID) != own {
					t.Errorf("adds an own issue below another: %d %s", status, body)
				}
				if status, body := f.person.send(t, http.MethodPost, path+own+"/relations", map[string]any{"type": "blocks", "relatedIssueId": other}); status != http.StatusCreated {
					t.Errorf("blocks the other issue: %d %s", status, body)
				}
			})
		}
	}
}

// The same rule for the issue tool, which names the sub-issue.
func TestParentByIssueToolNeedsEditorOfSubIssue(t *testing.T) {
	f := newParentRelationFixture(t)
	own, mine := f.issue(t, f.person.client, "Own", nil), f.issue(t, f.person.client, "Mine", nil)
	for _, team := range []string{f.open, f.private} {
		other := f.issue(t, f.admin, "Other", map[string]any{"teamId": team})
		if team == f.private {
			f.share(t, other, "viewer")
		}
		if done, body := f.saveIssue(t, map[string]any{"id": other, "parentId": own}); done || f.stored(t, other).ParentID != nil {
			t.Errorf("sets the parent: %s", body)
		}
		placed := f.issue(t, f.admin, "Placed", map[string]any{"teamId": team})
		if team == f.private {
			f.share(t, placed, "viewer")
		}
		f.relate(t, own, "parent_of", placed)
		if done, body := f.saveIssue(t, map[string]any{"id": placed, "parentId": nil}); done || optionalID(f.stored(t, placed).ParentID) != own {
			t.Errorf("takes the parent away: %s", body)
		}
		// Below an issue that it can only read.
		if done, body := f.saveIssue(t, map[string]any{"id": mine, "parentId": other}); !done || optionalID(f.stored(t, mine).ParentID) != other {
			t.Errorf("sets the parent of its own issue: %s", body)
		}
	}
}

// A sub-issue inherits what is shared on its parents. A relation that somebody
// adds to an own issue gives nobody a higher role on the other one, nor on the
// issues below it.
func TestParentRelationKeepsRoles(t *testing.T) {
	f := newParentRelationFixture(t)
	for _, target := range []struct{ name, team string }{{"an issue of an open team", f.open}, {"an issue shared to read", f.private}} {
		t.Run(target.name, func(t *testing.T) {
			other := f.issue(t, f.admin, "Other", map[string]any{"teamId": target.team})
			if target.team == f.private {
				f.share(t, other, "viewer")
			}
			below := f.issue(t, f.admin, "Below", map[string]any{"teamId": f.private, "parentId": other})
			outcome := func(issue string) map[string]int {
				t.Helper()
				result := map[string]int{}
				result["read"], _ = f.person.send(t, http.MethodGet, "/api/issue-records/"+issue, nil)
				result["comment"], _ = f.person.send(t, http.MethodPost, "/api/issue-records/"+issue+"/comments", map[string]any{"body": "Text"})
				result["edit"], _ = f.person.send(t, http.MethodPatch, "/api/issue-records/"+issue, map[string]any{"title": idgen.New("Title ")})
				result["edit by the old route"], _ = f.person.send(t, http.MethodPatch, "/api/issues/"+issue, map[string]any{"title": idgen.New("Title ")})
				result["bulk edit"], _ = f.person.send(t, http.MethodPost, "/api/issue-records/batch", map[string]any{"issueIds": []string{issue}, "update": map[string]any{"title": idgen.New("Title ")}})
				result["share"], _ = f.person.send(t, http.MethodPut, "/api/issue-records/"+issue+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": f.user.ID, "role": "editor"}}})
				if done, _ := f.saveIssue(t, map[string]any{"id": issue, "title": idgen.New("Title ")}); done {
					result["tool"] = http.StatusOK
				}
				return result
			}
			before := map[string]map[string]int{"the other issue": outcome(other), "the issue below it": outcome(below)}

			own := f.issue(t, f.person.client, "Own", nil)
			if status, body := f.person.send(t, http.MethodPut, "/api/issue-records/"+own+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": f.user.ID, "role": "editor"}}}); status != http.StatusOK {
				t.Fatalf("shares its own issue: %d %s", status, body)
			}
			status, _ := f.person.send(t, http.MethodPost, "/api/issue-records/"+own+"/relations", map[string]any{"type": "parent_of", "relatedIssueId": other})
			t.Logf("the relation answered %d", status)
			for name, issue := range map[string]string{"the other issue": other, "the issue below it": below} {
				for way, after := range outcome(issue) {
					if was := before[name][way]; after != was {
						t.Errorf("%s of %s: %d before the relation, %d after", way, name, was, after)
					}
				}
			}
		})
	}
}

// Whoever may edit the sub-issue through a share of an issue above it, with the
// whole workspace or in person, still takes it out of its parent. A key limited
// to teams does so only for an issue of its teams.
func TestParentRelationKeepsInheritedEditors(t *testing.T) {
	f := newParentRelationFixture(t)
	limited := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for _, grant := range []map[string]string{{"subjectType": "user", "subjectId": f.user.ID, "role": "editor"}, {"subjectType": "workspace", "role": "editor"}} {
		top := f.issue(t, f.admin, "Top", map[string]any{"teamId": f.open})
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issue-records/"+top+"/permissions", map[string]any{"permissions": []map[string]string{grant}}, f.key, http.StatusOK)
		middle := f.issue(t, f.admin, "Middle", map[string]any{"teamId": f.open, "parentId": top})
		below := f.issue(t, f.admin, "Below", map[string]any{"teamId": f.open})
		relation := f.relate(t, middle, "parent_of", below)
		if status, body := f.person.send(t, http.MethodDelete, "/api/issue-records/"+middle+"/relations/"+relation, nil); status != http.StatusNoContent || f.stored(t, below).ParentID != nil {
			t.Errorf("an editor by a %s share takes the sub-issue out: %d %s", grant["subjectType"], status, body)
		}
	}

	// The administrator, whose key names only the public team.
	key := linkEditor{f.initiativeLinkFixture, http.DefaultClient, limited}
	own, other, same := f.issue(t, f.admin, "Own", nil), f.issue(t, f.admin, "Other", map[string]any{"teamId": f.private}), f.issue(t, f.admin, "Same", nil)
	outside, inside := f.relate(t, own, "parent_of", other), f.relate(t, own, "parent_of", same)
	if status, body := key.send(t, http.MethodDelete, "/api/issue-records/"+own+"/relations/"+outside, nil); status < http.StatusBadRequest || optionalID(f.stored(t, other).ParentID) != own {
		t.Errorf("the key takes out an issue of another team: %d %s", status, body)
	}
	if status, body := key.send(t, http.MethodDelete, "/api/issue-records/"+own+"/relations/"+inside, nil); status != http.StatusNoContent || f.stored(t, same).ParentID != nil {
		t.Errorf("the key takes out an issue of its team: %d %s", status, body)
	}
}

// A relation is removed by whoever sees it: an issue that the caller cannot
// read keeps its relations and its parent.
func TestRemovedRelationNeedsSightOfBothIssues(t *testing.T) {
	f := newParentRelationFixture(t)
	client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Admin outside", idgen.New("relation-admin-")+"@example.test", "admin", f.public)
	admin := linkEditor{f.initiativeLinkFixture, client, ""}
	limited := authRequest[struct{ Secret string }](t, f.person.client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Limited", "scopes": []string{"read", "write"}, "teamIds": []string{f.public}}, f.key, http.StatusCreated).Secret
	for _, test := range []struct {
		name, team, role string
		caller           linkEditor
		sees             bool
	}{
		{"a member outside the private team", f.private, "", f.person, false},
		{"an admin outside the private team", f.private, "", admin, false},
		{"a key for another team", f.open, "", linkEditor{f.initiativeLinkFixture, http.DefaultClient, limited}, false},
		{"a member with a grant to read", f.private, "viewer", f.person, true},
		{"a member and an open team", f.open, "", f.person, true},
	} {
		for _, kind := range []string{"blocks", "related", "sub_issue_of", "parent_of"} {
			if test.role == "viewer" && kind == "sub_issue_of" {
				continue // An own issue below a read-only shared parent already gets 403 on main.
			}
			for _, path := range []string{"/api/issues/", "/api/issue-records/"} {
				t.Run(test.name+"/"+kind+path, func(t *testing.T) {
					own := f.issue(t, f.admin, "Own", nil)
					other := f.issue(t, f.admin, "Other", map[string]any{"teamId": test.team})
					if test.role != "" {
						f.share(t, other, test.role)
					}
					relation := f.relate(t, own, kind, other)
					read, _ := test.caller.send(t, http.MethodGet, "/api/issue-records/"+other, nil)
					if (read == http.StatusOK) != test.sees {
						t.Fatalf("reads the other issue: %d", read)
					}
					before := f.stored(t, other)
					status, body := test.caller.send(t, http.MethodDelete, path+own+"/relations/"+relation, nil)
					after, left := f.stored(t, other), f.stored(t, own)
					kept := slices.ContainsFunc(after.Relations, func(item domain.IssueRelation) bool { return item.ID == relation })
					want := http.StatusNotFound
					if test.sees && kind == "parent_of" {
						want = http.StatusForbidden // The parent belongs to the sub-issue.
					} else if test.sees {
						if status != http.StatusNoContent || kept {
							t.Errorf("does not remove it: %d %s", status, body)
						}
						return
					}
					if status != want {
						t.Errorf("answers %d, want %d: %s", status, want, body)
					}
					if !kept || !slices.ContainsFunc(left.Relations, func(item domain.IssueRelation) bool { return item.ID == relation }) {
						t.Error("the relation is gone")
					}
					if optionalID(after.ParentID) != optionalID(before.ParentID) || !slices.Equal(after.SubIssueIDs, before.SubIssueIDs) {
						t.Errorf("the other issue has the parent %q and the sub-issues %v", optionalID(after.ParentID), after.SubIssueIDs)
					}
				})
			}
		}
	}
}
