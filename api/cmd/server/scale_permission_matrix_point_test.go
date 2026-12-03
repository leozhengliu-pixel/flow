package main

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScalePermissionMatrixPointAuthorization(t *testing.T) {
	documentReadAuthorityEnv(t)
	defer completeDocumentAuthorizationReads.Store(false)
	defer completeIssueWriteReads.Store(false)
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) { checkPointAuthorizationMatrix(t, repo) })
	}
}

func checkPointAuthorizationMatrix(t *testing.T, repo *store.SQLiteStore) {
	t.Helper()
	d := seedDocumentReadAuthority(t, repo, 1024)
	f := d.policyDifferentialFixture
	workspace := f.data.Workspace.URLKey
	for _, name := range []string{"suspended", "removed"} {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("point-user-")+"@example.test", "member", f.public)
		f.principals = append(f.principals, policyFixturePrincipal{name, user})
	}
	owner, member, guest := f.principals[1].user, f.principals[2].user, f.principals[3].user
	publicIssue, privateIssue, childIssue := d.prefix+"issue-public", d.prefix+"issue-private", d.prefix+"issue-child"
	cycleID := d.prefix + "cycle"
	const formerAlias = "P284-419"
	projectAlias := d.prefix + "project-former-slug"
	var privateTeam, childTeam string
	if err := repo.MutateWorkspace(t.Context(), workspace, "point_authorization.seed", "", nil, func(data *domain.Bootstrap) error {
		var public, private, child domain.Team
		for _, team := range data.Teams {
			switch {
			case team.ID == f.public:
				public = team
			case strings.HasPrefix(team.ID, "m2-private-"):
				private = team
			case strings.HasPrefix(team.ID, "m2-child-"):
				child = team
			}
		}
		privateTeam, childTeam = private.ID, child.ID
		data.Issues = append(data.Issues,
			domain.Issue{ID: publicIssue, Identifier: "P284-420", PreviousIdentifiers: []string{formerAlias}, Title: "Public", Team: public, Creator: member},
			domain.Issue{ID: privateIssue, Identifier: "P284-421", Title: "Private", Team: private, Creator: owner, Permissions: []domain.IssuePermission{{SubjectType: "user", SubjectID: guest.ID, Role: "editor"}}},
			domain.Issue{ID: childIssue, Identifier: "P284-422", Title: "Child", Team: child, Creator: owner, ParentID: &privateIssue},
		)
		data.Cycles = append(data.Cycles, domain.Cycle{ID: cycleID, TeamID: f.public})
		for i := range data.Projects {
			if data.Projects[i].ID == d.prefix+"project-public" {
				data.Projects[i].PreviousSlugIDs = []string{projectAlias}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sessions := map[string]string{}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		sessions[principal.user.ID] = token
	}
	suspended, removed := f.principals[5].user, f.principals[6].user
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, suspended.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveMember(t.Context(), f.data.Workspace.ID, removed.ID); err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	documents, issues := "/api/documents/", "/api/issue-records/"
	estimate := map[string]any{"estimate": 3}
	routes := []documentAuthRoutesRoute{
		{"save", http.MethodPatch, documents + d.public, map[string]any{"content": "Saved content"}},
		{"link-project", http.MethodPatch, documents + d.public, map[string]any{"projectIds": []string{d.prefix + "project-public"}}},
		{"link-private-project", http.MethodPatch, documents + d.public, map[string]any{"projectIds": []string{d.prefix + "project-private"}}},
		{"change-teams", http.MethodPatch, documents + d.public, map[string]any{"teamIds": []string{privateTeam, childTeam}}},
		{"open-comments", http.MethodGet, documents + d.public + "/comments", nil},
		{"private-comments", http.MethodGet, documents + d.private + "/comments", nil},
		{"inherited-comments", http.MethodGet, documents + d.inherited + "/comments", nil},
		{"add-granted-comment", http.MethodPost, documents + d.granted + "/comments", map[string]any{"body": "Comment"}},
		{"history", http.MethodGet, documents + d.linked + "/history", nil},
		{"permissions", http.MethodGet, documents + d.granted + "/permissions", nil},
		{"subscribers", http.MethodGet, documents + d.public + "/subscribers", nil},
		{"delete", http.MethodDelete, documents + d.private, nil},
		{"estimate", http.MethodPatch, issues + publicIssue, estimate},
		{"estimate-alias", http.MethodPatch, issues + formerAlias, estimate},
		{"estimate-private", http.MethodPatch, issues + privateIssue, estimate},
		{"estimate-child", http.MethodPatch, issues + childIssue, estimate},
		{"issue-targets", http.MethodPatch, issues + publicIssue, map[string]any{"projectId": d.prefix + "project-public", "cycleId": cycleID, "assigneeId": guest.ID}},
		{"issue-parent", http.MethodPatch, issues + publicIssue, map[string]any{"parentId": privateIssue}},
		{"issue-suspended-assignee", http.MethodPatch, issues + publicIssue, map[string]any{"assigneeId": suspended.ID}},
		{"issue-removed-assignee", http.MethodPatch, issues + publicIssue, map[string]any{"assigneeId": removed.ID}},
		{"link-existing-project-alias", http.MethodPatch, documents + d.linked, map[string]any{"projectIds": []string{projectAlias}}},
		{"move-issue-to-private-team", http.MethodPatch, issues + publicIssue, map[string]any{"teamId": privateTeam}},
		{"issue-private-project-target", http.MethodPatch, issues + publicIssue, map[string]any{"projectId": d.prefix + "project-private"}},
	}
	compare := func(t *testing.T, user domain.User, key *domain.APIKey, route documentAuthRoutesRoute) bool {
		t.Helper()
		completeDocumentAuthorizationReads.Store(true)
		completeIssueWriteReads.Store(true)
		before, _ := documentAuthRoutesAuthorize(t, f, f.probe, user, key, sessions[user.ID], route.method, route.path, route.body, false)
		completeDocumentAuthorizationReads.Store(false)
		completeIssueWriteReads.Store(false)
		after, _ := documentAuthRoutesAuthorize(t, f, f.probe, user, key, sessions[user.ID], route.method, route.path, route.body, false)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("authorization changed: before=%d %s after=%d %s", before.Code, before.Body, after.Code, after.Body)
		}
		return after.Code == http.StatusNoContent
	}
	controls := map[string]bool{
		"admin/session/save": true, "member-private-outsider/session/estimate": true,
		"member-private-outsider/session/private-comments": false, "sub-team-inheritance/session/inherited-comments": true,
		"guest-explicit/session/add-granted-comment": true, "guest-explicit/session/estimate-child": true,
		"admin/unrestricted/estimate-alias": true, "admin/selected-set/estimate": true, "admin/selected-set/estimate-private": false,
		"admin/selected-empty/open-comments": false, "suspended/session/save": false, "removed/session/estimate": false,
		"admin/session/link-existing-project-alias": true,
	}
	documentAuthRoutesCredentials(f, func(name string, user domain.User, key *domain.APIKey) {
		for _, route := range routes {
			cell := name + "/" + route.name
			t.Run(cell, func(t *testing.T) {
				allowed := compare(t, user, key, route)
				if want, ok := controls[cell]; ok && allowed != want {
					t.Fatalf("fixture control allowed=%v, want %v", allowed, want)
				}
			})
		}
	})
	if err := repo.MutateWorkspace(store.WithMetadataFields(t.Context(), "workspaceSettings"), workspace, "point_authorization.require_mfa", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.RequireTwoFactor, data.WorkspaceSettings.DisableAdminBypass = true, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refresh()
	for _, verified := range []bool{false, true} {
		if err := repo.SetSessionAuthentication(t.Context(), sessions[member.ID], "password", "", verified); err != nil {
			t.Fatal(err)
		}
		for _, route := range []documentAuthRoutesRoute{routes[0], routes[4], routes[12]} {
			if got := compare(t, member, nil, route); got != verified {
				t.Errorf("%s allowed=%v with MFA verified=%v", route.name, got, verified)
			}
		}
	}
	read, err := f.probe.BeginIssueWriteAuthorizationRead(t.Context(), member.ID, nil, store.IssueWriteAuthorizationRequest{
		Query: store.IssueRecordQuery{Workspace: workspace}, IDs: []string{publicIssue}, PointPolicy: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := read.ValidatePointPolicy(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if err := read.ValidatePointPolicy(t.Context()); !errors.Is(err, store.ErrResourceAccessChanged) {
		t.Fatalf("authorization remained reusable after revocation: %v", err)
	}
}
