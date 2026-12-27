package main

import (
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestWorkspaceSwitchReopensSelectedWorkspace(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	api := base + "/api"
	second := authRequest[domain.Bootstrap](t, client, "POST", api+"/workspaces", map[string]any{"name": "Planning", "urlKey": idgen.New("planning-"), "tutorial": false}, "", 201)
	db.workspaces = append(db.workspaces, second.Workspace.URLKey)
	for _, want := range []domain.Workspace{second.Workspace, db.bootstrap(t).Workspace} {
		if want.ID == db.workspaceID {
			authRequest[any](t, client, "PUT", api+"/account/last-workspace", map[string]string{"workspaceKey": want.URLKey}, "", 204)
		}
		account := authRequest[domain.AccountBootstrap](t, client, "GET", api+"/account/bootstrap", nil, "", 200)
		if len(account.Workspaces) != 2 || account.LastWorkspaceKey != want.URLKey {
			t.Fatal("unexpected workspace selection")
		}
		opened := authRequest[domain.Bootstrap](t, client, "GET", api+"/bootstrap", nil, account.LastWorkspaceKey, 200)
		if opened.Workspace.ID != want.ID || opened.Viewer.ID != account.Viewer.ID {
			t.Fatal("opened the wrong workspace")
		}
	}
}

func TestFormerMemberReopensWorkspaceFromNewInvitation(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	person := db.users[1]
	member := db.login(t, base, person)
	workspace := base + "/api/workspaces/" + db.key
	authRequest[any](t, owner, "DELETE", workspace+"/members/"+person.ID, nil, db.key, 204)
	account := func() domain.AccountBootstrap {
		return authRequest[domain.AccountBootstrap](t, member, "GET", base+"/api/account/bootstrap", nil, "", 200)
	}
	if len(account().Workspaces) != 0 {
		t.Fatal("departed workspace still listed")
	}
	invites := authRequest[[]domain.Invitation](t, owner, "POST", workspace+"/invitations", map[string]any{"emails": []string{person.Email}, "role": "member", "teamIds": []string{db.bootstrap(t).Teams[0].ID}}, db.key, 201)
	authRequest[any](t, member, "POST", base+"/api/invitations/accept", map[string]string{"token": invites[0].Token}, "", 200)
	back := account()
	if len(back.Workspaces) != 1 || back.Workspaces[0].Workspace.ID != db.workspaceID {
		t.Fatal("missing rejoined workspace")
	}
	opened := authRequest[domain.Bootstrap](t, member, "GET", base+"/api/bootstrap", nil, back.Workspaces[0].Workspace.URLKey, 200)
	if opened.Workspace.ID != db.workspaceID || opened.Viewer.ID != person.ID {
		t.Fatal("expected the returning member")
	}
}

func TestMemberSeesRoleAfterGuestRoundTrip(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	person := db.users[1]
	member := db.login(t, base, person)
	for _, role := range []string{"guest", "member"} {
		authRequest[domain.WorkspaceMember](t, owner, "PATCH", base+"/api/workspaces/"+db.key+"/members/"+person.ID, map[string]string{"role": role}, db.key, 200)
		opened := authRequest[domain.Bootstrap](t, member, "GET", base+"/api/bootstrap", nil, db.key, 200)
		if opened.Viewer.ID != person.ID || opened.ViewerRole != role {
			t.Fatalf("viewer role = %q, want %q", opened.ViewerRole, role)
		}
	}
}

func TestResumedMemberReopensWorkspace(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	person := db.users[1]
	member := db.login(t, base, person)
	endpoint := base + "/api/workspaces/" + db.key + "/members/" + person.ID
	for i, action := range []string{"/suspend", "/resume"} {
		authRequest[any](t, owner, "POST", endpoint+action, nil, db.key, 204)
		account := authRequest[domain.AccountBootstrap](t, member, "GET", base+"/api/account/bootstrap", nil, "", 200)
		if len(account.Workspaces) != i {
			t.Fatalf("%s listed %d workspaces", action, len(account.Workspaces))
		}
	}
	opened := authRequest[domain.Bootstrap](t, member, "GET", base+"/api/bootstrap", nil, db.key, 200)
	if opened.Workspace.ID != db.workspaceID || opened.Viewer.ID != person.ID {
		t.Fatal("expected the resumed member")
	}
}
