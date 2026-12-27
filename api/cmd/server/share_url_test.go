package main

import (
	"testing"

	"flow/api/internal/domain"
)

func TestSavedViewReturnedLink(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	view := authRequest[domain.SavedView](t, owner, "POST", base+"/api/views", map[string]string{"name": "Roadmap", "scope": "workspace", "resource": "projects"}, db.key, 201)
	endpoint := base + "/api/views/" + view.ID + "/share"
	link := authRequest[struct{ URL string }](t, owner, "POST", endpoint, nil, db.key, 200)
	reader := authClient(t)
	opened := authRequest[struct{ View domain.SavedView }](t, reader, "GET", base+link.URL, nil, "", 200)
	if opened.View.ID != view.ID || opened.View.Name != "Roadmap" {
		t.Fatal("public link did not open the saved view")
	}
	authRequest[any](t, owner, "DELETE", endpoint, nil, db.key, 204)
	authStatus(t, reader, "GET", base+link.URL, 404)
}

func TestIssueReturnedLink(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	team := db.bootstrap(t).Teams[0]
	authRequest[domain.TeamSettings](t, owner, "PATCH", base+"/api/teams/"+team.ID+"/settings", map[string]bool{"issueSharingEnabled": true}, db.key, 200)
	issue := authRequest[domain.Issue](t, owner, "POST", base+"/api/issues", map[string]string{"title": "Release notes", "teamId": team.ID}, db.key, 201)
	endpoint := base + "/api/issues/" + issue.ID + "/share"
	link := authRequest[struct{ URL string }](t, owner, "POST", endpoint, nil, db.key, 200)
	reader := authClient(t)
	opened := authRequest[struct{ Issue domain.Issue }](t, reader, "GET", base+link.URL, nil, "", 200)
	if opened.Issue.ID != issue.ID || opened.Issue.Title != "Release notes" {
		t.Fatal("public link did not open the issue")
	}
	authRequest[any](t, owner, "DELETE", endpoint, nil, db.key, 204)
	authStatus(t, reader, "GET", base+link.URL, 404)
}
