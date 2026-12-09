package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// TriageIssue reads the source's suggestion state and, when an edit role is
// required, the same grant chain used by the issue PATCH authorization.
func (r *PointAuthorization) TriageIssue(ctx context.Context, ref string, edit bool) (domain.Issue, domain.Bootstrap, error) {
	var issue domain.Issue
	id, err := r.IssueID(ctx, ref)
	if err != nil {
		return issue, domain.Bootstrap{}, err
	}
	if id == "" {
		return issue, domain.Bootstrap{}, sql.ErrNoRows
	}
	s := r.owner.store
	q, err := r.issueVisibilityQuery(ctx, IssueRecordQuery{}, []string{id}, r.policy.selected())
	if err != nil {
		return issue, domain.Bootstrap{}, err
	}
	columns := []string{"i.id", "i.team_id", "i.state_type", "i.updated_at"}
	for _, field := range []string{"triagedAt", "suggestionsGeneratedAt", "suggestionsSource", "suggestionsThinking"} {
		columns = append(columns, s.jsonText("i.data", field))
	}
	statement, args, err := authorizedIssueByIDStatement(s.dialect, q, id, strings.Join(columns, ","))
	if err != nil {
		return issue, domain.Bootstrap{}, err
	}
	var updated string
	var triaged, generated, source, thinking sql.NullString
	err = s.db.QueryRowContext(ctx, statement, args...).Scan(&issue.ID, &issue.Team.ID, &issue.State.Type, &updated, &triaged, &generated, &source, &thinking)
	if err != nil {
		return issue, domain.Bootstrap{}, err
	}
	if err := r.owner.reserve(ctx, uint64(len(thinking.String))*4+4096); err != nil {
		return issue, domain.Bootstrap{}, err
	}
	issue.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	issue.TriagedAt = parseOptionalTime(triaged.String)
	issue.SuggestionsGeneratedAt = parseOptionalTime(generated.String)
	issue.SuggestionsSource, issue.SuggestionsThinking = source.String, thinking.String
	data, _ := r.teamPolicy(issue.Team.ID)
	data.WorkspaceSettings = r.source.WorkspaceSettings
	if edit {
		q.Archived, q.Limit = "all", 500
		q.Filter = IssueFilter{Field: "id", Values: []string{id}}
		read := IssueWriteAuthorizationRead{owner: r.owner, query: q, pointPolicy: true}
		if err := read.loadIssueHeaders(ctx); err != nil {
			return issue, domain.Bootstrap{}, err
		}
		if len(read.Data.Issues) == 0 || read.Data.Issues[0].ID != id {
			return issue, domain.Bootstrap{}, sql.ErrNoRows
		}
		teams := []string{issue.Team.ID}
		for _, header := range read.Data.Issues {
			teams = append(teams, header.Team.ID)
		}
		for _, member := range data.TeamMembers {
			teams = append(teams, member.TeamID)
		}
		data.Teams, data.TeamSettings = authorizationTeamPolicy(r.source, teams)
		data.Issues = read.Data.Issues
	}
	if triage, ok := r.source.TeamSettings[issue.Team.ID]; ok {
		settings := data.TeamSettings[issue.Team.ID]
		settings.TeamID, settings.TriageEnabled = triage.TeamID, triage.TriageEnabled
		data.TeamSettings[issue.Team.ID] = settings
	}
	return issue, data, nil
}

func (r *PointAuthorization) ActiveTriageSuggestions(ctx context.Context, issueID string) ([]domain.IssueSuggestion, error) {
	suggestions := []domain.IssueSuggestion{}
	err := r.owner.visitNative(ctx, "issueSuggestions", func(_ int, node metadataLogicalNode) error {
		for _, match := range []struct{ field, value string }{{"IssueID", issueID}, {"State", "active"}} {
			field, err := issueHotField(ctx, node, match.field)
			if err != nil {
				return err
			}
			ok, err := field.StringEqual(ctx, match.value)
			if err != nil || !ok {
				return err
			}
		}
		value, err := r.owner.node(ctx, node, true)
		if err == nil {
			item := value.Interface().(domain.IssueSuggestion)
			if !item.IsSelfTarget() {
				suggestions = append(suggestions, item)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return filterDeletedLabelSuggestions(ctx, r.owner.store.db, r.Workspace.URLKey, suggestions, r.owner)
}

func (r *PointAuthorization) TriageLabelVisible(ctx context.Context, id string) (bool, error) {
	var credential func(string) bool
	if r.policy.selected() {
		credential = func(scope string) bool {
			return scope == "" || strings.EqualFold(scope, "workspace") || slices.Contains(r.policy.key.TeamIDs, scope)
		}
	}
	return r.owner.labelVisibleInProjection(ctx, id, r.TeamVisible, credential)
}
