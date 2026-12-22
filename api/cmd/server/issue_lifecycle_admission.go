package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type lifecycleRequestKey struct{}

// This request-local selection is allocated before opening the snapshot.
// No reader, issue body or SQL connection is handed to the mutation.
type lifecycleRequest struct {
	event        string
	ids          []string
	defaultTeam  string
	template     templateAccess
	createDenial string
	legacyTrash  bool
}

func issueLifecycleRule(event string) *routeWriteRule {
	return &routeWriteRule{
		keys: true, restarts: 1, grant: grantIssueLifecycle,
		target: func(s *server, r *http.Request) string {
			if r.URL.EscapedPath() != r.URL.Path || r.URL.Query().Has("releaseId") ||
				store.IssueCreationKey(r.Context()) != "" || store.ChatMutationKey(r.Context()) != "" {
				return ""
			}
			if strings.HasPrefix(event, "subscription.") && !strings.HasPrefix(r.URL.Path, "/api/subscriptions/issue/") {
				return ""
			}
			switch event {
			case "subscription.added":
				var input domain.SubscriptionMutationInput
				if r.ContentLength > 0 && !peekRequestJSON(r, &input) {
					return ""
				}
			case "issue.created":
				var input domain.IssueCreateInput
				if !peekRequestJSON(r, &input) {
					return ""
				}
			case "issue.batch_updated":
				var input domain.BatchIssueUpdateInput
				if !peekStrictRequestJSON(r, &input) || len(input.IssueIDs) == 0 || len(input.IssueIDs) > 1000 {
					return ""
				}
			case "issue.relation_added":
				var input domain.RelationCreateInput
				if !peekRequestJSON(r, &input) {
					return ""
				}
			}
			*r = *r.WithContext(context.WithValue(r.Context(), lifecycleRequestKey{}, &lifecycleRequest{event: event}))
			return r.URL.Path
		},
	}
}

func lifecycleSelection(r *http.Request) *lifecycleRequest {
	selection, _ := r.Context().Value(lifecycleRequestKey{}).(*lifecycleRequest)
	return selection
}

func grantIssueLifecycle(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	selection := lifecycleSelection(r)
	if selection == nil {
		return false, store.ErrAuthForbidden
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	var targets store.IssueLifecycleTargets
	var update domain.IssueUpdateInput
	var batch domain.BatchIssueUpdateInput
	var create domain.IssueCreateInput
	var source, related string
	switch selection.event {
	case "issue.created":
		if !peekRequestJSON(r, &create) {
			return false, authorizationBodyError(r)
		}
		update = domain.IssueUpdateInput{ProjectID: create.ProjectID, CycleID: create.CycleID, AssigneeID: create.AssigneeID, ParentID: create.ParentID}
		targets.Template = create.TemplateID
	case "issue.batch_updated":
		if !peekStrictRequestJSON(r, &batch) {
			return false, authorizationBodyError(r)
		}
		update = batch.Update
		selection.ids = slices.Clone(batch.IssueIDs)
	case "trash.restored":
		targets.Trash = parts[2]
	case "subscription.added", "subscription.removed":
		source = parts[3]
	case "issue.relation_added", "issue.relation_removed", "issue.deleted":
		source = parts[2]
		if selection.event == "issue.relation_added" {
			var input domain.RelationCreateInput
			if !peekRequestJSON(r, &input) {
				return false, authorizationBodyError(r)
			}
			related = input.RelatedIssueID
		}
	default:
		return false, store.ErrAuthForbidden
	}
	if source != "" {
		selection.ids = append(selection.ids, source)
	}
	if related != "" {
		selection.ids = append(selection.ids, related)
	}
	present := func(id *string) bool { return id != nil && *id != "" }
	if present(update.ParentID) {
		selection.ids = append(selection.ids, *update.ParentID)
	}
	if present(update.ProjectID) {
		targets.Project = *update.ProjectID
	}
	if present(update.CycleID) {
		targets.Cycle = *update.CycleID
	}
	if present(update.AssigneeID) {
		targets.Assignee = *update.AssigneeID
	}
	metadata, access, err := s.requestIssueQueryAccess(r)
	if err != nil {
		return false, err
	}
	query := store.IssueRecordQuery{Workspace: admitted.workspace, Archived: "all", Filter: store.IssueFilter{Field: "id", Values: selection.ids}}
	query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, metadata, access)
	read, err := s.store.IssueLifecycleAccess(r.Context(), admitted.actor, admitted.key, query, targets)
	if err != nil {
		return false, err
	}
	defer read.Close()
	data := read.Data
	if data.Workspace.ID != admitted.workspaceID || data.Viewer.ID != admitted.actor {
		return false, nil
	}
	if targets.Trash != "" {
		for _, entry := range data.Trash {
			if entry.ID == parts[2] && entry.ResourceType == "issue" {
				return (workspaceAdminRole(data.ViewerRole) || entry.DeletedBy.ID == admitted.actor) && !apiKeyTrashOutsideScope(r, data, entry), nil
			}
		}
		// Other resource types must pass their original authorization again.
		selection.legacyTrash = true
		return true, nil
	}
	allowed := func(id string, edit bool) bool {
		for _, issue := range data.Issues {
			if issue.ID != id || query.AllowedTeamIDs != nil && !slices.Contains(query.AllowedTeamIDs, issue.Team.ID) {
				continue
			}
			role := issueRole(s, data, issue)
			if edit {
				return issuePermissionRank(role) >= issuePermissionRank("editor")
			}
			return teamContentVisible(data, issue.Team.ID) || role != "none"
		}
		return false
	}
	if source != "" {
		return allowed(source, !strings.HasPrefix(selection.event, "subscription.")) &&
			(selection.event != "issue.relation_added" || allowed(related, false)), nil
	}
	for _, id := range batch.IssueIDs {
		if !allowed(id, true) {
			return false, nil
		}
	}
	invalidAssignee := targets.Assignee != "" && !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == targets.Assignee })
	invalidProject := targets.Project != "" && !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == targets.Project })
	invalidCycle := targets.Cycle != "" && !slices.ContainsFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == targets.Cycle })
	invalidParent := present(update.ParentID) && !allowed(*update.ParentID, false)
	if selection.event == "issue.created" {
		// The collection POST passes issueRecordQueryOnly. Its handler
		// reports target errors after title validation, in this order,
		// before binding any write grant.
		team := create.TeamID
		if team == "" && len(data.Teams) > 0 {
			team = data.Teams[0].ID
			selection.defaultTeam = team
		}
		switch {
		case !teamContentVisible(data, team):
			selection.createDenial = "Team is outside your workspace access"
		case invalidAssignee:
			selection.createDenial = "Assignee is outside this workspace"
		case invalidProject:
			selection.createDenial = "Project is outside your teams"
		case invalidCycle:
			selection.createDenial = "Cycle is outside your teams"
		case targets.Template != "":
			selection.template = templateAccess{data: metadata, access: access}
			if query.AllowedTeamIDs != nil {
				selection.template.keyTeams = map[string]bool{}
				for _, id := range query.AllowedTeamIDs {
					selection.template.keyTeams[id] = true
				}
			}
			index := slices.IndexFunc(data.IssueTemplates, func(t domain.IssueTemplate) bool { return t.ID == targets.Template })
			if index < 0 {
				selection.createDenial = "Template is outside your teams"
			} else if slices.ContainsFunc(data.IssueTemplates[index].SubIssues, func(child domain.TemplateSubIssue) bool {
				return child.TeamID != "" && !teamContentVisible(data, child.TeamID)
			}) {
				selection.createDenial = "Template includes an inaccessible team"
			}
		}
		if invalidParent && selection.createDenial == "" {
			selection.createDenial = "Parent issue is outside your teams"
		}
		return true, nil
	}
	if invalidParent || invalidProject || invalidCycle || invalidAssignee ||
		update.TeamID != nil && issueTeamMoveForbidden(s, data, *update.TeamID) != "" {
		return false, nil
	}
	return true, nil
}

func (s *server) bindIssueLifecycle(w http.ResponseWriter, r *http.Request, event string) bool {
	a := writeAdmissionFrom(r.Context())
	if a == nil {
		return true
	}
	selection := lifecycleSelection(r)
	if selection == nil || selection.event != event || a.workspace != workspaceKey(r) || a.actor != authUser(r).ID {
		writeAdmissionDenied(w, r, store.ErrAuthForbidden)
		return false
	}
	if selection.createDenial != "" {
		writeError(w, http.StatusForbidden, selection.createDenial)
		return false
	}
	if selection.legacyTrash {
		return s.authorizeInstalledWrite(w, r)
	}
	ctx, err := s.store.WithIssueLifecycleWrite(r.Context(), a.workspace, event, a.session)
	if err != nil {
		writeAdmissionDenied(w, r, err)
		return false
	}
	if strings.HasPrefix(event, "issue.") {
		ctx = store.WithIssueRecordMutations(ctx, selection.ids...)
	}
	*r = *r.WithContext(ctx)
	return true
}

func sessionLifecycleRule(r *http.Request) *routeWriteRule {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/issue-records":
		return routeWriteModes["POST /api/issue-records"]
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/issue-records/") &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, "/api/issue-records/"), "/"):
		return routeWriteModes["DELETE /api/issue-records/{id}"]
	}
	return nil
}

type lifecycleSessionKey struct{}

// Single-server sessions use the installed authorization middleware. Retain
// only identity for a restart, never mark these requests as SQL-admitted.
func bindLifecycleSession(w http.ResponseWriter, r *http.Request, workspaceID string) bool {
	first, _ := r.Context().Value(lifecycleSessionKey{}).(*writeAdmission)
	if first == nil {
		return true
	}
	attempt := &writeAdmission{rule: sessionLifecycleRule(r), workspaceID: workspaceID, target: r.URL.Path}
	if attempt.rule == nil || !attempt.bindCredential(r) || first.actor != "" && !first.sameWrite(attempt) {
		writeAdmissionDenied(w, r, store.ErrAuthForbidden)
		return false
	}
	*first = *attempt
	return true
}

// The writer has returned and rolled back. Only a new admission can
// authorize the original request under a later policy.
func (s *server) restartIssueLifecycle(w http.ResponseWriter, r *http.Request, err error) bool {
	selection := lifecycleSelection(r)
	session, _ := r.Context().Value(lifecycleSessionKey{}).(*writeAdmission)
	boundSession := session != nil && session.actor != ""
	// Create has no client version. Exhausting internal retries is
	// temporary contention. The store retains the precise conflict cause.
	if errors.Is(err, store.ErrConcurrentWrite) && !errors.Is(err, store.ErrResourceAccessChanged) &&
		(boundSession && session.rule == routeWriteModes["POST /api/issue-records"] || store.HasIssueLifecycleGrant(r.Context(), "issue.created")) {
		writeProjectionBusy(w, busyDeadlineRetryAfter)
		return true
	}
	if boundSession {
		// A stale projection can also wrap ErrAuthForbidden. The retry
		// helper only accepts an explicit policy change, never a bare denial.
		return deferAuthorizationRetry(r, err)
	}
	if !errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrAuthForbidden) {
		return false
	}
	if selection == nil || !store.HasIssueLifecycleGrant(r.Context(), selection.event) {
		return false
	}
	if !s.restartWrite(r, err) {
		writeProjectionBusy(w, authorizationRetryAfter(err))
	}
	return true
}
