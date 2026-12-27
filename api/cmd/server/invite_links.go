package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type inviteLinkPreview struct {
	Token               string           `json:"token"`
	Workspace           domain.Workspace `json:"workspace"`
	AllowedAuthServices []string         `json:"allowedAuthServices"`
	AlreadyMember       bool             `json:"alreadyMember"`
}

func (s *server) getWorkspaceInviteLink(w http.ResponseWriter, r *http.Request) {
	data, ok, err := s.store.WorkspaceMetadataScoped(r.Context(), r.PathValue("workspaceKey"), store.MetadataRecordScope{Fields: []string{"workspaceInviteLink"}, Read: []store.RecordKey{{Kind: "workspaceSettings", ID: "inviteLinksEnabled"}}})
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !data.WorkspaceSettings.InviteLinksEnabled {
		writeError(w, http.StatusForbidden, "Workspace invite links are disabled")
		return
	}
	if data.WorkspaceInviteLink == nil || !data.WorkspaceInviteLink.Enabled {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	writeJSON(w, http.StatusOK, data.WorkspaceInviteLink)
}

func (s *server) createOrRotateWorkspaceInviteLink(w http.ResponseWriter, r *http.Request) {
	data, ok, err := s.store.WorkspaceMetadataScoped(r.Context(), r.PathValue("workspaceKey"), store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "workspaceSettings", ID: "inviteLinksEnabled"}}})
	if err != nil {
		markCreateReceiptRefused(w)
		issueRecordsError(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !data.WorkspaceSettings.InviteLinksEnabled {
		writeError(w, http.StatusForbidden, "Workspace invite links are disabled")
		return
	}
	var created domain.WorkspaceInviteLink
	err = s.store.MutateWorkspaceScoped(r.Context(), r.PathValue("workspaceKey"), "workspace_invite_link.rotated", "", nil, store.MetadataRecordScope{Fields: []string{"workspaceInviteLink"}, Read: []store.RecordKey{{Kind: "workspaceSettings", ID: "inviteLinksEnabled"}}}, func(workspace *domain.Bootstrap) error {
		if !workspace.WorkspaceSettings.InviteLinksEnabled {
			return errInvalid
		}
		now := time.Now().UTC()
		createdBy := ""
		if user := authUser(r); user.ID != "" {
			createdBy = user.ID
		} else if workspace.Viewer.ID != "" {
			createdBy = workspace.Viewer.ID
		}
		created = domain.WorkspaceInviteLink{
			Token:     randomURLToken(24),
			Enabled:   true,
			CreatedBy: createdBy,
			CreatedAt: now,
			UpdatedAt: now,
		}
		workspace.WorkspaceInviteLink = &created
		return nil
	})
	respondMutation(w, err, http.StatusOK, created)
}

func (s *server) disableWorkspaceInviteLink(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspaceScoped(r.Context(), r.PathValue("workspaceKey"), "workspace_invite_link.disabled", "", nil, store.MetadataRecordScope{Fields: []string{"workspaceInviteLink"}}, func(workspace *domain.Bootstrap) error {
		if workspace.WorkspaceInviteLink == nil {
			return errNotFound
		}
		workspace.WorkspaceInviteLink.Enabled = false
		workspace.WorkspaceInviteLink.UpdatedAt = time.Now().UTC()
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) inviteLinkPreview(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		writeError(w, http.StatusNotFound, "This invite link is invalid or has expired")
		return
	}
	var readErr error
	if err := s.store.LoadMissingWorkspaces(r.Context()); lookupReadFailed(&readErr, err) {
		slog.WarnContext(r.Context(), "load workspaces created on other servers", "cause", requestErrorCode(err))
	}
	scope := store.MetadataRecordScope{
		Fields: []string{"workspaceInviteLink"},
		Read: []store.RecordKey{
			{Kind: "workspaceSettings", ID: "inviteLinksEnabled"},
			{Kind: "workspaceSettings", ID: "googleAuthEnabled"},
			{Kind: "workspaceSettings", ID: "emailAuthEnabled"},
		},
	}
	matches := func(data *domain.Bootstrap) bool {
		link := data.WorkspaceInviteLink
		return link != nil && link.Token == token && link.Enabled && data.WorkspaceSettings.InviteLinksEnabled
	}
	for _, key := range s.store.WorkspaceKeys() {
		if r.Context().Err() != nil {
			return
		}
		data, ok, err := s.store.WorkspaceMetadataFieldsScoped(r.Context(), key, scope, "workspaceInviteLink", "workspaceSettings", "viewer")
		if lookupReadFailed(&readErr, err) || !ok || !matches(&data) {
			continue
		}
		user := authUser(r)
		if user.ID != "" || s.authDisabled && data.Viewer.ID != "" {
			// Directories can exceed the record batch limit. Check the link
			// again on the same installed copy as the members.
			data, ok, err = s.store.WorkspaceMetadataFieldsContext(r.Context(), key, "members", "users", "viewer", "workspaceInviteLink", "workspaceSettings")
			if lookupReadFailed(&readErr, err) || !ok || !matches(&data) {
				continue
			}
			if user.ID == "" {
				user = data.Viewer
			}
		}
		allowed := []string{}
		if data.WorkspaceSettings.GoogleAuthEnabled {
			allowed = append(allowed, "google")
		}
		if data.WorkspaceSettings.EmailAuthEnabled {
			allowed = append(allowed, "email")
		}
		already := false
		if user.ID != "" {
			materializeDevelopmentMembers(&data)
			// Bootstrap resolves a member's current email from the user directory.
			emails := make(map[string]string, len(data.Users))
			for _, u := range data.Users {
				emails[u.ID] = u.Email
			}
			already = slices.ContainsFunc(data.Members, func(member domain.WorkspaceMember) bool {
				email, found := emails[member.User.ID]
				if !found {
					email = member.User.Email
				}
				return (member.User.ID == user.ID || strings.EqualFold(email, user.Email)) && member.Status != "suspended"
			})
		}
		writeJSON(w, http.StatusOK, inviteLinkPreview{
			Token:               token,
			Workspace:           s.signedWorkspaceLogo(r.Context(), data.Workspace),
			AllowedAuthServices: allowed,
			AlreadyMember:       already,
		})
		return
	}
	if writeStoreReadUnavailable(w, readErr) {
		return
	}
	writeError(w, http.StatusNotFound, "This invite link is invalid or has expired")
}

func (s *server) joinOrganization(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Token = strings.TrimSpace(input.Token)
	if input.Token == "" {
		writeError(w, http.StatusBadRequest, "Invite token is required")
		return
	}
	user := authUser(r)
	if user.ID == "" && !s.authDisabled {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if user.App {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, nil)
		return
	}
	// A workspace created on another server a moment ago holds the link too.
	if err := s.store.LoadMissingWorkspaces(r.Context()); err != nil {
		slog.WarnContext(r.Context(), "load workspaces created on other servers", "cause", requestErrorCode(err))
	}
	checkMember := func(workspaceID string) bool {
		erased, err := s.store.ErasedFromWorkspace(r.Context(), workspaceID, user.ID)
		if err != nil {
			writeStoreReadUnavailable(w, errors.Join(store.ErrDatabaseUnavailable, err))
			return false
		}
		if erased {
			writeError(w, http.StatusConflict, store.ErrErasedFromWorkspace.Error())
			return false
		}
		// A new member has no row yet.
		_, status, err := s.store.WorkspaceRole(r.Context(), workspaceID, user.ID)
		if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
			writeStoreReadUnavailable(w, errors.Join(store.ErrDatabaseUnavailable, err))
			return false
		}
		if err == nil && status != "active" {
			respondMutation(w, store.ErrAuthForbidden, http.StatusOK, nil)
			return false
		}
		if err != nil {
			if _, err := s.store.InviteLinkRole(r.Context(), workspaceID, user.ID); errors.Is(err, store.ErrAuthForbidden) {
				respondMutation(w, err, http.StatusOK, nil)
				return false
			} else if err != nil {
				writeStoreReadUnavailable(w, errors.Join(store.ErrDatabaseUnavailable, err))
				return false
			}
		}
		return true
	}
	for _, key := range s.store.WorkspaceKeys() {
		var checkedID, pendingID string
		if !s.authDisabled {
			// A matching installed token lets us check the member before the first write.
			scope := store.MetadataRecordScope{Fields: []string{"workspaceInviteLink"}}
			link, ok, err := s.store.WorkspaceMetadataFieldsScoped(r.Context(), key, scope, "workspace", "workspaceInviteLink")
			if err != nil {
				issueRecordsError(w, err)
				return
			}
			if ok && link.WorkspaceInviteLink != nil && link.WorkspaceInviteLink.Token == input.Token {
				checkedID = link.Workspace.ID
				if !checkMember(checkedID) {
					return
				}
			}
		}
		var membership domain.WorkspaceMembership
		found := false
		joined := false
		joinedUserID := ""
		var needDates bool
		join := func(workspace *domain.Bootstrap) error {
			found, joined, pendingID = false, false, ""
			if workspace.WorkspaceInviteLink == nil || !workspace.WorkspaceInviteLink.Enabled || workspace.WorkspaceInviteLink.Token != input.Token {
				return errNotFound
			}
			if !workspace.WorkspaceSettings.InviteLinksEnabled {
				return errInvalid
			}
			if !s.authDisabled && (checkedID == "" || checkedID != workspace.Workspace.ID) {
				pendingID = workspace.Workspace.ID
				return store.ErrNoMutation
			}
			if !needDates && len(workspace.Members) == 0 && workspace.Workspace.CreatedAt.IsZero() {
				// Undated development fixtures derive the join date from the earliest issue.
				needDates = true
				return store.ErrNoMutation
			}
			empty := len(workspace.Members) == 0
			materializeDevelopmentMembers(workspace)
			now := time.Now().UTC()
			memberUser := user
			if memberUser.ID == "" {
				memberUser = workspace.Viewer
			}
			if idx := slices.IndexFunc(workspace.Members, func(member domain.WorkspaceMember) bool {
				return member.User.ID == memberUser.ID || strings.EqualFold(member.User.Email, memberUser.Email)
			}); idx >= 0 {
				member := workspace.Members[idx]
				if member.Status == "suspended" {
					return errInvalid
				}
				if empty && !s.authDisabled {
					// The list was built around the person joining.
					member.Role = "member"
					workspace.Members[idx] = member
				}
				membership = domain.WorkspaceMembership{
					Workspace:  workspace.Workspace,
					Role:       member.Role,
					JoinedAt:   member.JoinedAt,
					IssueCount: len(workspace.Issues),
				}
				found = true
				return nil
			}
			if memberUser.ID == "" {
				return errInvalid
			}
			if !slices.ContainsFunc(workspace.Users, func(item domain.User) bool { return item.ID == memberUser.ID }) {
				workspace.Users = append(workspace.Users, memberUser)
			}
			joined, joinedUserID = true, memberUser.ID
			workspace.Members = append(workspace.Members, domain.WorkspaceMember{
				User:       memberUser,
				Role:       "member",
				Status:     "active",
				JoinedAt:   now,
				LastSeenAt: &now,
			})
			membership = domain.WorkspaceMembership{
				Workspace:  workspace.Workspace,
				Role:       "member",
				JoinedAt:   now,
				IssueCount: len(workspace.Issues),
			}
			found = true
			return nil
		}
		apply := func() error {
			scope := store.MetadataRecordScope{
				Fields: []string{"workspaceInviteLink"},
				Read:   []store.RecordKey{{Kind: "workspaceSettings", ID: "inviteLinksEnabled"}},
			}
			if s.authDisabled || checkedID != "" {
				// Email matching needs the current directory even with no members.
				scope.Fields = append(scope.Fields, "members", "users")
			}
			count, full := -1, false
			ctx := store.WithInviteLinkJoin(r.Context(), checkedID, &count, &full)
			err := s.store.MutateWorkspaceScoped(ctx, key, "workspace_invite_link.joined", "", nil, scope, join)
			if err == nil && (needDates || full) {
				return s.store.MutateWorkspace(r.Context(), key, "workspace_invite_link.joined", "", nil, join)
			}
			if count >= 0 {
				membership.IssueCount = count
			}
			return err
		}
		err := apply()
		if err == nil && pendingID != "" {
			// The writer found a newer link. Check outside the lock, then validate the link again.
			if !checkMember(pendingID) {
				return
			}
			checkedID = pendingID
			err = apply()
		}
		if err == nil && found && !s.authDisabled {
			// The directory above lists people; the membership gives access.
			// If only the first write succeeds, joining again completes it.
			var added bool
			membership.Role, added, err = s.store.AddInviteLinkMember(context.WithoutCancel(r.Context()), membership.Workspace.ID, user.ID)
			if added {
				joined, joinedUserID = true, user.ID
			}
		}
		if err == nil && found {
			if joined {
				s.sendWelcomeMessage(r.Context(), membership.Workspace.URLKey, joinedUserID)
			}
			writeJSON(w, http.StatusOK, membership)
			return
		}
		if err != nil && err != errNotFound {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
	}
	writeError(w, http.StatusBadRequest, "This invite link is invalid or has expired")
}

func (s *server) rotateSCIMToken(w http.ResponseWriter, r *http.Request) {
	if !s.requireWorkspaceAdmin(w, r) {
		return
	}
	data, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{})
	if !ok {
		return
	}
	tokenID := r.PathValue("id")
	existing, err := s.store.ListSCIMTokens(r.Context(), data.Workspace.ID)
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	name := ""
	for _, item := range existing {
		if item.ID == tokenID {
			name = item.Name
			break
		}
	}
	if name == "" {
		writeError(w, http.StatusNotFound, "SCIM token not found")
		return
	}
	rotatedName := strings.TrimSpace(strings.TrimSuffix(name, "(rotated)"))
	if rotatedName == "" {
		rotatedName = "SCIM"
	}
	rotatedName = rotatedName + " (rotated)"
	item, err := s.store.CreateSCIMToken(r.Context(), data.Workspace.ID, rotatedName)
	if err != nil {
		respondMutation(w, err, http.StatusCreated, nil)
		return
	}
	_ = s.store.RevokeSCIMToken(r.Context(), data.Workspace.ID, tokenID)
	_ = s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "scim.token_rotated", tokenID, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "workspaceSettings", ID: "scimEnabled"}}}, func(next *domain.Bootstrap) error {
		next.WorkspaceSettings.SCIMEnabled = true
		appendAudit(next, "rotated", "scim_token", tokenID, map[string]any{"name": name, "replacementId": item.ID})
		return nil
	})
	respondMutation(w, nil, http.StatusCreated, item)
}

func (s *server) listOAuthAppFailures(w http.ResponseWriter, r *http.Request) {
	data, ok := s.settingsFields(w, r, "webhookFailureEvents", "webhooks")
	if !ok {
		return
	}
	appID := r.PathValue("id")
	result := make([]domain.WebhookFailureEvent, 0)
	for _, item := range data.WebhookFailureEvents {
		if item.ApplicationID == appID {
			result = append(result, item)
			continue
		}
		for _, hook := range data.Webhooks {
			if hook.ID == item.WebhookID && hook.ApplicationID == appID {
				result = append(result, item)
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) listOAuthSyncGroupRequests(w http.ResponseWriter, r *http.Request) {
	data, ok := s.settingsFields(w, r, "oauthSyncGroupRequests")
	if !ok {
		return
	}
	appID := r.PathValue("id")
	result := make([]domain.OAuthSyncGroupRequest, 0)
	for _, item := range data.OAuthSyncGroupRequests {
		if item.ApplicationID == appID {
			result = append(result, item)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) decideOAuthSyncGroupRequest(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Status string `json:"status"`
		TeamID string `json:"teamId"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Status = strings.ToLower(strings.TrimSpace(input.Status))
	if input.Status != "approved" && input.Status != "denied" {
		writeError(w, http.StatusUnprocessableEntity, "status must be approved or denied")
		return
	}
	requestID := r.PathValue("requestId")
	var updated domain.OAuthSyncGroupRequest
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "oauth_sync_group."+input.Status, requestID, input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "oauthSyncGroupRequests", ID: requestID}}}, func(workspace *domain.Bootstrap) error {
		index := slices.IndexFunc(workspace.OAuthSyncGroupRequests, func(item domain.OAuthSyncGroupRequest) bool {
			return item.ID == requestID && item.ApplicationID == r.PathValue("id")
		})
		if index < 0 {
			return errNotFound
		}
		now := time.Now().UTC()
		workspace.OAuthSyncGroupRequests[index].Status = input.Status
		workspace.OAuthSyncGroupRequests[index].ReviewedAt = &now
		if input.TeamID != "" {
			workspace.OAuthSyncGroupRequests[index].TeamID = input.TeamID
		}
		if user := authUser(r); user.ID != "" {
			workspace.OAuthSyncGroupRequests[index].ReviewedBy = user.ID
		}
		updated = workspace.OAuthSyncGroupRequests[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}
