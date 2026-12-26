package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func issuePermissionRank(role string) int {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return 4
	case "editor":
		return 3
	case "commenter":
		return 2
	case "viewer":
		return 1
	default:
		return 0
	}
}

// issueRole resolves the strongest direct or inherited issue grant. Sub-issues
// inherit permissions from their parent, while team membership still governs
// the normal visibility of public and private team issues.
func issueRole(s *server, data domain.Bootstrap, issue domain.Issue) string {
	if s.authDisabled || issue.Creator.ID == data.Viewer.ID || workspaceAdminRole(data.ViewerRole) {
		return "owner"
	}
	if inheritedTeamOwner(data, issue.Team.ID, data.Viewer.ID) {
		return "owner"
	}
	if best := issueGrantedRole(data, issue); best != "" {
		return best
	}
	if data.Viewer.App && data.Viewer.Active && slices.Contains(data.Viewer.AppTeamIDs, issue.Team.ID) {
		if slices.Contains(data.Viewer.AppScopes, "write") || slices.Contains(data.Viewer.AppScopes, "create_issues") {
			return "editor"
		}
		if slices.Contains(data.Viewer.AppScopes, "create_comments") {
			return "commenter"
		}
		return "viewer"
	}
	if slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
		return member.TeamID == issue.Team.ID && member.UserID == data.Viewer.ID
	}) {
		return "editor"
	}
	// Public teams are visible to workspace members even without explicit team
	// membership. Private/restricted teams are projected out by the store.
	for _, team := range data.Teams {
		if team.ID == issue.Team.ID && !team.Private {
			settings := data.TeamSettings[team.ID]
			if !strings.EqualFold(settings.Access, "private") && !strings.EqualFold(settings.Access, "restricted") {
				return "viewer"
			}
		}
	}
	return "none"
}

func inheritedTeamOwner(data domain.Bootstrap, teamID, userID string) bool {
	seen := map[string]bool{}
	for current := teamID; current != "" && !seen[current]; {
		seen[current] = true
		for _, member := range data.TeamMembers {
			if member.TeamID == current && member.UserID == userID && strings.EqualFold(member.Role, "owner") {
				return true
			}
		}
		settings, ok := data.TeamSettings[current]
		if !ok {
			break
		}
		current = settings.ParentTeamID
	}
	return false
}

func (s *server) findIssueForPermissions(w http.ResponseWriter, r *http.Request, subjects ...domain.IssuePermission) (*domain.Bootstrap, *domain.Issue, bool) {
	var data domain.Bootstrap
	// Both write routes pass through issueRecordAlias. Its retained headers
	// decide ownership. Dates and removed grants come from the locked issue.
	read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
	if s.store.BoundedMetadataEnabled() && boundedIssuePermissionReadRequest(r) {
		if read != nil {
			data = read.Data
		}
	} else if !completeIssueWriteReads.Load() && read != nil && read.CoversPermissionWrite(r.PathValue("id"), s.authDisabled) {
		data = read.Data
		if len(subjects) != 0 && issueRole(s, data, data.Issues[0]) == "owner" {
			var err error
			data.Users, err = read.PermissionUsers(r.Context(), subjects, s.authDisabled)
			if writeAuthCheckFailure(w, err) {
				return nil, nil, false
			}
		}
	} else {
		var err error
		data, err = s.workspaceDataWithError(r)
		if writeAuthCheckFailure(w, err) {
			return nil, nil, false
		}
	}
	id := r.PathValue("id")
	index := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == id })
	if index < 0 {
		writeError(w, http.StatusNotFound, "issue not found")
		return nil, nil, false
	}
	return &data, &data.Issues[index], true
}

func (s *server) listIssuePermissions(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listIssuePermissionsBounded(w, r)
		return
	}
	data, issue, ok := s.findIssueForPermissions(w, r)
	if !ok {
		return
	}
	if issueRole(s, *data, *issue) == "none" {
		writeError(w, http.StatusNotFound, "issue not found")
		return
	}
	writeJSON(w, http.StatusOK, slices.Clone(issue.Permissions))
}

// listIssuePermissionsBounded answers the permission list from the retained
// bounded issue authorization read only and never reaches workspaceData. A GET
// pattern also serves HEAD; boundedIssuePermissionReadRequest classifies a
// HEAD as its GET, so the issue-record alias hands a HEAD the same retained
// full-permission read it hands the GET, and a HEAD reuses it here exactly as
// the GET does instead of reading it a second time.
func (s *server) listIssuePermissionsBounded(w http.ResponseWriter, r *http.Request) {
	permissionRead := boundedIssuePermissionReadRequest(r)
	read, retained := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
	if permissionRead && (!retained || read == nil) && strings.HasPrefix(r.URL.Path, "/api/issues/") {
		if _, _, err := s.boundedIssueWriteAuthorizationMetadata(r); err != nil {
			if r.Context().Err() != nil {
				issueRecordsError(w, r.Context().Err())
			} else if errors.Is(err, store.ErrMetadataWorkBudget) || errors.Is(err, store.ErrMetadataPageBudget) || errors.Is(err, store.ErrBoundedMetadataCoverage) {
				writeError(w, http.StatusServiceUnavailable, "Issue permissions are temporarily unavailable")
			} else {
				issueRecordsError(w, err)
			}
			return
		}
		read, retained = r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
	}
	var data domain.Bootstrap
	if permissionRead && retained && read != nil {
		data = read.Data
	}
	id := r.PathValue("id")
	index := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == id })
	if index < 0 || issueRole(s, data, data.Issues[index]) == "none" {
		writeError(w, http.StatusNotFound, "issue not found")
		return
	}
	writeJSON(w, http.StatusOK, slices.Clone(data.Issues[index].Permissions))
}

func validIssuePermission(data domain.Bootstrap, permission domain.IssuePermission) bool {
	permission.SubjectType = strings.ToLower(strings.TrimSpace(permission.SubjectType))
	permission.Role = strings.ToLower(strings.TrimSpace(permission.Role))
	if permission.SubjectID == "" && permission.SubjectType != "workspace" {
		return false
	}
	if !slices.Contains([]string{"viewer", "commenter", "editor", "owner"}, permission.Role) {
		return false
	}
	if permission.Role == "owner" {
		return false // the issue creator remains the sole canonical owner
	}
	switch permission.SubjectType {
	case "user":
		return slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == permission.SubjectID })
	case "team":
		return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == permission.SubjectID })
	case "workspace":
		return permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey
	default:
		return false
	}
}

func (s *server) replaceIssuePermissions(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Permissions []domain.IssuePermission `json:"permissions"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	data, issue, ok := s.findIssueForPermissions(w, r, input.Permissions...)
	if !ok {
		return
	}
	if issueRole(s, *data, *issue) != "owner" {
		writeError(w, http.StatusForbidden, "issue owner access required")
		return
	}
	var updated []domain.IssuePermission
	changed := false
	payload := &struct {
		Permissions []domain.IssuePermission `json:"permissions"`
		issueEventAccess
	}{Permissions: input.Permissions}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue.permissions_updated", issue.ID, payload, func(next *domain.Bootstrap) error {
		index := slices.IndexFunc(next.Issues, func(item domain.Issue) bool { return item.ID == issue.ID })
		if index < 0 {
			return errNotFound
		}
		payload.reset()
		now := time.Now().UTC()
		seen := map[string]bool{}
		permissions := make([]domain.IssuePermission, 0, len(input.Permissions))
		for _, permission := range input.Permissions {
			permission.IssueID = issue.ID
			permission.SubjectType = strings.ToLower(strings.TrimSpace(permission.SubjectType))
			permission.SubjectID = strings.TrimSpace(permission.SubjectID)
			permission.Role = strings.ToLower(strings.TrimSpace(permission.Role))
			key := permission.SubjectType + ":" + permission.SubjectID
			if seen[key] || !validIssuePermission(*data, permission) {
				return errInvalid
			}
			seen[key] = true
			permission.ID = "issue_permission_" + strings.ReplaceAll(key, ":", "_")
			permission.CreatedAt, permission.UpdatedAt = now, now
			// A grant that stays keeps its dates; one whose role changes keeps
			// its creation date.
			if existing := slices.IndexFunc(next.Issues[index].Permissions, func(item domain.IssuePermission) bool { return item.ID == permission.ID }); existing >= 0 {
				current := next.Issues[index].Permissions[existing]
				permission.CreatedAt = current.CreatedAt
				if unchangedEdit(current, permission) {
					permission.UpdatedAt = current.UpdatedAt
				}
			}
			permissions = append(permissions, permission)
		}
		updated = slices.Clone(permissions)
		if unchangedEdit(next.Issues[index].Permissions, permissions) {
			return store.ErrNoMutation
		}
		if removed := slices.DeleteFunc(slices.Clone(next.Issues[index].Permissions), func(item domain.IssuePermission) bool { return seen[item.SubjectType+":"+item.SubjectID] }); len(removed) > 0 {
			payload.add(issue.ID, next.Issues[index].Team.ID, issueGrantSubjects(removed))
		}
		next.Issues[index].Permissions = permissions
		changed = true
		return nil
	})
	if err == nil && changed {
		// In force before the response, like document permission changes.
		s.applyIssueAccessChange(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) updateIssuePermission(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	data, issue, ok := s.findIssueForPermissions(w, r)
	if !ok {
		return
	}
	if issueRole(s, *data, *issue) != "owner" {
		writeError(w, http.StatusForbidden, "issue owner access required")
		return
	}
	var updated domain.IssuePermission
	changed := false
	// Every role can read, so nobody loses the issue.
	payload := struct {
		Role string `json:"role"`
		issueEventAccess
	}{Role: input.Role, issueEventAccess: issueEventAccess{IssueAccess: []deletedIssueAccess{}}}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue.permission_updated", issue.ID, payload, func(next *domain.Bootstrap) error {
		index := slices.IndexFunc(next.Issues, func(item domain.Issue) bool { return item.ID == issue.ID })
		if index < 0 {
			return errNotFound
		}
		permissionIndex := slices.IndexFunc(next.Issues[index].Permissions, func(item domain.IssuePermission) bool { return item.ID == r.PathValue("permissionId") })
		if permissionIndex < 0 || !slices.Contains([]string{"viewer", "commenter", "editor"}, strings.ToLower(strings.TrimSpace(input.Role))) {
			return errInvalid
		}
		updated = next.Issues[index].Permissions[permissionIndex]
		if updated.Role == strings.ToLower(strings.TrimSpace(input.Role)) {
			return store.ErrNoMutation
		}
		next.Issues[index].Permissions[permissionIndex].Role = strings.ToLower(strings.TrimSpace(input.Role))
		next.Issues[index].Permissions[permissionIndex].UpdatedAt = time.Now().UTC()
		updated = next.Issues[index].Permissions[permissionIndex]
		changed = true
		return nil
	})
	if err == nil && changed {
		// In force before the response, like document permission changes.
		s.applyIssueAccessChange(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteIssuePermission(w http.ResponseWriter, r *http.Request) {
	data, issue, ok := s.findIssueForPermissions(w, r)
	if !ok {
		return
	}
	if issueRole(s, *data, *issue) != "owner" {
		writeError(w, http.StatusForbidden, "issue owner access required")
		return
	}
	payload := &struct {
		PermissionID string `json:"permissionId"`
		issueEventAccess
	}{PermissionID: r.PathValue("permissionId")}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue.permission_deleted", issue.ID, payload, func(next *domain.Bootstrap) error {
		payload.reset()
		index := slices.IndexFunc(next.Issues, func(item domain.Issue) bool { return item.ID == issue.ID })
		if index < 0 {
			return errNotFound
		}
		permissionIndex := slices.IndexFunc(next.Issues[index].Permissions, func(item domain.IssuePermission) bool { return item.ID == r.PathValue("permissionId") })
		if permissionIndex < 0 {
			return errNotFound
		}
		payload.add(issue.ID, next.Issues[index].Team.ID, issueGrantSubjects(next.Issues[index].Permissions[permissionIndex:permissionIndex+1]))
		next.Issues[index].Permissions = slices.Delete(next.Issues[index].Permissions, permissionIndex, permissionIndex+1)
		return nil
	})
	if err == nil {
		// In force before the response, like document permission changes.
		s.applyIssueAccessChange(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

// issueGrantedRole is the strongest grant data.Viewer has on issue or one of
// its ancestors (sub-issues inherit their parents' grants), "" without one.
func issueGrantedRole(data domain.Bootstrap, issue domain.Issue) string {
	best := ""
	seen := map[string]bool{}
	for current := &issue; current != nil && !seen[current.ID]; {
		seen[current.ID] = true
		for _, permission := range current.Permissions {
			matched := permission.SubjectType == "user" && permission.SubjectID == data.Viewer.ID
			if !matched && permission.SubjectType == "workspace" {
				matched = permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey
			}
			if !matched && permission.SubjectType == "team" {
				matched = slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
					return member.TeamID == permission.SubjectID && member.UserID == data.Viewer.ID
				})
				matched = matched || data.Viewer.App && slices.Contains(data.Viewer.AppTeamIDs, permission.SubjectID)
			}
			if matched && issuePermissionRank(permission.Role) > issuePermissionRank(best) {
				best = strings.ToLower(strings.TrimSpace(permission.Role))
			}
		}
		if current.ParentID == nil || *current.ParentID == "" {
			break
		}
		parent := slices.IndexFunc(data.Issues, func(candidate domain.Issue) bool { return candidate.ID == *current.ParentID })
		if parent < 0 || parent == slices.IndexFunc(data.Issues, func(candidate domain.Issue) bool { return candidate.ID == current.ID }) {
			break
		}
		current = &data.Issues[parent]
	}
	return best
}
