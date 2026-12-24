package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

var errDocumentTeamRestrictionUnavailable = fmt.Errorf("%w: restricted access for team documents is unavailable", errInvalid)

func (s *server) canRestrictDocument(document domain.Document) bool {
	return len(document.TeamIDs) == 0 || store.TeamDocumentRestrictionsAvailable && (s.documentTeamRestrictions || document.Restricted)
}

func documentGeneralAccess(data domain.Bootstrap, document domain.Document) (string, string) {
	role := ""
	for _, permission := range document.Permissions {
		if permission.SubjectType == "workspace" && (permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey) && documentRoleRank(permission.Role) > documentRoleRank(role) {
			role = permission.Role
		}
	}
	if role != "" {
		return "workspace", role
	}
	if document.Restricted {
		return "restricted", ""
	}
	if len(document.TeamIDs) > 0 {
		role = "viewer"
		for _, permission := range document.Permissions {
			if permission.SubjectType == "team" && slices.Contains(document.TeamIDs, permission.SubjectID) && documentRoleRank(permission.Role) > documentRoleRank(role) {
				role = permission.Role
			}
		}
		return "team", role
	}
	if len(document.Permissions) == 0 {
		return "workspace", "viewer"
	}
	return "restricted", ""
}

func (s *server) documentAccessView(r *http.Request, data domain.Bootstrap, document, sharing domain.Document) publicapi.DocumentAccess {
	level, role := documentGeneralAccess(data, sharing)
	viewerRole := s.requestDocumentRole(r.Context(), data, document)
	canManage := viewerRole == "owner"
	if viewerRole == "none" {
		viewerRole = "viewer" // Only a key's team filter leaves no role here.
	}
	if key := documentRecordCredential(r); key != nil {
		canManage = canManage && apiKeyHasScope(*key, "write")
	}
	permissions := append([]domain.DocumentPermission{}, document.Permissions...)
	teams := append([]string{}, document.TeamIDs...)
	if !s.authDisabled {
		teams = slices.DeleteFunc(teams, func(id string) bool {
			return !store.TeamRowVisible(data, id, data.Viewer.ID, data.ViewerRole)
		})
	}
	canRestrict := canManage && s.canRestrictDocument(sharing)
	if allowed, selected := requestKeyTeams(r); selected {
		permissions = slices.DeleteFunc(permissions, func(permission domain.DocumentPermission) bool {
			return permission.SubjectType == "team" && !slices.Contains(allowed, permission.SubjectID)
		})
		teams = slices.DeleteFunc(teams, func(id string) bool { return !slices.Contains(allowed, id) })
		canRestrict = canRestrict && !slices.ContainsFunc(sharing.TeamIDs, func(id string) bool { return !slices.Contains(allowed, id) })
	}
	return publicapi.DocumentAccess{
		DocumentID: document.ID, Level: level, Role: strings.Clone(role), ViewerRole: viewerRole,
		CanManage: canManage, CanRestrict: canRestrict,
		TeamIDs: teams, Permissions: permissions,
		Path: "/" + url.PathEscape(data.Workspace.URLKey) + "/document/" + url.PathEscape(firstNonEmpty(document.SlugID, document.ID)),
	}
}

// General access describes the saved policy even when the authorized document
// projection hides some of its filing teams or grants from this credential.
func (s *server) documentSharingPolicy(r *http.Request, data domain.Bootstrap, document domain.Document) (domain.Document, func(), error) {
	if _, selected := requestKeyTeams(r); !selected && (s.authDisabled || workspaceAdminRole(data.ViewerRole)) {
		return document, func() {}, nil
	}
	if !s.store.BoundedMetadataEnabled() {
		if saved, found := s.store.DocumentByID(data.Workspace.URLKey, document.ID); found {
			return saved, func() {}, nil
		}
		return domain.Document{}, nil, errNotFound
	}
	read, found, err := s.store.BeginPresenceDocumentRead(r.Context(), data.Workspace.URLKey, document.ID)
	if err != nil {
		return domain.Document{}, nil, err
	}
	if !found || !read.Found {
		read.Close()
		return domain.Document{}, nil, errNotFound
	}
	return read.Document, read.Close, nil
}

func (s *server) getDocumentAccess(w http.ResponseWriter, r *http.Request) {
	for attempt := 0; ; attempt++ {
		authority := takeDocumentReadAuthority(r, "access")
		data, err := s.readDocumentWorkspaceData(r)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
		document, err := documentByID(&data, r.PathValue("id"))
		if err != nil || !s.projectedDocumentVisible(data, *document) || apiKeyDocumentOutsideScope(r, data, *document) {
			writeError(w, http.StatusNotFound, "document not found")
			return
		}
		sharing, release, err := s.documentSharingPolicy(r, data, *document)
		if err != nil {
			if errors.Is(err, errNotFound) {
				writeError(w, http.StatusNotFound, "document not found")
			} else {
				issueRequestAccessError(w, r, err)
			}
			return
		}
		result := s.documentAccessView(r, data, *document, sharing)
		release()
		if authority != nil {
			if err := authority.ValidateAuthority(r.Context()); errors.Is(err, store.ErrResourceAccessChanged) {
				authority.Close()
				if attempt > 0 || documentRecordCredential(r) != nil {
					writeProjectionBusy(w, busyDeadlineRetryAfter)
					return
				}
				if !s.authorizeResourceRequest(w, r, workspaceKey(r), authUser(r).ID) {
					return
				}
				continue
			} else if err != nil {
				issueRequestAccessError(w, r, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
}

func (s *server) updateDocumentAccess(w http.ResponseWriter, r *http.Request) {
	var input publicapi.DocumentAccessUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id, workspace := r.PathValue("id"), workspaceKey(r)
	directory := s.documentMemberDirectory(r)
	var result publicapi.DocumentAccess
	changed := false
	err := s.store.MutateWorkspaceWithAggregate(documentMutationScope(r.Context(), id), workspace, "document.permissions_updated", input, func(data *domain.Bootstrap) (string, error) {
		changed = false
		document, err := documentByID(data, id)
		if err != nil {
			return "", err
		}
		if s.requestDocumentRole(r.Context(), *data, *document) != "owner" || apiKeyDocumentOutsideScope(r, *data, *document) {
			return "", store.ErrAuthForbidden
		}
		before := *document
		now := time.Now().UTC()
		if err := s.applyDocumentAccess(r, *data, document, input, directory, now); err != nil {
			return "", err
		}
		result = s.documentAccessView(r, *data, *document, *document)
		workspace = data.Workspace.URLKey
		if before.Restricted == document.Restricted && slices.Equal(before.Permissions, document.Permissions) {
			return document.ID, store.ErrNoMutation
		}
		document.MarkUpdated(data.Viewer, now)
		notifyDocumentOwnerChanges(s, data, directory, before, *document, now)
		appendAudit(data, "permissions_updated", "document", document.ID, nil)
		changed = true
		return document.ID, nil
	})
	if err == nil && changed {
		s.realtime.invalidateDocumentAccess(workspace, result.DocumentID)
	}
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) applyDocumentAccess(r *http.Request, data domain.Bootstrap, document *domain.Document, input publicapi.DocumentAccessUpdateInput, directory memberDirectory, now time.Time) error {
	if input.Level == nil && (input.Role != nil || len(input.Grants) == 0) {
		return errInvalid
	}
	keyTeams, selected := requestKeyTeams(r)
	teamAllowed := func(id string) bool {
		return (!selected || slices.Contains(keyTeams, id)) &&
			slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id && team.ArchivedAt == nil }) &&
			(s.authDisabled || store.TeamRowVisible(data, id, data.Viewer.ID, data.ViewerRole))
	}
	grants := make([]domain.DocumentPermission, 0, len(input.Grants))
	seen := make(map[[2]string]bool, len(input.Grants))
	for _, grant := range input.Grants {
		permission := domain.DocumentPermission{SubjectType: strings.ToLower(strings.TrimSpace(grant.SubjectType)), SubjectID: strings.TrimSpace(grant.SubjectID), Role: strings.ToLower(strings.TrimSpace(grant.Role))}
		key := [2]string{permission.SubjectType, permission.SubjectID}
		if permission.SubjectID == "" || seen[key] || documentRoleRank(permission.Role) == 0 {
			return errInvalid
		}
		seen[key] = true
		switch permission.SubjectType {
		case "user":
			_, active := directory.users[permission.SubjectID]
			if s.authDisabled {
				active = userByID(&data, permission.SubjectID) != nil
			}
			if !active || permission.SubjectID == document.Creator.ID && permission.Role != "owner" {
				return errInvalid
			}
			if err := refuseNewFormerMembers(&data, nil, permission.SubjectID); err != nil {
				return err
			}
		case "team":
			if selected && !slices.Contains(keyTeams, permission.SubjectID) {
				return store.ErrAuthForbidden
			}
			if permission.Role == "owner" || !teamAllowed(permission.SubjectID) {
				return errInvalid
			}
		default:
			return errInvalid
		}
		grants = append(grants, permission)
	}
	previous := document.Permissions
	document.Permissions = slices.Clone(previous)
	if input.Level != nil {
		if selected && slices.ContainsFunc(document.TeamIDs, func(id string) bool { return !slices.Contains(keyTeams, id) }) {
			return store.ErrAuthForbidden
		}
		if err := s.setDocumentGeneralAccess(data, document, *input.Level, input.Role, teamAllowed, now); err != nil {
			return err
		}
	}
	for _, permission := range grants {
		upsertDocumentAccessGrant(document, previous, permission, now)
	}
	// An explicit list must not turn into legacy workspace access when a
	// document has no filing teams. Keep the creator's owner grant.
	if document.Creator.ID != "" && !slices.ContainsFunc(document.Permissions, func(permission domain.DocumentPermission) bool {
		return permission.SubjectType == "user" && permission.SubjectID == document.Creator.ID
	}) {
		upsertDocumentAccessGrant(document, previous, domain.DocumentPermission{SubjectType: "user", SubjectID: document.Creator.ID, Role: "owner"}, now)
	}
	if document.Restricted && len(document.Permissions) == 0 {
		// An older reader treats an unfiled document with no ACL as shared.
		// Require an explicit grant even on an imported document without a creator.
		return errInvalid
	}
	return nil
}

func (s *server) setDocumentGeneralAccess(data domain.Bootstrap, document *domain.Document, level string, roleInput *string, teamAllowed func(string) bool, now time.Time) error {
	level = strings.ToLower(strings.TrimSpace(level))
	currentLevel, currentRole := documentGeneralAccess(data, *document)
	role := "editor"
	if currentLevel == level && currentRole != "" {
		role = currentRole
	}
	if roleInput != nil {
		role = strings.ToLower(strings.TrimSpace(*roleInput))
		if level == "restricted" || documentRoleRank(role) == 0 || role == "owner" {
			return errInvalid
		}
	}
	switch level {
	case "restricted":
		if !s.canRestrictDocument(*document) {
			return errDocumentTeamRestrictionUnavailable
		}
	case "team":
		if len(document.TeamIDs) == 0 || slices.ContainsFunc(document.TeamIDs, func(id string) bool { return !teamAllowed(id) }) {
			return errInvalid
		}
	case "workspace":
	default:
		return errInvalid
	}
	previous := slices.Clone(document.Permissions)
	workspaceKept := false
	document.Permissions = slices.DeleteFunc(document.Permissions, func(permission domain.DocumentPermission) bool {
		if permission.SubjectType == "workspace" {
			if level == "workspace" && !workspaceKept {
				workspaceKept = true
				return false
			}
			return true
		}
		return currentLevel == "team" && level != "team" && permission.SubjectType == "team" && slices.Contains(document.TeamIDs, permission.SubjectID)
	})
	document.Restricted = level == "restricted"
	if level == "workspace" {
		upsertDocumentAccessGrant(document, previous, domain.DocumentPermission{SubjectType: "workspace", Role: role}, now)
	} else if level == "team" {
		for _, id := range document.TeamIDs {
			upsertDocumentAccessGrant(document, previous, domain.DocumentPermission{SubjectType: "team", SubjectID: id, Role: role}, now)
		}
	}
	return nil
}

func upsertDocumentAccessGrant(document *domain.Document, previous []domain.DocumentPermission, grant domain.DocumentPermission, now time.Time) {
	match := func(item domain.DocumentPermission) bool {
		return item.SubjectType == grant.SubjectType && (item.SubjectID == grant.SubjectID || grant.SubjectType == "workspace")
	}
	if index := slices.IndexFunc(document.Permissions, match); index >= 0 {
		if document.Permissions[index].Role != grant.Role {
			document.Permissions[index].Role = grant.Role
			document.Permissions[index].UpdatedAt = now
		}
		return
	}
	if index := slices.IndexFunc(previous, match); index >= 0 {
		item := previous[index]
		if item.Role != grant.Role {
			item.Role, item.UpdatedAt = grant.Role, now
		}
		document.Permissions = append(document.Permissions, item)
		return
	}
	grant.ID = "document_permission_" + grant.SubjectType + "_" + grant.SubjectID
	grant.DocumentID, grant.CreatedAt, grant.UpdatedAt = document.ID, now, now
	document.Permissions = append(document.Permissions, grant)
}
