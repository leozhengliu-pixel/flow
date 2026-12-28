package main

import (
	"context"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type triageTeamContextKey struct{}

// triageOnlyTeam is the team a background triage job is limited to. A job
// that no member asked for (an issue that arrived by email) and a recovered
// job know nothing beyond the issue's own team.
func triageOnlyTeam(ctx context.Context) string {
	team, _ := ctx.Value(triageTeamContextKey{}).(string)
	return team
}

// unattendedTriageActor is who a job that no member asked for runs as: the
// built-in application with a key limited to the issue's team when the model
// may be asked, otherwise nobody (triageIssueQuery then reads the team).
func (s *server) unattendedTriageActor(ctx context.Context, job store.PostCommitJob) (mcpActor, string, error) {
	actor := mcpActor{WorkspaceKey: job.Workspace}
	id := job.Subject
	if !job.UseModel && len(job.IDs) != 0 {
		id = job.IDs[0] // Mail creates one issue at a time.
	}
	issue, err := s.store.IssueRecord(ctx, job.Workspace, id)
	if err != nil || !job.UseModel || !s.agent.Enabled {
		return actor, issue.Team.ID, err
	}
	applications, err := s.store.ListApplications(ctx, job.Workspace)
	if err != nil {
		return actor, "", err
	}
	for _, app := range applications {
		if app.Builtin && app.Active && slices.Contains(app.AccessTeamIDs(), issue.Team.ID) {
			actor.User = app.User()
			actor.APIKey = domain.APIKey{CreatorID: app.UserID, SubjectUserID: app.UserID, Actor: "app", Scopes: app.Scopes,
				TeamRestriction: "selected", TeamIDs: []string{issue.Team.ID}, OAuthClientID: app.ClientID}
		}
	}
	return actor, issue.Team.ID, nil
}

// triageIssueQuery is mcpIssueQuery for a triage run's actor. A run without
// one reads the issues of its team only, not those shared from elsewhere.
func (s *server) triageIssueQuery(ctx context.Context, actor mcpActor) (store.IssueRecordQuery, error) {
	team := triageOnlyTeam(ctx)
	if team == "" || actor.User.ID != "" {
		return s.mcpIssueQuery(ctx, actor)
	}
	data, ok := s.store.IssueAccessMetadata(ctx, actor.WorkspaceKey)
	if !ok {
		// A refusal ends the job for good, so the workspace must really be gone.
		_, err := s.store.WorkspaceIDForKey(ctx, actor.WorkspaceKey)
		if err == nil {
			err = store.ErrWorkspaceReloadRace
		}
		return store.IssueRecordQuery{}, err
	}
	access := &store.IssueRecordAccess{WorkspaceID: data.Workspace.ID, Admin: true, ArchivedTeamIDs: store.ArchivedTeamIDs(data)}
	return store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: access, AllowedTeamIDs: []string{team}, Archived: "all"}, nil
}

// generateTeamIssueSuggestions is generateIssueSuggestionsCached with only
// the projects, labels and team of a job limited to one team.
func generateTeamIssueSuggestions(team string, data *domain.Bootstrap, issue *domain.Issue, now time.Time, candidates []triageSuggestionCandidate, cache *triageGenerationCache) []domain.IssueSuggestion {
	if team == "" {
		return generateIssueSuggestionsCached(data, issue, now, candidates, cache)
	}
	scoped := *data
	scoped.Teams, scoped.Projects, scoped.Labels = nil, nil, nil
	for _, item := range data.Teams {
		if item.ID == team {
			scoped.Teams = append(scoped.Teams, item)
		}
	}
	for _, item := range data.Projects {
		if len(item.TeamIDs) == 0 || slices.Contains(item.TeamIDs, team) {
			scoped.Projects = append(scoped.Projects, item)
		}
	}
	for _, item := range data.Labels {
		if labelScopeIsWorkspace(item.Scope) || item.Scope == team {
			scoped.Labels = append(scoped.Labels, item)
		}
	}
	// A related issue of the team can still carry a project or label that has
	// since gone to another team.
	return slices.DeleteFunc(generateIssueSuggestionsCached(&scoped, issue, now, candidates, cache), func(item domain.IssueSuggestion) bool {
		return item.SuggestedProjectID != "" && projectByID(&scoped, item.SuggestedProjectID) == nil ||
			item.SuggestedLabelID != "" && labelByID(&scoped, item.SuggestedLabelID) == nil
	})
}
