package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScalePermissionMatrixPointAuthorization(t *testing.T) {
	documentReadAuthorityEnv(t)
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
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "point_authorization.seed", "", nil, func(data *domain.Bootstrap) error {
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
	const documentScope = "save link-project open-comments history subscribers link-existing-project-alias"
	const issueScope = "estimate estimate-alias issue-targets issue-suspended-assignee issue-removed-assignee"
	const privateDocuments = "link-private-project change-teams private-comments inherited-comments delete"
	documentAuthRoutesCredentials(f, func(name string, user domain.User, key *domain.APIKey) {
		principal, credential, _ := strings.Cut(name, "/")
		allowed, all := "", false
		switch {
		case principal == "suspended" || principal == "removed" || credential == "selected-empty":
		case credential == "selected-set" || credential == "app":
			allowed = documentScope
			if principal != "sub-team-inheritance" {
				allowed += " " + issueScope
			}
		case principal == "admin":
			all = true
		case principal == "sub-team-inheritance":
			allowed = documentScope + " " + privateDocuments + " estimate-private"
		default:
			allowed = documentScope + " " + issueScope + " permissions"
			if principal == "admin-private-outsider" || principal == "guest-explicit" {
				allowed += " add-granted-comment"
			}
			if principal == "guest-explicit" {
				allowed += " estimate-private estimate-child issue-parent"
			}
		}
		expected := strings.Fields(allowed)
		for _, route := range routes {
			t.Run(name+"/"+route.name, func(t *testing.T) {
				want := http.StatusForbidden
				if all || slices.Contains(expected, route.name) {
					want = http.StatusNoContent
				}
				checkDocumentAuthorization(t, f, sessions[user.ID], user, key, false, route, want)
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
			want := http.StatusForbidden
			if verified {
				want = http.StatusNoContent
			}
			checkDocumentAuthorization(t, f, sessions[member.ID], member, nil, false, route, want)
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
