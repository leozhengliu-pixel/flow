package main

import (
	"context"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) boundedIssueCreateTargets(w http.ResponseWriter, r *http.Request, workspace string, input domain.IssueCreateInput) (domain.Bootstrap, *store.InstalledMetadataRead, func(), bool) {
	ctx := context.WithoutCancel(r.Context())
	installed, found, err := s.store.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		if err == nil {
			err = store.ErrAuthForbidden
		}
		issueRecordsError(w, err)
		return domain.Bootstrap{}, nil, nil, false
	}
	releases := []func(){installed.Close}
	release := func() {
		for index := len(releases) - 1; index >= 0; index-- {
			releases[index]()
		}
	}
	fail := func(err error) (domain.Bootstrap, *store.InstalledMetadataRead, func(), bool) {
		release()
		issueRecordsError(w, err)
		return domain.Bootstrap{}, nil, nil, false
	}
	var data domain.Bootstrap
	if s.authDisabled {
		data, _ = s.store.IssueAccessMetadata(ctx, workspace)
	}
	var scope *store.ViewerProjectionScope
	if !s.authDisabled {
		_, apiKey := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		if authorization, ok := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead); ok && !apiKey && authorization.Data.Workspace.URLKey == workspace {
			selected, err := authorization.AuthorizationProjectionScope(r.Context())
			if err != nil {
				return fail(err)
			}
			data, scope = authorization.Data, &selected
			if input.AssigneeID != nil && *input.AssigneeID != "" {
				projected, err := installed.ProjectedWorkspace(r.Context(), authUser(r).ID)
				if err != nil {
					return fail(err)
				}
				releases = append(releases, projected.Close)
				data.Users = projected.Data.Users
			}
		} else if input.TemplateID == "" && (input.AssigneeID == nil || *input.AssigneeID == "") {
			policy, selected, close, err := installed.IssueCreatePolicy(r.Context(), authUser(r).ID)
			if err != nil {
				return fail(err)
			}
			releases = append(releases, close)
			data, scope = policy, &selected
		} else {
			projected, err := installed.ProjectedWorkspaceWithScope(r.Context(), authUser(r).ID)
			if err != nil {
				return fail(err)
			}
			releases = append(releases, projected.Close)
			data = projected.Data
			selected, err := projected.ProjectionScope(r.Context())
			if err != nil {
				return fail(err)
			}
			scope = &selected
		}
	}
	filterBootstrapForAPIKey(&data, r)
	var credential func(string) bool
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		credential = func(id string) bool { return slices.Contains(key.TeamIDs, id) }
		if s.authDisabled {
			scope = &store.ViewerProjectionScope{Content: map[string]bool{}}
			for _, id := range key.TeamIDs {
				scope.Content[id] = true
			}
		}
	}
	for _, target := range []struct {
		kind string
		id   *string
	}{{"projects", input.ProjectID}, {"cycles", input.CycleID}, {"users", input.AssigneeID}} {
		if target.id == nil || *target.id == "" {
			continue
		}
		var present bool
		if s.authDisabled && (credential == nil || target.kind == "users") {
			present, err = installed.RecordIDPresent(ctx, target.kind, *target.id)
		} else {
			switch target.kind {
			case "projects":
				present, err = installed.ProjectVisibleInProjection(ctx, *scope, *target.id, credential)
			case "cycles":
				present, err = installed.CycleVisibleInProjection(ctx, *scope, *target.id, credential)
			case "users":
				present = slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == *target.id })
			}
		}
		if err != nil {
			return fail(err)
		}
		if present {
			switch target.kind {
			case "projects":
				data.Projects = []domain.Project{{ID: *target.id}}
			case "cycles":
				data.Cycles = []domain.Cycle{{ID: *target.id}}
			case "users":
				if s.authDisabled {
					data.Users = []domain.User{{ID: *target.id}}
				}
			}
		}
	}
	if input.TemplateID != "" {
		templateScope := scope
		if s.authDisabled {
			templateScope = nil
		}
		template, err := installed.ReadIssueCreateTemplate(ctx, input.TemplateID, templateScope, credential)
		if err != nil {
			return fail(err)
		}
		releases = append(releases, template.Close)
		if template.Template != nil {
			data.IssueTemplates = []domain.IssueTemplate{*template.Template}
		}
	}
	return data, installed, release, true
}

const errIssueTeamRequired = invalidField("teamId is required because no team is available for issue creation")

func (s *server) requestDefaultIssueTeam(w http.ResponseWriter, r *http.Request) (string, bool) {
	// The records handler has already read this request's team policy.
	data, access, err := s.requestIssueQueryAccess(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return "", false
	}
	id := defaultIssueTeam(data, access, issueKeyTeams(r))
	if id == "" {
		writeError(w, http.StatusBadRequest, errIssueTeamRequired.Error())
		return "", false
	}
	return id, true
}

// VisibleTeamIDs follows workspace order and applies content access to the
// complete team hierarchy. A key can narrow the result without hiding a parent
// from that check. Creation also requires an active team in the directory.
func defaultIssueTeam(data domain.Bootstrap, access store.IssueRecordAccess, keyTeams map[string]bool) string {
	for _, id := range access.VisibleTeamIDs {
		if keyTeams != nil && !keyTeams[id] {
			continue
		}
		index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
		if index >= 0 && data.Teams[index].RetiredAt == nil && store.TeamRowVisible(data, id, data.Viewer.ID, data.ViewerRole) {
			return id
		}
	}
	return ""
}

func issueKeyTeams(r *http.Request) map[string]bool {
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		return apiKeyTeamSet(key)
	}
	return nil
}
