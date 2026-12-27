package main

import (
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectMemberOpensNewProjectBySlug(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	member := db.users[1]
	reader := db.login(t, base, member)
	projects := base + "/api/projects"
	project := authRequest[domain.Project](t, author, "POST", projects, map[string]any{
		"name": "Release checklist", "teamIds": []string{db.bootstrap(t).Teams[0].ID}, "memberIds": []string{member.ID},
	}, db.key, 201)
	opened := authRequest[domain.Project](t, reader, "GET", projects+"/"+project.SlugID, nil, db.key, 200)
	if opened.ID != project.ID || opened.Name != "Release checklist" || !slices.Contains(opened.MemberIDs, member.ID) {
		t.Fatal("expected the new project and its member")
	}
}

func TestInitiativeOwnerOpensNewInitiativeBySlug(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	owner := db.users[1]
	reader := db.login(t, base, owner)
	initiatives := base + "/api/initiatives"
	created := authRequest[domain.Initiative](t, author, "POST", initiatives, map[string]string{
		"name": "Improve onboarding", "ownerId": owner.ID, "leadTeamId": db.bootstrap(t).Teams[0].ID,
	}, db.key, 201)
	opened := authRequest[domain.Initiative](t, reader, "GET", initiatives+"/"+created.SlugID, nil, db.key, 200)
	if opened.ID != created.ID || opened.Name != "Improve onboarding" || opened.Owner == nil || opened.Owner.ID != owner.ID {
		t.Fatal("expected the new initiative and its owner")
	}
}

func TestTeammateFindsNewViewBySlug(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	reader := db.login(t, base, db.users[1])
	view := authRequest[domain.SavedView](t, author, "POST", base+"/api/views", map[string]string{
		"name": "Team backlog", "scope": "team", "teamId": db.bootstrap(t).Teams[0].ID, "resource": "issues", "view": "backlog",
	}, db.key, 201)
	data := authRequest[domain.Bootstrap](t, reader, "GET", base+"/api/issue-records/bootstrap", nil, db.key, 200)
	index := slices.IndexFunc(data.SavedViews, func(item domain.SavedView) bool { return item.SlugID == view.SlugID })
	if view.SlugID == "" || index < 0 || data.SavedViews[index].ID != view.ID || data.SavedViews[index].View != "backlog" {
		t.Fatal("team view did not resolve by slug in the reader's workspace")
	}
}
