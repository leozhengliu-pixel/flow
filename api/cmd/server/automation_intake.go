package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type triageResponsibilityInput struct {
	Name    string   `json:"name"`
	Mode    string   `json:"mode"`
	UserIDs []string `json:"userIds"`
	Enabled *bool    `json:"enabled,omitempty"`
}

type triageRuleInput struct {
	Name             string            `json:"name"`
	Position         *int              `json:"position,omitempty"`
	Enabled          *bool             `json:"enabled,omitempty"`
	Conditions       map[string]string `json:"conditions"`
	ResponsibilityID string            `json:"responsibilityId"`
	Priority         *int              `json:"priority,omitempty"`
	LabelIDs         []string          `json:"labelIds"`
}

func (s *server) listTriageResponsibilities(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	teamID := r.PathValue("id")
	result := make([]domain.TriageResponsibility, 0)
	for _, item := range data.TriageResponsibilities {
		if item.TeamID == teamID {
			result = append(result, item)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// validateTriageResponsibility checks a responsibility's owners; kept are the
// ones it already has (a former member among them may stay).
func validateTriageResponsibility(data *domain.Bootstrap, teamID string, input triageResponsibilityInput, kept []string) error {
	if strings.TrimSpace(input.Name) == "" || !slices.Contains([]string{"individual", "roundRobin"}, input.Mode) || len(input.UserIDs) == 0 {
		return errInvalid
	}
	if input.Mode == "individual" && len(input.UserIDs) != 1 {
		return fmt.Errorf("%w: individual responsibility requires exactly one user", errInvalid)
	}
	for _, userID := range input.UserIDs {
		if userByID(data, userID) == nil || !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == teamID && member.UserID == userID }) {
			return fmt.Errorf("%w: responsibility users must be active team members", errInvalid)
		}
	}
	return refuseNewFormerMembers(data, kept, input.UserIDs...)
}

func (s *server) createTriageResponsibility(w http.ResponseWriter, r *http.Request) {
	var input triageResponsibilityInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID := r.PathValue("id")
	var created domain.TriageResponsibility
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "triage_responsibility.created", input, func(data *domain.Bootstrap) (string, error) {
		if !teamExists(data, teamID) {
			return "", errNotFound
		}
		if err := validateTriageResponsibility(data, teamID, input, nil); err != nil {
			return "", err
		}
		now := time.Now().UTC()
		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		created = domain.TriageResponsibility{ID: idgen.New("triage_resp_"), TeamID: teamID, Name: strings.TrimSpace(input.Name), Mode: input.Mode, UserIDs: slices.Clone(input.UserIDs), Enabled: enabled, CreatedAt: now, UpdatedAt: now}
		data.TriageResponsibilities = append(data.TriageResponsibilities, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateTriageResponsibility(w http.ResponseWriter, r *http.Request) {
	var input triageResponsibilityInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID, id := r.PathValue("id"), r.PathValue("responsibilityId")
	var updated domain.TriageResponsibility
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "triage_responsibility.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.TriageResponsibilities, func(item domain.TriageResponsibility) bool { return item.ID == id && item.TeamID == teamID })
		if index < 0 {
			return errNotFound
		}
		if err := validateTriageResponsibility(data, teamID, input, data.TriageResponsibilities[index].UserIDs); err != nil {
			return err
		}
		item := &data.TriageResponsibilities[index]
		before := *item
		item.Name, item.Mode, item.UserIDs, item.UpdatedAt = strings.TrimSpace(input.Name), input.Mode, slices.Clone(input.UserIDs), time.Now().UTC()
		if input.Enabled != nil {
			item.Enabled = *input.Enabled
		}
		if item.Cursor >= len(item.UserIDs) {
			item.Cursor = 0
		}
		updated = *item
		if unchangedEdit(before, updated) {
			updated = before
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteTriageResponsibility(w http.ResponseWriter, r *http.Request) {
	teamID, id := r.PathValue("id"), r.PathValue("responsibilityId")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "triage_responsibility.deleted", id, nil, func(data *domain.Bootstrap) error {
		if slices.ContainsFunc(data.TriageRoutingRules, func(rule domain.TriageRoutingRule) bool { return rule.TeamID == teamID && rule.ResponsibilityID == id }) {
			return fmt.Errorf("%w: responsibility is used by a routing rule", errConflict)
		}
		before := len(data.TriageResponsibilities)
		data.TriageResponsibilities = slices.DeleteFunc(data.TriageResponsibilities, func(item domain.TriageResponsibility) bool { return item.ID == id && item.TeamID == teamID })
		if len(data.TriageResponsibilities) == before {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) listTriageRules(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	teamID := r.PathValue("id")
	result := make([]domain.TriageRoutingRule, 0)
	for _, item := range data.TriageRoutingRules {
		if item.TeamID == teamID {
			result = append(result, item)
		}
	}
	slices.SortFunc(result, func(a, b domain.TriageRoutingRule) int { return a.Position - b.Position })
	writeJSON(w, http.StatusOK, result)
}

func validateTriageRule(data *domain.Bootstrap, teamID string, input triageRuleInput) error {
	if strings.TrimSpace(input.Name) == "" || !slices.ContainsFunc(data.TriageResponsibilities, func(item domain.TriageResponsibility) bool {
		return item.ID == input.ResponsibilityID && item.TeamID == teamID
	}) {
		return errInvalid
	}
	if input.Priority != nil && (*input.Priority < 0 || *input.Priority > 4) {
		return errInvalid
	}
	for _, labelID := range input.LabelIDs {
		if !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == labelID }) {
			return errInvalid
		}
	}
	return nil
}

func (s *server) createTriageRule(w http.ResponseWriter, r *http.Request) {
	var input triageRuleInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID := r.PathValue("id")
	var created domain.TriageRoutingRule
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "triage_rule.created", input, func(data *domain.Bootstrap) (string, error) {
		if err := validateTriageRule(data, teamID, input); err != nil {
			return "", err
		}
		now := time.Now().UTC()
		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		position := len(data.TriageRoutingRules)
		if input.Position != nil {
			position = *input.Position
		}
		created = domain.TriageRoutingRule{ID: idgen.New("triage_rule_"), TeamID: teamID, Name: strings.TrimSpace(input.Name), Position: position, Enabled: enabled, Conditions: input.Conditions, ResponsibilityID: input.ResponsibilityID, Priority: input.Priority, LabelIDs: slices.Clone(input.LabelIDs), CreatedAt: now, UpdatedAt: now}
		if created.Conditions == nil {
			created.Conditions = map[string]string{}
		}
		data.TriageRoutingRules = append(data.TriageRoutingRules, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateTriageRule(w http.ResponseWriter, r *http.Request) {
	var input triageRuleInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID, id := r.PathValue("id"), r.PathValue("ruleId")
	var updated domain.TriageRoutingRule
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "triage_rule.updated", id, input, func(data *domain.Bootstrap) error {
		if err := validateTriageRule(data, teamID, input); err != nil {
			return err
		}
		index := slices.IndexFunc(data.TriageRoutingRules, func(item domain.TriageRoutingRule) bool { return item.ID == id && item.TeamID == teamID })
		if index < 0 {
			return errNotFound
		}
		item := &data.TriageRoutingRules[index]
		before := *item
		item.Name, item.Conditions, item.ResponsibilityID, item.Priority, item.LabelIDs, item.UpdatedAt = strings.TrimSpace(input.Name), input.Conditions, input.ResponsibilityID, input.Priority, slices.Clone(input.LabelIDs), time.Now().UTC()
		if input.Enabled != nil {
			item.Enabled = *input.Enabled
		}
		if input.Position != nil {
			item.Position = *input.Position
		}
		updated = *item
		if unchangedEdit(before, updated) {
			updated = before
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteTriageRule(w http.ResponseWriter, r *http.Request) {
	teamID, id := r.PathValue("id"), r.PathValue("ruleId")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "triage_rule.deleted", id, nil, func(data *domain.Bootstrap) error {
		before := len(data.TriageRoutingRules)
		data.TriageRoutingRules = slices.DeleteFunc(data.TriageRoutingRules, func(item domain.TriageRoutingRule) bool { return item.ID == id && item.TeamID == teamID })
		if before == len(data.TriageRoutingRules) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func applyTriageRouting(data *domain.Bootstrap, issue *domain.Issue, now time.Time) {
	routeTriageIssue(data, issue, now, data.Viewer.ID)
}

func routeTriageIssue(data *domain.Bootstrap, issue *domain.Issue, now time.Time, initiator string) {
	settings := teamSettings(data, issue.Team.ID)
	if !settings.TriageEnabled {
		return
	}
	rules := make([]*domain.TriageRoutingRule, 0)
	for index := range data.TriageRoutingRules {
		if data.TriageRoutingRules[index].TeamID == issue.Team.ID && data.TriageRoutingRules[index].Enabled {
			rules = append(rules, &data.TriageRoutingRules[index])
		}
	}
	slices.SortFunc(rules, func(a, b *domain.TriageRoutingRule) int { return a.Position - b.Position })
	for _, rule := range rules {
		if !triageRuleMatches(*rule, *issue) {
			continue
		}
		respIndex := slices.IndexFunc(data.TriageResponsibilities, func(item domain.TriageResponsibility) bool {
			return item.ID == rule.ResponsibilityID && item.Enabled && len(item.UserIDs) > 0
		})
		if respIndex < 0 {
			continue
		}
		resp := &data.TriageResponsibilities[respIndex]
		readers := issueReaders(data, *issue, resp.UserIDs)
		userID := resp.UserIDs[0]
		if resp.Mode == "roundRobin" {
			// The rotation passes over people who are no longer members or
			// cannot open the issue.
			for range resp.UserIDs {
				userID = resp.UserIDs[resp.Cursor%len(resp.UserIDs)]
				resp.Cursor = (resp.Cursor + 1) % len(resp.UserIDs)
				if readers[userID] {
					break
				}
			}
			resp.UpdatedAt = now
		}
		if !readers[userID] {
			userID = ""
		}
		issue.Assignee = userByID(data, userID)
		if rule.Priority != nil {
			issue.Priority, issue.PriorityLabel = *rule.Priority, priorityLabel(*rule.Priority)
		}
		issue.Labels = append(issue.Labels, labelsByID(data, keepStrings(rule.LabelIDs, func(id string) bool { return !slicesContainsIssueLabel(issue.Labels, id) }))...)
		data.TriageAssignments = append(data.TriageAssignments, domain.TriageAssignment{ID: idgen.New("triage_assignment_"), IssueID: issue.ID, RuleID: rule.ID, ResponsibilityID: resp.ID, AssigneeID: userID, CreatedAt: now})
		applyTriageResponsibility(data, settings, issue, now, initiator)
		return
	}
	if issue.Assignee == nil && settings.TriageAction == "creator" && issueReaders(data, *issue, []string{issue.Creator.ID})[issue.Creator.ID] {
		issue.Assignee = userByID(data, issue.Creator.ID)
	}
	if issue.Assignee == nil && settings.TriageAction == "teamOwner" {
		owners := []string{}
		for _, member := range data.TeamMembers {
			if member.TeamID == issue.Team.ID && member.Role == "owner" {
				owners = append(owners, member.UserID)
			}
		}
		readers := issueReaders(data, *issue, owners)
		if index := slices.IndexFunc(owners, func(id string) bool { return readers[id] }); index >= 0 {
			issue.Assignee = userByID(data, owners[index])
		}
	}
	applyTriageResponsibility(data, settings, issue, now, initiator)
}

// triageResponsibilityActions are the team "When a new issue is added to triage"
// actions: the reference app's No action / Notify / Assign, plus Flow's earlier rule modes.
var triageResponsibilityActions = []string{"none", "notify", "assign", "creator", "teamOwner", "responsibility"}

// applyTriageResponsibility runs the team's triage responsibility for an issue
// entering triage: "assign" gives an unassigned issue to the chosen member and
// "notify" sends the chosen members a triage inbox notification. It only touches
// the incoming issue and appends notifications, so it stays scoped at any size.
func applyTriageResponsibility(data *domain.Bootstrap, settings domain.TeamSettings, issue *domain.Issue, now time.Time, initiator string) {
	if issue.State.Type != "backlog" || issue.TriagedAt != nil || len(settings.TriageActionUserIDs) == 0 {
		return
	}
	switch settings.TriageAction {
	case "assign":
		if id := settings.TriageActionUserIDs[0]; issue.Assignee == nil && issueReaders(data, *issue, []string{id})[id] {
			issue.Assignee = userByID(data, id)
		}
	case "notify":
		recipients := slices.DeleteFunc(slices.Clone(settings.TriageActionUserIDs), func(id string) bool { return id == initiator })
		readers := issueReaders(data, *issue, recipients)
		for _, recipientID := range recipients {
			if !readers[recipientID] {
				continue
			}
			preferences, ok := data.NotificationPreferences[recipientID]
			if !ok {
				preferences = defaultPreferences(recipientID)
			}
			if !preferences.Inbox.Enabled || !categoryEnabled(preferences.Inbox, "triage") {
				continue
			}
			notification := domain.Notification{ID: fmt.Sprintf("notification_triage_%s_%s", issue.ID, recipientID), RecipientID: recipientID, Type: "triage", Category: "triage", GroupKey: recipientID + ":" + issue.ID + ":triage", OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, SourceType: "issue", SourceID: issue.ID, IssueID: issue.ID, Actor: data.Viewer, CreatedAt: now, UpdatedAt: now}
			data.Notifications = append(data.Notifications, notification)
			enqueueNotificationDeliveries(data, notification, preferences)
		}
	}
}

func triageRuleMatches(rule domain.TriageRoutingRule, issue domain.Issue) bool {
	for key, expected := range rule.Conditions {
		switch key {
		case "titleContains":
			if !strings.Contains(strings.ToLower(issue.Title), strings.ToLower(expected)) {
				return false
			}
		case "creatorId":
			if issue.Creator.ID != expected {
				return false
			}
		case "priority":
			if strconv.Itoa(issue.Priority) != expected {
				return false
			}
		case "labelId":
			if !slices.ContainsFunc(issue.Labels, func(label domain.IssueLabel) bool { return label.ID == expected }) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type workflowInput struct {
	Name, Description, TeamID, Trigger, Schedule string
	Conditions                                   map[string]string       `json:"conditions"`
	Actions                                      []domain.WorkflowAction `json:"actions"`
	Enabled                                      *bool                   `json:"enabled,omitempty"`
	MaxAttempts                                  int                     `json:"maxAttempts,omitempty"`
	OwnerID                                      *string                 `json:"ownerId,omitempty"`
	TrustedSourceKeys                            *[]string               `json:"trustedSourceKeys,omitempty"`
}

func validateWorkflowInput(data *domain.Bootstrap, input workflowInput) (*time.Time, error) {
	if strings.TrimSpace(input.Name) == "" || !slices.Contains([]string{"manual", "schedule", "issueCreated"}, input.Trigger) || len(input.Actions) == 0 {
		return nil, errInvalid
	}
	if input.TeamID != "" && !teamExists(data, input.TeamID) {
		return nil, errInvalid
	}
	for _, action := range input.Actions {
		if !slices.Contains([]string{"notify", "assignIssue", "setIssuePriority", "addIssueLabel", "createIssue"}, action.Type) {
			return nil, fmt.Errorf("%w: unsupported workflow action %s", errInvalid, action.Type)
		}
	}
	if input.Trigger == "schedule" {
		next, err := nextWorkflowSchedule(input.Schedule, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		return &next, nil
	}
	return nil, nil
}

func (s *server) listWorkflowDefinitions(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	writeArrayPage(w, r, data.WorkflowDefinitions)
}
func (s *server) listWorkflowRuns(w http.ResponseWriter, r *http.Request) {
	var workspaceID string
	if !s.authDisabled {
		_, access, err := s.requestIssueQueryAccess(r)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
		workspaceID = access.WorkspaceID
	}
	offset, limit := arrayPageArgs(r)
	read, err := s.store.BeginWorkflowRunPage(r.Context(), workspaceKey(r), workspaceID, r.URL.Query().Get("workflowId"), offset, limit)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	defer read.Close()
	writeArrayPageHeaders(w, read.End, read.Total)
	writeJSON(w, http.StatusOK, read.Items)
}

func (s *server) createWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	var input workflowInput
	if !decodeJSON(w, r, &input) {
		return
	}
	var created domain.WorkflowDefinition
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "workflow_definition.created", input, func(data *domain.Bootstrap) (string, error) {
		next, err := validateWorkflowInput(data, input)
		if err != nil {
			return "", err
		}
		now := time.Now().UTC()
		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		max := input.MaxAttempts
		if max < 1 {
			max = 3
		}
		ownerID := data.Viewer.ID
		if input.OwnerID != nil && strings.TrimSpace(*input.OwnerID) != "" {
			ownerID = strings.TrimSpace(*input.OwnerID)
		}
		if userByID(data, ownerID) == nil {
			return "", fmt.Errorf("%w: owner not found", errInvalid)
		}
		created = domain.WorkflowDefinition{ID: idgen.New("workflow_"), Name: strings.TrimSpace(input.Name), Description: strings.TrimSpace(input.Description), TeamID: input.TeamID, Trigger: input.Trigger, Schedule: strings.TrimSpace(input.Schedule), Conditions: input.Conditions, Actions: input.Actions, Enabled: enabled, MaxAttempts: max, NextRunAt: next, CreatorID: data.Viewer.ID, OwnerID: ownerID, CreatedAt: now, UpdatedAt: now}
		if input.TrustedSourceKeys != nil {
			created.TrustedSourceKeys = slices.Clone(*input.TrustedSourceKeys)
		}
		if created.Conditions == nil {
			created.Conditions = map[string]string{}
		}
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	var input workflowInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.WorkflowDefinition
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "workflow_definition.updated", id, input, func(data *domain.Bootstrap) error {
		next, err := validateWorkflowInput(data, input)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(data.WorkflowDefinitions, func(item domain.WorkflowDefinition) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		item := &data.WorkflowDefinitions[index]
		before := *item
		item.Name, item.Description, item.TeamID, item.Trigger, item.Schedule, item.Conditions, item.Actions, item.MaxAttempts, item.NextRunAt, item.UpdatedAt = strings.TrimSpace(input.Name), strings.TrimSpace(input.Description), input.TeamID, input.Trigger, strings.TrimSpace(input.Schedule), input.Conditions, input.Actions, max(1, input.MaxAttempts), next, time.Now().UTC()
		if input.Enabled != nil {
			item.Enabled = *input.Enabled
		}
		if input.OwnerID != nil {
			ownerID := strings.TrimSpace(*input.OwnerID)
			if ownerID == "" {
				ownerID = item.CreatorID
			}
			if userByID(data, ownerID) == nil {
				return fmt.Errorf("%w: owner not found", errInvalid)
			}
			item.OwnerID = ownerID
		}
		if item.OwnerID == "" {
			item.OwnerID = item.CreatorID
		}
		if input.TrustedSourceKeys != nil {
			item.TrustedSourceKeys = slices.Clone(*input.TrustedSourceKeys)
		}
		if item.MaxAttempts < before.MaxAttempts {
			for i := range data.WorkflowRuns {
				run := &data.WorkflowRuns[i]
				if run.WorkflowID == id && run.NextRetryAt != nil && workflowOccurrenceAttempt(*run) >= item.MaxAttempts {
					run.NextRetryAt = nil
				}
			}
		}
		updated = *item
		// The next run is recomputed from the schedule on every save; with the
		// schedule unchanged the stored one stands.
		if unchangedEdit(before, updated, "NextRunAt") {
			updated = before
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}
func (s *server) deleteWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "workflow_definition.deleted", id, nil, func(data *domain.Bootstrap) error {
		before := len(data.WorkflowDefinitions)
		data.WorkflowDefinitions = slices.DeleteFunc(data.WorkflowDefinitions, func(item domain.WorkflowDefinition) bool { return item.ID == id })
		if before == len(data.WorkflowDefinitions) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}
func (s *server) runWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	run, err := s.executeWorkflow(r.Context(), workspaceKey(r), r.PathValue("id"), "manual", "", "")
	respondMutation(w, err, http.StatusAccepted, run)
}

type workflowAlreadySucceededError struct{}

func (workflowAlreadySucceededError) Error() string { return "This workflow run has already succeeded" }
func (workflowAlreadySucceededError) Unwrap() error { return errConflict }

func (s *server) retryWorkflowRun(w http.ResponseWriter, r *http.Request) {
	var prior domain.WorkflowRun
	read, ok, err := s.store.BeginInstalledMetadataRead(r.Context(), workspaceKey(r))
	if err == nil && ok {
		data, access, accessErr := s.requestIssueQueryAccess(r)
		if err = accessErr; err == nil {
			query := store.IssueRecordQuery{Workspace: data.Workspace.URLKey}
			if !s.authDisabled {
				query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, data, access)
			}
			prior, err = read.WorkflowRetry(r.Context(), r.PathValue("runId"), data, query)
		}
		read.Close()
	}
	if writeAuthorizationReadFailure(w, r, err) {
		setCreateReceiptRefused(w, !store.MayHaveCommitted(err))
		return
	}
	if prior.ID == "" {
		writeError(w, http.StatusNotFound, "workflow run not found")
		return
	}
	if prior.Status == "succeeded" {
		writeError(w, http.StatusConflict, workflowAlreadySucceededError{}.Error())
		return
	}
	run, err := s.runWorkflow(r.Context(), workspaceKey(r), prior.WorkflowID, "retry", prior.ResourceType, prior.ResourceID, false, firstNonEmpty(prior.Output["occurrenceId"], prior.ID))
	respondMutation(w, err, http.StatusAccepted, run)
}

func (s *server) executeWorkflow(ctx context.Context, key, id, trigger, resourceType, resourceID string) (domain.WorkflowRun, error) {
	return s.runWorkflow(ctx, key, id, trigger, resourceType, resourceID, false)
}

func workflowOccurrenceAttempt(run domain.WorkflowRun) int {
	if n, err := strconv.Atoi(run.Output["occurrenceAttempt"]); err == nil && n > 0 {
		return n
	}
	// Older runs counted unrelated history. A manual or scheduled start
	// always begins its own occurrence, even when the history number is high.
	if run.Trigger == "manual" || run.Trigger == "schedule" {
		return 1
	}
	return run.Attempt
}

// errWorkflowNotDue: the scheduler found a definition or retry due in its
// snapshot, but another replica already ran it.
var errWorkflowNotDue = errors.New("workflow is no longer due")
var errScheduleConsumed = errors.New("scheduled occurrence already completed")

// runWorkflow runs a workflow definition. dueOnly (the scheduler) re-checks
// inside the serialized workspace write that the scheduled run or retry is
// still due, so replicas polling the same workspace run it once.
func (s *server) runWorkflow(ctx context.Context, key, id, trigger, resourceType, resourceID string, dueOnly bool, occurrence ...string) (domain.WorkflowRun, error) {
	var run domain.WorkflowRun
	var requested string
	if len(occurrence) != 0 {
		requested = occurrence[0]
	}
	if trigger == "retry" {
		ctx = store.WithWorkflowRetryOccurrence(ctx, requested)
	}
	mutate := func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.WorkflowDefinitions, func(item domain.WorkflowDefinition) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		definition := &data.WorkflowDefinitions[index]
		if !definition.Enabled && trigger != "manual" {
			return errInvalid
		}
		now := time.Now().UTC()
		if dueOnly && trigger == "schedule" && (definition.NextRunAt == nil || definition.NextRunAt.After(now)) {
			return errWorkflowNotDue
		}
		if dueOnly && trigger == "schedule" && definition.LastRunAt != nil && !definition.NextRunAt.After(*definition.LastRunAt) {
			return errScheduleConsumed
		}
		attempt, occurrenceAttempt := 1, 1 // History numbering spans independent runs.
		var prior domain.WorkflowRun
		for i := len(data.WorkflowRuns) - 1; i >= 0; i-- {
			if requested != "" && firstNonEmpty(data.WorkflowRuns[i].Output["occurrenceId"], data.WorkflowRuns[i].ID) != requested {
				continue
			}
			if data.WorkflowRuns[i].WorkflowID == id {
				if dueOnly && trigger == "retry" && (data.WorkflowRuns[i].Status != "failed" || data.WorkflowRuns[i].NextRetryAt == nil || data.WorkflowRuns[i].NextRetryAt.After(now)) {
					return errWorkflowNotDue
				}
				prior = data.WorkflowRuns[i]
				attempt = prior.Attempt + 1
				if trigger == "retry" && data.WorkflowRuns[i].Status == "failed" && data.WorkflowRuns[i].NextRetryAt != nil {
					data.WorkflowRuns[i].NextRetryAt = nil
				}
				break
			}
		}
		run = domain.WorkflowRun{ID: idgen.New("workflow_run_"), WorkflowID: id, Trigger: trigger, ResourceType: resourceType, ResourceID: resourceID, Status: "running", Attempt: attempt, Output: map[string]string{}, ScheduledAt: now, StartedAt: now}
		if trigger == "retry" {
			if dueOnly && prior.WorkflowID == "" {
				return errWorkflowNotDue
			}
			receipt := prior.Output["occurrenceId"]
			if requested != "" {
				receipt = firstNonEmpty(receipt, prior.ID)
			}
			if requested != "" && prior.Status == "succeeded" {
				return workflowAlreadySucceededError{}
			}
			if len(occurrence) != 0 && requested != receipt ||
				(len(occurrence) != 0 || receipt != "") && (prior.Status != "failed" || prior.ResourceType != resourceType || prior.ResourceID != resourceID) {
				return errConflict
			}
			used := workflowOccurrenceAttempt(prior)
			if dueOnly && used >= definition.MaxAttempts {
				return errWorkflowNotDue
			}
			occurrenceAttempt = used + 1
			maps.Copy(run.Output, prior.Output)
			delete(run.Output, "occurrenceAttempt")
			if requested != "" {
				run.Output["occurrenceId"] = requested
			} else if dueOnly && receipt == "" && prior.ID != "" {
				run.Output["occurrenceId"] = prior.ID
			}
		}
		execErr := applyWorkflowActions(data, *definition, &run, !dueOnly, prior.CompletedAt)
		done := time.Now().UTC()
		run.CompletedAt = &done
		definition.UpdatedAt = done
		if definition.Trigger != "schedule" || trigger != "retry" {
			definition.LastRunAt = &done
			if definition.Trigger == "schedule" {
				advanceWorkflowSchedule(definition, done)
			}
		}
		if execErr != nil {
			run.Status = "failed"
			run.Error = execErr.Error()
			definition.LastRunStatus = "failed"
			definition.ConsecutiveErr++
			run.Output["occurrenceAttempt"] = strconv.Itoa(occurrenceAttempt)
			if occurrenceAttempt < definition.MaxAttempts {
				retry := done.Add(time.Duration(1<<min(occurrenceAttempt, 6)) * time.Minute)
				run.NextRetryAt = &retry
			}
		} else {
			run.Status = "succeeded"
			definition.LastRunStatus = "succeeded"
			definition.ConsecutiveErr = 0
		}
		data.WorkflowRuns = append(data.WorkflowRuns, run)
		if len(data.WorkflowRuns) > 500 {
			data.WorkflowRuns = data.WorkflowRuns[len(data.WorkflowRuns)-500:]
		}
		return nil
	}
	payload := map[string]string{"trigger": trigger}
	ctx, finish := beginMetadataOutputReads(ctx)
	defer finish()
	if dueOnly && trigger == "schedule" && resourceType == "" && resourceID == "" {
		item := store.WorkflowScheduleItem{WorkflowID: id, Trigger: trigger}
		if handled, err := s.store.TryScheduledNotify(ctx, key, item, mutate); handled {
			return run, err
		}
	}
	err := s.store.MutateWorkflowRun(ctx, key, id, resourceType, resourceID, payload, mutate)
	return run, err
}

// applyWorkflowActions runs a workflow's actions. started says that a person
// caused the run; the scheduler has none, so nobody follows what it creates.
func applyWorkflowActions(data *domain.Bootstrap, definition domain.WorkflowDefinition, run *domain.WorkflowRun, started bool, priorCompletion *time.Time) (err error) {
	var issue *domain.Issue
	if run.ResourceType == "issue" && run.ResourceID != "" {
		issue, _ = issueByID(data, run.ResourceID)
	}
	ordinal := map[string]int{}
	completed := map[string]string{}
	occurrence := firstNonEmpty(run.Output["occurrenceId"], run.ID)
	// Newer runs pair every completed step with an action hash.
	var steps, hashes bool
	for key, value := range run.Output {
		if value == occurrence && strings.Contains(key, ":") {
			steps = true
			hashes = hashes || strings.HasPrefix(key, "action:")
		}
	}
	ordinalOnly := steps && !hashes
	if ordinalOnly && (priorCompletion == nil || definition.UpdatedAt.After(*priorCompletion) || run.Output["reviewRequired"] == occurrence) {
		run.Output["reviewRequired"] = occurrence
		return errors.New("Workflow needs review. Completed actions were not repeated.")
	}
	defer func() {
		if err != nil {
			run.Output["occurrenceId"] = occurrence
			maps.Copy(run.Output, completed)
		}
	}()
	for _, action := range definition.Actions {
		ordinal[action.Type]++
		step := action.Type + ":" + strconv.Itoa(ordinal[action.Type])
		body, _ := json.Marshal(action)
		key := fmt.Sprintf("action:%x", sha256.Sum256(body))
		ordinal[key]++
		receipt := key + ":" + strconv.Itoa(ordinal[key])
		if run.Output[receipt] == occurrence || ordinalOnly && run.Output[step] == occurrence {
			completed[receipt] = occurrence
			continue
		}
		switch action.Type {
		case "notify":
			if run.ResourceType == "issue" && run.ResourceID != "" && issue == nil {
				continue
			}
			recipient := action.Config["recipientId"]
			if recipient == "" {
				recipient = definition.CreatorID
			}
			if userByID(data, recipient) == nil || formerMember(data, recipient) {
				return fmt.Errorf("notification recipient no longer exists")
			}
			if issue != nil && !issueReaders(data, *issue, []string{recipient})[recipient] {
				continue
			}
			now := time.Now().UTC()
			data.Notifications = append(data.Notifications, domain.Notification{ID: idgen.New("notification_workflow_"), RecipientID: recipient, Type: "workflow", SourceType: "workflow", SourceID: definition.ID, IssueID: run.ResourceID, Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + definition.ID, OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, CreatedAt: now, UpdatedAt: now})
		case "assignIssue":
			if issue == nil {
				return fmt.Errorf("assignIssue requires an issue trigger")
			}
			user := userByID(data, action.Config["userId"])
			if user == nil || formerMember(data, user.ID) {
				return fmt.Errorf("workflow assignee no longer exists")
			}
			issue.Assignee = user
			issue.UpdatedAt = time.Now().UTC()
		case "setIssuePriority":
			if issue == nil {
				return fmt.Errorf("setIssuePriority requires an issue trigger")
			}
			priority, err := strconv.Atoi(action.Config["priority"])
			if err != nil || priority < 0 || priority > 4 {
				return fmt.Errorf("invalid priority")
			}
			issue.Priority, issue.PriorityLabel = priority, priorityLabel(priority)
			issue.UpdatedAt = time.Now().UTC()
		case "addIssueLabel":
			if issue == nil {
				return fmt.Errorf("addIssueLabel requires an issue trigger")
			}
			labels := labelsByID(data, []string{action.Config["labelId"]})
			if len(labels) == 0 {
				return fmt.Errorf("workflow label no longer exists")
			}
			if !slices.ContainsFunc(issue.Labels, func(item domain.IssueLabel) bool { return item.ID == labels[0].ID }) {
				issue.Labels = append(issue.Labels, labels[0])
			}
		case "createIssue":
			teamID := action.Config["teamId"]
			teamIndex := slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == teamID })
			if teamIndex < 0 {
				return fmt.Errorf("workflow team no longer exists")
			}
			number := nextIssueNumber(data.Issues)
			settings := teamSettings(data, teamID)
			state := stateForTeam(data, teamID, settings.DefaultStateID)
			if state == nil {
				return fmt.Errorf("workflow team has no default state")
			}
			now := time.Now().UTC()
			created := domain.Issue{ID: fmt.Sprintf("issue_%d", number), Version: 1, Identifier: fmt.Sprintf("%s-%d", data.Teams[teamIndex].Key, number), Number: number, Title: strings.TrimSpace(action.Config["title"]), Priority: settings.DefaultPriority, PriorityLabel: priorityLabel(settings.DefaultPriority), SortOrder: float64(number), CreatedAt: now, UpdatedAt: now, Team: data.Teams[teamIndex], State: *state, Creator: data.Viewer, Labels: []domain.IssueLabel{}, SubscriberIDs: []string{data.Viewer.ID}, Reactions: map[string][]string{}, SubIssueIDs: []string{}, Relations: []domain.IssueRelation{}, Attachments: []domain.Attachment{}}
			if created.Title == "" {
				return fmt.Errorf("createIssue title is required")
			}
			if !started {
				created.SubscriberIDs = []string{}
			}
			data.Issues = append([]domain.Issue{created}, data.Issues...)
			if issue != nil {
				// Later actions target the original issue in the new slice.
				issue, _ = issueByID(data, run.ResourceID)
			}
			run.Output["issueId"] = created.ID
		}
		completed[step] = occurrence
		completed[receipt] = occurrence
	}
	return nil
}

func applyTriggeredWorkflows(data *domain.Bootstrap, trigger, resourceType, resourceID string) {
	for index := range data.WorkflowDefinitions {
		definition := &data.WorkflowDefinitions[index]
		if !definition.Enabled || definition.Trigger != trigger {
			continue
		}
		if definition.TeamID != "" && resourceType == "issue" {
			issue, err := issueByID(data, resourceID)
			if err != nil || issue.Team.ID != definition.TeamID {
				continue
			}
		}
		if !workflowConditionsMatch(data, *definition, resourceType, resourceID) {
			continue
		}
		now := time.Now().UTC()
		run := domain.WorkflowRun{ID: fmt.Sprintf("workflow_run_%s_%d", idgen.Stamp(), index), WorkflowID: definition.ID, Trigger: trigger, ResourceType: resourceType, ResourceID: resourceID, Status: "running", Attempt: 1, Output: map[string]string{}, ScheduledAt: now, StartedAt: now}
		err := applyWorkflowActions(data, *definition, &run, true, nil)
		done := time.Now().UTC()
		run.CompletedAt = &done
		definition.LastRunAt = &done
		if err != nil {
			run.Status = "failed"
			run.Error = err.Error()
			definition.LastRunStatus = "failed"
			definition.ConsecutiveErr++
		} else {
			run.Status = "succeeded"
			definition.LastRunStatus = "succeeded"
			definition.ConsecutiveErr = 0
		}
		data.WorkflowRuns = append(data.WorkflowRuns, run)
	}
}

func workflowConditionsMatch(data *domain.Bootstrap, definition domain.WorkflowDefinition, resourceType, resourceID string) bool {
	if len(definition.Conditions) == 0 {
		return true
	}
	if resourceType != "issue" {
		return false
	}
	issue, err := issueByID(data, resourceID)
	if err != nil {
		return false
	}
	match := func(field, operator string, value any) bool {
		expected := fmt.Sprint(value)
		var matched bool
		switch field {
		case "teamId":
			matched = automationOperandMatches(value, func(id string) bool { return id != "" && id == issue.Team.ID })
		case "team":
			matched = automationTeamMatches(issue.Team, value)
		case "priority":
			matched = strconv.Itoa(issue.Priority) == expected
		case "stateId":
			matched = issue.State.ID == expected
		case "labelId", "labels", "labelIds", "label":
			return automationLabelFilterMatches(issue.Labels, value, operator, false)
		case "titleContains":
			matched = strings.Contains(strings.ToLower(issue.Title), strings.ToLower(expected))
		default:
			return false
		}
		return matched != negativeAutomationFilter(operator)
	}
	for key, expected := range definition.Conditions {
		switch {
		case workflowFilterField(key):
			if !workflowFilterMatches(key, workflowParamValue(expected), match) {
				return false
			}
		case workflowLabelField(key):
			if !match(key, "is", workflowParamValue(expected)) {
				return false
			}
		default:
			if !match(key, "is", expected) {
				return false
			}
		}
	}
	return true
}

func advanceWorkflowSchedule(d *domain.WorkflowDefinition, after time.Time) {
	next, err := nextWorkflowSchedule(d.Schedule, after)
	if err != nil {
		d.Enabled, d.NextRunAt = false, nil
		return
	}
	d.NextRunAt = &next
}

func nextWorkflowSchedule(schedule string, after time.Time) (time.Time, error) {
	value := strings.TrimSpace(strings.ToLower(schedule))
	switch value {
	case "@hourly":
		return after.Truncate(time.Hour).Add(time.Hour), nil
	case "@daily":
		return time.Date(after.Year(), after.Month(), after.Day()+1, 0, 0, 0, 0, time.UTC), nil
	case "@weekly":
		day := time.Date(after.Year(), after.Month(), after.Day(), 0, 0, 0, 0, time.UTC)
		return day.AddDate(0, 0, 7-int(day.Weekday())), nil
	}
	if strings.HasPrefix(value, "@every ") {
		duration, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(value, "@every ")))
		if err != nil || duration < time.Minute {
			return time.Time{}, fmt.Errorf("%w: schedule interval must be at least one minute", errInvalid)
		}
		return after.Add(duration), nil
	}
	parts := strings.Fields(value)
	if len(parts) != 5 {
		return time.Time{}, fmt.Errorf("%w: schedule must be a five-field cron expression", errInvalid)
	}
	// Evaluate each field once per possible value, including the weekday
	// constraint on a specific day of the month.
	noDate := fmt.Errorf("%w: schedule has no occurrence", errInvalid)
	var values [5][]int
	for i, bounds := range [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}} {
		for n := bounds[0]; n <= bounds[1]; n++ {
			if cronField(parts[i], n, bounds[0], bounds[1]) {
				values[i] = append(values[i], n)
			}
		}
		if len(values[i]) == 0 {
			return time.Time{}, noDate
		}
	}
	minutes, hours, days, months, weekdays := values[0], values[1], values[2], values[3], values[4]
	// Even in a leap year, some months have no eligible day.
	months = slices.DeleteFunc(months, func(m int) bool {
		return days[0] > time.Date(2000, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	})
	if len(months) == 0 {
		return time.Time{}, noDate
	}
	first := after.Truncate(time.Minute).Add(time.Minute)
	startYear, startMonth, startDay := first.Date()
	// The Gregorian calendar repeats every 400 years. Visit only selected
	// months and days, and check the clock only on a matching date.
	for year := startYear; year <= startYear+400; year++ {
		for _, month := range months {
			if year == startYear && month < int(startMonth) {
				continue
			}
			currentMonth := year == startYear && month == int(startMonth)
			for _, day := range days {
				if currentMonth && day < startDay {
					continue
				}
				date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, first.Location())
				if date.Day() != day {
					break
				}
				if !slices.Contains(weekdays, int(date.Weekday())) {
					continue
				}
				if currentMonth && day == startDay {
					date = first
				}
				if next, ok := workflowTimeOnDay(date, hours, minutes); ok {
					return next, nil
				}
			}
		}
	}
	return time.Time{}, noDate
}

// Start at the first eligible minute of the day. Each later hour starts
// at minute zero, so only the first allowed minute in that hour can win.
func workflowTimeOnDay(start time.Time, hours, minutes []int) (time.Time, bool) {
	for t := start; t.Day() == start.Day(); t = t.Add(time.Duration(60-t.Minute()) * time.Minute) {
		if !slices.Contains(hours, t.Hour()) {
			continue
		}
		i, _ := slices.BinarySearch(minutes, t.Minute())
		if i < len(minutes) {
			return t.Add(time.Duration(minutes[i]-t.Minute()) * time.Minute), true
		}
	}
	return time.Time{}, false
}

func cronField(expression string, value, minValue, maxValue int) bool {
	for _, part := range strings.Split(expression, ",") {
		step := 1
		base := part
		if pair := strings.SplitN(part, "/", 2); len(pair) == 2 {
			parsed, err := strconv.Atoi(pair[1])
			if err != nil || parsed < 1 {
				return false
			}
			step = parsed
			base = pair[0]
		}
		low, high := minValue, maxValue
		if base != "*" {
			if pair := strings.SplitN(base, "-", 2); len(pair) == 2 {
				var e1, e2 error
				low, e1 = strconv.Atoi(pair[0])
				high, e2 = strconv.Atoi(pair[1])
				if e1 != nil || e2 != nil {
					return false
				}
			} else {
				parsed, err := strconv.Atoi(base)
				if err != nil {
					return false
				}
				low, high = parsed, parsed
			}
		}
		if value >= low && value <= high && (value-low)%step == 0 {
			return true
		}
	}
	return false
}

func (s *server) startWorkflowScheduler() {
	if !s.workflowSchedulerStarted.CompareAndSwap(false, true) {
		return
	}
	s.goWorker(func(lifetime context.Context) {
		ticker := time.NewTicker(workflowScheduleInterval)
		defer ticker.Stop()
		ctx := s.coldWorkerContext(lifetime)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			// Hand the lock back just before the leader's next tick, so a
			// replica that starts its tick then can take over.
			s.electedWorkflowScheduleTick(ctx, workflowScheduleInterval-time.Second, func() { s.boundedWorkflowScheduleTick(ctx, time.Now().UTC()) })
		}
	})
}

func (s *server) receiveEmailIntake(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	token := r.PathValue("token")
	var input struct {
		MessageID, From, Subject, Text string
		Attachments                    []string `json:"attachments"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.MessageID = strings.TrimSpace(input.MessageID)
	input.From, input.Subject = strings.TrimSpace(input.From), strings.TrimSpace(input.Subject)
	if input.MessageID == "" || input.Subject == "" || len(input.MessageID) > 512 || len(input.Subject) > 1000 || len(input.Text) > 1<<20 || len(input.Attachments) > 50 {
		writeError(w, http.StatusBadRequest, "messageId and subject are required")
		return
	}
	if input.From != "" {
		if _, err := mail.ParseAddress(input.From); err != nil || len(input.From) > 320 {
			writeError(w, http.StatusBadRequest, "from must be a valid email address")
			return
		}
	}
	for _, attachment := range input.Attachments {
		parsed, err := url.ParseRequestURI(strings.TrimSpace(attachment))
		if err != nil || parsed.Host == "" || !slices.Contains([]string{"http", "https"}, parsed.Scheme) || len(attachment) > 2048 {
			writeError(w, http.StatusBadRequest, "attachments must be valid http or https URLs")
			return
		}
	}
	var created domain.Issue
	duplicate := false
	key := ""
	tokenHash := []byte(secretHash(token))
	var readErr error
	for _, workspaceKey := range s.store.WorkspaceKeys() {
		data, ok, err := s.store.WorkspaceMetadataFieldsContext(r.Context(), workspaceKey, "emailIntakeAddresses")
		if lookupReadFailed(&readErr, err) || !ok {
			continue
		}
		for _, address := range data.EmailIntakeAddresses {
			valid := subtle.ConstantTimeCompare([]byte(address.InboundTokenHash), tokenHash) == 1
			for _, alias := range address.Aliases {
				if alias.ExpiresAt.After(time.Now().UTC()) && subtle.ConstantTimeCompare([]byte(alias.TokenHash), tokenHash) == 1 {
					valid = true
				}
			}
			if address.Enabled && address.VerificationState == "verified" && valid {
				key = workspaceKey
				break
			}
		}
		if key != "" {
			break
		}
	}
	if key == "" {
		if writeStoreReadUnavailable(w, readErr) {
			return
		}
		writeError(w, http.StatusUnauthorized, "invalid or unverified intake address")
		return
	}
	// Remove identity before constructing the persisted event payload as well as
	// the intake record. The message body is retained as submitted.
	// Customer matching reads the sender before the personal-info reduction
	// below; only the matched customer is stored, never the address.
	senderEmail := ""
	if sender, err := mail.ParseAddress(input.From); err == nil {
		senderEmail = sender.Address
	}
	if metadata, ok := s.store.WorkspaceSettingsMetadata(key); ok && (metadata.WorkspaceSettings.ReduceSupportPersonalInfo || metadata.WorkspaceSettings.HIPAACompliance) {
		input.From = ""
	}
	// Only a redelivered message's issue is read; the new issue is created.
	ctx := issueCreationScope(r.Context(), func(data domain.Bootstrap) store.MutationScope {
		scope := store.MutationScope{}
		for _, message := range data.EmailIntakeMessages {
			if message.MessageID == input.MessageID {
				scope.IssueIDs = append(scope.IssueIDs, message.IssueID)
			}
		}
		return scope
	})
	ctx, postCommit := store.WithPostCommitPlan(ctx, "email_intake.received")
	err := s.store.MutateWorkspaceWithAggregate(ctx, key, "email_intake.received", input, func(data *domain.Bootstrap) (string, error) {
		postCommit.Reset()
		if existing := slices.IndexFunc(data.EmailIntakeMessages, func(item domain.EmailIntakeMessage) bool { return item.MessageID == input.MessageID }); existing >= 0 {
			if issue, e := issueByID(data, data.EmailIntakeMessages[existing].IssueID); e == nil {
				created = *issue
				duplicate = true
				return created.ID, nil
			}
			return "", errConflict
		}
		addressIndex := slices.IndexFunc(data.EmailIntakeAddresses, func(item domain.EmailIntakeAddress) bool {
			if !item.Enabled || item.VerificationState != "verified" {
				return false
			}
			if subtle.ConstantTimeCompare([]byte(item.InboundTokenHash), tokenHash) == 1 {
				return true
			}
			return slices.ContainsFunc(item.Aliases, func(alias domain.EmailIntakeAlias) bool {
				return alias.ExpiresAt.After(time.Now().UTC()) && subtle.ConstantTimeCompare([]byte(alias.TokenHash), tokenHash) == 1
			})
		})
		if addressIndex < 0 {
			return "", errNotFound
		}
		address := data.EmailIntakeAddresses[addressIndex]
		teamID := address.TeamID
		var template *domain.IssueTemplate
		templateID := ""
		if address.TemplateID != "" {
			// Issues land in the address's team. A template of another team
			// (configured before this was enforced, or moved since) is not
			// applied: it would create the issue, with its properties, in a
			// team the address's managers may not reach.
			if index := slices.IndexFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool { return item.ID == address.TemplateID }); index >= 0 && emailIntakeTemplateFits(data.IssueTemplates[index], teamID) {
				template = &data.IssueTemplates[index]
				templateID = template.ID
			}
		}
		teamIndex := slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == teamID })
		if teamIndex < 0 {
			return "", errNotFound
		}
		settings := teamSettings(data, teamID)
		state := stateForTeam(data, teamID, settings.DefaultStateID)
		priority := settings.DefaultPriority
		if template != nil {
			if templateState := stateForTeam(data, teamID, template.StateID); template.StateID != "" && templateState != nil {
				state = templateState
			}
			priority = template.Priority
		}
		if state == nil {
			return "", errInvalid
		}
		now := time.Now().UTC()
		number := max(data.NextIssueNumber, nextIssueNumber(data.Issues))
		description := strings.TrimSpace(input.Text)
		if len(input.Attachments) > 0 {
			description += "\n\nAttachments:\n- " + strings.Join(input.Attachments, "\n- ")
		}
		// Nobody signed in, so nobody follows the issue yet: the last person to
		// edit the workspace may not even see this team.
		// The email subject and body always override the template's title and description.
		created = domain.Issue{ID: fmt.Sprintf("issue_%d", number), Version: 1, Identifier: fmt.Sprintf("%s-%d", data.Teams[teamIndex].Key, number), Number: number, Title: strings.TrimSpace(input.Subject), Description: description, Priority: priority, PriorityLabel: priorityLabel(priority), SortOrder: float64(number), CreatedAt: now, UpdatedAt: now, Team: data.Teams[teamIndex], State: *state, Creator: data.Viewer, Labels: []domain.IssueLabel{}, SubscriberIDs: []string{}, Reactions: map[string][]string{}, SubIssueIDs: []string{}, Relations: []domain.IssueRelation{}, Attachments: []domain.Attachment{}}
		if template != nil {
			update := domain.IssueUpdateInput{}
			if template.AssigneeID != "" {
				update.AssigneeID = &template.AssigneeID
			}
			if template.ProjectID != "" {
				update.ProjectID = &template.ProjectID
			}
			if len(template.LabelIDs) > 0 {
				labelIDs := slices.Clone(template.LabelIDs)
				update.LabelIDs = &labelIDs
			}
			if _, err := applyUpdate(data, &created, update); err != nil {
				return "", err
			}
		}
		// Nobody in the workspace initiated this delivery. Every designated
		// reader can receive the triage notice, including the stored viewer.
		routeTriageIssue(data, &created, now, "")
		data.Issues = append([]domain.Issue{created}, data.Issues...)
		data.EmailIntakeMessages = append(data.EmailIntakeMessages, domain.EmailIntakeMessage{ID: idgen.New("email_message_"), AddressID: address.ID, MessageID: input.MessageID, From: input.From, Subject: input.Subject, IssueID: created.ID, Status: "processed", ReceivedAt: now, ProcessedAt: &now})
		requester := domain.User{ID: "email_requester", Name: "Email requester", DisplayName: "Email requester"}
		if !data.WorkspaceSettings.ReduceSupportPersonalInfo && !data.WorkspaceSettings.HIPAACompliance && input.From != "" {
			if sender, err := mail.ParseAddress(input.From); err == nil {
				requester.Email = sender.Address
				requester.Name = sender.Name
				requester.DisplayName = sender.Name
				if requester.DisplayName == "" {
					requester.DisplayName = sender.Address
				}
			}
		}
		if address.Type == "asks" || slices.ContainsFunc(data.WorkspaceSettings.FeatureSettings.AsksEmailAddresses, func(value string) bool { return strings.EqualFold(value, address.Address) }) {
			data.Asks = append(data.Asks, domain.Ask{ID: idgen.New("ask_email_"), Title: created.Title, Body: created.Description, Source: "email", TeamID: teamID, TemplateID: templateID, Requester: requester, Status: "approved", IssueID: created.ID, Approvals: []domain.AskApproval{}, CreatedAt: now, UpdatedAt: now})
		}
		// "Link incoming emails as customer requests": attach the email to the
		// customer whose domain matches the sender.
		if address.CustomerRequestsEnabled && customerRequestsFeatureEnabled(data) && senderEmail != "" {
			if customer, ok := customerForEmailSender(data, senderEmail); ok {
				data.CustomerRequests = append([]domain.CustomerRequest{{ID: idgen.New("customer_request_email_"), CustomerID: customer.ID, Body: created.Description, Source: "email", Creator: requester, IssueID: created.ID, Attachments: []domain.Attachment{}, CreatedAt: now, UpdatedAt: now}}, data.CustomerRequests...)
			}
		}
		s.stageTriageWork(postCommit, r, data, []domain.Issue{created})
		return created.ID, nil
	})
	status := http.StatusCreated
	if duplicate {
		status = http.StatusOK
	}
	if !writeReceiverConflict(w, err) {
		respondMutation(w, err, status, created)
	}
}

type pushSubscriptionInput struct{ Endpoint, P256DH, Auth string }

func (s *server) listPushSubscriptions(w http.ResponseWriter, r *http.Request) {
	var data domain.Bootstrap
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
		data.Viewer = authUser(r)
		var err error
		data.PushSubscriptions, err = read.ViewerPushSubscriptions(r.Context(), workspaceKey(r), data.Viewer.ID)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
	} else {
		data = s.workspaceData(r)
	}
	result := make([]domain.PushSubscription, 0)
	for _, item := range data.PushSubscriptions {
		if item.UserID == data.Viewer.ID {
			item.P256DH, item.Auth = "", ""
			result = append(result, item)
		}
	}
	s.writeIssueRead(w, r, result)
}
func (s *server) createPushSubscription(w http.ResponseWriter, r *http.Request) {
	var input pushSubscriptionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if !strings.HasPrefix(input.Endpoint, "https://") || input.P256DH == "" || input.Auth == "" {
		writeError(w, http.StatusBadRequest, "valid endpoint and browser keys are required")
		return
	}
	viewerID := s.workspaceData(r).Viewer.ID
	var created domain.PushSubscription
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "push_subscription.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		index := slices.IndexFunc(data.PushSubscriptions, func(item domain.PushSubscription) bool {
			return item.UserID == viewerID && item.Endpoint == input.Endpoint
		})
		if index >= 0 {
			item := &data.PushSubscriptions[index]
			item.P256DH, item.Auth, item.Enabled, item.UpdatedAt = input.P256DH, input.Auth, true, now
			created = *item
			return item.ID, nil
		}
		created = domain.PushSubscription{ID: idgen.New("push_subscription_"), UserID: viewerID, Endpoint: input.Endpoint, P256DH: input.P256DH, Auth: input.Auth, UserAgent: r.UserAgent(), Enabled: true, CreatedAt: now, UpdatedAt: now}
		data.PushSubscriptions = append(data.PushSubscriptions, created)
		return created.ID, nil
	})
	created.P256DH, created.Auth = "", ""
	respondMutation(w, err, http.StatusCreated, created)
}
func (s *server) deletePushSubscription(w http.ResponseWriter, r *http.Request) {
	viewerID := authUser(r).ID
	if !s.store.BoundedMetadataEnabled() {
		viewerID = s.workspaceData(r).Viewer.ID
	} else if s.authDisabled {
		viewer, ok, err := s.store.WorkspaceMetadataScoped(r.Context(), workspaceKey(r), store.MetadataRecordScope{})
		if err != nil || !ok {
			if err == nil {
				err = store.ErrAuthForbidden
			}
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		viewerID = viewer.Viewer.ID
	}
	id := r.PathValue("id")
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "push_subscription.deleted", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "pushSubscriptions", ID: id}}}, func(data *domain.Bootstrap) error {
		before := len(data.PushSubscriptions)
		data.PushSubscriptions = slices.DeleteFunc(data.PushSubscriptions, func(item domain.PushSubscription) bool { return item.ID == id && item.UserID == viewerID })
		if before == len(data.PushSubscriptions) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}
