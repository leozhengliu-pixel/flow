package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

var teamIdentifierPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,4}$`)

var notificationCategories = []string{
	"assignments", "statusChanges", "comments", "mentions", "reactions", "subscriptions",
	"documents", "updates", "reminders", "loops", "integrations", "customerRequests", "triage", "pulse",
}

func defaultPreferences(userID string) domain.NotificationPreferences {
	categoryMap := func() map[string]bool {
		result := make(map[string]bool, len(notificationCategories))
		for _, category := range notificationCategories {
			result[category] = true
		}
		return result
	}
	preferences := domain.NotificationPreferences{
		UserID:      userID,
		Inbox:       domain.NotificationChannelPreferences{Enabled: true, Categories: categoryMap()},
		Email:       domain.NotificationChannelPreferences{Enabled: true, Categories: categoryMap()},
		Desktop:     domain.NotificationChannelPreferences{Enabled: true, Categories: categoryMap()},
		EmailFormat: "digest", DelayLowPriority: true, ImmediateUrgent: true, SoundEnabled: true, UpdatedAt: time.Now().UTC(),
	}
	// The operator's defaults (defaults.user.notifications in the config file).
	domain.CurrentCreationDefaults().User.ApplyNotifications(&preferences)
	return preferences
}

func (s *server) getNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	var data domain.Bootstrap
	if !s.store.BoundedMetadataEnabled() {
		data = s.workspaceData(r)
	} else {
		var access store.AccessContext
		var err error
		viewerID := ""
		if s.authDisabled {
			var ok bool
			data, ok, err = s.store.WorkspaceMetadataScoped(r.Context(), workspaceKey(r), store.MetadataRecordScope{})
			if err != nil {
				issueRecordsError(w, err)
				return
			}
			if !ok {
				writeError(w, http.StatusNotFound, "workspace not found")
				return
			}
			viewerID = data.Viewer.ID
		} else {
			var key *domain.APIKey
			if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
				key = &credential
			}
			access, err = s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, key)
			if err != nil {
				issueRecordsError(w, err)
				return
			}
			viewerID = access.PrincipalID
		}
		var ok bool
		data, ok, err = s.store.WorkspaceMetadataScoped(r.Context(), workspaceKey(r), store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "notificationPreferences", ID: viewerID}}})
		if err != nil {
			issueRecordsError(w, err)
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "workspace not found")
			return
		}
		if !s.authDisabled {
			if err := s.store.ValidateAccess(r.Context(), access); err != nil {
				issueRecordsError(w, err)
				return
			}
		}
		data.Viewer.ID = viewerID
	}
	preferences, ok := data.NotificationPreferences[data.Viewer.ID]
	if !ok {
		preferences = defaultPreferences(data.Viewer.ID)
	}
	writeJSON(w, http.StatusOK, preferences)
}

func (s *server) updateNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	var input domain.NotificationPreferences
	if !decodeJSON(w, r, &input) {
		return
	}
	viewerID := authUser(r).ID
	if s.authDisabled {
		if !s.store.BoundedMetadataEnabled() {
			viewerID = s.workspaceData(r).Viewer.ID
		} else {
			viewer, ok, err := s.store.WorkspaceMetadataScoped(r.Context(), workspaceKey(r), store.MetadataRecordScope{})
			if err != nil || !ok {
				if err == nil {
					err = store.ErrAuthForbidden
				}
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			viewerID = viewer.Viewer.ID
		}
	}
	var updated domain.NotificationPreferences
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "notification_preferences.updated", viewerID, input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: viewerID}}}, func(data *domain.Bootstrap) error {
		current, ok := data.NotificationPreferences[viewerID]
		if !ok {
			current = defaultPreferences(viewerID)
		}
		// The merge edits nested maps in place, so compare against a snapshot.
		before := jsonSnapshot(current)
		mergeNotificationPreferences(&current, input)
		if !slices.Contains([]string{"immediate", "digest"}, current.EmailFormat) {
			return errInvalid
		}
		current.UserID = viewerID
		if ok && unchangedJSON(before, current) {
			updated = current
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		data.NotificationPreferences[viewerID] = current
		updated = current
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func mergeNotificationPreferences(current *domain.NotificationPreferences, input domain.NotificationPreferences) {
	current.Inbox = mergeChannelPreferences(current.Inbox, input.Inbox)
	current.Email = mergeChannelPreferences(current.Email, input.Email)
	current.Desktop = mergeChannelPreferences(current.Desktop, input.Desktop)
	if input.Chat != nil {
		base := domain.NotificationChannelPreferences{}
		if current.Chat != nil {
			base = *current.Chat
		}
		merged := mergeChannelPreferences(base, *input.Chat)
		current.Chat = &merged
	}
	if input.EmailFormat != "" {
		current.EmailFormat = input.EmailFormat
	}
	current.DelayLowPriority = input.DelayLowPriority
	current.ImmediateUrgent = input.ImmediateUrgent
	current.SoundEnabled = input.SoundEnabled
	if input.DesktopPermission != "" {
		current.DesktopPermission = input.DesktopPermission
	}
}

func mergeChannelPreferences(current, input domain.NotificationChannelPreferences) domain.NotificationChannelPreferences {
	current.Enabled = input.Enabled
	if current.Categories == nil {
		current.Categories = map[string]bool{}
	}
	for key, value := range input.Categories {
		if slices.Contains(notificationCategories, key) {
			current.Categories[key] = value
		}
	}
	return current
}

func (s *server) batchNotifications(w http.ResponseWriter, r *http.Request) {
	var input domain.NotificationBatchInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if !slices.Contains([]string{"delete", "deleteAll", "deleteRead", "deleteReadCompleted", "markRead", "markAllRead", "markUnread", "archive", "archiveAll", "unarchive", "snooze", "snoozeAll", "unsnooze"}, input.Action) {
		writeError(w, http.StatusBadRequest, "invalid notification batch action")
		return
	}
	selectedAction := slices.Contains([]string{"delete", "markRead", "markUnread", "archive", "unarchive", "snooze", "unsnooze"}, input.Action)
	if selectedAction && len(input.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "notification ids are required")
		return
	}
	var snoozedUntil *time.Time
	if input.Action == "snooze" || input.Action == "snoozeAll" {
		if input.SnoozedUntil == nil {
			writeError(w, http.StatusBadRequest, "snoozedUntil is required")
			return
		}
		parsed, err := time.Parse(time.RFC3339, *input.SnoozedUntil)
		if err != nil || !parsed.After(time.Now()) {
			writeError(w, http.StatusBadRequest, "snoozedUntil must be a future RFC3339 timestamp")
			return
		}
		snoozedUntil = &parsed
	}
	data, ok := s.store.WorkspaceSettingsMetadata(workspaceKey(r))
	if !ok {
		writeError(w, 404, "workspace not found")
		return
	}
	if len(input.IDs) > 1000 {
		writeError(w, 400, "select no more than 1000 notifications per batch")
		return
	}
	reader, hidden := store.NotificationQuery{Workspace: data.Workspace.URLKey, UserID: requestActor(s, r).ID, IncludeArchived: true, IncludeDeleted: true, IncludeSnoozed: true}, []string{}
	err := s.readNotifications(r.Context(), reader, func(query store.NotificationQuery) (err error) {
		reader = query
		_, hidden, err = s.store.HiddenNotifications(r.Context(), query, input.IDs...)
		return err
	})
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	updated, err := s.store.BatchReadableNotificationRecords(r.Context(), reader, hidden, input, snoozedUntil)
	respondMutation(w, err, http.StatusOK, map[string]int{"updated": updated})
}

func (s *server) listNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	data := domain.Bootstrap{Viewer: authUser(r)}
	hidden, err := s.hiddenNotificationsWithHistory(r, &data.NotificationDeliveries)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if hidden.ids == nil {
		data, err = s.workspaceDataWithError(r)
		if workspaceProjectionFailed(w, data.Workspace.ID, err) {
			return
		}
	}
	result := []domain.NotificationDelivery{}
	for _, delivery := range data.NotificationDeliveries {
		if delivery.RecipientID == data.Viewer.ID && !hidden.ids[delivery.NotificationID] {
			result = append(result, delivery)
		}
	}
	slices.SortFunc(result, func(a, b domain.NotificationDelivery) int { return b.CreatedAt.Compare(a.CreatedAt) })
	writeJSON(w, http.StatusOK, result)
}

func (s *server) acknowledgeDesktopNotifications(w http.ResponseWriter, r *http.Request) {
	var input store.DesktopAckInput
	restart := writeRestartFrom(r)
	if restart != nil && restart.desktopAck != nil {
		input = *restart.desktopAck
	} else if !decodeJSON(w, r, &input) {
		return
	}
	if !s.authDisabled && workspaceKey(r) == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	admitted := writeAdmissionFrom(r.Context())
	if admitted != nil && !admitted.installed {
		err := s.store.AcknowledgeDesktopDeliveries(r.Context(), workspaceKey(r), admitted.session, input)
		if errors.Is(err, store.ErrResourceAccessChanged) {
			if s.restartWrite(r, err) {
				restart.desktopAck = &input
			} else {
				issueRecordsErrorFor(w, r, err)
			}
			return
		}
		if !store.MayHaveCommitted(err) && errors.Is(err, store.ErrAuthExpired) {
			writeExpiredAdmission(w, r)
			return
		}
		if store.MayHaveCommitted(err) || !errors.Is(err, store.ErrDesktopAckSelection) {
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		if !s.authorizeInstalledWrite(w, r) {
			return
		}
	}
	ctx := r.Context()
	if admitted != nil {
		ctx = store.WithWriteAuthority(ctx, nil)
	}
	viewerID := ""
	if s.store.BoundedMetadataEnabled() {
		data, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{})
		if !ok {
			return
		}
		viewerID = data.Viewer.ID
		ctx = store.ContextWithDesktopNotificationAcknowledgement(ctx)
	} else {
		viewerID = s.workspaceData(r).Viewer.ID
	}
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "notification.desktop_acknowledged", viewerID, input, func(data *domain.Bootstrap) error {
		if admitted != nil && data.Workspace.ID != admitted.workspaceID {
			return store.ErrResourceAccessChanged
		}
		now := time.Now().UTC()
		for index := range data.NotificationDeliveries {
			delivery := &data.NotificationDeliveries[index]
			if delivery.RecipientID == viewerID && delivery.Channel == "desktop" && slices.Contains(input.NotificationIDs, delivery.NotificationID) {
				delivery.Status, delivery.AcknowledgedAt, delivery.DeliveredAt, delivery.UpdatedAt = "delivered", &now, &now, now
			}
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) retryNotificationDelivery(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	access, ok := s.workspaceDataScoped(w, r, store.MetadataRecordScope{})
	if !ok {
		return
	}
	viewerID := access.Viewer.ID
	var updated domain.NotificationDelivery
	ctx := store.WithMutationScope(r.Context(), store.MutationScope{DeliveryIDs: []string{id}})
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "notification.delivery_retried", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.ID == id && item.RecipientID == viewerID })
		if index < 0 {
			return errNotFound
		}
		delivery := &data.NotificationDeliveries[index]
		if delivery.Status != "failed" && delivery.Status != "pending-disabled" && delivery.Status != "pending" {
			return fmt.Errorf("%w: delivery cannot be retried in its current state", errConflict)
		}
		store.RequeueIssueDelivery(delivery, "pending", time.Now().UTC())
		delivery.Error, delivery.NextAttemptAt = "", nil
		updated = *delivery
		return nil
	})
	if err == nil && updated.Channel == "email" {
		s.queueNotificationEmails(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// The delivery scheduler also sweeps persisted pending rows. Keep at most
// one immediate dispatch in flight so a slow mailer cannot start extra workers
// or delay a mutation response.
func (s *server) queueNotificationEmails(workspace string) {
	if s.mailer == nil {
		// The scheduler marks pending deliveries disabled when email is unconfigured.
		return
	}
	s.deliverySchedulerMu.Lock()
	defer s.deliverySchedulerMu.Unlock()
	if !s.notificationEmailPending.CompareAndSwap(false, true) {
		s.notificationEmailQueue = appendUnique(s.notificationEmailQueue, workspace)
		return
	}
	if !s.goBackground(func(ctx context.Context) {
		for {
			s.dispatchNotificationEmails(s.coldWorkerContext(ctx), workspace)
			s.deliverySchedulerMu.Lock()
			if len(s.notificationEmailQueue) == 0 {
				s.notificationEmailQueue = nil
				s.notificationEmailPending.Store(false)
				s.deliverySchedulerMu.Unlock()
				return
			}
			workspace, s.notificationEmailQueue = s.notificationEmailQueue[0], s.notificationEmailQueue[1:]
			s.deliverySchedulerMu.Unlock()
		}
	}) {
		s.notificationEmailPending.Store(false)
	}
}

func (s *server) dispatchNotificationEmails(ctx context.Context, key string) {
	selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"pending"}, MissingNotifications: make(map[string]bool)}
	now := time.Now().UTC()
	snapshot := s.store.NotificationDeliverySnapshot
	if s.mailer == nil {
		// Without a mailer deliveries are only marked pending-disabled; the
		// workspace metadata used to render emails is not needed.
		snapshot = s.store.NotificationDeliveries
	}
	var data domain.Bootstrap
	var snapshotErr error
	if s.store.BoundedMetadataEnabled() {
		selection.ScheduleMail = true
		if s.mailer == nil {
			read, readErr := s.store.BeginDueNotificationDeliveryRead(ctx, key, selection, now)
			if readErr != nil {
				return
			}
			defer read.Close()
			ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
			data.NotificationDeliveries = read.Deliveries
		} else {
			read, readErr := s.store.BeginNotificationDeliveryContextRead(ctx, key, selection, now)
			if readErr != nil {
				return
			}
			defer read.Close()
			ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
			data = read.Data
		}
	} else {
		data, snapshotErr = snapshot(ctx, key, selection, now)
		ctx = store.WithDeliveryWorkspace(ctx, data.Workspace.ID)
	}
	if snapshotErr != nil {
		return
	}
	ctx, endRound := s.store.WithRoundPolicy(ctx, key)
	defer endRound()
	for _, delivery := range data.NotificationDeliveries {
		if delivery.Channel != "email" || delivery.Status != "pending" {
			continue
		}
		claimed := false
		claimErr := s.store.MutateNotificationDelivery(ctx, key, delivery.ID, func(next *domain.NotificationDelivery) error {
			// A refresh can reuse this delivery ID with new content.
			if next.Status != "pending" || !next.UpdatedAt.Equal(delivery.UpdatedAt) {
				return store.ErrNoMutation
			}
			claimNotificationMail(next)
			delivery, claimed = *next, true
			return nil
		})
		if claimErr != nil || !claimed {
			continue
		}
		status, message := "delivered", ""
		var deliveryErr error
		if s.mailer == nil {
			status = "pending-disabled"
		} else {
			notificationIndex := slices.IndexFunc(data.Notifications, func(item domain.Notification) bool { return item.ID == delivery.NotificationID })
			if notificationIndex < 0 && selection.MissingNotifications[delivery.ID] {
				s.dropNotificationDelivery(ctx, key, delivery)
				continue
			}
			recipient := userByID(&data, delivery.RecipientID)
			var notification []domain.Notification
			if notificationIndex >= 0 && recipient != nil {
				notification = []domain.Notification{data.Notifications[notificationIndex]}
				// The recipient may have lost the source since it was queued.
				var deliverable map[string]bool
				deliverable, deliveryErr = s.deliverableNotifications(ctx, key, delivery.RecipientID, notification, data.Issues...)
				if deliveryErr == nil && !deliverable[delivery.NotificationID] {
					s.dropNotificationDelivery(ctx, key, delivery)
					continue
				}
			}
			if deliveryErr != nil {
				status, message = "failed", deliveryErr.Error()
			} else if notificationIndex < 0 || recipient == nil {
				status, message = "failed", "notification source is unavailable"
			} else if item, err := s.notificationEmailItem(&data, key, notification[0]); err != nil {
				status, message = "failed", err.Error()
			} else if live, err := s.store.CurrentNotificationMailClaims(ctx, key, []domain.NotificationDelivery{delivery}); err != nil {
				status, message, deliveryErr = "failed", err.Error(), err
			} else if len(live) == 0 {
				s.dropNotificationDelivery(ctx, key, delivery)
				continue
			} else if err := s.sendNotificationEmail(ctx, delivery.UpdatedAt, recipient.Email, key, item.Title, []notificationEmailItem{item}, data.WorkspaceSettings.HIPAACompliance); err != nil {
				status, message, deliveryErr = "failed", err.Error(), err
			}
		}
		s.finishNotificationEmail(ctx, key, delivery, status, message, deliveryErr)
	}
}

// Permanent rejections, uncertain handoffs and exhausted access checks need manual retry.
func (s *server) finishNotificationEmail(ctx context.Context, key string, claim domain.NotificationDelivery, status, message string, deliveryErr error) {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.store.MutateNotificationDelivery(persistCtx, key, claim.ID, func(item *domain.NotificationDelivery) error {
		if item.Status != "delivering" || !item.UpdatedAt.Equal(claim.UpdatedAt) {
			return store.ErrNoMutation
		}
		now := time.Now().UTC()
		item.Attempts++
		item.Status, item.Error, item.UpdatedAt, item.NextAttemptAt = status, message, now, nil
		if status == "delivered" {
			item.DeliveredAt = &now
		} else if status == "failed" {
			if !mailNeedsManualRetry(deliveryErr) && !notificationAccessExhausted(deliveryErr, item.Attempts) {
				retry := now.Add(time.Duration(1<<min(item.Attempts, 6)) * time.Minute)
				item.NextAttemptAt = &retry
			}
		}
		return nil
	})
}

func (s *server) listWorkflowStates(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	if !s.store.BoundedMetadataEnabled() {
		data := s.workspaceData(r)
		if !s.authDisabled && !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
			writeJSON(w, http.StatusOK, []domain.WorkflowState{})
			return
		}
		catalog, release, ok := s.workflowDirectoryCatalog(w, r, data)
		if ok {
			defer release()
			writeJSON(w, http.StatusOK, statesForTeam(&catalog, teamID))
		}
		return
	}
	if !acquireProjectionWaiting(r) {
		return
	}
	ctx := r.Context()
	installed, found, err := s.store.BeginInstalledMetadataRead(ctx, workspaceKey(r))
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, []domain.WorkflowState{})
		return
	}
	defer installed.Close()
	if s.authDisabled {
		trusted, err := installed.TrustedWorkspace(ctx, "teamSettings", "states")
		if err != nil {
			publicDirectoryError(w, r, err)
			return
		}
		defer trusted.Close()
		writeJSON(w, http.StatusOK, statesForTeam(&trusted.Data, teamID))
		return
	}
	projected, err := installed.ProjectedDirectory(ctx, authUser(r).ID, "states")
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	defer projected.Close()
	filterBootstrapForAPIKey(&projected.Data, r)
	sequence, headers, err := projected.EffectiveWorkflowHeaders(ctx, func(team domain.Team) bool { return team.ID == teamID })
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	states := []domain.WorkflowState{}
	if len(sequence) > 0 {
		for _, header := range headers[sequence[0]] {
			state, err := projected.WorkflowState(ctx, header)
			if err != nil {
				publicDirectoryError(w, r, err)
				return
			}
			states = append(states, state)
		}
		sortWorkflowStates(states)
	}
	if !s.validateDirectoryRead(w, r, projected) {
		return
	}
	writeJSON(w, http.StatusOK, states)
}

func respondWorkflowMutation(w http.ResponseWriter, err error, success int, value any) {
	respondBudgetedMutation(w, err, success, value, "An administrator can temporarily raise server.database.maxTransactionBytes for this change.")
}

const deletionAdvice = "If there are linked issues, move some first, including archived issues. An administrator can temporarily raise server.database.maxTransactionBytes."

func respondBudgetedMutation(w http.ResponseWriter, err error, success int, value any, advice string) {
	if errors.Is(err, store.ErrTransactionWriteBudget) && !store.MayHaveCommitted(err) && !writeMayHaveCommitted(w) {
		writeAPIError(w, http.StatusRequestEntityTooLarge, apiErrorInvalidInput, "This change exceeds the configured transaction limit. Nothing was changed. "+advice)
		return
	}
	respondMutation(w, err, success, value)
}

func (s *server) createWorkflowState(w http.ResponseWriter, r *http.Request) {
	var input domain.WorkflowStateMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" || input.Type == nil {
		writeError(w, http.StatusBadRequest, "name and type are required")
		return
	}
	teamID := r.PathValue("id")
	var created domain.WorkflowState
	err := s.store.MutateWorkspaceWithAggregate(workflowIssueScope(r.Context(), teamID), workspaceKey(r), "workflow_state.created", input, func(data *domain.Bootstrap) (string, error) {
		if !teamExists(data, teamID) || !validWorkflowType(*input.Type) {
			return "", errInvalid
		}
		if teamSettings(data, teamID).InheritWorkflowStatuses {
			return "", fmt.Errorf("%w: issue statuses are inherited from the parent team", errInvalid)
		}
		materializeTeamStates(data, teamID)
		states := statesForTeam(data, teamID)
		position := float64(len(states))
		created = domain.WorkflowState{ID: idgen.New("state_"), TeamID: teamID, Name: strings.TrimSpace(*input.Name), Type: *input.Type, Color: "#6B6F76", Position: position}
		if input.Description != nil {
			created.Description = strings.TrimSpace(*input.Description)
		}
		if input.Color != nil {
			created.Color = *input.Color
		}
		if input.Position != nil {
			created.Position = *input.Position
		}
		if input.Default != nil {
			created.Default = *input.Default
		}
		if created.Default {
			clearDefaultState(data, teamID)
		}
		data.States = append(data.States, created)
		normalizeWorkflowStatePositions(data, teamID)
		if normalized := stateForTeam(data, teamID, created.ID); normalized != nil {
			created = *normalized
		}
		if created.Default {
			settings := teamSettings(data, teamID)
			settings.DefaultStateID = created.ID
			data.TeamSettings[teamID] = settings
		}
		remapInheritedWorkflowIssues(data, teamID)
		return created.ID, nil
	})
	if err != nil && created.ID == "" {
		markCreateReceiptRefused(w)
	}
	respondWorkflowMutation(w, err, http.StatusCreated, created)
}

// A settings page can still hold the shared IDs when a team first copies its workflow.
func workflowStateForEdit(data *domain.Bootstrap, teamID, id string) *domain.WorkflowState {
	if state := stateForTeam(data, teamID, id); state != nil {
		return state
	}
	return stateForTeam(data, teamID, teamID+"_"+id)
}

func (s *server) updateWorkflowState(w http.ResponseWriter, r *http.Request) {
	var input domain.WorkflowStateMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID, stateID := r.PathValue("id"), r.PathValue("stateId")
	var updated domain.WorkflowState
	ctx := r.Context()
	if workflowStateEditMetadataOnly(s.store, workspaceKey(r), teamID, input) {
		// Issues resolve their status display data on read; with no type
		// change, no materialization and no inheriting sub-team, the write
		// touches no issue record.
		ctx = store.WithMutationScope(ctx, store.MutationScope{})
	} else {
		ctx = workflowIssueScope(ctx, teamID, stateID, teamID+"_"+stateID)
	}
	// The event carries the updated state (payload.state) so clients patch their
	// embedded copies without refetching; it is filled in by the mutation.
	payload := inputEventPayload(input)
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "workflow_state.updated", stateID, payload, func(data *domain.Bootstrap) error {
		if teamSettings(data, teamID).InheritWorkflowStatuses {
			return fmt.Errorf("%w: issue statuses are inherited from the parent team", errInvalid)
		}
		statesBefore, settingsBefore := slices.Clone(data.States), data.TeamSettings[teamID]
		materializeTeamStates(data, teamID)
		state := workflowStateForEdit(data, teamID, stateID)
		if state == nil {
			return errNotFound
		}
		if state.Reserved && (input.Name != nil || input.Type != nil || input.Default != nil) {
			return fmt.Errorf("%w: reserved status cannot be changed", errInvalid)
		}
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" {
				return errInvalid
			}
			state.Name = name
		}
		if input.Description != nil {
			state.Description = strings.TrimSpace(*input.Description)
		}
		if input.Color != nil {
			state.Color = *input.Color
		}
		if input.Type != nil && *input.Type != state.Type {
			if !validWorkflowType(*input.Type) {
				return errInvalid
			}
			if countStatesOfType(data, teamID, state.Type) <= 1 {
				return fmt.Errorf("%w: each workflow type needs at least one status", errInvalid)
			}
			state.Type = *input.Type
		}
		if input.Position != nil {
			state.Position = *input.Position
		}
		if input.Default != nil && *input.Default {
			clearDefaultState(data, teamID)
			state.Default = true
			settings := teamSettings(data, teamID)
			settings.DefaultStateID = state.ID
			data.TeamSettings[teamID] = settings
		}
		updated = *state
		if unchangedEdit(statesBefore, data.States) && unchangedEdit(settingsBefore, data.TeamSettings[teamID]) {
			return store.ErrNoMutation
		}
		for index := range data.Issues {
			if data.Issues[index].Team.ID == teamID && data.Issues[index].State.ID == updated.ID {
				data.Issues[index].State = updated
			}
		}
		remapInheritedWorkflowIssues(data, teamID)
		payload["teamId"], payload["state"] = teamID, updated
		return nil
	})
	respondWorkflowMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteWorkflowState(w http.ResponseWriter, r *http.Request) {
	teamID, stateID := r.PathValue("id"), r.PathValue("stateId")
	var input domain.WorkflowStateMutationInput
	if r.Body != nil && r.ContentLength != 0 && !decodeJSON(w, r, &input) {
		return
	}
	validate := func(data *domain.Bootstrap, inUse bool) (domain.WorkflowState, *domain.WorkflowState, error) {
		if teamSettings(data, teamID).InheritWorkflowStatuses {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: issue statuses are inherited from the parent team", errInvalid)
		}
		state := workflowStateForEdit(data, teamID, stateID)
		if state == nil {
			return domain.WorkflowState{}, nil, errNotFound
		}
		if state.Reserved {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: reserved status cannot be deleted", errInvalid)
		}
		if state.Default {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: default status cannot be deleted", errInvalid)
		}
		if countStatesOfType(data, teamID, state.Type) <= 1 {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: each workflow type needs at least one status", errInvalid)
		}
		if state.TeamID != teamID {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: configure a team-specific workflow before deleting this status", errInvalid)
		}
		var replacement *domain.WorkflowState
		if input.ReplacementStateID != "" {
			replacement = workflowStateForEdit(data, teamID, input.ReplacementStateID)
			if replacement == nil || replacement.TeamID != teamID || replacement.ID == state.ID {
				return domain.WorkflowState{}, nil, fmt.Errorf("%w: replacementStateId must be another status in this team", errInvalid)
			}
		}
		if inUse && replacement == nil {
			return domain.WorkflowState{}, nil, fmt.Errorf("%w: replacementStateId is required for a status in use", errInvalid)
		}
		return *state, replacement, nil
	}
	workspace := s.store.ResolveWorkspaceKey(workspaceKey(r))
	err := store.ErrTransactionWriteBudget
	if !s.store.DeletionTooLarge(r.Context(), workspace, stateID, teamID, validate) {
		err = s.store.DeleteWorkflowStateRecords(r.Context(), workspace, teamID, validate)
	}
	if errors.Is(err, errInvalid) {
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), errInvalid.Error()+": "))
		return
	}
	respondBudgetedMutation(w, err, http.StatusNoContent, nil, deletionAdvice)
}

func (s *server) reorderWorkflowStates(w http.ResponseWriter, r *http.Request) {
	var input domain.WorkflowStateReorderInput
	if !decodeJSON(w, r, &input) || len(input.StateIDs) == 0 {
		writeError(w, http.StatusBadRequest, "stateIds are required")
		return
	}
	teamID := r.PathValue("id")
	var updated []domain.WorkflowState
	err := s.store.MutateWorkspace(workflowIssueScope(r.Context(), teamID), workspaceKey(r), "workflow_states.reordered", teamID, input, func(data *domain.Bootstrap) error {
		if teamSettings(data, teamID).InheritWorkflowStatuses {
			return fmt.Errorf("%w: issue statuses are inherited from the parent team", errInvalid)
		}
		owner, _ := workflowStateTeam(data, teamID)
		materializeTeamStates(data, teamID)
		states := statesForTeam(data, teamID)
		ids := slices.Clone(input.StateIDs)
		for i, id := range ids {
			if state := workflowStateForEdit(data, teamID, id); state != nil {
				ids[i] = state.ID
			}
		}
		if owner != "" && !slices.Equal(ids, input.StateIDs) && !slices.EqualFunc(ids, states, func(id string, state domain.WorkflowState) bool { return id == state.ID }) {
			updated = states
			return errConflict
		}
		if len(ids) != len(states) || !allUniqueStrings(ids) {
			return errInvalid
		}
		lastRank := -1
		for position, id := range ids {
			state := stateForTeam(data, teamID, id)
			if state == nil {
				return errInvalid
			}
			rank := workflowStateRank(*state)
			if rank < lastRank {
				return errInvalid
			}
			lastRank = rank
			state.Position = float64(position)
		}
		updated = statesForTeam(data, teamID)
		for issueIndex := range data.Issues {
			if data.Issues[issueIndex].Team.ID != teamID {
				continue
			}
			if state := stateForTeam(data, teamID, data.Issues[issueIndex].State.ID); state != nil {
				data.Issues[issueIndex].State = *state
			}
		}
		remapInheritedWorkflowIssues(data, teamID)
		return nil
	})
	if errors.Is(err, errConflict) {
		writeVersionConflict(w, updated)
		return
	}
	respondWorkflowMutation(w, err, http.StatusOK, updated)
}

func (s *server) updateStructuredTeamSettings(w http.ResponseWriter, r *http.Request) {
	var input domain.TeamSettingsMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID := r.PathValue("id")
	var updated domain.TeamSettings
	access, _ := r.Context().Value(teamSettingsPatchAuthorizationKey{}).(*store.TeamSettingsPatchAuthorization)
	if !s.authDisabled && access == nil {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, nil)
		return
	}
	ctx := store.WithTeamSettingsPatch(r.Context(), access, func(data *domain.Bootstrap) []string {
		return teamSettingsIssueCascade(data, teamID, input)
	})
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "team.settings_updated", teamID, input, func(data *domain.Bootstrap) error {
		if !teamExists(data, teamID) {
			return errNotFound
		}
		settings := teamSettings(data, teamID)
		previousParentTeamID := settings.ParentTeamID
		if input.Description != nil {
			settings.Description = strings.TrimSpace(*input.Description)
		}
		if input.Timezone != nil {
			if strings.TrimSpace(*input.Timezone) == "" {
				return errInvalid
			}
			settings.Timezone = strings.TrimSpace(*input.Timezone)
		}
		for _, pick := range []struct {
			value   *string
			target  *string
			project bool
			members bool
		}{
			{input.DefaultIssueTemplateForMembersID, &settings.DefaultIssueTemplateForMembersID, false, true},
			{input.DefaultIssueTemplateForNonMembersID, &settings.DefaultIssueTemplateForNonMembersID, false, false},
			{input.DefaultProjectTemplateID, &settings.DefaultProjectTemplateID, true, false},
		} {
			if pick.value == nil {
				continue
			}
			id := strings.TrimSpace(*pick.value)
			if id != "" {
				if pick.project {
					if !slices.ContainsFunc(data.ProjectTemplates, func(item domain.ProjectTemplate) bool { return item.ID == id }) {
						return errInvalid
					}
				} else {
					index := slices.IndexFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool { return item.ID == id })
					// Form templates collect input from requesters, so they
					// cannot be the default for the team's own members.
					if index < 0 || (pick.members && data.IssueTemplates[index].TemplateType == "customForm") {
						return errInvalid
					}
				}
			}
			*pick.target = id
		}
		if input.DefaultStateID != nil {
			requestedID := *input.DefaultStateID
			if settings.InheritWorkflowStatuses || workflowStateForEdit(data, teamID, requestedID) == nil {
				return errInvalid
			}
			materializeTeamStates(data, teamID)
			state := workflowStateForEdit(data, teamID, requestedID)
			if state == nil {
				return errInvalid
			}
			clearDefaultState(data, teamID)
			state.Default = true
			settings.DefaultStateID = state.ID
		}
		if input.DefaultPriority != nil {
			if *input.DefaultPriority < 0 || *input.DefaultPriority > 4 {
				return errInvalid
			}
			settings.DefaultPriority = *input.DefaultPriority
		}
		if input.IssueEmailEnabled != nil {
			settings.IssueEmailEnabled = *input.IssueEmailEnabled
		}
		if input.DetailedHistory != nil {
			settings.DetailedHistory = *input.DetailedHistory
		}
		permissionValues := []string{"allMembers", "teamMembers", "owners"}
		if input.Access != nil {
			if !slices.Contains([]string{"public", "private", "restricted"}, *input.Access) {
				return errInvalid
			}
			settings.Access = *input.Access
			for index := range data.Teams {
				if data.Teams[index].ID == teamID {
					data.Teams[index].Private = strings.EqualFold(*input.Access, "private")
					break
				}
			}
		}
		if input.MembershipRestriction != nil {
			if !slices.Contains([]string{"open", "members", "owners"}, *input.MembershipRestriction) {
				return errInvalid
			}
			settings.MembershipRestriction = *input.MembershipRestriction
		}
		for value, target := range map[*string]*string{
			input.SettingsPermission:   &settings.SettingsPermission,
			input.LabelPermission:      &settings.LabelPermission,
			input.TemplatePermission:   &settings.TemplatePermission,
			input.AgentSkillPermission: &settings.AgentSkillPermission,
			input.LoopPermission:       &settings.LoopPermission,
			input.MemberPermission:     &settings.MemberPermission,
			input.PinnedViewPermission: &settings.PinnedViewPermission,
		} {
			if value != nil {
				if !slices.Contains(permissionValues, *value) {
					return errInvalid
				}
				*target = *value
			}
		}
		if input.IssueSharingEnabled != nil {
			settings.IssueSharingEnabled = *input.IssueSharingEnabled
		}
		if input.IssueSharingPermission != nil {
			if !slices.Contains(permissionValues, *input.IssueSharingPermission) {
				return errInvalid
			}
			settings.IssueSharingPermission = *input.IssueSharingPermission
		}
		if input.ApplyToSubTeams != nil && *input.ApplyToSubTeams {
			for _, descendantID := range teamDescendantIDsIncludingRetired(data, teamID) {
				if descendantID == teamID {
					continue
				}
				child := teamSettings(data, descendantID)
				if input.MembershipRestriction != nil {
					child.MembershipRestriction = settings.MembershipRestriction
				}
				if input.SettingsPermission != nil {
					child.SettingsPermission = settings.SettingsPermission
				}
				if input.LabelPermission != nil {
					child.LabelPermission = settings.LabelPermission
				}
				if input.TemplatePermission != nil {
					child.TemplatePermission = settings.TemplatePermission
				}
				if input.AgentSkillPermission != nil {
					child.AgentSkillPermission = settings.AgentSkillPermission
				}
				if input.LoopPermission != nil {
					child.LoopPermission = settings.LoopPermission
				}
				if input.MemberPermission != nil {
					child.MemberPermission = settings.MemberPermission
				}
				if input.PinnedViewPermission != nil {
					child.PinnedViewPermission = settings.PinnedViewPermission
				}
				if input.IssueSharingEnabled != nil {
					child.IssueSharingEnabled = settings.IssueSharingEnabled
				}
				if input.IssueSharingPermission != nil {
					child.IssueSharingPermission = settings.IssueSharingPermission
				}
				data.TeamSettings[descendantID] = child
			}
		}
		if input.SlackChannelID != nil {
			settings.SlackChannelID = strings.TrimSpace(*input.SlackChannelID)
		}
		if input.SlackChannelName != nil {
			settings.SlackChannelName = strings.TrimSpace(*input.SlackChannelName)
		}
		if input.SlackNotifications != nil {
			settings.SlackNotifications = maps.Clone(*input.SlackNotifications)
		}
		if input.PRAutomations != nil {
			settings.PRAutomations = maps.Clone(*input.PRAutomations)
		}
		if input.AutoCloseParents != nil {
			settings.AutoCloseParents = *input.AutoCloseParents
		}
		if input.AutoCloseSubIssues != nil {
			settings.AutoCloseSubIssues = *input.AutoCloseSubIssues
		}
		if input.AutoCloseStale != nil {
			settings.AutoCloseStale = *input.AutoCloseStale
		}
		if input.StaleMonths != nil {
			if *input.StaleMonths < 1 || *input.StaleMonths > 24 {
				return errInvalid
			}
			settings.StaleMonths = *input.StaleMonths
		}
		if input.StaleStatusID != nil {
			if *input.StaleStatusID != "" && stateForTeam(data, teamID, *input.StaleStatusID) == nil {
				return errInvalid
			}
			settings.StaleStatusID = *input.StaleStatusID
		}
		if input.AutoArchiveMonths != nil {
			if *input.AutoArchiveMonths < 1 || *input.AutoArchiveMonths > 24 {
				return errInvalid
			}
			settings.AutoArchiveMonths = *input.AutoArchiveMonths
		}
		if input.ProgressOrder != nil {
			if !slices.Contains([]string{"first", "last", "noAction"}, *input.ProgressOrder) {
				return errInvalid
			}
			settings.ProgressOrder = *input.ProgressOrder
		}
		if input.ReleaseAutomations != nil {
			if len(*input.ReleaseAutomations) > 100 {
				return errInvalid
			}
			for _, rule := range *input.ReleaseAutomations {
				if stateForTeam(data, teamID, rule.Action) == nil {
					return errInvalid
				}
				if rule.Trigger != "" && rule.Trigger != "*" {
					pipeline := releasePipelineByID(data, rule.Trigger)
					if pipeline == nil || !pipeline.Production || len(pipeline.TeamIDs) > 0 && !slices.Contains(pipeline.TeamIDs, teamID) {
						return errInvalid
					}
				}
			}
			settings.ReleaseAutomations = slices.Clone(*input.ReleaseAutomations)
		}
		if input.IssueViewDefaults != nil {
			// Team default display per issue view; a JSON null value removes that view's default.
			if len(input.IssueViewDefaults) > 8 {
				return errInvalid
			}
			if settings.IssueViewDefaults == nil {
				settings.IssueViewDefaults = map[string]json.RawMessage{}
			}
			for view, value := range input.IssueViewDefaults {
				if !slices.Contains([]string{"all", "active", "backlog", "board"}, view) || len(value) > 16<<10 {
					return errInvalid
				}
				if string(value) == "null" {
					delete(settings.IssueViewDefaults, view)
					continue
				}
				var object map[string]any
				if json.Unmarshal(value, &object) != nil {
					return errInvalid
				}
				settings.IssueViewDefaults[view] = slices.Clone(value)
			}
		}
		if input.IssueViewInsights != nil {
			// Shared Insights defaults ("Set default for everyone") are an admin
			// decision: workspace admins and team owners only.
			if !s.authDisabled && !canManageTeamHierarchy(data, teamID, data.Viewer.ID) {
				return store.ErrAuthForbidden
			}
			if len(input.IssueViewInsights) > 8 {
				return errInvalid
			}
			next := maps.Clone(settings.IssueViewInsights)
			if next == nil {
				next = map[string]json.RawMessage{}
			}
			for view, value := range input.IssueViewInsights {
				if !slices.Contains([]string{"all", "active", "backlog", "board"}, view) {
					return errInvalid
				}
				if len(value) == 0 || string(value) == "null" {
					delete(next, view)
					continue
				}
				normalized, ok := normalizeInsightsConfig(value)
				if !ok {
					return errInvalid
				}
				next[view] = normalized
			}
			if len(next) == 0 {
				next = nil
			}
			settings.IssueViewInsights = next
		}
		if input.TriageEnabled != nil {
			settings.TriageEnabled = *input.TriageEnabled
		}
		if input.TriageRequirePriority != nil {
			settings.TriageRequirePriority = *input.TriageRequirePriority
		}
		if input.TriageAction != nil {
			action := strings.TrimSpace(*input.TriageAction)
			if !slices.Contains(triageResponsibilityActions, action) {
				return errInvalid
			}
			settings.TriageAction = action
		}
		if input.TriageActionUserIDs != nil {
			ids := []string{}
			for _, id := range *input.TriageActionUserIDs {
				if userByID(data, id) == nil {
					return errInvalid
				}
				if err := refuseNewFormerMembers(data, settings.TriageActionUserIDs, id); err != nil {
					return err
				}
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
			if len(ids) > 50 {
				return errInvalid
			}
			settings.TriageActionUserIDs = ids
		}
		if settings.TriageAction == "assign" && len(settings.TriageActionUserIDs) > 1 {
			return fmt.Errorf("%w: assign takes one member", errInvalid)
		}
		if input.TriageRules != nil {
			settings.TriageRules = slices.Clone(*input.TriageRules)
		}
		if input.AgentSkills != nil {
			settings.AgentSkills = slices.Clone(*input.AgentSkills)
		}
		if input.AgentConnectors != nil {
			settings.AgentConnectors = slices.Clone(*input.AgentConnectors)
		}
		if input.ProjectUpdatePrompt != nil {
			settings.ProjectUpdatePrompt = strings.TrimSpace(*input.ProjectUpdatePrompt)
		}
		if input.AgentGuidance != nil {
			guidance := strings.TrimSpace(*input.AgentGuidance)
			if len([]rune(guidance)) > teamAgentGuidanceLimit {
				return fmt.Errorf("%w: team guidance must not exceed %d characters", errInvalid, teamAgentGuidanceLimit)
			}
			settings.AgentGuidance = guidance
		}
		if input.ResolvedSummaries != nil {
			settings.ResolvedSummaries = *input.ResolvedSummaries
		}
		if input.ShowInitiatives != nil {
			settings.ShowInitiatives = *input.ShowInitiatives
		}
		if input.InheritIssueEstimation != nil {
			if settings.ParentTeamID == "" && *input.InheritIssueEstimation {
				return errInvalid
			}
			settings.InheritIssueEstimation = *input.InheritIssueEstimation
		}
		if input.InheritWorkflowStatuses != nil {
			if settings.ParentTeamID == "" && *input.InheritWorkflowStatuses {
				return errInvalid
			}
			settings.InheritWorkflowStatuses = *input.InheritWorkflowStatuses
		}
		if input.InheritProjectStatuses != nil {
			if settings.ParentTeamID == "" && *input.InheritProjectStatuses {
				return errInvalid
			}
			settings.InheritProjectStatuses = *input.InheritProjectStatuses
		}
		if input.InheritCycles != nil {
			if settings.ParentTeamID == "" && *input.InheritCycles {
				return errInvalid
			}
			settings.InheritCycles = *input.InheritCycles
		}
		if input.ParentTeamID != nil {
			if !s.authDisabled && !canManageTeamHierarchy(data, teamID, data.Viewer.ID) {
				return store.ErrAuthForbidden
			}
			// Its members become members of the new parent team, so that team
			// has to be managed too, as for creating a team below it.
			if parentID := *input.ParentTeamID; access != nil && parentID != "" && parentID != previousParentTeamID {
				if !canManageTeamHierarchy(data, parentID, data.Viewer.ID) || access.Key != nil && apiKeyTeamRestrictionSelected(*access.Key) && !slices.Contains(access.Key.TeamIDs, parentID) {
					return store.ErrAuthForbidden
				}
			}
			if err := domain.ValidateTeamParent(data, teamID, *input.ParentTeamID); err != nil {
				return fmt.Errorf("%w: %s", errInvalid, err)
			}
			settings.ParentTeamID = *input.ParentTeamID
			if *input.ParentTeamID == "" {
				settings.InheritIssueEstimation = false
				settings.InheritWorkflowStatuses = false
				settings.InheritProjectStatuses = false
				settings.InheritCycles = false
			} else {
				if input.InheritIssueEstimation == nil {
					settings.InheritIssueEstimation = true
				}
				if input.InheritWorkflowStatuses == nil {
					settings.InheritWorkflowStatuses = true
				}
				if input.InheritProjectStatuses == nil {
					settings.InheritProjectStatuses = true
				}
				if input.InheritCycles == nil {
					settings.InheritCycles = true
				}
			}
		}
		// Inherited responses contain the parent's options. Only save local options after opting out.
		if !settings.InheritIssueEstimation {
			if input.EstimateType != nil {
				if !slices.Contains([]string{"notUsed", "exponential", "fibonacci", "flow", "tShirt"}, *input.EstimateType) {
					return errInvalid
				}
				settings.EstimateType = *input.EstimateType
			}
			if input.EstimateAllowZero != nil {
				settings.EstimateAllowZero = *input.EstimateAllowZero
			}
			if input.EstimateExtended != nil {
				settings.EstimateExtended = *input.EstimateExtended
			}
			if input.EstimateCountUnestimated != nil {
				value := *input.EstimateCountUnestimated
				settings.EstimateCountUnestimated = &value
			}
		}
		if input.Identifier != nil {
			identifier := strings.ToUpper(strings.TrimSpace(*input.Identifier))
			if !teamIdentifierPattern.MatchString(identifier) {
				return fmt.Errorf("%w: identifier must be 2-5 uppercase letters or numbers", errInvalid)
			}
			if domain.TeamKeyTaken(data, identifier, teamID) {
				return fmt.Errorf("%w: identifier is already in use", errInvalid)
			}
			for index := range data.Teams {
				if data.Teams[index].ID == teamID {
					data.Teams[index].Key = identifier
				}
			}
		}
		previousAccess := ""
		if previous, exists := data.TeamSettings[teamID]; exists {
			previousAccess = strings.ToLower(strings.TrimSpace(previous.Access))
		}
		data.TeamSettings[teamID] = settings
		if input.ParentTeamID != nil && *input.ParentTeamID != "" && *input.ParentTeamID != previousParentTeamID {
			inheritParentTeamConfiguration(data, teamID, *input.ParentTeamID)
		}
		if input.InheritCycles != nil && *input.InheritCycles {
			syncInheritedCycles(data, teamID)
		}
		if input.ParentTeamID != nil && s.authDisabled {
			domain.SyncTeamAncestorMembers(data)
		}
		if strings.EqualFold(settings.Access, "private") && previousAccess != "private" {
			memberIDs := map[string]bool{}
			for _, member := range data.TeamMembers {
				if member.TeamID == teamID {
					memberIDs[member.UserID] = true
				}
			}
			for index := range data.Issues {
				if data.Issues[index].Team.ID != teamID {
					continue
				}
				if data.Issues[index].Assignee != nil && !memberIDs[data.Issues[index].Assignee.ID] {
					data.Issues[index].Assignee = nil
				}
				data.Issues[index].SubscriberIDs = slices.DeleteFunc(data.Issues[index].SubscriberIDs, func(id string) bool { return !memberIDs[id] })
			}
		}
		updated = access.ProjectSettings(*data, teamID)
		return nil
	})
	respondWorkflowMutation(w, err, http.StatusOK, updated)
}

// teamSettingsIssueCascade lists the teams whose issues a settings patch
// rewrites, from the metadata before it: a default status the first time
// the team owns statuses (materializeTeamStates), private access (outsiders
// leave the team's issues), and a new parent or inherited cycles (the
// subtree's statuses are remapped and its inherited cycles reconciled).
func teamSettingsIssueCascade(data *domain.Bootstrap, teamID string, input domain.TeamSettingsMutationInput) []string {
	teams := []string{}
	add := func(ids ...string) {
		for _, id := range ids {
			if !slices.Contains(teams, id) {
				teams = append(teams, id)
			}
		}
	}
	if input.DefaultStateID != nil && !slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == teamID }) {
		add(teamID)
		for _, id := range teamDescendantIDs(data, teamID) {
			if owner, ok := domain.WorkflowOwner(data.TeamSettings, id); ok && owner == teamID {
				add(id)
			}
		}
	}
	if input.Access != nil && strings.EqualFold(*input.Access, "private") && !strings.EqualFold(strings.TrimSpace(data.TeamSettings[teamID].Access), "private") {
		add(teamID)
	}
	if input.ParentTeamID != nil && *input.ParentTeamID != "" && *input.ParentTeamID != teamSettings(data, teamID).ParentTeamID || input.InheritCycles != nil && *input.InheritCycles {
		add(teamID)
		add(teamDescendantIDs(data, teamID)...)
	}
	return teams
}

func (s *server) listIssueTemplates(w http.ResponseWriter, r *http.Request) {
	data, err := s.workspaceDataWithError(r)
	if workspaceProjectionFailed(w, data.Workspace.ID, err) {
		return
	}
	teamID := r.PathValue("id")
	result := []domain.IssueTemplate{}
	for _, template := range data.IssueTemplates {
		if issueTemplateOwnedByTeam(template, teamID) {
			result = append(result, template)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) createIssueTemplate(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueTemplateMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	teamID := r.PathValue("id")
	viewer, ok := s.issueTemplateEditAccess(w, r, input)
	if !ok {
		return
	}
	var created domain.IssueTemplate
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "issue_template.created", input, func(data *domain.Bootstrap) (string, error) {
		if !teamExists(data, teamID) || !viewer.teamRow(teamID) {
			return "", errNotFound
		}
		now := time.Now().UTC()
		created = domain.IssueTemplate{ID: idgen.New("template_"), TeamID: teamID, LabelIDs: []string{}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
		if err := applyIssueTemplate(data, &created, input); err != nil {
			return "", err
		}
		if afterOwner := issueTemplateOwnerTeamID(created); afterOwner != teamID {
			if afterOwner != "" {
				if err := viewer.teamTemplateWritable(afterOwner); err != nil {
					return "", err
				}
			} else if !viewer.all && !workspacePermissionAllows(data.WorkspaceSettings, "template", viewer.data.ViewerRole) {
				return "", errTeamTemplatePermission
			}
		}
		data.IssueTemplates = append(data.IssueTemplates, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateIssueTemplate(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueTemplateMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID, templateID := r.PathValue("id"), r.PathValue("templateId")
	viewer, ok := s.issueTemplateEditAccess(w, r, input)
	if !ok {
		return
	}
	var updated domain.IssueTemplate
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue_template.updated", templateID, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool {
			return item.ID == templateID && issueTemplateOwnedByTeam(item, teamID) && issueTemplateReachable(viewer, item)
		})
		if index < 0 {
			return errNotFound
		}
		before := data.IssueTemplates[index]
		if err := applyIssueTemplate(data, &data.IssueTemplates[index], input); err != nil {
			return err
		}
		if afterOwner := issueTemplateOwnerTeamID(data.IssueTemplates[index]); afterOwner != teamID {
			if afterOwner != "" {
				if err := viewer.teamTemplateWritable(afterOwner); err != nil {
					data.IssueTemplates[index] = before
					return err
				}
			} else if !viewer.all && !workspacePermissionAllows(data.WorkspaceSettings, "template", viewer.data.ViewerRole) {
				data.IssueTemplates[index] = before
				return errTeamTemplatePermission
			}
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

func (s *server) deleteIssueTemplate(w http.ResponseWriter, r *http.Request) {
	teamID, templateID := r.PathValue("id"), r.PathValue("templateId")
	viewer, ok := s.issueTemplateEditAccess(w, r, domain.IssueTemplateMutationInput{})
	if !ok {
		return
	}
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "issue_template.deleted", templateID, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "issueTemplates", ID: templateID}}}, func(data *domain.Bootstrap) error {
		before := len(data.IssueTemplates)
		data.IssueTemplates = slices.DeleteFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool {
			return item.ID == templateID && issueTemplateOwnedByTeam(item, teamID) && issueTemplateReachable(viewer, item)
		})
		if len(data.IssueTemplates) == before {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) listTeamLabels(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	if s.store.BoundedMetadataEnabled() {
		s.listLabelsBounded(w, r, func(label domain.IssueLabel) bool { return label.Scope == teamID })
		return
	}
	data := s.workspaceData(r)
	result := []domain.IssueLabel{}
	for _, label := range data.Labels {
		if label.Scope == teamID {
			result = append(result, label)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) createTeamLabel(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueLabelMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	teamID := r.PathValue("id")
	var created domain.IssueLabel
	scope := store.MetadataAppendScope{AppendKinds: []string{"labels"}}
	if len(teamID) <= 191 && !strings.ContainsRune(teamID, '\x00') {
		scope.Read = append(scope.Read, store.RecordKey{Kind: "teams", ID: teamID})
	}
	if input.GroupID != nil && *input.GroupID != "" && len(*input.GroupID) <= 191 && !strings.ContainsRune(*input.GroupID, '\x00') {
		scope.Read = append(scope.Read, store.RecordKey{Kind: "labelGroups", ID: *input.GroupID})
	}
	err := s.store.MutateWorkspaceAppendingWithAggregate(r.Context(), workspaceKey(r), "issue_label.created", input, scope, func(data *domain.Bootstrap) (string, error) {
		if !teamExists(data, teamID) {
			return "", errNotFound
		}
		created = domain.IssueLabel{ID: idgen.New("label_"), Name: strings.TrimSpace(*input.Name), Color: "#5E6AD2", Scope: teamID, ResourceType: "issue", CreatorID: data.Viewer.ID, CreatedAt: time.Now().UTC()}
		if input.ResourceType != nil && *input.ResourceType != "" {
			resource := strings.TrimSpace(*input.ResourceType)
			if resource != "issue" && resource != "project" {
				return "", errInvalid
			}
			created.ResourceType = resource
		}
		if input.GroupID != nil && *input.GroupID != "" {
			groupIndex := slices.IndexFunc(data.LabelGroups, func(group domain.LabelGroup) bool { return group.ID == *input.GroupID })
			if groupIndex < 0 {
				return "", errNotFound
			}
			group := data.LabelGroups[groupIndex]
			if group.ArchivedAt != nil || group.ResourceType != created.ResourceType || (group.Scope != teamID && group.Scope != "Workspace" && group.Scope != "") {
				return "", errInvalid
			}
			created.GroupID = group.ID
		}
		if input.Color != nil {
			created.Color = *input.Color
		}
		if input.Description != nil {
			created.Description = strings.TrimSpace(*input.Description)
		}
		data.Labels = append(data.Labels, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateTeamLabel(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueLabelMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID, labelID := r.PathValue("id"), r.PathValue("labelId")
	var updated domain.IssueLabel
	scope := store.MetadataRecordScope{}
	if labelID != "" && len(labelID) <= 191 && !strings.ContainsRune(labelID, '\x00') {
		scope.Write = []store.RecordKey{{Kind: "labels", ID: labelID}}
		scope.Read = []store.RecordKey{
			{Kind: "providerJobs", ID: labelID},
			{Kind: "users", ID: labelID},
			{Kind: "teams", ID: labelID},
			{Kind: "customers", ID: labelID},
			{Kind: "states", ID: labelID},
		}
		switch {
		case strings.HasPrefix(labelID, "label_"):
			scope.Read = nil
		case strings.HasPrefix(labelID, "team_resource_section_"):
			scope.Read = []store.RecordKey{{Kind: "teamResourceSections", ID: labelID}}
		case strings.HasPrefix(labelID, "team_resource_"):
			scope.Read = []store.RecordKey{{Kind: "teamPinnedResources", ID: labelID}}
		case strings.HasPrefix(labelID, "project_"):
			scope.Read = append(scope.Read, store.RecordKey{Kind: "projects", ID: labelID})
		case strings.HasPrefix(labelID, "cycle_"):
			scope.Read = append(scope.Read, store.RecordKey{Kind: "cycles", ID: labelID})
		}
	}
	writeCtx := r.Context()
	var timestamps *store.MetadataTimestampInputs
	if s.store.BoundedMetadataEnabled() {
		writeCtx, timestamps = s.store.WithMetadataTimestampInputs(writeCtx)
	}
	err := s.store.MutateWorkspaceResolved(writeCtx, workspaceKey(r), "issue_label.updated", labelID, input, store.MetadataResolvedScope{
		MetadataRecordScope: scope,
		ResolveRead:         teamMetadataProjectDisplayReads,
	}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == labelID && item.Scope == teamID })
		if index < 0 {
			return errNotFound
		}
		before := data.Labels[index]
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" {
				return errInvalid
			}
			data.Labels[index].Name = name
		}
		if input.Description != nil {
			data.Labels[index].Description = strings.TrimSpace(*input.Description)
		}
		if input.Color != nil {
			data.Labels[index].Color = *input.Color
		}
		if input.ArchivedAt != nil {
			value := strings.TrimSpace(*input.ArchivedAt)
			if value == "" {
				data.Labels[index].ArchivedAt = nil
			} else {
				var parsed time.Time
				var parseErr error
				if timestamps == nil {
					parsed, parseErr = time.Parse(time.RFC3339, value)
				} else {
					parsed, parseErr = timestamps.ParseRFC3339(value)
				}
				if parseErr != nil {
					var syntax *time.ParseError
					if errors.As(parseErr, &syntax) {
						return errInvalid
					}
					return parseErr
				}
				data.Labels[index].ArchivedAt = &parsed
			}
		}
		updated = data.Labels[index]
		if unchangedEdit(before, updated, "IssueCount") {
			return store.ErrNoMutation
		}
		for issueIndex := range data.Issues {
			for issueLabelIndex := range data.Issues[issueIndex].Labels {
				if data.Issues[issueIndex].Labels[issueLabelIndex].ID == labelID {
					data.Issues[issueIndex].Labels[issueLabelIndex] = updated
				}
			}
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func teamMetadataProjectDisplayReads(data domain.Bootstrap) ([]store.RecordKey, error) {
	var keys []store.RecordKey
	for _, project := range data.Projects {
		for _, user := range []*domain.User{project.Lead, project.Creator} {
			if user != nil && user.ID != "" && len(user.ID) <= 191 && !strings.ContainsRune(user.ID, '\x00') {
				keys = append(keys, store.RecordKey{Kind: "users", ID: user.ID})
			}
		}
	}
	return keys, nil
}

func (s *server) deleteTeamLabel(w http.ResponseWriter, r *http.Request) {
	teamID, labelID := r.PathValue("id"), r.PathValue("labelId")
	err := s.store.MutateLabelDeletion(s.labelDeletionContext(r, teamID), workspaceKey(r), "issue_label.deleted", labelID, false, func(data *domain.Bootstrap) error {
		before := len(data.Labels)
		data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == labelID && item.Scope == teamID })
		if len(data.Labels) == before {
			return errNotFound
		}
		removeLabelReferences(data, map[string]struct{}{labelID: {}})
		removeResourcePreferences(data, "label", labelID)
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// issueTemplateOwnedByTeam reports whether a template is one of the team's own templates: created through the team
// (its team is the owner; workspace templates only use teamId as a default property) or a workspace template whose
// visibility was narrowed to the team.
func issueTemplateOwnedByTeam(template domain.IssueTemplate, teamID string) bool {
	if template.VisibilityTeamID != "" {
		return template.VisibilityTeamID == teamID
	}
	return template.Scope != "workspace" && template.TeamID == teamID
}

func applyIssueTemplate(data *domain.Bootstrap, template *domain.IssueTemplate, input domain.IssueTemplateMutationInput) error {
	if input.TeamID != nil {
		if *input.TeamID != "" && !teamExists(data, *input.TeamID) {
			return errInvalid
		}
		template.TeamID = *input.TeamID
	}
	if input.VisibilityTeamID != nil {
		if *input.VisibilityTeamID != "" && !teamExists(data, *input.VisibilityTeamID) {
			return errInvalid
		}
		template.VisibilityTeamID = *input.VisibilityTeamID
		template.Scope = "workspace"
		if *input.VisibilityTeamID != "" {
			template.Scope = "team"
		}
	}
	if input.Icon != nil {
		template.Icon = strings.TrimSpace(*input.Icon)
	}
	if input.Color != nil {
		template.Color = strings.TrimSpace(*input.Color)
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return errInvalid
		}
		// An issue made from a template without a title is named after it.
		if err := checkTemplateName(name); err != nil {
			return err
		}
		template.Name = name
	}
	if input.Title != nil {
		// Keep a trailing space: a template title is often a prefix ("Bug: ") the author completes when composing.
		template.Title = strings.TrimRight(strings.TrimLeftFunc(*input.Title, unicode.IsSpace), "\r\n\t")
		if err := checkIssueTitle(template.Title); err != nil {
			return err
		}
	}
	if input.Description != nil {
		template.Description = strings.TrimSpace(*input.Description)
	}
	if input.Body != nil {
		template.Body = *input.Body
	}
	if input.StateID != nil {
		if stateForTeam(data, template.TeamID, *input.StateID) == nil {
			return errInvalid
		}
		template.StateID = *input.StateID
	}
	if input.Priority != nil {
		if *input.Priority < 0 || *input.Priority > 4 {
			return errInvalid
		}
		template.Priority = *input.Priority
	}
	if input.AssigneeID != nil {
		if *input.AssigneeID != "" && userByID(data, *input.AssigneeID) == nil {
			return errInvalid
		}
		if err := refuseNewFormerMembers(data, []string{template.AssigneeID}, *input.AssigneeID); err != nil {
			return err
		}
		template.AssigneeID = *input.AssigneeID
	}
	if input.ProjectID != nil {
		if *input.ProjectID != "" && projectByID(data, *input.ProjectID) == nil {
			return errInvalid
		}
		template.ProjectID = *input.ProjectID
	}
	if input.LabelIDs != nil {
		labels := labelsByIDForResource(data, *input.LabelIDs, "issue")
		if len(labels) != len(*input.LabelIDs) || !validLabelGroupSelection(data, labels) || !labelsAvailableToTeam(data, labels, template.TeamID) {
			return errInvalid
		}
		template.LabelIDs = slices.Clone(*input.LabelIDs)
	}
	if input.TemplateType != nil {
		if !slices.Contains([]string{"standard", "customForm"}, *input.TemplateType) {
			return errInvalid
		}
		template.TemplateType = *input.TemplateType
	}
	if input.FormFields != nil {
		for _, field := range *input.FormFields {
			if !slices.Contains([]string{"text", "longText", "dropdown", "checkboxes", "date", "upload", "instructions", "title", "labelGroup", "priority", "dueDate"}, field.Type) {
				return errInvalid
			}
			if !slices.Contains([]string{"instructions", "title", "labelGroup", "priority", "dueDate"}, field.Type) && strings.TrimSpace(field.Label) == "" {
				return errInvalid
			}
		}
		template.FormFields = slices.Clone(*input.FormFields)
	}
	if input.SubIssues != nil {
		for index := range *input.SubIssues {
			item := &(*input.SubIssues)[index]
			if strings.TrimSpace(item.Title) == "" || item.Priority < 0 || item.Priority > 4 {
				return errInvalid
			}
			if utf8.RuneCountInString(strings.TrimSpace(item.Title)) > domain.IssueTitleMaxLength {
				return textTooLong("sub-issue title", domain.IssueTitleMaxLength)
			}
			if item.TeamID != "" && !teamExists(data, item.TeamID) {
				return errInvalid
			}
			if item.AssigneeID != "" && userByID(data, item.AssigneeID) == nil {
				return errInvalid
			}
			labels := labelsByIDForResource(data, item.LabelIDs, "issue")
			if len(labels) != len(item.LabelIDs) || !validLabelGroupSelection(data, labels) || !labelsAvailableToTeam(data, labels, item.TeamID) {
				return errInvalid
			}
			if item.ID == "" {
				item.ID = fmt.Sprintf("template_sub_issue_%s_%d", idgen.Stamp(), index)
			}
		}
		template.SubIssues = slices.Clone(*input.SubIssues)
	}
	return nil
}

func labelsAvailableToTeam(data *domain.Bootstrap, labels []domain.IssueLabel, teamID string) bool {
	allowedScopes := map[string]bool{teamID: true}
	for _, ancestorID := range teamAncestorIDs(data, teamID) {
		allowedScopes[ancestorID] = true
	}
	return !slices.ContainsFunc(labels, func(label domain.IssueLabel) bool {
		return !labelScopeIsWorkspace(label.Scope) && !allowedScopes[label.Scope]
	})
}

func validWorkflowType(value string) bool {
	return slices.Contains([]string{"backlog", "unstarted", "started", "completed", "canceled"}, value)
}
func teamExists(data *domain.Bootstrap, teamID string) bool {
	domain.EnsureTeamDirectory(data)
	if data.TeamByID != nil {
		_, ok := data.TeamByID[teamID]
		return ok
	}
	return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID })
}
func teamSettings(data *domain.Bootstrap, teamID string) domain.TeamSettings {
	settings := data.TeamSettings[teamID]
	if settings.TeamID == "" {
		settings = domain.TeamSettings{
			TeamID: teamID, Timezone: "Etc/UTC", EstimateType: "notUsed", Access: "public",
			MembershipRestriction: "open", SettingsPermission: "allMembers", LabelPermission: "allMembers",
			TemplatePermission: "allMembers", AgentSkillPermission: "allMembers", LoopPermission: "allMembers",
			MemberPermission: "allMembers", SlackNotifications: map[string]bool{}, PRAutomations: map[string]string{},
			StaleMonths: 6, AutoArchiveMonths: 6, ProgressOrder: "first", TriageAction: "none",
			ReleaseAutomations: []domain.TeamAutomationRule{}, TriageRules: []domain.TeamAutomationRule{},
			AgentSkills: []domain.TeamAgentSkill{}, AgentConnectors: []domain.TeamAgentConnector{}, ResolvedSummaries: true,
		}
		states := statesForTeam(data, teamID)
		if len(states) > 0 {
			settings.DefaultStateID = states[0].ID
			for _, state := range states {
				if state.Default {
					settings.DefaultStateID = state.ID
				}
			}
		}
	}
	if settings.Access == "" {
		settings.Access = "public"
	}
	if settings.MembershipRestriction == "" {
		settings.MembershipRestriction = "open"
	}
	if settings.SettingsPermission == "" {
		settings.SettingsPermission = "allMembers"
	}
	if settings.LabelPermission == "" {
		settings.LabelPermission = "allMembers"
	}
	if settings.TemplatePermission == "" {
		settings.TemplatePermission = "allMembers"
	}
	if settings.AgentSkillPermission == "" {
		settings.AgentSkillPermission = "allMembers"
	}
	if settings.LoopPermission == "" {
		settings.LoopPermission = "allMembers"
	}
	if settings.MemberPermission == "" {
		settings.MemberPermission = "allMembers"
	}
	if settings.PinnedViewPermission == "" {
		settings.PinnedViewPermission = "allMembers"
	}
	if settings.SlackNotifications == nil {
		settings.SlackNotifications = map[string]bool{}
	}
	if settings.PRAutomations == nil {
		settings.PRAutomations = map[string]string{}
	}
	if settings.StaleMonths == 0 {
		settings.StaleMonths = 6
	}
	if settings.AutoArchiveMonths == 0 {
		settings.AutoArchiveMonths = 6
	}
	if settings.ProgressOrder == "" {
		settings.ProgressOrder = "first"
	}
	if settings.TriageAction == "" {
		settings.TriageAction = "none"
	}
	if settings.TriageActionUserIDs == nil {
		settings.TriageActionUserIDs = []string{}
	}
	if settings.ReleaseAutomations == nil {
		settings.ReleaseAutomations = []domain.TeamAutomationRule{}
	}
	if settings.TriageRules == nil {
		settings.TriageRules = []domain.TeamAutomationRule{}
	}
	if settings.AgentSkills == nil {
		settings.AgentSkills = []domain.TeamAgentSkill{}
	}
	if settings.AgentConnectors == nil {
		settings.AgentConnectors = []domain.TeamAgentConnector{}
	}
	return settings
}

func teamAncestorIDs(data *domain.Bootstrap, teamID string) []string {
	result := []string{}
	seen := map[string]bool{teamID: true}
	for parent := data.TeamSettings[teamID].ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
		seen[parent] = true
		result = append(result, parent)
	}
	return result
}

func teamDescendantIDs(data *domain.Bootstrap, teamID string) []string {
	return domain.TeamDescendantIDs(data, teamID)
}

func teamDescendantIDsIncludingRetired(data *domain.Bootstrap, teamID string) []string {
	children := map[string][]string{}
	for _, team := range data.Teams {
		parent := data.TeamSettings[team.ID].ParentTeamID
		children[parent] = append(children[parent], team.ID)
	}
	result := []string{}
	seen := map[string]bool{}
	queue := append([]string(nil), children[teamID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
		queue = append(queue, children[id]...)
	}
	return result
}

func teamRoleForUser(data *domain.Bootstrap, teamID, userID string) string {
	seen := map[string]bool{}
	for current := teamID; current != "" && !seen[current]; current = data.TeamSettings[current].ParentTeamID {
		seen[current] = true
		for _, member := range data.TeamMembers {
			if member.TeamID == current && member.UserID == userID {
				return member.Role
			}
		}
	}
	return ""
}

// canManageTeamHierarchy: workspace admins and owners of the team or of one of
// its parent teams, as for the team's own settings (effectiveTeamRole).
func canManageTeamHierarchy(data *domain.Bootstrap, teamID, userID string) bool {
	if workspaceAdminRole(data.ViewerRole) {
		return true
	}
	directRoles := map[string]string{}
	for _, member := range data.TeamMembers {
		// The first membership of a team counts, as in teamRoleForUser.
		if member.UserID == userID && directRoles[member.TeamID] == "" {
			directRoles[member.TeamID] = member.Role
		}
	}
	return effectiveTeamRole(data, teamID, directRoles) == "owner"
}

func inheritParentTeamConfiguration(data *domain.Bootstrap, teamID, parentID string) {
	parentSettings := teamSettings(data, parentID)
	settings := data.TeamSettings[teamID]
	settings.ParentTeamID = parentID
	settings.InheritWorkflowStatuses = true
	settings.InheritProjectStatuses = true
	settings.InheritCycles = true
	settings.DefaultStateID = parentSettings.DefaultStateID
	settings.DefaultPriority = parentSettings.DefaultPriority
	data.TeamSettings[teamID] = settings

	remapInheritedWorkflowIssues(data, teamID)
	ensureSubtreeLabelUniqueness(data, teamID)
	syncInheritedCycles(data, teamID)
}

// workflowStateEditMetadataOnly reports whether a status edit leaves every
// issue record unchanged: the team already owns its statuses (no
// materialization remap), the type is unchanged (it is an indexed issue
// column) and no sub-team inherits the statuses (no name-based remap).
func workflowStateEditMetadataOnly(repository *store.SQLiteStore, workspace, teamID string, input domain.WorkflowStateMutationInput) bool {
	if input.Type != nil {
		return false
	}
	data, ok := repository.WorkspaceMetadataFields(workspace, "teams", "states", "teamSettings")
	if !ok || !slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == teamID }) {
		return false
	}
	for _, id := range append([]string{teamID}, teamDescendantIDs(&data, teamID)...) {
		if settings := data.TeamSettings[id]; settings.InheritWorkflowStatuses && settings.ParentTeamID != "" {
			return false
		}
	}
	return true
}

func remapInheritedWorkflowIssues(data *domain.Bootstrap, rootTeamID string) {
	for _, id := range append([]string{rootTeamID}, teamDescendantIDs(data, rootTeamID)...) {
		child := data.TeamSettings[id]
		if !child.InheritWorkflowStatuses || child.ParentTeamID == "" {
			continue
		}
		for index := range data.Issues {
			if data.Issues[index].Team.ID != id {
				continue
			}
			if current := stateForTeam(data, id, data.Issues[index].State.ID); current != nil {
				data.Issues[index].State = *current
				continue
			}
			states := statesForTeam(data, id)
			next := slices.IndexFunc(states, func(state domain.WorkflowState) bool {
				return state.Type == data.Issues[index].State.Type && strings.EqualFold(state.Name, data.Issues[index].State.Name)
			})
			if next < 0 {
				next = slices.IndexFunc(states, func(state domain.WorkflowState) bool { return state.Type == data.Issues[index].State.Type })
			}
			if next >= 0 {
				data.Issues[index].State = states[next]
			}
		}
	}
}

func ensureSubtreeLabelUniqueness(data *domain.Bootstrap, rootTeamID string) {
	occupied := map[string]map[string]bool{}
	for _, ancestorID := range teamAncestorIDs(data, rootTeamID) {
		for _, label := range data.Labels {
			if label.Scope == ancestorID {
				key := labelResourceType(label)
				if occupied[key] == nil {
					occupied[key] = map[string]bool{}
				}
				occupied[key][strings.ToLower(label.Name)] = true
			}
		}
	}
	for _, teamID := range append([]string{rootTeamID}, teamDescendantIDs(data, rootTeamID)...) {
		team := slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == teamID })
		if team < 0 {
			continue
		}
		for index := range data.Labels {
			label := &data.Labels[index]
			if label.Scope != teamID {
				continue
			}
			resource := labelResourceType(*label)
			if occupied[resource] == nil {
				occupied[resource] = map[string]bool{}
			}
			name := label.Name
			if occupied[resource][strings.ToLower(name)] {
				base := fmt.Sprintf("%s (%s)", name, data.Teams[team].Key)
				name = base
				for suffix := 2; occupied[resource][strings.ToLower(name)]; suffix++ {
					name = fmt.Sprintf("%s %d", base, suffix)
				}
				label.Name = name
				cascadeLabel(data, *label)
			}
			occupied[resource][strings.ToLower(name)] = true
		}
	}
}

func syncInheritedCycles(data *domain.Bootstrap, rootTeamID string) {
	for _, teamID := range append([]string{rootTeamID}, teamDescendantIDs(data, rootTeamID)...) {
		settings := data.TeamSettings[teamID]
		if !settings.InheritCycles || settings.ParentTeamID == "" {
			continue
		}
		parent := data.CycleSettings[settings.ParentTeamID]
		data.CycleSettings[teamID] = parent
		reconcileInheritedCycles(data, teamID, settings.ParentTeamID)
	}
}

func reconcileInheritedCycles(data *domain.Bootstrap, teamID, parentID string) {
	now := time.Now().UTC()
	settings := data.CycleSettings[teamID]
	if !settings.Enabled {
		for index := range data.Cycles {
			cycle := &data.Cycles[index]
			if cycle.TeamID != teamID {
				continue
			}
			if cycle.Status == "current" {
				cycle.Status = "completed"
				cycle.EndsAt = now
				cycle.UpdatedAt = now
			}
		}
		removed := map[string]bool{}
		data.Cycles = slices.DeleteFunc(data.Cycles, func(cycle domain.Cycle) bool {
			remove := cycle.TeamID == teamID && cycle.Status == "upcoming"
			if remove {
				removed[cycle.ID] = true
			}
			return remove
		})
		for index := range data.Issues {
			if data.Issues[index].Team.ID == teamID && data.Issues[index].CycleID != nil && removed[*data.Issues[index].CycleID] {
				data.Issues[index].CycleID = nil
			}
		}
		return
	}
	parentCycles := []domain.Cycle{}
	for _, cycle := range data.Cycles {
		if cycle.TeamID == parentID && (cycle.Status == "current" || cycle.Status == "upcoming") {
			parentCycles = append(parentCycles, cycle)
		}
	}
	parentKeys := map[string]bool{}
	for index, parent := range parentCycles {
		parentKeys[parent.StartsAt.UTC().Format(time.RFC3339)] = true
		target := -1
		for childIndex := range data.Cycles {
			child := data.Cycles[childIndex]
			if child.TeamID == teamID && child.StartsAt.Equal(parent.StartsAt) {
				target = childIndex
				break
			}
		}
		if target < 0 {
			clone := parent
			clone.ID = fmt.Sprintf("cycle_%s_%d", idgen.Stamp(), index)
			clone.TeamID = teamID
			// The sub-team plans with its own (automatic) capacity.
			clone.Capacity, clone.CapacityOverride = 0, nil
			clone.CreatedAt = now
			clone.UpdatedAt = now
			data.Cycles = append(data.Cycles, clone)
			continue
		}
		data.Cycles[target].Number = parent.Number
		data.Cycles[target].Name = parent.Name
		data.Cycles[target].StartsAt = parent.StartsAt
		data.Cycles[target].EndsAt = parent.EndsAt
		data.Cycles[target].Status = parent.Status
		data.Cycles[target].UpdatedAt = now
	}
	removed := map[string]bool{}
	data.Cycles = slices.DeleteFunc(data.Cycles, func(cycle domain.Cycle) bool {
		if cycle.TeamID != teamID || (cycle.Status != "current" && cycle.Status != "upcoming") {
			return false
		}
		remove := !parentKeys[cycle.StartsAt.UTC().Format(time.RFC3339)]
		if remove {
			removed[cycle.ID] = true
		}
		return remove
	})
	for index := range data.Issues {
		if data.Issues[index].Team.ID == teamID && data.Issues[index].CycleID != nil && removed[*data.Issues[index].CycleID] {
			data.Issues[index].CycleID = nil
		}
	}
}

func statesForTeam(data *domain.Bootstrap, teamID string) []domain.WorkflowState {
	owner, ok := workflowStateTeam(data, teamID)
	if !ok {
		return []domain.WorkflowState{}
	}
	result := []domain.WorkflowState{}
	for _, state := range data.States {
		if state.TeamID == owner {
			result = append(result, state)
		}
	}
	sortWorkflowStates(result)
	return result
}

func sortWorkflowStates(states []domain.WorkflowState) {
	slices.SortStableFunc(states, domain.CompareWorkflowStates)
}

func workflowStateTeam(data *domain.Bootstrap, teamID string) (string, bool) {
	owner, ok := domain.WorkflowOwner(data.TeamSettings, teamID)
	if !ok || owner == "" {
		return "", ok
	}
	if !slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == owner }) {
		return "", true
	}
	return owner, true
}

func stateForTeamByType(data *domain.Bootstrap, teamID, stateType string) *domain.WorkflowState {
	states := statesForTeam(data, teamID)
	for index := range states {
		if states[index].Type == stateType && !states[index].Reserved {
			return &states[index]
		}
	}
	for index := range states {
		if states[index].Type == stateType {
			return &states[index]
		}
	}
	return nil
}

func stateForTeam(data *domain.Bootstrap, teamID, stateID string) *domain.WorkflowState {
	owner, ok := workflowStateTeam(data, teamID)
	if !ok {
		return nil
	}
	for index := range data.States {
		state := &data.States[index]
		if state.TeamID == owner && state.ID == stateID {
			return state
		}
	}
	return nil
}
func countStatesOfType(data *domain.Bootstrap, teamID, stateType string) int {
	count := 0
	for _, state := range statesForTeam(data, teamID) {
		if state.Type == stateType && !state.Reserved {
			count++
		}
	}
	return count
}

func workflowStateRank(state domain.WorkflowState) int {
	if state.Reserved {
		return 5
	}
	return map[string]int{"backlog": 0, "unstarted": 1, "started": 2, "completed": 3, "canceled": 4}[state.Type]
}

func normalizeWorkflowStatePositions(data *domain.Bootstrap, teamID string) {
	indexes := make([]int, 0)
	for index := range data.States {
		if data.States[index].TeamID == teamID {
			indexes = append(indexes, index)
		}
	}
	slices.SortStableFunc(indexes, func(left, right int) int {
		leftState, rightState := data.States[left], data.States[right]
		if rank := workflowStateRank(leftState) - workflowStateRank(rightState); rank != 0 {
			return rank
		}
		if leftState.Position < rightState.Position {
			return -1
		}
		if leftState.Position > rightState.Position {
			return 1
		}
		return strings.Compare(leftState.Name, rightState.Name)
	})
	for position, index := range indexes {
		data.States[index].Position = float64(position)
	}
}

func allUniqueStrings(values []string) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}
func clearDefaultState(data *domain.Bootstrap, teamID string) {
	for index := range data.States {
		if data.States[index].TeamID == teamID {
			data.States[index].Default = false
		}
	}
}

func materializeTeamStates(data *domain.Bootstrap, teamID string) {
	if slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == teamID }) {
		return
	}
	idMap := map[string]domain.WorkflowState{}
	for _, source := range data.States {
		if source.TeamID != "" {
			continue
		}
		clone := source
		clone.ID = teamID + "_" + source.ID
		clone.TeamID = teamID
		idMap[source.ID] = clone
		data.States = append(data.States, clone)
	}
	for index := range data.Issues {
		if owner, ok := domain.WorkflowOwner(data.TeamSettings, data.Issues[index].Team.ID); ok && owner == teamID {
			if state, ok := idMap[data.Issues[index].State.ID]; ok {
				data.Issues[index].State = state
			}
		}
	}
	for index := range data.IssueTemplates {
		if data.IssueTemplates[index].TeamID == teamID {
			if state, ok := idMap[data.IssueTemplates[index].StateID]; ok {
				data.IssueTemplates[index].StateID = state.ID
			}
		}
	}
	settings := teamSettings(data, teamID)
	if state, ok := idMap[settings.DefaultStateID]; ok {
		settings.DefaultStateID = state.ID
	}
	data.TeamSettings[teamID] = settings
}

func currentCycle(data *domain.Bootstrap, teamID string) *domain.Cycle {
	for index := range data.Cycles {
		if data.Cycles[index].TeamID == teamID && data.Cycles[index].Status == "current" {
			return &data.Cycles[index]
		}
	}
	return nil
}

func applyCycleAutomation(data *domain.Bootstrap, issue *domain.Issue) {
	if issue.CycleID != nil {
		return
	}
	settings := data.CycleSettings[issue.Team.ID]
	if !settings.Enabled {
		return
	}
	cycle := currentCycle(data, issue.Team.ID)
	if cycle == nil {
		return
	}
	active := issue.State.Type == "started"
	completed := issue.State.Type == "completed"
	dueInCycle := false
	if issue.DueDate != nil {
		if due, err := time.Parse("2006-01-02", *issue.DueDate); err == nil {
			dueInCycle = !due.Before(cycle.StartsAt) && !due.After(cycle.EndsAt)
		}
	}
	if settings.AutoAddActive && active || settings.AutoAddStarted && active || settings.AutoAddCompleted && completed || settings.AutoAddDueDate && dueInCycle {
		issue.CycleID = stringPointer(cycle.ID)
	}
}

func (s *server) maintainCycleSchedule(ctx context.Context, key string, now time.Time) error {
	var data domain.Bootstrap
	var releasePreflight func()
	if s.store.BoundedMetadataEnabled() {
		read, found, err := s.store.BeginCycleScheduleRead(ctx, key)
		if err != nil || !found {
			return err
		}
		defer read.Close()
		releasePreflight = read.Close
		data = read.Data
	} else {
		var found bool
		data, found = s.store.WorkspaceMetadataFields(key, "teams", "teamSettings", "cycleSettings", "cycles")
		if !found {
			return nil
		}
	}
	needed := false
	for _, team := range data.Teams {
		if cycleScheduleDue(&data, team.ID, now) {
			needed = true
			break
		}
	}
	if releasePreflight != nil {
		releasePreflight()
		data = domain.Bootstrap{}
	}
	if !needed {
		return nil
	}
	advance := func(next *domain.Bootstrap) error {
		changed := false
		for _, team := range next.Teams {
			if cycleScheduleDue(next, team.ID, now) {
				advanceCycleSchedule(next, team.ID, now)
				changed = true
			}
		}
		if !changed {
			return store.ErrNoMutation
		}
		return nil
	}

	bounded := s.store.BoundedMetadataEnabled()
	write := func(group []string) (due []string, err error) {
		writeCtx := store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
			var scope store.MutationScope
			scope, due = cycleScheduleScope(data, now)
			return scope
		}})
		if bounded {
			var closeOutputs func()
			writeCtx, closeOutputs = beginIndependentMetadataOutputReads(writeCtx)
			defer closeOutputs()
			writeCtx = store.ContextWithCycleScheduleMaintenance(writeCtx, now, group...)
		}
		err = s.store.MutateWorkspace(writeCtx, key, "cycles.automatically_maintained", "cycles", nil, advance)
		return due, err
	}

	// Split only when the group exceeds the work budget even on an idle server.
	// A team that does so alone must not hold up the teams after it.
	tooLarge := func(err error) bool {
		return errors.Is(err, store.ErrMetadataWorkBudget) && !store.MetadataWorkContended(err) && !store.MayHaveCommitted(err)
	}
	var run func([]string) error
	run = func(group []string) error {
		due, err := write(group)
		if !bounded || len(due) < 2 || ctx.Err() != nil || !tooLarge(err) {
			return err
		}
		mid := len(due) / 2
		left := run(due[:mid])
		if left != nil && !tooLarge(left) {
			return left
		}
		right := run(due[mid:])
		if left == nil || right != nil && !tooLarge(right) {
			return right
		}
		return errors.Join(left, right)
	}
	return run(nil)
}

// cycleScheduleDue reports whether automatic cycles need maintenance: the current cycle's last
// day is over or the next cycle's start day has come (after a cooldown). Days begin at midnight
// in the team's timezone.
// An early start's upcoming shortfall waits for a boundary.
func cycleScheduleDue(data *domain.Bootstrap, teamID string, now time.Time) bool {
	settings := data.CycleSettings[teamID]
	if !settings.Enabled || !settings.AutoCreate {
		return false
	}
	clock := cycleClock(data, teamID, now)
	if current := currentCycle(data, teamID); current != nil {
		return cycleEnded(current, clock)
	}
	next := earliestUpcomingCycle(data, teamID)
	return next == nil || !next.StartsAt.After(clock)
}

// cycleScheduleMigrates reports whether maintenance at now ends a cycle that holds issues: the
// current cycle's last day is over, or the next upcoming cycle has already run its days.
func cycleScheduleMigrates(data *domain.Bootstrap, teamID string, now time.Time) bool {
	if !cycleScheduleDue(data, teamID, now) {
		return false
	}
	clock := cycleClock(data, teamID, now)
	if current := currentCycle(data, teamID); current != nil {
		return true
	}
	next := earliestUpcomingCycle(data, teamID)
	return next != nil && cycleEnded(next, clock)
}

// cycleScheduleCatchUpLimit bounds the cycles one maintenance pass completes for a team; a
// server stopped for longer than this many cycles catches up over the next passes.
const cycleScheduleCatchUpLimit = 64

// advanceCycleSchedule completes a current cycle whose last day is over and starts the next one
// on its start day: with a cooldown the team has no current cycle until then. Days begin at
// midnight in the team's timezone.
//
// Cycles whose days passed while no maintenance ran (a stopped server) are completed in order,
// on their planned dates, and their open issues move on to the first cycle that has not ended,
// so the schedule keeps its dates.
func advanceCycleSchedule(data *domain.Bootstrap, teamID string, now time.Time) {
	clock := cycleClock(data, teamID, now)
	if current := currentCycle(data, teamID); current != nil && !cycleEnded(current, clock) {
		return
	}
	for range cycleScheduleCatchUpLimit {
		current := currentCycle(data, teamID)
		if current != nil && !cycleEnded(current, clock) {
			break
		}
		next := earliestUpcomingCycle(data, teamID)
		if next == nil {
			next = appendFutureCycle(data, teamID, latestCycle(data, teamID), now)
			// Appending can move the slice: the current cycle is looked up again.
			current = currentCycle(data, teamID)
		}
		if current != nil {
			completeCurrentCycle(data, current, next, now)
		}
		if next.StartsAt.After(clock) {
			break
		}
		if cycleEnded(next, clock) {
			// Its days are over too: it runs on its planned dates and ends on the next turn.
			next.Status = "current"
			next.UpdatedAt = now
			continue
		}
		startCycleOn(next, clock)
		break
	}
	ensureUpcomingCycles(data, teamID, now)
}

func appendIssueNotifications(data *domain.Bootstrap, issue domain.Issue, activity domain.ActivityEvent, comment *domain.Comment, plans ...*store.PostCommitPlan) (pendingEmail bool) {
	if activity.ID == "" {
		return false
	}
	recipients := map[string]string{}
	if newAssignee := activity.Metadata["assignee"]; newAssignee != "" && newAssignee != activity.Metadata["previousAssignee"] {
		recipients[newAssignee] = "assignments"
	}
	baseCategory := "subscriptions"
	if comment != nil {
		baseCategory = "comments"
	} else if activity.Metadata["state"] != "" {
		baseCategory = "statusChanges"
	}
	// Comments in a thread reach its watchers (participants and explicit
	// subscribers); a muted thread stays silent for issue subscribers too.
	threadMuted := map[string]bool{}
	if comment != nil && activity.Type != "comment.updated" {
		if rootID, ok := threadRootID(data.Comments[issue.ID], comment.ID); ok {
			var watchers []string
			watchers, threadMuted = threadAudience(data, issue.ID, rootID)
			if rootID != comment.ID {
				for _, watcherID := range watchers {
					if _, assigned := recipients[watcherID]; !assigned {
						recipients[watcherID] = baseCategory
					}
				}
			}
		}
	}
	if activity.Type != "comment.updated" {
		for _, subscriberID := range issue.SubscriberIDs {
			if _, assigned := recipients[subscriberID]; !assigned && !threadMuted[subscriberID] {
				recipients[subscriberID] = baseCategory
			}
		}
	}
	mentionIDs := mentionedUserIDs(data, issue, activity, comment)
	for _, userID := range mentionIDs {
		recipients[userID] = "mentions"
	}
	// Following an issue, having created it or being mentioned in it is not
	// access to it: people can leave its team, and it can move to another one.
	delete(recipients, activity.Actor.ID)
	if len(recipients) > 0 && data.HasAudience != nil {
		*data.HasAudience = true
		return false
	}
	ordered := slices.Sorted(maps.Keys(recipients))
	readers := issueReaders(data, issue, ordered)
	for _, recipientID := range ordered {
		category := recipients[recipientID]
		if !readers[recipientID] {
			continue
		}
		preferences, ok := data.NotificationPreferences[recipientID]
		if !ok {
			preferences = defaultPreferences(recipientID)
		}
		if !preferences.Inbox.Enabled || !categoryEnabled(preferences.Inbox, category) {
			continue
		}
		kind := notificationType(category)
		sourceType, sourceID, commentID := "activity", activity.ID, ""
		if comment != nil {
			sourceType, sourceID, commentID = "comment", comment.ID, comment.ID
		}
		groupKey := recipientID + ":" + issue.ID + ":" + category
		notification := domain.Notification{ID: "notification_" + activity.ID + "_" + recipientID + "_" + category, RecipientID: recipientID, Type: kind, Category: category, GroupKey: groupKey, OccurrenceCount: 1, LatestActorIDs: []string{activity.Actor.ID}, SourceType: sourceType, SourceID: sourceID, IssueID: issue.ID, CommentID: commentID, ActivityID: activity.ID, Actor: activity.Actor, CreatedAt: activity.CreatedAt, UpdatedAt: activity.CreatedAt}
		// Only the sole eligible group has a known result if a read
		// commits after selection. Match the recipient independently of the group key.
		var existing *domain.Notification
		multiple := false
		for i := len(data.Notifications) - 1; i >= 0; i-- {
			item := &data.Notifications[i]
			if item.RecipientID != recipientID || item.IssueID != issue.ID {
				continue
			}
			if store.CanAggregateNotification(item, groupKey, activity.CreatedAt) {
				if existing != nil {
					multiple = true
					break
				}
				existing = item
			}
		}
		if existing != nil {
			store.MergeIssueOccurrence(existing, notification)
			if !multiple && len(plans) > 0 {
				plans[0].RecordIssueOccurrence(*existing, notification)
			}
			notification = *existing
		} else {
			data.Notifications = append(data.Notifications, notification)
		}
		if enqueueNotificationDeliveries(data, notification, preferences) {
			pendingEmail = true
		}
	}
	return pendingEmail
}

// issueReaders reports which of the people named by ids are current members
// who can open issue, as the write's database holds them. Outside a store
// write nobody can be checked, so nobody is reported.
func issueReaders(data *domain.Bootstrap, issue domain.Issue, ids []string) map[string]bool {
	people := make([]domain.User, 0, len(ids))
	for _, id := range ids {
		if user := userByID(data, id); id != "" && user != nil && !formerMember(data, id) {
			people = append(people, *user)
		}
	}
	if len(people) == 0 {
		return nil
	}
	if data.IssueReaders == nil {
		slog.Warn("issue recipients cannot be checked in this write", "issue", issue.ID)
		return nil
	}
	if issue.Team.ID == "" {
		// Its shares decide alone. Only an import into a workspace without
		// teams stores such an issue; otherwise a writer left out its team.
		slog.Warn("issue recipients are checked without a team", "issue", issue.ID)
	}
	return data.IssueReaders(issue, people)
}

func notificationType(category string) string {
	switch category {
	case "assignments":
		return "assignment"
	case "mentions":
		return "mention"
	case "comments":
		return "comment"
	default:
		return "activity"
	}
}
func categoryEnabled(channel domain.NotificationChannelPreferences, category string) bool {
	enabled, ok := channel.Categories[category]
	return !ok || enabled
}

func aggregatableNotification(data *domain.Bootstrap, groupKey string, now time.Time) *domain.Notification {
	for index := len(data.Notifications) - 1; index >= 0; index-- {
		item := &data.Notifications[index]
		if store.CanAggregateNotification(item, groupKey, now) {
			return item
		}
	}
	return nil
}

func enqueueNotificationDeliveries(data *domain.Bootstrap, notification domain.Notification, preferences domain.NotificationPreferences) (pendingEmail bool) {
	now := notification.UpdatedAt
	appendDelivery := func(channel, status string) {
		id := "delivery_" + notification.ID + "_" + channel
		index := slices.IndexFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.ID == id })
		if index >= 0 {
			store.RequeueIssueDelivery(&data.NotificationDeliveries[index], status, now)
			return
		}
		data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: id, NotificationID: notification.ID, RecipientID: notification.RecipientID, Channel: channel, Status: status, CreatedAt: now, UpdatedAt: now})
	}
	if preferences.Email.Enabled && categoryEnabled(preferences.Email, notification.Category) {
		status := "pending"
		if preferences.EmailFormat == "digest" && !(preferences.ImmediateUrgent && notificationUrgent(data, notification)) {
			status = "digest"
		}
		appendDelivery("email", status)
		pendingEmail = status == "pending"
		if status == "digest" {
			for index := range data.NotificationDeliveries {
				if data.NotificationDeliveries[index].ID == "delivery_"+notification.ID+"_email" {
					due := notificationDigestDue(data, notification, preferences)
					data.NotificationDeliveries[index].NextAttemptAt = &due
					break
				}
			}
		}
	}
	if preferences.Desktop.Enabled && categoryEnabled(preferences.Desktop, notification.Category) {
		appendDelivery("desktop", "pending")
	}
	// Sent by the chat worker as a bot direct message (chat_personal_notifications.go).
	if preferences.Chat != nil && preferences.Chat.Enabled && categoryEnabled(*preferences.Chat, notification.Category) {
		appendDelivery("chat", "pending")
	}
	if slices.ContainsFunc(data.PushSubscriptions, func(item domain.PushSubscription) bool {
		return item.UserID == notification.RecipientID && item.Enabled
	}) && preferences.Desktop.Enabled && categoryEnabled(preferences.Desktop, notification.Category) {
		appendDelivery("push", "pending")
	}
	return pendingEmail
}

func mentionedUserIDs(data *domain.Bootstrap, issue domain.Issue, activity domain.ActivityEvent, comment *domain.Comment) []string {
	text := ""
	var structured map[string]any
	if comment != nil {
		text, structured = comment.Body, comment.BodyData
	} else if activity.Metadata["description"] != "" || activity.Metadata["documentContent"] != "" {
		text = issue.Description
		if issue.DocumentContent != nil {
			structured = issue.DocumentContent.ContentData
		}
	}
	result := []string{}
	collectMentionIDs(structured, &result)
	lower := strings.ToLower(text)
	for _, user := range data.Users {
		if domain.UserMatchesTextMention(lower, user) {
			result = appendUnique(result, user.ID)
		}
	}
	return result
}

func collectMentionIDs(value any, result *[]string) {
	visitUserMentions(value, func(_ map[string]any, id string) { *result = appendUnique(*result, id) })
}

func visitUserMentions(value any, visit func(map[string]any, string)) {
	switch typed := value.(type) {
	case map[string]any:
		attrs, _ := typed["attrs"].(map[string]any)
		// A `mention` node names any workspace resource; only user mentions carry a person's id.
		mentionLike := typed["type"] == "mention" && domain.IsUserMention(attrs) || typed["type"] == "userMention" || typed["type"] == "user"
		if mentionLike {
			for _, key := range []string{"userId", "id"} {
				if id, ok := typed[key].(string); ok && id != "" {
					visit(typed, id)
				}
			}
			for _, key := range []string{"userId", "id"} {
				if id, ok := attrs[key].(string); ok && id != "" {
					visit(attrs, id)
				}
			}
		}
		for _, child := range typed {
			visitUserMentions(child, visit)
		}
	case []any:
		for _, child := range typed {
			visitUserMentions(child, visit)
		}
	case json.RawMessage:
		var decoded any
		if json.Unmarshal(typed, &decoded) == nil {
			visitUserMentions(decoded, visit)
		}
	}
}

// readableNotificationLine renders a notification that carries its own title
// and text as one line, e.g. "Daily Pulse: Update from Mobile app".
func readableNotificationLine(notification domain.Notification) string {
	if notification.Text == "" {
		return notification.Title
	}
	if notification.Title == "" {
		return notification.Text
	}
	return notification.Title + ": " + notification.Text
}
