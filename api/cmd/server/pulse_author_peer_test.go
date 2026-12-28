package main

import (
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPulseAuthorsAfterPeerRename(t *testing.T) {
	p := newBrowserPeer(t)
	ws, author := p.data.Workspace.URLKey, p.data.Viewer
	const project, initiative = "profile-project", "profile-initiative"
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.updates", project, nil, func(data *domain.Bootstrap) error {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		team := data.Teams[0].ID
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Plan", TeamIDs: []string{team}, Lead: &author})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: initiative, Name: "Delivery", LeadTeamID: team, Creator: author})
		now := time.Now().UTC()
		thread := func(id string) []domain.Comment {
			return []domain.Comment{
				{ID: id, Body: "Question", User: author, CreatedAt: now},
				{ID: id + "-reply", ParentID: &id, Body: "Answer", User: author, CreatedAt: now},
			}
		}
		data.ProjectUpdates = map[string][]domain.ProjectUpdate{project: {{ID: "plan-update", ProjectID: project, Body: "Ready", User: author, Comments: thread("plan"), CreatedAt: now}}}
		data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{initiative: {{ID: "delivery-update", InitiativeID: initiative, Body: "Started", User: author, Comments: thread("delivery"), CreatedAt: now}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	current, err := p.peer.store.UpdateProfile(t.Context(), author.ID, "Maple Orchard", "maplehandle", "/uploads/maple.png")
	if err != nil {
		t.Fatal(err)
	}
	// The first scoped save brings the account profile into this workspace.
	authRequest[domain.Project](t, p.admin, http.MethodPatch, p.host.URL+"/api/projects/"+project, map[string]string{"summary": "Ready"}, ws, http.StatusOK)
	type update struct {
		ID       string
		User     domain.User
		Comments []domain.Comment
	}
	check := func(u update) {
		t.Helper()
		if len(u.Comments) != 2 || u.Comments[1].ParentID == nil || *u.Comments[1].ParentID != u.Comments[0].ID {
			t.Fatalf("%s missing thread", u.ID)
		}
		for _, user := range []domain.User{u.User, u.Comments[0].User, u.Comments[1].User} {
			if user.ID != current.ID || user.Name != current.Name || user.DisplayName != current.DisplayName || user.AvatarURL != current.AvatarURL {
				t.Errorf("%s author does not match the workspace profile", u.ID)
			}
		}
	}
	checkServer := func(h http.Handler) {
		t.Helper()
		for _, path := range []string{"/api/projects/" + project + "/updates", "/api/initiatives/" + initiative + "/updates"} {
			items := decodeRecorder[[]update](t, browserPeerGET(t, p, h, p.admin, path), http.StatusOK)
			if len(items) != 1 {
				t.Fatalf("%s returned %d updates", path, len(items))
			}
			check(items[0])
		}
		for _, q := range []string{"orchard", "maplehandle"} {
			feed := decodeRecorder[struct{ Items []struct{ Update update } }](t, browserPeerGET(t, p, h, p.admin, "/api/pulse/feed?view=all&q="+q), http.StatusOK)
			if len(feed.Items) != 2 {
				t.Errorf("search for %s returned %d updates", q, len(feed.Items))
			}
			for _, item := range feed.Items {
				check(item.Update)
			}
		}
	}
	checkServer(p.host.Config.Handler)
	peer := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	if state, err := p.peer.store.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
		t.Fatalf("peer current=%t, error %v", state.Current, err)
	}
	checkServer(peer)
}
