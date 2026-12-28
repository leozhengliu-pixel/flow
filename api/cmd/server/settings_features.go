package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func requestActor(s *server, r *http.Request) domain.User {
	if user := authUser(r); user.ID != "" {
		return user
	}
	data, _, _ := s.store.WorkspaceMetadataFieldsScoped(r.Context(), workspaceKey(r), store.MetadataRecordScope{}, "viewer")
	return data.Viewer
}

func (s *server) getUserSettings(w http.ResponseWriter, r *http.Request) {
	key := workspaceKey(r)
	id := requestActor(s, r).ID
	var settings domain.UserSettings
	var releaseSettings func()
	var ok bool
	var err error
	coordinated := s.coordinator != nil && s.store.SmallRecordWritesEnabled()
	if coordinated && key == "" {
		key = s.store.DefaultWorkspaceKey()
	}
	_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	if pinned || coordinated && key != "" && s.store.HasWorkspace(key) && !s.store.InstalledWorkspaceCurrent(r.Context(), key) {
		var read *store.AccountCollectionRead
		read, ok, err = s.store.BeginSavedSettingsRead(r.Context(), key, id)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		} else if ok && err == nil {
			defer read.Close()
			releaseSettings = read.Close
			settings = read.Settings
		}
	} else {
		settings, ok, err = s.requestAccountSettings(r.Context(), key, id)
	}
	if err != nil {
		respondMutationWithFallback(w, err, http.StatusOK, nil, "Could not read account settings")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if s.validateIssueRead(w, r, releaseSettings) {
		writeJSON(w, http.StatusOK, settings)
	}
}

// Older settings can omit the theme or store an empty string for System.
func normalizedInterfaceTheme(theme string) string {
	switch value := strings.ToLower(theme); value {
	case "", "system", "system preference":
		return "system"
	case "light", "dark", "follow system":
		return value
	default:
		return ""
	}
}

func personalSettingsTarget(s *server, r *http.Request) string {
	if !s.store.SmallRecordWritesEnabled() || r.URL.RawQuery != "" || r.URL.Path != "/api/account/settings" {
		return ""
	}
	var patch map[string]json.RawMessage
	if !peekRequestJSON(r, &patch) {
		// The handler answers it, after the rate limit.
		prepareAuthorizationBody(r).afterAccess = true
		return ""
	}
	for key := range patch {
		if strings.EqualFold(key, "username") {
			return ""
		}
	}
	return authUser(r).ID
}

// Workspace authorization has already checked the active member and role.
// The only resource this session can change is its own settings row.
func personalSettingsGrant(_ *server, _ *http.Request, a *writeAdmission) (bool, error) {
	return a.session != "" && a.target == a.actor, nil
}

func (s *server) updateUserSettings(w http.ResponseWriter, r *http.Request) {
	patch, ok := decodeSettingsPatch[domain.UserSettings](w, r, "expectedInterfaceTheme")
	if !ok {
		return
	}
	var expectedTheme string
	if raw, ok := patch["expectedInterfaceTheme"]; ok {
		var value *string
		if json.Unmarshal(raw, &value) == nil && value != nil {
			expectedTheme = normalizedInterfaceTheme(*value)
		}
		if expectedTheme == "" {
			writeError(w, http.StatusBadRequest, errInvalid.Error())
			return
		}
		delete(patch, "expectedInterfaceTheme")
	}
	actor := requestActor(s, r)
	var updated domain.UserSettings
	seen := patch["feedLastSeenTime"]
	mutate := func(data *domain.Bootstrap) error {
		if seen != nil {
			patch["feedLastSeenTime"] = seen
		}
		if _, named := patch["username"]; named && workspaceIdentityErased(data, actor.ID) {
			return store.ErrAuthForbidden
		}
		stored, exists := data.UserSettings[actor.ID]
		if expectedTheme != "" && normalizedInterfaceTheme(stored.InterfaceTheme) != expectedTheme {
			updated = stored
			return store.ErrNoMutation
		}
		input, err := mergeSettingsPatch(stored, patch, "userId", "updatedAt", "commitSigningKey", "personalSettingsVersion")
		if err != nil {
			return err
		}
		// A tab can submit its full settings after another tab marked the
		// feed seen. Keep the later cursor while applying the other edits.
		if input.FeedLastSeenTime != stored.FeedLastSeenTime {
			previous, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(stored.FeedLastSeenTime))
			next, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(input.FeedLastSeenTime))
			if err == nil && (parseErr != nil || next.Before(previous)) {
				input.FeedLastSeenTime = stored.FeedLastSeenTime
				for key := range patch {
					if strings.EqualFold(key, "feedLastSeenTime") {
						delete(patch, key)
					}
				}
			}
		}
		if _, ok := patch["username"]; ok && input.Username != stored.Username {
			input.Username = normalizeUsernameInput(input.Username)
			if input.Username != "" && !validUsername(input.Username) {
				return errInvalid
			}
			if input.Username != "" && usernameTaken(*data, actor.ID, input.Username) {
				return errUsernameTaken
			}
		}
		input.UserID, input.UpdatedAt = actor.ID, time.Now().UTC()
		if input.PulseSchedule == "" {
			input.PulseSchedule = "default"
		}
		if !slices.Contains([]string{"default", "daily", "weekly", "never"}, input.PulseSchedule) {
			return errInvalid
		}
		if input.Timezone = strings.TrimSpace(input.Timezone); input.Timezone != "" {
			if _, err := time.LoadLocation(input.Timezone); err != nil || len(input.Timezone) > 64 {
				return errInvalid
			}
		}
		if err := validateCodingToolSettings(&input); err != nil {
			return err
		}
		if exists && unchangedEdit(stored, input) {
			updated = stored
			return store.ErrNoMutation
		}
		data.UserSettings[actor.ID] = input
		updated = input
		return nil
	}
	ctx := r.Context()
	admitted := writeAdmissionFrom(ctx)
	if admitted != nil {
		ctx = store.WithProjectResourceSession(ctx, admitted.session, allowedAuthenticationMethodPolicy)
	}
	err := s.store.MutateUserSettings(ctx, workspaceKey(r), actor.ID, patch, mutate)
	if admitted != nil && !store.MayHaveCommitted(err) && errors.Is(err, store.ErrSettingsSelection) {
		if !s.authorizeInstalledWrite(w, r) {
			return
		}
		err = s.store.MutateUserSettings(store.WithWriteAuthority(r.Context(), nil), workspaceKey(r), actor.ID, patch, func(data *domain.Bootstrap) error {
			if data.Workspace.ID != admitted.workspaceID {
				return store.ErrResourceAccessChanged
			}
			return mutate(data)
		})
	}
	if admitted != nil && !store.MayHaveCommitted(err) && errors.Is(err, store.ErrAuthExpired) {
		writeExpiredAdmission(w, r)
		return
	}
	if admitted != nil && errors.Is(err, store.ErrResourceAccessChanged) {
		if !s.restartWrite(r, err) {
			issueRecordsErrorFor(w, r, err)
		}
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) updateAccountProfile(w http.ResponseWriter, r *http.Request) {
	var input struct {
		DisplayName string `json:"displayName"`
		Username    string `json:"username"`
		AvatarURL   string `json:"avatarUrl"`
		JobTitle    string `json:"jobTitle"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	actor := requestActor(s, r)
	key := workspaceKey(r)
	if !s.authDisabled && key == "" {
		// Handles and job titles belong to a workspace.
		user, err := s.store.UpdateProfile(r.Context(), actor.ID, input.DisplayName, actor.Name, input.AvatarURL)
		respondMutation(w, err, http.StatusOK, user)
		return
	}
	input.Username = normalizeUsernameInput(input.Username)
	if !validUsername(input.Username) {
		writeError(w, http.StatusBadRequest, "Usernames can only contain lowercase letters, numbers, periods, underscores and hyphens")
		return
	}
	// Usernames live in workspace metadata; do not load every issue to check one.
	if data, ok, err := s.store.WorkspaceMetadataFieldsContext(r.Context(), key, "users", "members", "viewer", "userSettings"); err != nil {
		writeProjectionBusy(w, busyDeadlineRetryAfter)
		return
	} else if ok && usernameTaken(data, actor.ID, input.Username) {
		writeError(w, http.StatusConflict, errUsernameTaken.Error())
		return
	}
	user := actor
	var err error
	if !s.authDisabled {
		// The username lives in account settings; the account name (the profile
		// URL key) is left as it is.
		user, err = s.store.UpdateProfile(r.Context(), actor.ID, input.DisplayName, firstNonEmpty(actor.Name, input.Username), input.AvatarURL)
		if err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
	} else {
		user.DisplayName, user.AvatarURL = input.DisplayName, input.AvatarURL
	}
	err = s.store.MutateWorkspace(r.Context(), key, "account.profile_updated", actor.ID, input, func(data *domain.Bootstrap) error {
		if workspaceIdentityErased(data, actor.ID) {
			return store.ErrAuthForbidden
		}
		// The member list is rebuilt from the accounts, so the identity
		// changed when the account did; the handle and job title live in the
		// account settings compared below.
		changed := user.Name != actor.Name || user.DisplayName != actor.DisplayName || user.AvatarURL != actor.AvatarURL
		if index := slices.IndexFunc(data.Users, func(item domain.User) bool { return item.ID == actor.ID }); index >= 0 {
			data.Users[index] = user
		}
		if data.Viewer.ID == actor.ID {
			data.Viewer = user
		}
		if usernameTaken(*data, actor.ID, input.Username) {
			return errUsernameTaken
		}
		stored, known := data.UserSettings[actor.ID]
		settings := stored
		settings.UserID, settings.JobTitle, settings.Username = actor.ID, strings.TrimSpace(input.JobTitle), input.Username
		if !changed && known && unchangedEdit(stored, settings) {
			return store.ErrNoMutation
		}
		settings.UpdatedAt = time.Now().UTC()
		data.UserSettings[actor.ID] = settings
		return nil
	})
	user.Username = input.Username
	respondMutation(w, err, http.StatusOK, user)
}

func (s *server) listAccountSessions(w http.ResponseWriter, r *http.Request) {
	if s.authDisabled {
		item := domain.AccountSession{ID: "development", Current: true, CreatedAt: time.Now().UTC(), LastSeenAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour)}
		decorateAccountSession(&item, r)
		writeJSON(w, http.StatusOK, []domain.AccountSession{item})
		return
	}
	cookie, _ := r.Cookie(sessionCookieName)
	items, err := s.store.ListSessions(r.Context(), authUser(r).ID, cookie.Value)
	for index := range items {
		decorateAccountSession(&items[index], r)
	}
	if err != nil || s.validateIssueRead(w, r, nil) {
		respondMutation(w, err, http.StatusOK, items)
	}
}

// decorateAccountSession supplies the device label shown in account security.
// Legacy session rows do not persist user-agent metadata, so derive a
// conservative browser/OS label from the current request and leave location
// and IP unset rather than presenting fabricated values.
func decorateAccountSession(item *domain.AccountSession, r *http.Request) {
	ua := r.UserAgent()
	browser := "Browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Microsoft Edge"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	osName := ""
	switch {
	case strings.Contains(ua, "Mac OS X"):
		osName = "macOS"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "iPhone") || strings.Contains(ua, "iPad"):
		osName = "iOS"
	}
	// Newer session records may already carry the original device metadata.
	// Only derive values for legacy rows; otherwise every device would be
	// mislabeled with the browser that happens to request this page.
	if item.BrowserType == "" {
		item.BrowserType = browser
	}
	if item.OperatingSystem == "" {
		item.OperatingSystem = osName
	}
	if item.Name == "" {
		if item.OperatingSystem != "" {
			item.Name = item.BrowserType + " on " + item.OperatingSystem
		} else {
			item.Name = item.BrowserType
		}
	}
}

func (s *server) revokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	if s.authDisabled {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cookie, _ := r.Cookie(sessionCookieName)
	err := s.store.RevokeOtherSessions(r.Context(), authUser(r).ID, cookie.Value)
	s.recordAccountResult(r, authUser(r), "sessions_revoked", err)
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// changeAccountPassword sets a new password and ends the person's other sessions.
func (s *server) changeAccountPassword(w http.ResponseWriter, r *http.Request) {
	var input struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if s.authDisabled {
		writeJSON(w, http.StatusOK, map[string]bool{"changed": true})
		return
	}
	currentToken := ""
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		currentToken = cookie.Value
	}
	err := s.store.ChangePassword(r.Context(), authUser(r).ID, currentToken, input.CurrentPassword, input.NewPassword)
	s.recordAccountResult(r, authUser(r), "password_changed", err)
	if errors.Is(err, store.ErrAuthExpired) {
		clearSessionCookie(w, r)
		writeError(w, http.StatusUnauthorized, "Your session has expired")
		return
	}
	// A wrong current password is a validation error of the request (not a 401, which would sign the viewer out).
	if errors.Is(err, store.ErrAuthInvalid) {
		writeError(w, http.StatusBadRequest, "The current password is incorrect")
		return
	}
	respondMutation(w, err, http.StatusOK, map[string]bool{"changed": err == nil})
}

func (s *server) getWorkspacePreferences(w http.ResponseWriter, r *http.Request) {
	if r.Context().Value(issueReadSnapshotKey{}) != nil {
		data, _, err := s.requestIssueQueryAccess(r)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
		s.writeIssueRead(w, r, data.WorkspaceSettings)
		return
	}
	data, ok := s.store.WorkspaceSettingsMetadata(workspaceKey(r))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !s.authDisabled {
		_, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, authUser(r).ID)
		if err != nil || status != "active" {
			writeError(w, http.StatusForbidden, "Workspace access required")
			return
		}
	}
	writeJSON(w, http.StatusOK, data.WorkspaceSettings)
}

func (s *server) updateWorkspacePreferences(w http.ResponseWriter, r *http.Request) {
	patch, ok := decodeSettingsPatch[domain.WorkspaceSettings](w, r)
	if !ok {
		return
	}
	var updated domain.WorkspaceSettings
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "workspace_preferences.updated", "workspace", patch, func(data *domain.Bootstrap) error {
		input, err := mergeSettingsPatch(data.WorkspaceSettings, patch, "updatedAt")
		if err != nil {
			return err
		}
		if input.SessionDurationDays < 1 || input.SessionDurationDays > 365 {
			return errInvalid
		}
		if err := normalizeSpendLimits(&input.SpendLimits); err != nil {
			return err
		}
		// coding sessions (track B): validate and normalize the coding policy when it is patched.
		if _, ok := patch["codingAgentSettings"]; ok {
			if err := s.normalizeCodingAgentSettings(&input.CodingAgentSettings); err != nil {
				return err
			}
		}
		if !validTrustedSourcesMode(input.TrustedSourcesMode) {
			return fmt.Errorf("%w: trustedSourcesMode must be none or allowlist", errInvalid)
		}
		for _, groups := range []map[string]string{input.SCIMTeamGroupMapping, input.SCIMRoleGroups} {
			for key, name := range groups {
				if strings.TrimSpace(name) == "" {
					delete(groups, key)
				}
			}
		}
		if err := auditSCIMSettings(data, &input); err != nil {
			return err
		}
		if input.WelcomeMessage != data.WorkspaceSettings.WelcomeMessage || input.WelcomeMessageTitle != data.WorkspaceSettings.WelcomeMessageTitle {
			editedAt := time.Now().UTC()
			input.WelcomeMessageEditedByID, input.WelcomeMessageEditedAt = data.Viewer.ID, &editedAt
		}
		input.AllowedDomains = normalizedStrings(input.AllowedDomains)
		for index := range input.AllowedDomains {
			input.AllowedDomains[index] = strings.ToLower(strings.TrimPrefix(input.AllowedDomains[index], "@"))
			if !strings.Contains(input.AllowedDomains[index], ".") {
				return invalidField("Approved domains must include a dot.")
			}
		}
		if input.FeatureFlags == nil {
			input.FeatureFlags = data.WorkspaceSettings.FeatureFlags
		}
		if input.FeatureSettings.InitiativeUpdateSchedule == "" {
			input.FeatureSettings.InitiativeUpdateSchedule = "none"
		}
		if input.FeatureSettings.InitiativeUpdateFrequencyWeeks < 0 || input.FeatureSettings.InitiativeUpdateFrequencyWeeks > 8 {
			return errInvalid
		}
		if input.FeatureSettings.InitiativeUpdateWeekday < 0 || input.FeatureSettings.InitiativeUpdateWeekday > 6 {
			return errInvalid
		}
		if input.FeatureSettings.InitiativeUpdateHour < 0 || input.FeatureSettings.InitiativeUpdateHour > 23 {
			return errInvalid
		}
		if input.FeatureSettings.CustomerRevenueFormat == "" {
			input.FeatureSettings.CustomerRevenueFormat = "annual"
		}
		if input.FeatureSettings.CustomerRevenueCurrency == "" {
			input.FeatureSettings.CustomerRevenueCurrency = "USD"
		}
		if !slices.Contains(customerRevenueFormats, input.FeatureSettings.CustomerRevenueFormat) {
			return fmt.Errorf("%w: customerRevenueFormat must be annual or monthly", errInvalid)
		}
		if !slices.Contains(customerRevenueCurrencies, input.FeatureSettings.CustomerRevenueCurrency) {
			return fmt.Errorf("%w: unsupported customerRevenueCurrency", errInvalid)
		}
		if input.FeatureSettings.PulseWorkspaceSchedule == "" {
			input.FeatureSettings.PulseWorkspaceSchedule = "daily"
		}
		triageIntelligence := &input.FeatureSettings.TriageIntelligence
		for _, action := range []*string{
			&triageIntelligence.AssigneeAction,
			&triageIntelligence.ProjectAction,
			&triageIntelligence.LabelAction,
			&triageIntelligence.TeamAction,
			&triageIntelligence.DuplicateAction,
			&triageIntelligence.RelatedAction,
		} {
			if *action == "" {
				*action = "suggest"
			}
			if !slices.Contains([]string{"suggest", "auto", "hide"}, *action) {
				return errInvalid
			}
		}
		triageIntelligence.WorkspaceGuidance = strings.TrimSpace(triageIntelligence.WorkspaceGuidance)
		if len(triageIntelligence.WorkspaceGuidance) > 8000 {
			return errInvalid
		}
		if err := normalizeTriageValueRules(data, triageIntelligence); err != nil {
			return err
		}
		input.FeatureSettings.InitiativeUpdateGuidance = strings.TrimSpace(input.FeatureSettings.InitiativeUpdateGuidance)
		input.FeatureSettings.ProjectUpdateGuidance = strings.TrimSpace(input.FeatureSettings.ProjectUpdateGuidance)
		if len(input.FeatureSettings.InitiativeUpdateGuidance) > 8000 || len(input.FeatureSettings.ProjectUpdateGuidance) > 8000 {
			return fmt.Errorf("%w: update guidance is limited to 8000 characters", errInvalid)
		}
		input.FeatureSettings.CustomerExcludedDomains = normalizedCustomerSources(input.FeatureSettings.CustomerExcludedDomains)
		input.FeatureSettings.CustomerGenericDomains = normalizedCustomerSources(input.FeatureSettings.CustomerGenericDomains)
		applyCustomerExclusionChanges(data, data.WorkspaceSettings.FeatureSettings.CustomerExcludedDomains, input.FeatureSettings.CustomerExcludedDomains, time.Now().UTC())
		input.FeatureSettings.AsksEmailAddresses = normalizedStrings(input.FeatureSettings.AsksEmailAddresses)
		for _, address := range input.FeatureSettings.AsksEmailAddresses {
			if slices.Contains(data.WorkspaceSettings.FeatureSettings.AsksEmailAddresses, address) {
				continue
			}
			if !slices.ContainsFunc(data.EmailIntakeAddresses, func(item domain.EmailIntakeAddress) bool {
				return item.Enabled && item.VerificationState == "verified" && strings.EqualFold(item.Address, address)
			}) {
				return fmt.Errorf("%w: Asks requires an enabled, verified team email intake address", errInvalid)
			}
		}
		channels := make([]domain.AsksSlackChannelMapping, 0, len(input.FeatureSettings.AsksSlackChannels))
		seenChannels := map[string]struct{}{}
		for _, item := range input.FeatureSettings.AsksSlackChannels {
			channel := strings.TrimSpace(item.Channel)
			teamID := strings.TrimSpace(item.TeamID)
			templateID := strings.TrimSpace(item.TemplateID)
			if channel == "" || teamID == "" {
				return fmt.Errorf("%w: Asks Slack channel mapping requires channel and teamId", errInvalid)
			}
			key := strings.ToLower(channel)
			if _, exists := seenChannels[key]; exists {
				return fmt.Errorf("%w: duplicate Asks Slack channel mapping", errInvalid)
			}
			if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
				return fmt.Errorf("%w: Asks Slack channel team not found", errInvalid)
			}
			if templateID != "" && !slices.ContainsFunc(data.IssueTemplates, func(template domain.IssueTemplate) bool {
				return template.ID == templateID && (template.TeamID == "" || template.TeamID == teamID)
			}) {
				return fmt.Errorf("%w: Asks Slack channel template not found", errInvalid)
			}
			seenChannels[key] = struct{}{}
			channels = append(channels, domain.AsksSlackChannelMapping{
				Channel:    channel,
				TeamID:     teamID,
				TemplateID: templateID,
				Enabled:    item.Enabled,
			})
		}
		input.FeatureSettings.AsksSlackChannels = channels
		if !slices.Contains([]string{"daily", "weekly", "never"}, input.FeatureSettings.PulseWorkspaceSchedule) {
			return errInvalid
		}
		ensureAllowedAuthServices(&input, data.WorkspaceSettings, patch)
		reconcileAgentWebAccess(&input, data.WorkspaceSettings, patch)
		reconcileMCPConnectors(&input, data.WorkspaceSettings, patch)
		if unchangedEdit(data.WorkspaceSettings, input) {
			updated = data.WorkspaceSettings
			return store.ErrNoMutation
		}
		input.UpdatedAt = time.Now().UTC()
		data.WorkspaceSettings = input
		updated = input
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

type labelInput struct {
	Name         *string `json:"name,omitempty"`
	Description  *string `json:"description,omitempty"`
	Color        *string `json:"color,omitempty"`
	ResourceType *string `json:"resourceType,omitempty"`
	GroupID      *string `json:"groupId,omitempty"`
	ArchivedAt   *string `json:"archivedAt,omitempty"`
}

func (s *server) listWorkspaceLabels(w http.ResponseWriter, r *http.Request) {
	resource := r.URL.Query().Get("resourceType")
	if s.store.BoundedMetadataEnabled() {
		s.listLabelsBounded(w, r, func(label domain.IssueLabel) bool {
			return labelScopeIsWorkspace(label.Scope) && (resource == "" || labelResourceType(label) == resource)
		})
		return
	}
	result := []domain.IssueLabel{}
	for _, label := range s.workspaceData(r).Labels {
		if labelScopeIsWorkspace(label.Scope) && (resource == "" || labelResourceType(label) == resource) {
			result = append(result, label)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) createWorkspaceLabel(w http.ResponseWriter, r *http.Request) {
	var input labelInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	actor := requestActor(s, r)
	var created domain.IssueLabel
	scope := store.MetadataAppendScope{AppendKinds: []string{"labels"}}
	if input.GroupID != nil {
		scope.Read = labelGroupReads(strings.TrimSpace(*input.GroupID))
	}
	err := s.store.MutateWorkspaceAppendingWithAggregate(r.Context(), workspaceKey(r), "label.created", input, scope, func(data *domain.Bootstrap) (string, error) {
		var err error
		created, err = newLabel(data, actor.ID, "Workspace", input)
		if err != nil {
			return "", err
		}
		data.Labels = append(data.Labels, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateWorkspaceLabel(w http.ResponseWriter, r *http.Request) {
	var input labelInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.IssueLabel
	// The event carries the updated label (payload.label) so clients patch their
	// embedded copies without refetching; it is filled in by the mutation.
	payload := inputEventPayload(input)
	err := s.store.MutateWorkspaceResolved(r.Context(), workspaceKey(r), "label.updated", id, payload, store.MetadataResolvedScope{
		MetadataRecordScope: labelRecordScope(id),
		ResolveRead: func(data domain.Bootstrap) ([]store.RecordKey, error) {
			// The label's group: the requested one, else its current one.
			var keys []store.RecordKey
			if input.GroupID != nil {
				keys = labelGroupReads(strings.TrimSpace(*input.GroupID))
			} else if index := slices.IndexFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id }); index >= 0 {
				keys = labelGroupReads(data.Labels[index].GroupID)
			}
			projects, err := teamMetadataProjectDisplayReads(data)
			return append(keys, projects...), err
		},
	}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id && labelScopeIsWorkspace(label.Scope) })
		if index < 0 {
			return errNotFound
		}
		resource := labelResourceType(data.Labels[index])
		if input.ResourceType != nil {
			nextResource := strings.TrimSpace(*input.ResourceType)
			if !validLabelResourceType(nextResource) {
				return errInvalid
			}
			resource = nextResource
		}
		groupID := data.Labels[index].GroupID
		if input.GroupID != nil {
			groupID = strings.TrimSpace(*input.GroupID)
		}
		if !validLabelGroup(data, resource, data.Labels[index].Scope, groupID) {
			return errInvalid
		}
		before := data.Labels[index]
		applyLabelInput(&data.Labels[index], input)
		updated = data.Labels[index]
		if unchangedEdit(before, updated, "IssueCount") {
			return store.ErrNoMutation
		}
		cascadeLabel(data, updated)
		// issueCount is derived per read and differs between mutation paths; clients keep their own.
		eventLabel := updated
		eventLabel.IssueCount = 0
		payload["label"] = eventLabel
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func newLabel(data *domain.Bootstrap, actorID, scope string, input labelInput) (domain.IssueLabel, error) {
	resource := "issue"
	if input.ResourceType != nil {
		resource = strings.TrimSpace(*input.ResourceType)
	}
	if !validLabelResourceType(resource) || resource == "initiative" && !labelScopeIsWorkspace(scope) {
		return domain.IssueLabel{}, errInvalid
	}
	created := domain.IssueLabel{ID: idgen.New("label_"), Name: strings.TrimSpace(*input.Name), Color: "#5E6AD2", Scope: scope, ResourceType: resource, CreatorID: actorID, CreatedAt: time.Now().UTC()}
	applyLabelInput(&created, input)
	if !validLabelGroup(data, resource, created.Scope, created.GroupID) {
		return domain.IssueLabel{}, errInvalid
	}
	return created, nil
}

func validLabelResourceType(resource string) bool {
	return resource == "issue" || resource == "project" || resource == "initiative"
}

func validLabelGroup(data *domain.Bootstrap, resource, scope, groupID string) bool {
	if groupID == "" {
		return true
	}
	return slices.ContainsFunc(data.LabelGroups, func(group domain.LabelGroup) bool {
		return group.ID == groupID &&
			group.ResourceType == resource &&
			group.ArchivedAt == nil &&
			labelScopesMatch(group.Scope, scope)
	})
}

func labelScopesMatch(left, right string) bool {
	leftWorkspace, rightWorkspace := labelScopeIsWorkspace(left), labelScopeIsWorkspace(right)
	if leftWorkspace || rightWorkspace {
		return leftWorkspace && rightWorkspace
	}
	return left == right
}

func applyLabelInput(label *domain.IssueLabel, input labelInput) {
	if input.Name != nil && strings.TrimSpace(*input.Name) != "" {
		label.Name = strings.TrimSpace(*input.Name)
	}
	if input.Description != nil {
		label.Description = strings.TrimSpace(*input.Description)
	}
	if input.Color != nil && strings.TrimSpace(*input.Color) != "" {
		label.Color = *input.Color
	}
	if input.ResourceType != nil {
		label.ResourceType = strings.TrimSpace(*input.ResourceType)
	}
	if input.GroupID != nil {
		label.GroupID = strings.TrimSpace(*input.GroupID)
	}
	if input.ArchivedAt != nil {
		value := strings.TrimSpace(*input.ArchivedAt)
		if value == "" {
			label.ArchivedAt = nil
		} else if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			label.ArchivedAt = &parsed
		}
	}
}

func labelScopeIsWorkspace(scope string) bool {
	return scope == "" || strings.EqualFold(scope, "workspace")
}

func cascadeLabel(data *domain.Bootstrap, label domain.IssueLabel) {
	label.IssueCount = 0
	for issueIndex := range data.Issues {
		for labelIndex := range data.Issues[issueIndex].Labels {
			if data.Issues[issueIndex].Labels[labelIndex].ID == label.ID {
				data.Issues[issueIndex].Labels[labelIndex] = label
			}
		}
	}
}

func (s *server) moveWorkspaceLabelToTeams(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	moved := []domain.IssueLabel{}
	// Only issues carrying the label change.
	ctx := store.WithMutationScope(r.Context(), store.MutationScope{LabelIssues: []string{id}, Retires: retiredRecords("labels", id)})
	ctx = store.WithLabelAutomationScope(ctx, func(domain.Bootstrap) []string { return []string{id} })
	ctx, postCommit := store.WithPostCommitPlan(ctx, "label.moved_to_teams")
	err := s.store.MutateWorkspaceWithAggregate(ctx, workspaceKey(r), "label.moved_to_teams", id, func(data *domain.Bootstrap) (string, error) {
		postCommit.Reset()
		index := slices.IndexFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id && labelScopeIsWorkspace(label.Scope) })
		if index < 0 {
			return "", errNotFound
		}
		source := data.Labels[index]
		if labelResourceType(source) != "issue" {
			return "", errInvalid
		}
		// The copies are ungrouped; see moveLabelsToTeams.
		move, err := moveLabelsToTeams(data, []domain.IssueLabel{source}, nil)
		if err != nil {
			return "", err
		}
		moved = []domain.IssueLabel{}
		for _, teamID := range move.receiving {
			moved = append(moved, move.copies[teamID][id])
		}
		appendAudit(data, "moved_to_teams", "label", id, map[string]any{"name": source.Name, "teamIds": move.receiving})
		stageSuggestionPrune(postCommit, data.Workspace.URLKey, "label", []string{id})
		return id, nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	writeJSON(w, http.StatusOK, moved)
}

func (s *server) deleteWorkspaceLabel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, postCommit := store.WithPostCommitPlan(s.labelDeletionContext(r, ""), "label.deleted")
	if r.Pattern == "DELETE /api/labels/{id}" {
		ctx = store.WithRetryableEpochRead(ctx)
	}
	err := s.store.MutateLabelDeletion(ctx, workspaceKey(r), "label.deleted", id, false, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		before := len(data.Labels)
		data.Labels = slices.DeleteFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id && labelScopeIsWorkspace(label.Scope) })
		if before == len(data.Labels) {
			return errNotFound
		}
		removeLabelReferences(data, map[string]struct{}{id: {}})
		removeResourcePreferences(data, "label", id)
		stageSuggestionPrune(postCommit, data.Workspace.URLKey, "label", []string{id})
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type labelGroupInput struct {
	Name         *string `json:"name,omitempty"`
	Color        *string `json:"color,omitempty"`
	Description  *string `json:"description,omitempty"`
	ResourceType *string `json:"resourceType,omitempty"`
	ArchivedAt   *string `json:"archivedAt,omitempty"`
	// Scope is a team ID for team-owned groups; empty means workspace.
	Scope *string `json:"scope,omitempty"`
	// MultiSelect is the group type: true lets an item carry several of the
	// group's labels.
	MultiSelect *bool `json:"multiSelect,omitempty"`
}

func (s *server) createLabelGroup(w http.ResponseWriter, r *http.Request) {
	var input labelGroupInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.LabelGroup
	scope := store.MetadataAppendScope{AppendKinds: []string{"labelGroups"}}
	if input.Scope != nil && *input.Scope != "" && *input.Scope != "Workspace" && validLabelRecordKey(*input.Scope) {
		scope.Read = []store.RecordKey{{Kind: "teams", ID: *input.Scope}}
	}
	err := s.store.MutateWorkspaceAppendingWithAggregate(r.Context(), workspaceKey(r), "label_group.created", input, scope, func(data *domain.Bootstrap) (string, error) {
		resource := "issue"
		if input.ResourceType != nil {
			resource = strings.TrimSpace(*input.ResourceType)
		}
		if !validLabelResourceType(resource) {
			return "", errInvalid
		}
		created = domain.LabelGroup{ID: idgen.New("label_group_"), Name: strings.TrimSpace(*input.Name), Color: "#8b8d98", Scope: "Workspace", ResourceType: resource, CreatedAt: time.Now().UTC()}
		if input.Scope != nil && *input.Scope != "" && *input.Scope != "Workspace" {
			if !teamExists(data, *input.Scope) {
				return "", errNotFound
			}
			created.Scope = *input.Scope
		}
		if input.Color != nil {
			created.Color = *input.Color
		}
		if input.Description != nil {
			created.Description = strings.TrimSpace(*input.Description)
		}
		if input.MultiSelect != nil {
			created.MultiSelect = *input.MultiSelect
		}
		data.LabelGroups = append(data.LabelGroups, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateLabelGroup(w http.ResponseWriter, r *http.Request) {
	var input labelGroupInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.LabelGroup
	scope := labelRecordScope(id)
	scope.Write = nil
	if validLabelRecordKey(id) {
		scope.Write = []store.RecordKey{{Kind: "labelGroups", ID: id}}
	}
	if input.ArchivedAt != nil {
		// Archiving a group archives each of its labels.
		scope.Fields = []string{"labels"}
	}
	err := s.store.MutateWorkspaceResolved(r.Context(), workspaceKey(r), "label_group.updated", id, input, store.MetadataResolvedScope{
		MetadataRecordScope: scope,
		ResolveRead:         teamMetadataProjectDisplayReads,
	}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.LabelGroups, func(group domain.LabelGroup) bool { return group.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.LabelGroups[index]
		if input.Name != nil && strings.TrimSpace(*input.Name) != "" {
			data.LabelGroups[index].Name = strings.TrimSpace(*input.Name)
		}
		if input.Color != nil {
			data.LabelGroups[index].Color = *input.Color
		}
		if input.Description != nil {
			data.LabelGroups[index].Description = strings.TrimSpace(*input.Description)
		}
		if input.MultiSelect != nil {
			data.LabelGroups[index].MultiSelect = *input.MultiSelect
		}
		if input.ArchivedAt != nil {
			value := strings.TrimSpace(*input.ArchivedAt)
			if value == "" {
				data.LabelGroups[index].ArchivedAt = nil
			} else {
				parsed, parseErr := time.Parse(time.RFC3339, value)
				if parseErr != nil {
					return errInvalid
				}
				data.LabelGroups[index].ArchivedAt = &parsed
			}
		}
		if unchangedEdit(before, data.LabelGroups[index]) {
			updated = before
			return store.ErrNoMutation
		}
		if input.ArchivedAt != nil {
			for labelIndex := range data.Labels {
				if data.Labels[labelIndex].GroupID != id {
					continue
				}
				data.Labels[labelIndex].ArchivedAt = data.LabelGroups[index].ArchivedAt
				cascadeLabel(data, data.Labels[labelIndex])
			}
		}
		updated = data.LabelGroups[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteLabelGroup(w http.ResponseWriter, r *http.Request) {
	s.deleteScopedLabelGroup(w, r, r.PathValue("id"), "", labelScopeIsWorkspace)
}

// deleteTeamLabelGroup deletes a team-owned label group from that team's
// label settings; the workspace route only deletes workspace groups.
func (s *server) deleteTeamLabelGroup(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	s.deleteScopedLabelGroup(w, r, r.PathValue("groupId"), teamID, func(scope string) bool { return scope == teamID })
}

func (s *server) deleteScopedLabelGroup(w http.ResponseWriter, r *http.Request, id, teamID string, inScope func(string) bool) {
	err := s.store.MutateLabelDeletion(s.labelDeletionContext(r, teamID), workspaceKey(r), "label_group.deleted", id, true, func(data *domain.Bootstrap) error {
		before := len(data.LabelGroups)
		data.LabelGroups = slices.DeleteFunc(data.LabelGroups, func(group domain.LabelGroup) bool { return group.ID == id && inScope(group.Scope) })
		if before == len(data.LabelGroups) {
			return errNotFound
		}
		childIDs := map[string]struct{}{}
		for _, label := range data.Labels {
			if label.GroupID == id {
				childIDs[label.ID] = struct{}{}
			}
		}
		if len(childIDs) > 0 {
			data.Labels = slices.DeleteFunc(data.Labels, func(label domain.IssueLabel) bool {
				_, remove := childIDs[label.ID]
				return remove
			})
			removeLabelReferences(data, childIDs)
			for childID := range childIDs {
				removeResourcePreferences(data, "label", childID)
			}
		}
		removeResourcePreferences(data, "label", id)
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func removeLabelReferences(data *domain.Bootstrap, ids map[string]struct{}) {
	removeIDs := func(values []string) []string {
		return slices.DeleteFunc(values, func(id string) bool {
			_, remove := ids[id]
			return remove
		})
	}
	for index := range data.Issues {
		data.Issues[index].Labels = slices.DeleteFunc(data.Issues[index].Labels, func(label domain.IssueLabel) bool {
			_, remove := ids[label.ID]
			return remove
		})
		data.Issues[index].SuggestedLabelIDs = removeIDs(data.Issues[index].SuggestedLabelIDs)
	}
	for index := range data.Projects {
		data.Projects[index].LabelIDs = removeIDs(data.Projects[index].LabelIDs)
	}
	for index := range data.Initiatives {
		data.Initiatives[index].LabelIDs = removeIDs(data.Initiatives[index].LabelIDs)
	}
	for index := range data.IssueTemplates {
		data.IssueTemplates[index].LabelIDs = removeIDs(data.IssueTemplates[index].LabelIDs)
		for childIndex := range data.IssueTemplates[index].SubIssues {
			data.IssueTemplates[index].SubIssues[childIndex].LabelIDs = removeIDs(data.IssueTemplates[index].SubIssues[childIndex].LabelIDs)
		}
	}
	for index := range data.ProjectTemplates {
		data.ProjectTemplates[index].LabelIDs = removeIDs(data.ProjectTemplates[index].LabelIDs)
		for issueIndex := range data.ProjectTemplates[index].Issues {
			data.ProjectTemplates[index].Issues[issueIndex].LabelIDs = removeIDs(data.ProjectTemplates[index].Issues[issueIndex].LabelIDs)
		}
	}
	for index := range data.TriageRoutingRules {
		data.TriageRoutingRules[index].LabelIDs = removeIDs(data.TriageRoutingRules[index].LabelIDs)
	}
	for index := range data.SavedViews {
		data.SavedViews[index].Filters = removeLabelReferencesFromJSON(data.SavedViews[index].Filters, ids)
	}
	rewriteWorkflowLabelReferences(data, func(id string) (string, bool) {
		_, ok := ids[id]
		return "", ok
	})
}

func removeLabelReferencesFromJSON(raw json.RawMessage, ids map[string]struct{}) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return raw
	}
	cleaned, remove := cleanLabelReferenceValue(value, ids)
	if remove {
		cleaned = []any{}
	}
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return raw
	}
	return encoded
}

func cleanLabelReferenceValue(value any, ids map[string]struct{}) (any, bool) {
	if text, ok := value.(string); ok {
		return value, deletedLabelReference(text, ids)
	}
	if values, ok := value.([]any); ok {
		cleaned := make([]any, 0, len(values))
		for _, item := range values {
			next, remove := cleanLabelReferenceValue(item, ids)
			if !remove {
				cleaned = append(cleaned, next)
			}
		}
		return cleaned, false
	}
	if object, ok := value.(map[string]any); ok {
		for _, key := range []string{"id", "value"} {
			if text, stringValue := object[key].(string); stringValue && deletedLabelReference(text, ids) {
				return nil, true
			}
		}
		cleaned := make(map[string]any, len(object))
		for key, item := range object {
			next, remove := cleanLabelReferenceValue(item, ids)
			if !remove {
				cleaned[key] = next
			}
		}
		return cleaned, false
	}
	return value, false
}

func deletedLabelReference(value string, ids map[string]struct{}) bool {
	if _, remove := ids[value]; remove {
		return true
	}
	for _, prefix := range []string{"label:", "labels:", "project-label:"} {
		if _, remove := ids[strings.TrimPrefix(value, prefix)]; strings.HasPrefix(value, prefix) && remove {
			return true
		}
	}
	return false
}

type projectStatusInput struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Color       *string `json:"color,omitempty"`
	Type        *string `json:"type,omitempty"`
}

var (
	projectStatusHexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)
	projectStatusLCHColor = regexp.MustCompile(`^lch\(\s*\d+(?:\.\d+)?%?\s+\d+(?:\.\d+)?\s+\d+(?:\.\d+)?\s*\)$`)
)

const maxProjectStatusNameLength = 255

// validateProjectStatusInput checks the editable fields a create or update sends:
// a name may not be blank, and a colour is a hex or LCH colour like the picker writes.
func validateProjectStatusInput(input projectStatusInput) string {
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return "name is required"
		}
		if len([]rune(name)) > maxProjectStatusNameLength {
			return "name is too long"
		}
	}
	if input.Color != nil && !projectStatusHexColor.MatchString(*input.Color) && !projectStatusLCHColor.MatchString(*input.Color) {
		return "color must be a hex or lch() color"
	}
	return ""
}

func (s *server) createProjectStatus(w http.ResponseWriter, r *http.Request) {
	var input projectStatusInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if message := validateProjectStatusInput(input); message != "" {
		writeError(w, http.StatusBadRequest, message)
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:createProjectStatus", "project_status.created", func(repo *store.SQLiteStore, request *http.Request) {
			s.createProjectStatusWithStore(w, request, repo, input)
		})
		return
	}
	var created domain.ProjectStatus
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "project_status.created", input, func(data *domain.Bootstrap) (string, error) {
		statusType := "planned"
		if input.Type != nil {
			statusType = *input.Type
		}
		if !slices.Contains([]string{"backlog", "planned", "started", "completed", "canceled"}, statusType) {
			return "", errInvalid
		}
		created = domain.ProjectStatus{ID: idgen.New("project_status_"), Name: strings.TrimSpace(*input.Name), Color: "#8b8d98", Type: statusType, Position: float64(len(data.ProjectStatuses))}
		if input.Description != nil {
			created.Description = strings.TrimSpace(*input.Description)
		}
		if input.Color != nil {
			created.Color = *input.Color
		}
		data.ProjectStatuses = append(data.ProjectStatuses, created)
		normalizeProjectStatusPositions(data)
		if index := slices.IndexFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == created.ID }); index >= 0 {
			created = data.ProjectStatuses[index]
		}
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateProjectStatus(w http.ResponseWriter, r *http.Request) {
	var input projectStatusInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if message := validateProjectStatusInput(input); message != "" {
		writeError(w, http.StatusBadRequest, message)
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:updateProjectStatus", "project_status.updated", func(repo *store.SQLiteStore, request *http.Request) {
			s.updateProjectStatusWithStore(w, request, repo, input)
		})
		return
	}
	id := r.PathValue("id")
	var updated domain.ProjectStatus
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "project_status.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.ProjectStatuses[index]
		if input.Name != nil {
			data.ProjectStatuses[index].Name = strings.TrimSpace(*input.Name)
		}
		if input.Description != nil {
			data.ProjectStatuses[index].Description = strings.TrimSpace(*input.Description)
		}
		if input.Color != nil {
			data.ProjectStatuses[index].Color = *input.Color
		}
		if input.Type != nil && *input.Type != data.ProjectStatuses[index].Type {
			return fmt.Errorf("%w: project status type cannot be changed", errInvalid)
		}
		if input.Type != nil {
			data.ProjectStatuses[index].Type = *input.Type
		}
		updated = data.ProjectStatuses[index]
		changed := !unchangedEdit(before, updated)
		for projectIndex := range data.Projects {
			if data.Projects[projectIndex].Status.ID == id {
				changed = changed || !unchangedEdit(data.Projects[projectIndex].Status, updated)
				data.Projects[projectIndex].Status = updated
			}
		}
		if !changed {
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteProjectStatus(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:deleteProjectStatus", "project_status.deleted", func(repo *store.SQLiteStore, request *http.Request) {
			s.deleteProjectStatusWithStore(w, request, repo)
		})
		return
	}
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "project_status.deleted", id, nil, func(data *domain.Bootstrap) error {
		statusIndex := slices.IndexFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id })
		if statusIndex < 0 {
			return errNotFound
		}
		statusType, typeCount := data.ProjectStatuses[statusIndex].Type, 0
		for _, status := range data.ProjectStatuses {
			if status.Type == statusType {
				typeCount++
			}
		}
		if typeCount == 1 {
			return fmt.Errorf("%w: can't delete the last status of a type", errInvalid)
		}
		if slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.Status.ID == id }) {
			return fmt.Errorf("%w: the status has projects assigned; archive or move them before deleting the status", errInvalid)
		}
		before := len(data.ProjectStatuses)
		data.ProjectStatuses = slices.DeleteFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id })
		if before == len(data.ProjectStatuses) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) reorderProjectStatuses(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IDs []string `json:"ids"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:reorderProjectStatuses", "project_status.reordered", func(repo *store.SQLiteStore, request *http.Request) {
			s.reorderProjectStatusesWithStore(w, request, repo, input)
		})
		return
	}
	var updated []domain.ProjectStatus
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "project_status.reordered", "workspace", input, func(data *domain.Bootstrap) error {
		if len(input.IDs) != len(data.ProjectStatuses) || !allUniqueStrings(input.IDs) {
			return errInvalid
		}
		ordered := make([]domain.ProjectStatus, 0, len(input.IDs))
		lastRank := -1
		for position, id := range input.IDs {
			index := slices.IndexFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id })
			if index < 0 {
				return errInvalid
			}
			status := data.ProjectStatuses[index]
			rank := projectStatusTypeRank(status.Type)
			if rank < lastRank {
				return errInvalid
			}
			lastRank = rank
			status.Position = float64(position)
			ordered = append(ordered, status)
		}
		data.ProjectStatuses, updated = ordered, ordered
		for projectIndex := range data.Projects {
			if statusIndex := slices.IndexFunc(ordered, func(status domain.ProjectStatus) bool { return status.ID == data.Projects[projectIndex].Status.ID }); statusIndex >= 0 {
				data.Projects[projectIndex].Status = ordered[statusIndex]
			}
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func projectStatusTypeRank(statusType string) int {
	return map[string]int{"backlog": 0, "planned": 1, "started": 2, "completed": 3, "canceled": 4}[statusType]
}

func normalizeProjectStatusPositions(data *domain.Bootstrap) {
	slices.SortStableFunc(data.ProjectStatuses, func(left, right domain.ProjectStatus) int {
		if rank := projectStatusTypeRank(left.Type) - projectStatusTypeRank(right.Type); rank != 0 {
			return rank
		}
		if left.Position < right.Position {
			return -1
		}
		if left.Position > right.Position {
			return 1
		}
		return strings.Compare(left.Name, right.Name)
	})
	for index := range data.ProjectStatuses {
		data.ProjectStatuses[index].Position = float64(index)
	}
}

func (s *server) listWorkspaceIssueTemplates(w http.ResponseWriter, r *http.Request) {
	data, err := s.workspaceDataWithError(r)
	if workspaceProjectionFailed(w, data.Workspace.ID, err) {
		return
	}
	result := []domain.IssueTemplate{}
	for _, template := range data.IssueTemplates {
		// Team templates (created through a team) and workspace templates narrowed to one team belong to that team's list.
		if template.Scope == "workspace" && template.VisibilityTeamID == "" {
			result = append(result, template)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) createWorkspaceIssueTemplate(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueTemplateMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	actor := requestActor(s, r)
	if _, ok := s.issueTemplateEditAccess(w, r, input); !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:createWorkspaceIssueTemplate", "issue_template.created", func(repo *store.SQLiteStore, request *http.Request) {
			s.createWorkspaceIssueTemplateWithStore(w, request, repo, input, actor)
		})
		return
	}
	var created domain.IssueTemplate
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "issue_template.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.IssueTemplate{ID: idgen.New("template_"), Scope: "workspace", TemplateType: "standard", LabelIDs: []string{}, FormFields: []domain.TemplateFormField{}, Creator: actor, CreatedAt: now, UpdatedAt: now}
		if err := applyIssueTemplate(data, &created, input); err != nil {
			return "", err
		}
		data.IssueTemplates = append([]domain.IssueTemplate{created}, data.IssueTemplates...)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateWorkspaceIssueTemplate(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueTemplateMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	viewer, ok := s.issueTemplateEditAccess(w, r, input)
	if !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:updateWorkspaceIssueTemplate", "issue_template.updated", func(repo *store.SQLiteStore, request *http.Request) {
			s.updateWorkspaceIssueTemplateWithStore(w, request, repo, input, viewer)
		})
		return
	}
	id := r.PathValue("id")
	var updated domain.IssueTemplate
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue_template.updated", id, input, func(data *domain.Bootstrap) error {
		// Team templates change only through their team's routes.
		index := slices.IndexFunc(data.IssueTemplates, func(template domain.IssueTemplate) bool {
			return template.ID == id && workspaceIssueTemplate(template) && issueTemplateReachable(viewer, template)
		})
		if index < 0 {
			return errNotFound
		}
		before := data.IssueTemplates[index]
		if err := applyIssueTemplate(data, &data.IssueTemplates[index], input); err != nil {
			return err
		}
		if unchangedEdit(before, data.IssueTemplates[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.IssueTemplates[index].UpdatedAt = time.Now().UTC()
		updated = data.IssueTemplates[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteWorkspaceIssueTemplate(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.issueTemplateEditAccess(w, r, domain.IssueTemplateMutationInput{})
	if !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:deleteWorkspaceIssueTemplate", "issue_template.deleted", func(repo *store.SQLiteStore, request *http.Request) {
			s.deleteWorkspaceIssueTemplateWithStore(w, request, repo, viewer)
		})
		return
	}
	id := r.PathValue("id")
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "issue_template.deleted", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "issueTemplates", ID: id}}}, func(data *domain.Bootstrap) error {
		before := len(data.IssueTemplates)
		// Team templates are deleted only through their team's routes.
		data.IssueTemplates = slices.DeleteFunc(data.IssueTemplates, func(template domain.IssueTemplate) bool {
			return template.ID == id && workspaceIssueTemplate(template) && issueTemplateReachable(viewer, template)
		})
		if before == len(data.IssueTemplates) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func randomSecret(prefix string) (string, error) {
	buffer := make([]byte, 24)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buffer), nil
}

func secretHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func personalAPIKey(key domain.APIKey) bool {
	return key.OAuthClientID == "" && key.AuthorizationID == "" && key.GrantType == ""
}

func publicAPIKey(key domain.APIKey) domain.APIKey {
	key.SecretHash = ""
	key.ClientSecretHash = ""
	return key
}

// API key scopes intentionally use the compact names persisted by Flow. The
// API also accepts the names used by clients of the public GraphQL API so an
// exported key can be recreated without translating permission identifiers.
var supportedAPIKeyScopes = []string{"read", "write", "admin", "create_issues", "create_comments"}

func canonicalAPIKeyScope(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "issues:create", "issue:create", "create-issues":
		return "create_issues"
	case "comments:create", "comment:create", "create-comments":
		return "create_comments"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

// normalizeAPIKeyScopes returns nil for full access. A nil slice is distinct
// from a non-nil empty slice in persisted JSON and is the same representation
// used by the public API for an unrestricted key.
func normalizeAPIKeyScopes(values []string) []string {
	if values == nil {
		return nil
	}
	result := []string{}
	for _, value := range values {
		value = canonicalAPIKeyScope(value)
		if value != "" && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	// Preserve a non-nil empty input as an explicit deny-all policy. JSON
	// decoding distinguishes an omitted/null scopes field (nil, full access)
	// from an explicitly supplied empty array ([]), and collapsing the latter
	// back to nil would accidentally widen a key's permissions.
	return result
}

func validateAPIKeyScopes(data *domain.Bootstrap, scopes []string) error {
	for _, scope := range scopes {
		if !slices.Contains(supportedAPIKeyScopes, scope) {
			return fmt.Errorf("%w: unsupported API key scope", errInvalid)
		}
		if scope == "admin" && !workspaceAdminRole(data.ViewerRole) {
			return fmt.Errorf("%w: admin API key scope is limited to admins", errInvalid)
		}
	}
	return nil
}

func validateAPIKeyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	length := len([]rune(name))
	if length == 0 {
		return "", fmt.Errorf("%w: name is required", errInvalid)
	}
	if length < 2 || length > 40 {
		return "", fmt.Errorf("%w: name must be between 2 and 40 characters", errInvalid)
	}
	return name, nil
}

func parseAPIKeyExpiry(value *string) (*time.Time, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*value))
	if err != nil || !parsed.After(time.Now().UTC()) {
		return nil, fmt.Errorf("%w: expiresAt must be a future RFC3339 timestamp", errInvalid)
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

func apiKeyUpdateScopes(raw json.RawMessage) ([]string, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true, nil
	}
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, true, fmt.Errorf("%w: scopes must be an array", errInvalid)
	}
	return normalizeAPIKeyScopes(values), true, nil
}

func apiKeyUpdateTeams(raw json.RawMessage) ([]string, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true, nil
	}
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, true, fmt.Errorf("%w: teamIds must be an array", errInvalid)
	}
	return normalizedStrings(values), true, nil
}

func apiKeyUpdateString(raw json.RawMessage) (value string, present bool, isNull bool, err error) {
	if len(raw) == 0 {
		return "", false, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return "", true, true, nil
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", true, false, fmt.Errorf("%w: value must be a string", errInvalid)
	}
	return strings.TrimSpace(value), true, false, nil
}

func (s *server) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	actor := requestActor(s, r)
	access, release, err := s.settingsReadAccess(r, actor.ID)
	if err != nil {
		respondMutationWithFallback(w, err, http.StatusOK, nil, "Could not read API keys")
		return
	}
	defer release()
	// A bearer request can only see its own credential if it reaches this handler.
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	read, err := s.store.BeginAPIKeySettingsRead(r.Context(), access.workspace, access.workspaceID, actor.ID, key.ID, workspaceAdminRole(access.role))
	if err != nil {
		respondMutationWithFallback(w, err, http.StatusOK, nil, "Could not read API keys")
		return
	}
	defer read.Close()
	result := make([]domain.APIKey, 0, len(read.Data.APIKeys))
	for _, item := range read.Data.APIKeys {
		if personalAPIKey(item) {
			result = append(result, publicAPIKey(item))
		}
	}
	if s.validateIssueRead(w, r, read.Close) {
		writeJSON(w, http.StatusOK, result)
	}
}

type apiKeyCreateInput struct {
	Name            string   `json:"name"`
	Scopes          []string `json:"scopes"`
	TeamIDs         []string `json:"teamIds"`
	TeamRestriction string   `json:"teamRestriction"`
	ExpiresAt       *string  `json:"expiresAt,omitempty"`
}

func (s *server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var input apiKeyCreateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	name, nameErr := validateAPIKeyName(input.Name)
	if nameErr != nil {
		respondMutation(w, nameErr, http.StatusBadRequest, nil)
		return
	}
	input.Name = name
	secret, err := randomSecret("flow_api_")
	if err != nil {
		respondMutation(w, err, http.StatusInternalServerError, nil)
		return
	}
	actor := requestActor(s, r)
	if s.store.BoundedMetadataEnabled() {
		s.createAPIKeyWithStore(w, r, s.store, input, secret, actor)
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:createAPIKey", "api_key.created", func(repo *store.SQLiteStore, request *http.Request) {
		s.createAPIKeyWithStore(w, request, repo, input, secret, actor)
	})
}

// updateAPIKey changes the non-secret metadata of an existing personal key.
// Secrets are deliberately rotated through the dedicated endpoint so an edit
// can never accidentally expose or replace credentials. Every field is
// optional, which lets clients update a label without resetting permissions.
func (s *server) updateAPIKey(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name            *string         `json:"name,omitempty"`
		Scopes          json.RawMessage `json:"scopes,omitempty"`
		TeamIDs         json.RawMessage `json:"teamIds,omitempty"`
		TeamRestriction json.RawMessage `json:"teamRestriction,omitempty"`
		ExpiresAt       json.RawMessage `json:"expiresAt,omitempty"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	name := ""
	if input.Name != nil {
		var err error
		name, err = validateAPIKeyName(*input.Name)
		if err != nil {
			respondMutation(w, err, http.StatusBadRequest, nil)
			return
		}
	}
	scopes, scopesSet, err := apiKeyUpdateScopes(input.Scopes)
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	teamIDs, teamIDsSet, err := apiKeyUpdateTeams(input.TeamIDs)
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	restrictionValue, restrictionSet, restrictionNull, err := apiKeyUpdateString(input.TeamRestriction)
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	if restrictionNull {
		restrictionValue = "all"
	}
	expiresSet := len(input.ExpiresAt) > 0
	var expiresAt *time.Time
	if expiresSet && strings.TrimSpace(string(input.ExpiresAt)) != "null" {
		var value string
		if err := json.Unmarshal(input.ExpiresAt, &value); err != nil {
			respondMutation(w, fmt.Errorf("%w: expiresAt must be a string or null", errInvalid), http.StatusBadRequest, nil)
			return
		}
		expiresAt, err = parseAPIKeyExpiry(&value)
		if err != nil {
			respondMutation(w, err, http.StatusBadRequest, nil)
			return
		}
	}
	actor := requestActor(s, r)
	update := apiKeyUpdate{id: id, name: name, nameSet: input.Name != nil, scopes: scopes, scopesSet: scopesSet, teamIDs: teamIDs, teamIDsSet: teamIDsSet,
		restrictionValue: restrictionValue, restrictionSet: restrictionSet, expiresSet: expiresSet, expiresAt: expiresAt}
	if s.store.BoundedMetadataEnabled() {
		s.updateAPIKeyWithStore(w, r, s.store, update, actor)
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:updateAPIKey", "api_key.updated", func(repo *store.SQLiteStore, request *http.Request) {
		s.updateAPIKeyWithStore(w, request, repo, update, actor)
	})
}

// rotateAPIKeySecret revokes the previous secret and returns a replacement
// exactly once. The key id and scopes remain unchanged, so clients can rotate
// credentials without widening access.
func (s *server) rotateAPIKeySecret(w http.ResponseWriter, r *http.Request) {
	id, actor := r.PathValue("id"), requestActor(s, r)
	secret, err := randomSecret("flow_api_")
	if err != nil {
		respondMutation(w, err, http.StatusInternalServerError, nil)
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.rotateAPIKeySecretWithStore(w, r, s.store, id, secret, actor)
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:rotateAPIKeySecret", "api_key.secret_rotated", func(repo *store.SQLiteStore, request *http.Request) {
		s.rotateAPIKeySecretWithStore(w, request, repo, id, secret, actor)
	})
}

func (s *server) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.revokeAPIKeyWithStore(w, r, s.store)
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:revokeAPIKey", "api_key.revoked", func(repo *store.SQLiteStore, request *http.Request) {
		s.revokeAPIKeyWithStore(w, request, repo)
	})
}

// GET /api/oauth-applications lists the workspace's applications without
// their client secrets.
func (s *server) listOAuthApplications(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.withOAuthApplicationsBounded(w, r, func(result []domain.OAuthApplication) {
			for index := range result {
				result[index].ClientSecret = ""
			}
			writeJSON(w, http.StatusOK, result)
		})
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:listOAuthApplications", "", func(repo *store.SQLiteStore, request *http.Request) {
		s.listOAuthApplicationsWithStore(w, request, repo)
	})
}

// GET /api/oauth-applications/{id} returns one application (without its
// client secret).
func (s *server) getOAuthApplication(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.withOAuthApplicationsBounded(w, r, func(apps []domain.OAuthApplication) {
			index := slices.IndexFunc(apps, func(app domain.OAuthApplication) bool { return app.ID == r.PathValue("id") })
			if index < 0 {
				writeError(w, http.StatusNotFound, "Application not found")
				return
			}
			app := apps[index]
			app.ClientSecret = ""
			writeJSON(w, http.StatusOK, app)
		})
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:getOAuthApplication", "", func(repo *store.SQLiteStore, request *http.Request) {
		s.getOAuthApplicationWithStore(w, request, repo)
	})
}

type oauthInput = publicapi.OAuthApplicationInput

func (s *server) createOAuthApplication(w http.ResponseWriter, r *http.Request) {
	var input oauthInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := validateOAuthInput(&input); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if err := s.checkOAuthAppLogoInput(r, input.LogoURL, ""); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	clientID, _ := randomSecret("flow_client_")
	secret, _ := randomSecret("flow_secret_")
	actor := requestActor(s, r)
	s.withColdMetadataRequest(w, r, "server/settings_features.go:createOAuthApplication", "oauth_application.created", func(repo *store.SQLiteStore, request *http.Request) {
		s.createOAuthApplicationWithStore(w, request, repo, input, clientID, secret, actor)
	})
}

func applyOAuthInput(app *domain.OAuthApplication, input oauthInput) {
	if input.Name != nil && strings.TrimSpace(*input.Name) != "" {
		app.Name = strings.TrimSpace(*input.Name)
	}
	if input.Description != nil {
		app.Description = strings.TrimSpace(*input.Description)
	}
	if input.LogoURL != nil {
		app.LogoURL = strings.TrimSpace(*input.LogoURL)
	}
	if input.RedirectURIs != nil {
		app.RedirectURIs = normalizedStrings(*input.RedirectURIs)
	}
	if input.Scopes != nil {
		app.Scopes = normalizedStrings(*input.Scopes)
	}
	if input.SupportsClientCredentials != nil {
		app.SupportsClientCredentials = *input.SupportsClientCredentials
	}
	if input.PublicEnabled != nil {
		app.PublicEnabled = *input.PublicEnabled
	}
	if input.DeveloperName != nil {
		app.DeveloperName = strings.TrimSpace(*input.DeveloperName)
	}
	if input.DeveloperURL != nil {
		app.DeveloperURL = strings.TrimSpace(*input.DeveloperURL)
	}
	if input.GitHubUsername != nil {
		app.GitHubUsername = strings.TrimSpace(*input.GitHubUsername)
	}
	app.UpdatedAt = time.Now().UTC()
}

func (s *server) updateOAuthApplication(w http.ResponseWriter, r *http.Request) {
	var input oauthInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := validateOAuthInput(&input); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	id := r.PathValue("id")
	if err := s.checkOAuthAppLogoInput(r, input.LogoURL, id); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	s.withColdMetadataRequest(w, r, "server/settings_features.go:updateOAuthApplication", "oauth_application.updated", func(repo *store.SQLiteStore, request *http.Request) {
		s.updateOAuthApplicationWithStore(w, request, repo, input)
	})
}

// DELETE /api/oauth-applications/{id} is COLD (registered in
// scaleColdRoutes).
func (s *server) deleteOAuthApplication(w http.ResponseWriter, r *http.Request) {
	s.withColdMetadataRequest(w, r, "server/settings_features.go:deleteOAuthApplication", "oauth_application.deleted", func(repo *store.SQLiteStore, request *http.Request) {
		s.deleteOAuthApplicationWithStore(w, request, repo)
	})
}

func (s *server) exchangeOAuthToken(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var input struct {
			GrantType    string `json:"grant_type"`
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
			Scope        string `json:"scope"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		s.issueClientCredentials(w, r, url.Values{"grant_type": {input.GrantType}, "client_id": {input.ClientID}, "client_secret": {input.ClientSecret}, "scope": {input.Scope}})
		return
	}
	s.exchangeMCPToken(w, r)
}

func (s *server) listIntegrations(w http.ResponseWriter, r *http.Request) {
	connections := []domain.IntegrationConnection{}
	var items []domain.IntegrationConnection
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
		var err error
		items, err = read.IntegrationList(r.Context(), workspaceKey(r))
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
	} else {
		data, ok := s.settingsFields(w, r, "integrationConnections")
		if !ok {
			return
		}
		items = data.IntegrationConnections
	}
	for _, connection := range items {
		if supportedIntegration(connection.Provider) {
			connections = append(connections, redactIntegrationConnection(connection))
		}
	}
	s.writeIssueRead(w, r, connections)
}

func (s *server) connectIntegration(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(r.PathValue("provider"))
	if !supportedIntegration(provider) {
		writeError(w, http.StatusBadRequest, "unsupported integration")
		return
	}
	var input struct {
		Name            string            `json:"name"`
		Config          map[string]string `json:"config"`
		Scopes          []string          `json:"scopes"`
		Channels        []string          `json:"channels"`
		LinkbackEnabled bool              `json:"linkbackEnabled"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Config == nil {
		input.Config = map[string]string{}
	}
	// OAuth client secrets and provider access tokens must come from the
	// deployment environment. Persisting them in workspace state would expose
	// credentials through backups and state exports.
	if strings.TrimSpace(input.Config["clientSecret"]) != "" || strings.TrimSpace(input.Config["oauthAccessToken"]) != "" || strings.TrimSpace(input.Config["oauthRefreshToken"]) != "" {
		writeError(w, http.StatusUnprocessableEntity, "clientSecret must be provided through FLOW_INTEGRATION_<PROVIDER>_CLIENT_SECRET or clientSecretEnv")
		return
	}
	if provider == "gitlab" && input.Config["mode"] != "oauth" {
		// GitLab connects with an access token that is validated against the
		// GitLab API and kept only in encrypted connector storage. The
		// deployment-configured OAuth path ({"mode":"oauth"} followed by
		// /oauth/start) still creates a pending connection below.
		s.connectGitLabToken(w, r, input.Name, input.Config)
		return
	}
	secret := strings.TrimSpace(input.Config["apiToken"])
	if provider == "github" && strings.TrimSpace(input.Config["organization"]) == "" {
		writeError(w, http.StatusBadRequest, "organization is required")
		return
	}
	if provider == "jira" {
		if err := validateJiraConnectConfig(input.Config); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if len(input.Scopes) == 0 {
			input.Scopes = []string{"read:jira-work", "write:jira-work", "read:jira-user", "offline_access"}
		}
	}
	delete(input.Config, "apiToken")
	if secret != "" {
		input.Config["tokenHint"] = secret[max(0, len(secret)-4):]
	}
	actor := requestActor(s, r)
	var updated domain.IntegrationConnection
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.connected", provider, input, func(data *domain.Bootstrap) error {
		scope := strings.TrimSpace(input.Config["organization"])
		if scope == "" {
			scope = strings.TrimSpace(input.Config["host"])
		}
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool {
			return item.Provider == provider && (scope == "" || item.Config["organization"] == scope || item.Config["host"] == scope)
		})
		now := time.Now().UTC()
		updated = domain.IntegrationConnection{ID: fmt.Sprintf("integration_%s_%s", provider, idgen.Stamp()), Provider: provider, Name: strings.TrimSpace(input.Name), Status: "configured", Config: input.Config, ConnectedBy: actor.ID, CreatedAt: now, UpdatedAt: now, Scopes: uniqueLower(input.Scopes), Channels: uniqueTrimmed(input.Channels), LinkbackEnabled: input.LinkbackEnabled}
		if secret != "" {
			updated.SecretHash = secretHash(secret)
		}
		if updated.Name == "" {
			updated.Name = strings.ToUpper(provider[:1]) + provider[1:]
		}
		if index >= 0 {
			updated.CreatedAt = data.IntegrationConnections[index].CreatedAt
			updated.ID = data.IntegrationConnections[index].ID
			if updated.SecretHash == "" {
				updated.SecretHash = data.IntegrationConnections[index].SecretHash
			}
			data.IntegrationConnections[index] = updated
		} else {
			data.IntegrationConnections = append(data.IntegrationConnections, updated)
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, redactIntegrationConnection(updated))
}

// startIntegrationOAuth creates a short-lived, single-use state value and
// returns the provider authorization URL. Credentials never enter Config or
// the browser response; the callback performs the server-side token exchange.
func (s *server) startIntegrationOAuth(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(r.PathValue("provider"))
	if !supportedIntegration(provider) {
		writeError(w, http.StatusBadRequest, "unsupported integration")
		return
	}
	// The tokens the callback obtains are only kept in encrypted storage.
	if !store.ConnectorSecretsConfigured() {
		writeError(w, http.StatusServiceUnavailable, integrationOAuthKeyMissing)
		return
	}
	var result map[string]string
	var providerConfig integrationOAuthConfig
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.oauth_started", provider, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.Provider == provider })
		if index < 0 {
			return errNotFound
		}
		connection := &data.IntegrationConnections[index]
		providerConfig = integrationOAuthConfigFor(provider, connection.Config)
		authorizationURL := providerConfig.AuthorizationURL
		clientID := providerConfig.ClientID
		redirectURI := providerConfig.RedirectURI
		if authorizationURL == "" || clientID == "" || redirectURI == "" {
			missing := "authorizationURL"
			if clientID == "" {
				missing = "clientID"
			} else if redirectURI == "" {
				missing = "redirectURI"
			}
			connection.LastError = integrationOAuthUnavailable(missing).Error()
			connection.Status = "error"
			connection.UpdatedAt = time.Now().UTC()
			return errInvalid
		}
		if integrationEndpoint(authorizationURL) != nil {
			connection.LastError = "OAuth authorization endpoint is invalid"
			connection.Status = "error"
			connection.UpdatedAt = time.Now().UTC()
			return errInvalid
		}
		state, err := randomSecret("flow_oauth_state_")
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		connection.OAuthState, connection.OAuthStartedAt, connection.LastError = state, &now, ""
		connection.Status, connection.UpdatedAt = "oauth_pending", now
		u, err := url.Parse(authorizationURL)
		if err != nil {
			return errInvalid
		}
		query := u.Query()
		query.Set("client_id", clientID)
		query.Set("redirect_uri", redirectURI)
		query.Set("response_type", "code")
		query.Set("state", state)
		scopes := connection.Scopes
		if len(scopes) == 0 && provider == "figma" {
			scopes = []string{"file_content:read", "file_metadata:read"}
			connection.Scopes = scopes
		}
		if len(scopes) > 0 {
			query.Set("scope", strings.Join(scopes, " "))
		}
		if provider == "jira" && strings.TrimSpace(connection.Config["mode"]) != "custom_personal" {
			query.Set("audience", "api.atlassian.com")
			query.Set("prompt", "consent")
		}
		u.RawQuery = query.Encode()
		result = map[string]string{"provider": provider, "connectionId": connection.ID, "state": state, "authorizationURL": u.String()}
		return nil
	})
	if err != nil {
		if err == errInvalid {
			writeError(w, http.StatusServiceUnavailable, "OAuth integration is unavailable; configure provider endpoints and credentials")
			return
		}
		respondMutation(w, err, http.StatusNotFound, nil)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// finishIntegrationOAuth marks the connection connected only after a successful
// token exchange. Errors retain a failed state; callbacks cannot be replayed.
func (s *server) finishIntegrationOAuth(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(r.PathValue("provider"))
	state, code := strings.TrimSpace(r.URL.Query().Get("state")), strings.TrimSpace(r.URL.Query().Get("code"))
	if state == "" {
		writeError(w, http.StatusBadRequest, "OAuth state is required")
		return
	}
	// Snapshot the credentials before the provider call. Network I/O must never
	// execute while MutateWorkspace holds the workspace write lock.
	// Provider callbacks have no authenticated Flow request context. Resolve
	// their workspace from the single-use state, never the last active workspace.
	var data domain.Bootstrap
	var readErr error
	index := -1
	for _, key := range s.store.WorkspaceKeys() {
		candidate, ok, err := s.store.WorkspaceMetadataFieldsContext(r.Context(), key, "integrationConnections")
		if lookupReadFailed(&readErr, err) || !ok {
			continue
		}
		found := slices.IndexFunc(candidate.IntegrationConnections, func(item domain.IntegrationConnection) bool {
			return item.Provider == provider && item.OAuthState == state
		})
		if found >= 0 {
			data, index = candidate, found
			r = r.WithContext(context.WithValue(r.Context(), workspaceKeyContextKey{}, key))
			break
		}
	}
	if index < 0 && writeStoreReadUnavailable(w, readErr) {
		return
	}
	if index < 0 || data.IntegrationConnections[index].Status != "oauth_pending" {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	snapshot := data.IntegrationConnections[index]
	if !s.authDisabled {
		role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, snapshot.ConnectedBy)
		if writeAuthCheckFailure(w, err) {
			return
		}
		if err != nil || status != "active" || !workspaceAdminRole(role) {
			writeError(w, http.StatusForbidden, "Integration administrator no longer has workspace access")
			return
		}
	}
	oauthConfig := integrationOAuthConfigFor(provider, snapshot.Config)
	if snapshot.OAuthStartedAt == nil || time.Since(*snapshot.OAuthStartedAt) > 10*time.Minute {
		_ = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.oauth_expired", snapshot.ID, nil, func(next *domain.Bootstrap) error {
			for i := range next.IntegrationConnections {
				if next.IntegrationConnections[i].ID == snapshot.ID && next.IntegrationConnections[i].OAuthState == state {
					next.IntegrationConnections[i].OAuthState = ""
					next.IntegrationConnections[i].Status = "error"
					next.IntegrationConnections[i].LastError = "OAuth state expired"
					next.IntegrationConnections[i].UpdatedAt = time.Now().UTC()
				}
			}
			return nil
		})
		writeError(w, http.StatusBadRequest, "OAuth state expired")
		return
	}
	providerError := strings.TrimSpace(r.URL.Query().Get("error"))
	if providerError == "" && oauthConfig.TokenURL == "" {
		_ = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.oauth_unavailable", snapshot.ID, nil, func(next *domain.Bootstrap) error {
			for i := range next.IntegrationConnections {
				if next.IntegrationConnections[i].ID == snapshot.ID && next.IntegrationConnections[i].OAuthState == state {
					next.IntegrationConnections[i].OAuthState = ""
					next.IntegrationConnections[i].Status = "error"
					next.IntegrationConnections[i].LastError = integrationOAuthUnavailable("tokenURL").Error()
					next.IntegrationConnections[i].UpdatedAt = time.Now().UTC()
				}
			}
			return nil
		})
		writeError(w, http.StatusServiceUnavailable, "OAuth integration is unavailable; token endpoint is not configured")
		return
	}
	access, refresh, expiresIn := "", "", int64(0)
	if providerError == "" && code != "" {
		var exchangeErr error
		access, refresh, expiresIn, exchangeErr = exchangeIntegrationToken(r.Context(), oauthConfig.TokenURL, oauthConfig, code, s.authDisabled)
		if exchangeErr != nil {
			providerError = exchangeErr.Error()
		}
	} else if providerError == "" {
		providerError = "OAuth provider did not return a code"
	}
	if providerError == "" {
		// The tokens go to encrypted storage only; the connection records
		// that they exist.
		tokens := store.IntegrationOAuthTokens{AccessToken: access, RefreshToken: refresh}
		if err := s.store.PutIntegrationOAuthTokens(r.Context(), integrationWorkspace(data, workspaceKey(r)), snapshot.ID, tokens); err != nil {
			providerError = "OAuth tokens could not be stored"
			if errors.Is(err, store.ErrSecretKeyMissing) {
				providerError = integrationOAuthKeyMissing
			}
		}
	}
	var result map[string]string
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.oauth_completed", provider, nil, func(next *domain.Bootstrap) error {
		currentIndex := slices.IndexFunc(next.IntegrationConnections, func(item domain.IntegrationConnection) bool {
			return item.ID == snapshot.ID && item.OAuthState == state && item.Status == "oauth_pending"
		})
		if currentIndex < 0 {
			return errInvalid
		}
		connection := &next.IntegrationConnections[currentIndex]
		now := time.Now().UTC()
		if providerError != "" {
			connection.Status, connection.LastError = "error", providerError
		} else {
			connection.OAuthAuthorized = true
			connection.OAuthExpiresAt = nil
			if expiresIn > 0 {
				expiry := now.Add(time.Duration(expiresIn) * time.Second)
				connection.OAuthExpiresAt = &expiry
			}
			connection.Status, connection.OAuthCompletedAt, connection.LastError = "connected", &now, ""
		}
		connection.OAuthState, connection.UpdatedAt = "", now
		result = map[string]string{"provider": provider, "connectionId": connection.ID, "status": connection.Status}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	if providerError != "" {
		status := http.StatusBadGateway
		if strings.TrimSpace(r.URL.Query().Get("error")) != "" {
			status = http.StatusBadRequest
		}
		if wantsHTMLRedirect(r) {
			http.Redirect(w, r, integrationOAuthCompletePath(provider, workspaceKey(r), "error", providerError), http.StatusSeeOther)
			return
		}
		writeError(w, status, providerError)
		return
	}
	if wantsHTMLRedirect(r) {
		http.Redirect(w, r, integrationOAuthCompletePath(provider, workspaceKey(r), "connected", ""), http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// finishIntegrationOAuthJSON completes a browser/popup OAuth code exchange for
// providers whose redirect URI lands on the SPA (e.g. Figma /connect/figma/callback).
func (s *server) finishIntegrationOAuthJSON(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	code, state := strings.TrimSpace(input.Code), strings.TrimSpace(input.State)
	if code == "" || state == "" {
		writeError(w, http.StatusBadRequest, "OAuth code and state are required")
		return
	}
	// Reuse the GET callback path by synthesizing a request query.
	q := r.URL.Query()
	q.Set("code", code)
	q.Set("state", state)
	r.URL.RawQuery = q.Encode()
	r.Header.Set("Accept", "application/json")
	s.finishIntegrationOAuth(w, r)
}

func exchangeIntegrationToken(ctx context.Context, tokenURL string, config integrationOAuthConfig, code string, allowLocal bool) (string, string, int64, error) {
	local := allowLocal && safeLocalDevelopmentURL(tokenURL)
	if !local && !safeOutboundHTTPS(ctx, tokenURL, outboundTrustedPrivate) {
		return "", "", 0, errors.New("unsafe OAuth token endpoint")
	}
	values := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {config.ClientID}, "redirect_uri": {config.RedirectURI}}
	secret := config.ClientSecret
	if secret != "" {
		values.Set("client_secret", secret)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return "", "", 0, fmt.Errorf("OAuth token exchange failed: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := secureOutboundClient(15*time.Second, outboundTrustedPrivate)
	if local {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	response, err := client.Do(request)
	if err != nil {
		return "", "", 0, fmt.Errorf("OAuth token exchange failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", "", 0, fmt.Errorf("OAuth token exchange returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", "", 0, err
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.AccessToken == "" {
		return "", "", 0, errors.New("OAuth token response did not include access_token")
	}
	return payload.AccessToken, payload.RefreshToken, payload.ExpiresIn, nil
}

func (s *server) refreshIntegrationOAuth(w http.ResponseWriter, r *http.Request) {
	provider, id := strings.ToLower(r.PathValue("provider")), r.PathValue("id")
	data, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "integrationConnections", ID: id}}})
	if !ok {
		return
	}
	index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
	if index < 0 {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	snapshot := data.IntegrationConnections[index]
	oauthConfig := integrationOAuthConfigFor(provider, snapshot.Config)
	workspace := integrationWorkspace(data, workspaceKey(r))
	tokens, _ := s.integrationOAuthTokens(r.Context(), workspace, snapshot)
	if tokens.RefreshToken == "" {
		writeError(w, http.StatusBadRequest, "OAuth refresh token is not available")
		return
	}
	if oauthConfig.TokenURL == "" {
		writeError(w, http.StatusServiceUnavailable, "OAuth integration is unavailable; token endpoint is not configured")
		return
	}
	if !integrationEndpointSafe(r.Context(), oauthConfig.TokenURL, s.authDisabled, outboundTrustedPrivate) {
		writeError(w, http.StatusUnprocessableEntity, "unsafe OAuth token endpoint")
		return
	}
	values := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.RefreshToken}, "client_id": {oauthConfig.ClientID}}
	if oauthConfig.ClientSecret != "" {
		values.Set("client_secret", oauthConfig.ClientSecret)
	}
	request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodPost, oauthConfig.TokenURL, strings.NewReader(values.Encode()))
	if requestErr != nil {
		writeError(w, http.StatusBadGateway, requestErr.Error())
		return
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := secureOutboundClient(15*time.Second, outboundTrustedPrivate)
	if s.authDisabled && safeLocalDevelopmentURL(oauthConfig.TokenURL) {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	response, exchangeErr := client.Do(request)
	if exchangeErr != nil {
		writeError(w, http.StatusBadGateway, exchangeErr.Error())
		return
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if readErr != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		message := fmt.Sprintf("OAuth refresh returned HTTP %d", response.StatusCode)
		persistOAuthIntegrationError(s, r, provider, id, message)
		writeError(w, http.StatusBadGateway, message)
		return
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.AccessToken == "" {
		persistOAuthIntegrationError(s, r, provider, id, "OAuth refresh response did not include access_token")
		writeError(w, http.StatusBadGateway, "OAuth refresh response did not include access_token")
		return
	}
	// Compare-and-swap on the refresh token that was exchanged: a concurrent
	// refresh or reconnect wins and this one is reported as not found.
	if err := s.store.RotateIntegrationOAuthTokens(r.Context(), workspace, id, tokens.RefreshToken, store.IntegrationOAuthTokens{AccessToken: payload.AccessToken, RefreshToken: payload.RefreshToken}); err != nil {
		if errors.Is(err, store.ErrIntegrationOAuthTokensChanged) {
			err = errNotFound
		}
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	var result domain.IntegrationConnection
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.oauth_refreshed", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: id}}}, func(data *domain.Bootstrap) error {
		currentIndex := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool {
			return item.ID == id && item.Provider == provider
		})
		if currentIndex < 0 {
			return errNotFound
		}
		connection := &data.IntegrationConnections[currentIndex]
		connection.OAuthAuthorized = true
		if payload.ExpiresIn > 0 {
			expiry := time.Now().UTC().Add(time.Duration(payload.ExpiresIn) * time.Second)
			connection.OAuthExpiresAt = &expiry
		}
		connection.Status, connection.LastError, connection.UpdatedAt = "connected", "", time.Now().UTC()
		result = *connection
		return nil
	})
	if errors.Is(err, errNotFound) {
		// Disconnected while the exchange ran: drop the new tokens too.
		_ = s.store.DeleteIntegrationOAuthTokens(r.Context(), workspace, id)
	}
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	writeJSON(w, http.StatusOK, redactIntegrationConnection(result))
}

func (s *server) revokeIntegrationOAuth(w http.ResponseWriter, r *http.Request) {
	provider, id := strings.ToLower(r.PathValue("provider")), r.PathValue("id")
	data, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "integrationConnections", ID: id}}})
	if !ok {
		return
	}
	index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
	if index < 0 {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	snapshot := data.IntegrationConnections[index]
	oauthConfig := integrationOAuthConfigFor(provider, snapshot.Config)
	workspace := integrationWorkspace(data, workspaceKey(r))
	var tokens store.IntegrationOAuthTokens
	if snapshot.OAuthAuthorized {
		var readErr error
		tokens, _, readErr = s.store.IntegrationOAuthTokens(r.Context(), workspace, id)
		if writeAuthCheckFailure(w, readErr) {
			return
		}
	}
	revocationToken := tokens.AccessToken
	if revocationToken == "" {
		revocationToken = tokens.RefreshToken
	}
	if revocationToken != "" {
		if oauthConfig.RevokeURL == "" {
			writeError(w, http.StatusServiceUnavailable, "OAuth integration is unavailable; revoke endpoint is not configured")
			return
		}
		if !integrationEndpointSafe(r.Context(), oauthConfig.RevokeURL, s.authDisabled, outboundTrustedPrivate) {
			writeError(w, http.StatusUnprocessableEntity, "unsafe OAuth revocation endpoint")
			return
		}
		request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodPost, oauthConfig.RevokeURL, strings.NewReader(url.Values{"token": {revocationToken}, "client_id": {oauthConfig.ClientID}}.Encode()))
		if requestErr != nil {
			writeError(w, http.StatusBadGateway, requestErr.Error())
			return
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		client := secureOutboundClient(15*time.Second, outboundTrustedPrivate)
		if s.authDisabled && safeLocalDevelopmentURL(oauthConfig.RevokeURL) {
			client = &http.Client{Timeout: 15 * time.Second}
		}
		response, callErr := client.Do(request)
		if callErr != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
			if response != nil {
				response.Body.Close()
			}
			writeError(w, http.StatusBadGateway, "OAuth provider rejected token revocation")
			return
		}
		response.Body.Close()
	}
	// Remove the revoked tokens unless a reconnect replaced them meanwhile.
	if removed, err := s.store.RemoveIntegrationOAuthTokens(r.Context(), workspace, id, tokens.AccessToken); err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	} else if !removed {
		respondMutation(w, errNotFound, http.StatusBadRequest, nil)
		return
	}
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.oauth_revoked", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: id}}}, func(data *domain.Bootstrap) error {
		currentIndex := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool {
			return item.ID == id && item.Provider == provider
		})
		if currentIndex < 0 {
			return errNotFound
		}
		connection := &data.IntegrationConnections[currentIndex]
		connection.OAuthAuthorized, connection.OAuthState, connection.OAuthExpiresAt = false, "", nil
		connection.Status, connection.LastError, connection.UpdatedAt = "disconnected", "", time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusBadRequest, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) updateIntegration(w http.ResponseWriter, r *http.Request) {
	provider, id := strings.ToLower(r.PathValue("provider")), r.PathValue("id")
	var input struct {
		Name            *string           `json:"name"`
		Config          map[string]string `json:"config"`
		Status          *string           `json:"status"`
		Scopes          *[]string         `json:"scopes"`
		Channels        *[]string         `json:"channels"`
		LinkbackEnabled *bool             `json:"linkbackEnabled"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if _, ok := input.Config["clientSecret"]; ok && strings.TrimSpace(input.Config["clientSecret"]) != "" {
		writeError(w, http.StatusUnprocessableEntity, "clientSecret must be provided through FLOW_INTEGRATION_<PROVIDER>_CLIENT_SECRET or clientSecretEnv")
		return
	}
	var updated domain.IntegrationConnection
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.updated", id, input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: id}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
		if index < 0 {
			return errNotFound
		}
		updated = data.IntegrationConnections[index]
		// The config map is edited in place, so compare against a snapshot.
		before := jsonSnapshot(updated)
		if updated.Config == nil {
			updated.Config = map[string]string{}
		}
		if input.Name != nil && strings.TrimSpace(*input.Name) != "" {
			updated.Name = strings.TrimSpace(*input.Name)
		}
		for key, value := range input.Config {
			if key != "apiToken" && key != "clientSecret" && key != "oauthAccessToken" && key != "oauthRefreshToken" {
				updated.Config[key] = strings.TrimSpace(value)
			}
		}
		if input.Status != nil && slices.Contains([]string{"configured", "paused"}, *input.Status) {
			updated.Status = *input.Status
		}
		if input.Scopes != nil {
			updated.Scopes = uniqueLower(*input.Scopes)
		}
		if input.Channels != nil {
			updated.Channels = uniqueTrimmed(*input.Channels)
		}
		if input.LinkbackEnabled != nil {
			updated.LinkbackEnabled = *input.LinkbackEnabled
		}
		if unchangedJSON(before, updated) {
			return store.ErrNoMutation
		}
		updated.UpdatedAt = time.Now().UTC()
		data.IntegrationConnections[index] = updated
		return nil
	})
	respondMutation(w, err, http.StatusOK, redactIntegrationConnection(updated))
}

func (s *server) disconnectIntegrationConnection(w http.ResponseWriter, r *http.Request) {
	provider, id := strings.ToLower(r.PathValue("provider")), r.PathValue("id")
	var metadata domain.Bootstrap
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.disconnected", id, nil, func(data *domain.Bootstrap) error {
		metadata.Workspace = data.Workspace
		before := len(data.IntegrationConnections)
		data.IntegrationConnections = slices.DeleteFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
		if before == len(data.IntegrationConnections) {
			return errNotFound
		}
		if provider == "jira" && !slices.ContainsFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.Provider == "jira" }) {
			ensureJiraLinksCleared(data, "jira")
		}
		return nil
	})
	if err == nil {
		err = s.store.DeleteConnectorSecret(r.Context(), connectorSecretID(metadata.Workspace.URLKey, "provider", id))
	}
	if err == nil {
		err = s.store.DeleteIntegrationOAuthTokens(r.Context(), integrationWorkspace(metadata, workspaceKey(r)), id)
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) disconnectIntegration(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(r.PathValue("provider"))
	var metadata domain.Bootstrap
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration.disconnected", provider, nil, func(data *domain.Bootstrap) error {
		metadata = domain.Bootstrap{Workspace: data.Workspace, IntegrationConnections: slices.Clone(data.IntegrationConnections)}
		before := len(data.IntegrationConnections)
		data.IntegrationConnections = slices.DeleteFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.Provider == provider })
		if before == len(data.IntegrationConnections) {
			return errNotFound
		}
		ensureJiraLinksCleared(data, provider)
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	for _, connection := range metadata.IntegrationConnections {
		if connection.Provider == provider {
			if err := s.store.DeleteConnectorSecret(r.Context(), connectorSecretID(metadata.Workspace.URLKey, "provider", connection.ID)); err != nil {
				writeError(w, 500, "Could not remove integration credentials")
				return
			}
			if err := s.store.DeleteIntegrationOAuthTokens(r.Context(), integrationWorkspace(metadata, workspaceKey(r)), connection.ID); err != nil {
				writeError(w, 500, "Could not remove integration credentials")
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type documentTemplateInput struct {
	TeamID       *string        `json:"teamId,omitempty"`
	Name         *string        `json:"name,omitempty"`
	Description  *string        `json:"description,omitempty"`
	Title        *string        `json:"title,omitempty"`
	Icon         *string        `json:"icon,omitempty"`
	Color        *string        `json:"color,omitempty"`
	Content      *string        `json:"content,omitempty"`
	ContentState *string        `json:"contentState,omitempty"`
	ContentData  map[string]any `json:"contentData,omitempty"`
}

func applyDocumentTemplateInput(data *domain.Bootstrap, item *domain.DocumentTemplate, input documentTemplateInput) error {
	if input.TeamID != nil {
		// An empty team ID scopes the template to the whole workspace.
		teamID := strings.TrimSpace(*input.TeamID)
		if teamID != "" && !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
			return errInvalid
		}
		item.TeamID = teamID
	}
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		item.Name = strings.TrimSpace(*input.Name)
	}
	if input.Description != nil {
		item.Description = strings.TrimSpace(*input.Description)
	}
	if input.Title != nil {
		item.Title = strings.TrimSpace(*input.Title)
	}
	if input.Icon != nil {
		item.Icon = *input.Icon
	}
	if input.Color != nil {
		// Empty clears the colour (the icon then uses the default grey).
		color := strings.TrimSpace(*input.Color)
		if color != "" && !validHexColor(color) {
			return errInvalid
		}
		item.Color = color
	}
	if input.Content != nil {
		item.Content = *input.Content
	}
	if input.ContentState != nil {
		item.ContentState = *input.ContentState
	}
	if input.ContentData != nil {
		item.ContentData = input.ContentData
	}
	item.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *server) createDocumentTemplate(w http.ResponseWriter, r *http.Request) {
	var input documentTemplateInput
	if !decodeJSON(w, r, &input) || input.Name == nil {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	actor := requestActor(s, r)
	if _, ok := s.documentTemplateEditAccess(w, r, input); !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:createDocumentTemplate", "document_template.created", func(repo *store.SQLiteStore, request *http.Request) {
			s.createDocumentTemplateWithStore(w, request, repo, input, actor)
		})
		return
	}
	var created domain.DocumentTemplate
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "document_template.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.DocumentTemplate{ID: idgen.New("document_template_"), Creator: actor, ContentData: map[string]any{"type": "doc", "content": []any{}}, CreatedAt: now, UpdatedAt: now}
		if err := applyDocumentTemplateInput(data, &created, input); err != nil {
			return "", err
		}
		data.DocumentTemplates = append([]domain.DocumentTemplate{created}, data.DocumentTemplates...)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateDocumentTemplate(w http.ResponseWriter, r *http.Request) {
	var input documentTemplateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	viewer, ok := s.documentTemplateEditAccess(w, r, input)
	if !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:updateDocumentTemplate", "document_template.updated", func(repo *store.SQLiteStore, request *http.Request) {
			s.updateDocumentTemplateWithStore(w, request, repo, input, viewer)
		})
		return
	}
	id := r.PathValue("id")
	var updated domain.DocumentTemplate
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "documentTemplates", ID: id}}}
	if input.TeamID != nil && strings.TrimSpace(*input.TeamID) != "" {
		scope.Read = []store.RecordKey{{Kind: "teams", ID: strings.TrimSpace(*input.TeamID)}}
	}
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "document_template.updated", id, input, scope, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.DocumentTemplates, func(item domain.DocumentTemplate) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		if err := viewer.documentTemplateWritable(data.DocumentTemplates[index]); err != nil {
			return err
		}
		before := data.DocumentTemplates[index]
		if err := applyDocumentTemplateInput(data, &data.DocumentTemplates[index], input); err != nil {
			return err
		}
		updated = data.DocumentTemplates[index]
		if unchangedEdit(before, updated) {
			updated = before
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteDocumentTemplate(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.documentTemplateEditAccess(w, r, documentTemplateInput{})
	if !ok {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.withColdMetadataRequest(w, r, "server/settings_features.go:deleteDocumentTemplate", "document_template.deleted", func(repo *store.SQLiteStore, request *http.Request) {
			s.deleteDocumentTemplateWithStore(w, request, repo, viewer)
		})
		return
	}
	id := r.PathValue("id")
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "document_template.deleted", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "documentTemplates", ID: id}}}, func(data *domain.Bootstrap) error {
		if index := slices.IndexFunc(data.DocumentTemplates, func(item domain.DocumentTemplate) bool { return item.ID == id }); index >= 0 {
			if err := viewer.documentTemplateWritable(data.DocumentTemplates[index]); err != nil {
				return err
			}
		}
		before := len(data.DocumentTemplates)
		data.DocumentTemplates = slices.DeleteFunc(data.DocumentTemplates, func(item domain.DocumentTemplate) bool { return item.ID == id })
		if before == len(data.DocumentTemplates) {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var knownCodingTools = []string{"claudeCodeDesktop", "codex", "cursor", "devin", "windsurf", "factory", "conductor", "customUrl"}

// validateCodingToolSettings keeps coding-tool launch settings safe to open:
// only known tools, and a custom link that is a plain http(s) URL.
func validateCodingToolSettings(input *domain.UserSettings) error {
	tools := make([]string, 0, len(input.EnabledCodingTools))
	for _, tool := range input.EnabledCodingTools {
		if !slices.Contains(knownCodingTools, tool) {
			return fmt.Errorf("%w: unknown coding tool %q", errInvalid, tool)
		}
		if !slices.Contains(tools, tool) {
			tools = append(tools, tool)
		}
	}
	input.EnabledCodingTools = tools
	input.CustomDeepLinkURLTemplate = strings.TrimSpace(input.CustomDeepLinkURLTemplate)
	if link := input.CustomDeepLinkURLTemplate; link != "" {
		lower := strings.ToLower(link)
		if len(link) > 2000 || (!strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://")) {
			return fmt.Errorf("%w: custom link must be an http(s) URL", errInvalid)
		}
	}
	if len(input.CodingPromptTemplate) > 8000 {
		return fmt.Errorf("%w: prompt template is too long", errInvalid)
	}
	return nil
}

// normalizeSpendLimits validates the AI spend limits: non-negative USD amounts,
// known reset frequencies (weekly by default) and in-range reset schedule values.
func normalizeSpendLimits(limits *domain.SpendLimitSettings) error {
	amounts := []float64{limits.WorkspaceLimit, limits.UserLimit, limits.LoopLimit}
	for _, overrides := range []map[string]float64{limits.UserOverrides, limits.LoopOverrides} {
		for _, amount := range overrides {
			amounts = append(amounts, amount)
		}
	}
	for _, amount := range amounts {
		if amount < 0 || amount > 1e9 || amount != amount {
			return fmt.Errorf("%w: spend limits must be between 0 and 1,000,000,000", errInvalid)
		}
	}
	for _, reset := range []*string{&limits.WorkspaceReset, &limits.UserReset, &limits.LoopReset} {
		if *reset == "" {
			*reset = "weekly"
		}
		if !slices.Contains([]string{"daily", "weekly", "monthly"}, *reset) {
			return fmt.Errorf("%w: spend limit reset must be daily, weekly or monthly", errInvalid)
		}
	}
	outside := func(value *int, low, high int) bool { return value != nil && (*value < low || *value > high) }
	if outside(limits.DailyResetHour, 0, 23) || outside(limits.WeeklyResetDay, 0, 6) || outside(limits.MonthlyResetDay, 1, 28) {
		return fmt.Errorf("%w: spend limit reset schedule is out of range", errInvalid)
	}
	return nil
}

// inputEventPayload turns a request input into a mutable event payload with the
// same JSON fields, so the mutation can add the resulting entity to it.
func inputEventPayload(input any) map[string]any {
	payload := map[string]any{}
	if raw, err := json.Marshal(input); err == nil {
		_ = json.Unmarshal(raw, &payload)
	}
	return payload
}
