package main

import (
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCommentActionsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	key := p.data.Workspace.URLKey
	for _, s := range []*server{p.service, p.peer} {
		s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	}
	create := func(team string) domain.Issue {
		return authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Proposal", "teamId": team}, key, 201)
	}
	public, private := create(p.data.Teams[0].ID), create(p.private)
	now := time.Now().UTC()
	update := func(edit func(*domain.Bootstrap)) {
		t.Helper()
		if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.proposals", "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	preference := func(enabled bool) {
		update(func(data *domain.Bootstrap) {
			if data.UserSettings == nil {
				data.UserSettings = map[string]domain.UserSettings{}
			}
			data.UserSettings[user.ID] = domain.UserSettings{UserID: user.ID, AgentEnabled: true, SuggestedActionsOnComments: &enabled}
		})
	}
	preference(false)
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	update(func(data *domain.Bootstrap) {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["ai-agent"] = true
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for _, issue := range []domain.Issue{public, private} {
			comment := domain.Comment{ID: idgen.New("comment-"), Version: 9, User: p.data.Viewer, Body: "Review this", CreatedAt: now}
			data.Comments[issue.ID] = []domain.Comment{comment}
			add := func(name, status string, version int64, priority int) {
				data.CommentActions = append(data.CommentActions, domain.CommentAction{
					ID: issue.ID + "-" + name, IssueID: issue.ID, CommentID: comment.ID, CommentVersion: version, CreatedAt: now,
					Status: status, Action: "priority", Arguments: domain.CommentActionArguments{Priority: &priority},
				})
			}
			next := (issue.Priority + 1) % 5
			add("pending", "pending", 9, next)
			add("obsolete", "pending", 8, next)
			add("dismissed", "dismissed", 9, next)
			add("unchanged", "pending", 9, issue.Priority)
			add("accepted", "accepted", 8, issue.Priority)
		}
	})
	preference(true)
	path := func(id string) string { return "/api/issue-records/" + id + "/comment-actions" }
	handler := holdBrowserPeer(t, p)
	page := checkBrowserPeerPage(t, p, handler, clients[0], path(public.ID), public.ID+"-pending", private.ID, public.ID+"-obsolete", public.ID+"-dismissed", public.ID+"-unchanged")
	actions := decodeRecorder[[]domain.CommentAction](t, page, 200)
	if len(actions) != 2 || actions[1].ID != public.ID+"-accepted" {
		t.Fatal("expected pending and accepted proposals in order")
	}
	comparePeerDetails(t, p, handler, clients, path(public.ID), path(private.ID))
	archivePeerTeam(t, p)
	comparePeerDetails(t, p, handler, clients, path(private.ID))
	preference(false)
	comparePeerDetails(t, p, handler, clients, path(public.ID))
	if got := decodeRecorder[[]domain.CommentAction](t, browserPeerGET(t, p, handler, clients[0], path(public.ID)), 200); len(got) != 0 {
		t.Fatal("expected disabled proposals")
	}
	preference(true)
	revokeBrowserPeerRead(t, p, clients[0], user, path("{id}"), path(public.ID), p.peer.issueRecordAlias(p.peer.listCommentActions), public.ID+"-pending")
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("retained %d work bytes", used)
	}
}
