package main

import (
	"context"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// Keep the caller's team projection and grants outside the callback. A point
// write can have the target record without the membership directory.
type toolWriteAccess struct {
	view domain.Bootstrap
	key  domain.APIKey
}
type toolWriteAccessKey struct{}

func withToolWriteAccess(ctx context.Context, actor mcpActor, data domain.Bootstrap) context.Context {
	if actor.requester != nil {
		data.Viewer, data.ViewerRole = actor.requester.Viewer, actor.requester.ViewerRole
		data.TeamMembers = actor.requester.TeamMembers
	}
	return context.WithValue(ctx, toolWriteAccessKey{}, &toolWriteAccess{view: data, key: actor.APIKey})
}

func toolAccess(ctx context.Context) *toolWriteAccess {
	access, _ := ctx.Value(toolWriteAccessKey{}).(*toolWriteAccess)
	return access
}

func (a *toolWriteAccess) team(id string) bool {
	return teamContentVisible(a.view, id) && (!apiKeyTeamRestrictionSelected(a.key) || slices.Contains(a.key.TeamIDs, id))
}

func (a *toolWriteAccess) project(project domain.Project) bool {
	return a == nil || len(project.TeamIDs) == 0 || slices.ContainsFunc(project.TeamIDs, a.team)
}

func (a *toolWriteAccess) issue(s *server, issue domain.Issue, role string) bool {
	if a == nil || s.authDisabled {
		return true
	}
	if apiKeyTeamRestrictionSelected(a.key) && !slices.Contains(a.key.TeamIDs, issue.Team.ID) {
		return false
	}
	if !a.team(issue.Team.ID) && issueGrantedRole(a.view, issue) == "" {
		// Comment writes include the current ancestors, so a grant must
		// still be present when the team itself is outside the caller's view.
		if role == "commenter" {
			return false
		}
		// A visible child may inherit access from an ancestor outside this write.
		// Keep that decision only for the same child, parent and team.
		if issue.ParentID == nil || !slices.ContainsFunc(a.view.Issues, func(old domain.Issue) bool {
			return old.ID == issue.ID && old.Team.ID == issue.Team.ID && old.ParentID != nil && *old.ParentID == *issue.ParentID && issueGrantedRole(a.view, old) == ""
		}) {
			return false
		}
	}
	if role == "viewer" {
		return true
	}
	rank := issuePermissionRank(issueRole(s, a.view, issue))
	if role == "commenter" {
		return canCommentIssue(a.view, issue, rank)
	}
	return rank >= issuePermissionRank(role)
}

func (a *toolWriteAccess) comment(s *server, data *domain.Bootstrap, event, id string) bool {
	if a == nil {
		return true
	}
	switch {
	case strings.HasPrefix(event, "project."):
		project, err := fullProjectByID(data, id)
		return err == nil && a.project(*project)
	case strings.HasPrefix(event, "initiative."):
		initiative, err := initiativeByID(data, id)
		return err == nil && initiativeInTeams(*initiative, a.view.ViewerRole, a.team, func(id string) bool {
			project, err := fullProjectByID(data, id)
			return err == nil && a.project(*project)
		})
	case strings.HasPrefix(event, "document."):
		return true // commentToolWrite.allows checks the document itself.
	}
	if issue, err := issueByID(data, id); err == nil {
		// The comment route checked the parent chain at admission. Use
		// the same child's current chain when checking its stored grants.
		if old, err := issueByID(&a.view, id); err == nil && (old.ParentID != nil || issue.ParentID != nil) && (old.Team.ID != issue.Team.ID || optionalID(old.ParentID) != optionalID(issue.ParentID)) {
			return false
		}
		current := *a
		current.view.Issues = data.Issues
		return current.issue(s, *issue, "commenter")
	}
	return slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
		return a.project(project) && slices.ContainsFunc(project.Milestones, func(m domain.ProjectMilestone) bool { return m.ID == id })
	})
}
