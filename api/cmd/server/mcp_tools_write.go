package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (s *server) callFlowWriteTool(ctx context.Context, actor mcpActor, data domain.Bootstrap, name string, args map[string]any) (any, error) {
	switch name {
	case "create_issue_label", "create_initiative_label":
		return s.createMCPLabel(ctx, actor, data, name, args)
	case "save_issue":
		return s.saveMCPIssue(ctx, actor, data, args)
	case "save_project":
		return s.saveMCPProject(ctx, actor, data, args)
	case "save_initiative":
		return s.saveMCPInitiative(ctx, actor, data, args)
	case "save_milestone":
		return s.saveMCPMilestone(ctx, actor, data, args)
	case "save_release":
		return s.saveMCPRelease(ctx, actor, data, args)
	case "save_comment":
		return s.saveMCPComment(ctx, actor, data, args)
	case "delete_comment":
		return s.deleteMCPComment(ctx, actor, stringArg(args, "id"))
	case "archive_agent_session":
		return s.archiveMCPAgentSession(ctx, actor, data, args)
	case "prepare_attachment_upload":
		return s.prepareMCPAttachmentUpload(ctx, actor, data, args)
	case "create_attachment":
		return s.createMCPAttachment(ctx, actor, data, args)
	case "create_attachment_from_upload":
		return s.finalizeMCPAttachmentUpload(ctx, actor, data, args)
	case "save_attachment":
		return s.saveMCPLinkAttachment(ctx, actor, data, args)
	case "delete_attachment":
		return s.deleteMCPAttachment(ctx, actor, data, stringArg(args, "id"))
	case "merge_diff":
		return s.updateMCPReview(ctx, actor, data, args, "merge")
	case "submit_diff_review":
		return s.updateMCPReview(ctx, actor, data, args, "submit")
	case "resolve_diff_thread":
		return s.resolveMCPDiffThread(ctx, actor, data, args)
	case "delete_diff_comment":
		return s.deleteMCPDiffComment(ctx, actor, data, args)
	case "save_status_update":
		return s.saveMCPStatusUpdate(ctx, actor, data, args)
	case "save_draft":
		return s.saveMCPDraft(ctx, actor, data, args)
	case "create_reminder":
		return s.createMCPReminder(ctx, actor, data, args)
	case "delete_issue":
		return s.deleteMCPIssue(ctx, actor, data, args)
	case "triage_issue":
		return s.triageMCPIssue(ctx, actor, data, args)
	case "save_team":
		return s.saveMCPTeam(ctx, actor, data, args)
	case "save_label":
		return s.saveMCPLabel(ctx, actor, data, args)
	case "delete_label":
		return s.deleteMCPLabel(ctx, actor, data, args)
	case "save_view":
		return s.saveMCPView(ctx, actor, data, args)
	case "save_reaction":
		return s.saveMCPReaction(ctx, actor, data, args)
	case "save_subscription":
		return s.saveMCPSubscription(ctx, actor, data, args)
	case "save_document":
		return s.saveMCPDocument(ctx, actor, data, args)
	case "delete_document":
		return s.deleteMCPDocument(ctx, actor, data, args)
	case "restore_document":
		return s.restoreMCPDocument(ctx, actor, data, args)
	case "restore_document_version":
		return s.restoreMCPDocumentVersion(ctx, actor, data, args)
	case "save_document_permissions":
		return s.saveMCPDocumentPermissions(ctx, actor, data, args)
	case "save_template":
		return s.saveMCPTemplate(ctx, actor, data, args)
	case "update_notification":
		return s.updateMCPNotification(ctx, actor, args)
	case "save_agent_skill":
		return s.saveMCPAgentSkill(ctx, actor, data, args)
	case "save_loop":
		return s.saveMCPLoop(ctx, actor, data, args)
	case startCodingSessionTool: // coding sessions (track L)
		return s.startCodingSessionFromTool(ctx, actor, args)
	case "delete_project", "delete_initiative", "delete_view", "delete_loop", "delete_agent_skill", "delete_customer", "delete_customer_request":
		return s.deleteMCPResource(ctx, actor, data, name, args)
	case "save_customer":
		return s.saveMCPCustomer(ctx, actor, data, args)
	case "save_customer_request":
		return s.saveMCPCustomerRequest(ctx, actor, data, args)
	case "save_cycle":
		return s.saveMCPCycle(ctx, actor, data, args)
	default:
		return nil, fmt.Errorf("tool %q is not implemented", name)
	}
}

func (s *server) createMCPLabel(ctx context.Context, actor mcpActor, data domain.Bootstrap, tool string, args map[string]any) (any, error) {
	name := stringArg(args, "name")
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	resourceType := "issue"
	if tool == "create_initiative_label" {
		resourceType = "initiative"
	}
	scope := ""
	if teamID := stringArg(args, "teamId"); teamID != "" {
		team, err := mcpFindTeam(data, teamID)
		if err != nil {
			return nil, err
		}
		scope = team.ID
	}
	color := stringArg(args, "color")
	if color == "" {
		color = "#5e6ad2"
	}
	if boolArg(args, "isGroup") {
		if resourceType == "initiative" {
			return nil, fmt.Errorf("initiative labels do not support groups")
		}
		groupInput := labelGroupInput{Name: &name, Color: &color, ResourceType: &resourceType}
		description := stringArg(args, "description")
		groupInput.Description = &description
		if multiSelect, ok := args["multiSelect"].(bool); ok {
			groupInput.MultiSelect = &multiSelect
		}
		if scope != "" {
			groupInput.Scope = &scope
		}
		return s.invokeMCPRouteFor(ctx, actor, http.MethodPost, "/api/label-groups", nil, groupInput, s.createLabelGroup)
	}
	groupID := ""
	if parent := stringArg(args, "parent"); parent != "" {
		for _, group := range data.LabelGroups {
			if equalFoldAny(parent, group.ID, group.Name) && group.ResourceType == resourceType {
				groupID = group.ID
				break
			}
		}
		if groupID == "" {
			return nil, fmt.Errorf("parent label group not found")
		}
	}
	description := stringArg(args, "description")
	if scope != "" {
		input := domain.IssueLabelMutationInput{Name: &name, Color: &color, Description: &description, ResourceType: &resourceType, GroupID: &groupID}
		return s.invokeMCPRouteFor(ctx, actor, http.MethodPost, "/api/teams/"+pathID(scope)+"/labels", map[string]string{"id": scope}, input, s.createTeamLabel)
	}
	input := labelInput{Name: &name, Color: &color, Description: &description, ResourceType: &resourceType, GroupID: &groupID}
	return s.invokeMCPRouteFor(ctx, actor, http.MethodPost, "/api/labels", nil, input, s.createWorkspaceLabel)
}

func (s *server) saveMCPIssue(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	if err := checkIssueTitle(strings.TrimSpace(stringArg(args, "title"))); err != nil {
		return nil, fmt.Errorf("title must be %d characters or fewer; nothing was saved", domain.IssueTitleMaxLength)
	}
	id := stringArg(args, "id")
	var current domain.Issue
	var err error
	if id != "" {
		current, err = mcpFindIssue(data, id)
		if err != nil {
			return nil, err
		}
	}
	team := current.Team
	if query := stringArg(args, "team"); query != "" {
		team, err = mcpFindTeam(data, query)
		if err != nil {
			return nil, err
		}
	}
	if team.ID == "" && id == "" {
		// A sub-issue goes to its parent's team unless another team is named.
		if parent := stringArg(args, "parentId"); parent != "" {
			if issue, err := mcpFindIssue(data, parent); err == nil {
				team = issue.Team
			}
		}
	}
	if team.ID == "" {
		return nil, fmt.Errorf("team is required when creating an issue")
	}
	// Resolve secondary operations before committing the issue itself. A typo in
	// a relation, release or URL must not leave a partially created issue behind.
	for _, field := range []string{"blockedBy", "blocks", "relatedTo", "removeBlockedBy", "removeBlocks", "removeRelatedTo", "duplicateOf"} {
		queries := stringsArg(args, field)
		if field == "duplicateOf" && stringArg(args, field) != "" {
			queries = []string{stringArg(args, field)}
		}
		for _, query := range queries {
			related, err := mcpFindIssue(data, query)
			if err != nil {
				return nil, err
			}
			if related.ID == current.ID {
				return nil, fmt.Errorf("an issue cannot relate to itself")
			}
		}
	}
	for _, field := range []string{"addReleases", "removeReleases", "setReleases"} {
		for _, query := range stringsArg(args, field) {
			if !slices.ContainsFunc(data.Releases, func(release domain.Release) bool {
				return release.ArchivedAt == nil && equalFoldAny(query, release.ID, release.SlugID, release.Name, release.Version)
			}) {
				return nil, fmt.Errorf("release %q not found", query)
			}
		}
	}
	if links, ok := args["links"].([]any); ok {
		for _, raw := range links {
			var link domain.IssueLinkInput
			if err := jsonClone(raw, &link); err != nil {
				return nil, err
			}
			parsed, err := url.ParseRequestURI(strings.TrimSpace(link.URL))
			if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
				return nil, fmt.Errorf("a valid http or https URL is required")
			}
		}
	}
	description := current.Description
	if value, ok := args["description"].(string); ok {
		description = value
	}
	if patches, ok := args["patch"].([]any); ok {
		description, err = applyTextPatches(description, patches)
		if err != nil {
			return nil, err
		}
	}
	// References in the markdown are stored as mention nodes beside it, as the
	// editor stores them.
	var descriptionData map[string]any
	if _, ok := args["description"]; ok || args["patch"] != nil {
		descriptionData = s.mcpMentionResolver(ctx, actor, &data, description).companionDocument(description)
	}
	var stateID string
	if query := stringArg(args, "state"); query != "" {
		stateID, err = s.resolveMCPStateID(ctx, data.Workspace.URLKey, team.ID, query)
		if err != nil {
			return nil, err
		}
	}
	assigneeID, err := resolveNullableUserID(data, args, "assignee")
	if err != nil {
		return nil, err
	}
	delegateID, err := resolveNullableUserID(data, args, "delegate")
	if err != nil {
		return nil, err
	}
	if instructions := stringArg(args, "delegateInstructions"); instructions != "" {
		// Instructions travel with a new delegation; an unchanged delegate has no task to receive them.
		if delegateID == nil || *delegateID == "" || current.Delegate != nil && current.Delegate.ID == *delegateID {
			return nil, fmt.Errorf("delegateInstructions requires delegating the issue to a new agent with `delegate`")
		}
		if len(instructions) > 16<<10 {
			return nil, fmt.Errorf("delegateInstructions is too long")
		}
		ctx = store.WithDelegationInstructions(ctx, instructions)
	}
	recurrence, recurrencePresent := nullableStringArg(args, "recurrence")
	icon, iconPresent := nullableStringArg(args, "icon")
	projectID, err := resolveNullableProjectID(data, args, "project")
	if err != nil {
		return nil, err
	}
	cycleID, err := resolveNullableCycleID(data, args, "cycle")
	if err != nil {
		return nil, err
	}
	parentID, err := resolveNullableIssueID(data, args, "parentId")
	if err != nil {
		return nil, err
	}
	labelIDs, err := resolveLabelIDs(data, stringsArg(args, "labels"), "issue")
	if err != nil {
		return nil, err
	}
	milestoneID := ""
	if milestone := stringArg(args, "milestone"); milestone != "" {
		milestoneID, err = resolveMilestoneID(data, projectID, milestone)
		if err != nil {
			return nil, err
		}
	}
	if id == "" && hasBoolArg(args, "archived") {
		return nil, fmt.Errorf("archived can only be set on an existing issue")
	}
	var estimate *float64
	if value, present := args["estimate"]; present {
		points, ok := value.(float64)
		if !ok {
			points = -1 // The issue writer uses -1 to clear an estimate.
		}
		estimate = &points
	}
	var result any
	if id == "" {
		title := stringArg(args, "title")
		if title == "" {
			return nil, fmt.Errorf("title is required when creating an issue")
		}
		input := domain.IssueCreateInput{Title: title, Description: description, DescriptionData: descriptionData, TeamID: team.ID, Estimate: estimate}
		if stateID != "" {
			input.StateID = &stateID
		}
		if hasNumberArg(args, "priority") {
			value := intArg(args, "priority", 0)
			input.Priority = &value
		}
		input.AssigneeID, input.DelegateID, input.ProjectID, input.CycleID, input.ParentID = assigneeID, delegateID, projectID, cycleID, parentID
		if milestoneID != "" {
			input.ProjectMilestoneID = &milestoneID
		}
		if value, present := nullableStringArg(args, "dueDate"); present {
			input.DueDate = &value
		}
		if value, present := nullableStringArg(args, "slaBreachesAt"); present {
			input.SLABreachesAt = &value
		}
		if value, present := nullableStringArg(args, "slaType"); present {
			input.SLAType = &value
		}
		input.LabelIDs = labelIDs
		if recurrencePresent && recurrence != "" {
			input.Recurrence = &recurrence
		}
		if iconPresent && icon != "" {
			input.Icon = &icon
		}
		result, err = invokeJSONHandler(ctx, http.MethodPost, nil, input, s.createIssueRecord)
	} else {
		if target := ctx.Value(agentReplayKey{}); target != nil && (current.ID != target || stateID != stringArg(args, "state") ||
			derefString(assigneeID) != stringArg(args, "assignee") || derefString(projectID) != stringArg(args, "project") ||
			derefString(cycleID) != stringArg(args, "cycle") || derefString(parentID) != stringArg(args, "parentId") || !slices.Equal(labelIDs, stringsArg(args, "labels"))) {
			return nil, errNotFound
		}
		input := domain.IssueUpdateInput{Estimate: estimate}
		if value, ok := args["title"].(string); ok {
			input.Title = &value
		}
		if _, ok := args["description"]; ok || args["patch"] != nil {
			input.Description, input.DescriptionData = &description, descriptionData
		}
		if stateID != "" {
			input.StateID = &stateID
		}
		if team.ID != current.Team.ID {
			input.TeamID = &team.ID
		}
		if hasNumberArg(args, "priority") {
			value := intArg(args, "priority", 0)
			input.Priority = &value
		}
		input.AssigneeID, input.DelegateID, input.ProjectID, input.CycleID, input.ParentID = assigneeID, delegateID, projectID, cycleID, parentID
		if replay, ok := ctx.Value(agentLabelReplayKey{}).(*agentLabelReplay); ok {
			input.AddedLabelsRaw, _ = json.Marshal(replay.add)
			input.RemovedLabelsRaw, _ = json.Marshal(replay.remove)
		} else if _, present := args["labels"]; present {
			input.LabelIDs = &labelIDs
		}
		if value, present := nullableStringArg(args, "dueDate"); present {
			input.DueDate = &value
		}
		if value, present := nullableStringArg(args, "slaBreachesAt"); present {
			input.SLABreachesAt = &value
		}
		if value, present := nullableStringArg(args, "slaType"); present {
			input.SLAType = &value
		}
		if milestoneID != "" {
			input.ProjectMilestoneID = &milestoneID
		}
		if recurrencePresent {
			input.Recurrence = &recurrence
		}
		if iconPresent {
			input.Icon = &icon
		}
		if hasBoolArg(args, "archived") {
			archived := boolArg(args, "archived")
			input.Archived = &archived
		}
		result, err = invokeJSONHandler(ctx, http.MethodPatch, map[string]string{"id": current.ID}, input, s.updateIssueRecord)
	}
	if err != nil {
		return nil, err
	}
	var saved domain.Issue
	if err := jsonClone(result, &saved); err != nil {
		return nil, err
	}
	issueScope := []string{saved.ID}
	for _, issue := range data.Issues {
		issueScope = append(issueScope, issue.ID)
	}
	ctx = store.WithIssueRecordMutations(ctx, issueScope...)
	if links, ok := args["links"].([]any); ok {
		for _, raw := range links {
			var link domain.IssueLinkInput
			if err := jsonClone(raw, &link); err != nil {
				return nil, err
			}
			result, err := invokeJSONHandler(ctx, http.MethodPost, map[string]string{"id": saved.ID}, link, s.createIssueLink)
			if err != nil {
				return nil, err
			}
			var attachment domain.Attachment
			if err := jsonClone(result, &attachment); err != nil {
				return nil, err
			}
			saved.Attachments = append(saved.Attachments, attachment)
		}
	}
	if err := s.updateMCPIssueRelations(ctx, data, &saved, args); err != nil {
		return nil, err
	}
	if duplicate := stringArg(args, "duplicateOf"); duplicate != "" {
		related, err := mcpFindIssue(data, duplicate)
		if err != nil {
			return nil, err
		}
		if err := s.addMCPIssueRelation(ctx, &saved, related.ID, "duplicate"); err != nil {
			return nil, err
		}
	}
	if mcpIssueChangesReleases(args) {
		if err := s.updateMCPIssueReleases(ctx, actor, data, saved.ID, args); err != nil {
			return nil, err
		}
	}
	captureAgentPostimage(ctx, saved, "")
	return mcpIssueWriteReceipt(saved, data.Workspace.URLKey, args), nil
}

func mcpIssueWriteReceipt(issue domain.Issue, workspace string, args map[string]any) map[string]any {
	receipt := map[string]any{
		"id":         issue.ID,
		"identifier": issue.Identifier,
		"url":        mcpIssueURL(workspace, issue.Identifier, args),
		"version":    issue.Version,
		"updatedAt":  issue.UpdatedAt,
	}
	creating := stringArg(args, "id") == ""
	put := func(include bool, key string, value any) {
		if include {
			receipt[key] = value
		}
	}
	put(creating || hasAnyArg(args, "title"), "title", issue.Title)
	put(hasAnyArg(args, "description", "patch"), "description", issue.Description)
	put(creating || hasAnyArg(args, "team"), "team", issue.Team)
	// The live status is always returned: automations (delegation, triage, parent/sub-issue rules) can move an
	// issue on any write, and the agent must report the real status, not guess it.
	receipt["state"] = issue.State
	put(hasAnyArg(args, "priority"), "priority", issue.Priority)
	put(hasAnyArg(args, "priority"), "priorityLabel", issue.PriorityLabel)
	put(hasAnyArg(args, "assignee"), "assignee", issue.Assignee)
	put(hasAnyArg(args, "delegate"), "delegate", issue.Delegate)
	put(hasAnyArg(args, "project"), "project", issue.Project)
	put(hasAnyArg(args, "milestone"), "projectMilestoneId", issue.ProjectMilestoneID)
	put(hasAnyArg(args, "cycle"), "cycleId", issue.CycleID)
	put(hasAnyArg(args, "labels"), "labels", issue.Labels)
	put(hasAnyArg(args, "parentId"), "parentId", issue.ParentID)
	put(hasAnyArg(args, "dueDate"), "dueDate", issue.DueDate)
	put(hasAnyArg(args, "slaBreachesAt"), "slaBreachesAt", issue.SLABreachesAt)
	put(hasAnyArg(args, "slaType"), "slaType", issue.SLAType)
	put(hasAnyArg(args, "estimate"), "estimate", issue.Estimate)
	put(hasAnyArg(args, "recurrence"), "recurrence", issue.Recurrence)
	put(hasAnyArg(args, "recurrence", "dueDate") && issue.NextOccurrenceAt != nil, "nextOccurrenceAt", issue.NextOccurrenceAt)
	put(hasAnyArg(args, "recurrence") && issue.Recurrence != "", "dueDate", issue.DueDate)
	put(hasAnyArg(args, "icon"), "icon", issue.Icon)
	put(hasAnyArg(args, "links"), "attachments", issue.Attachments)
	put(hasAnyArg(args, "archived"), "archivedAt", issue.ArchivedAt)
	put(hasAnyArg(args, "blockedBy", "blocks", "relatedTo", "removeBlockedBy", "removeBlocks", "removeRelatedTo", "duplicateOf"), "relations", issue.Relations)
	return receipt
}

func mcpIssueURL(workspace, identifier string, args map[string]any) string {
	path := "/" + url.PathEscape(workspace) + "/issue/" + url.PathEscape(identifier)
	if base := strings.TrimRight(stringArg(args, "__flowBaseURL"), "/"); base != "" {
		return base + path
	}
	return path
}

func (s *server) saveMCPProject(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	id := stringArg(args, "id")
	var current domain.Project
	var err error
	if id != "" {
		current, err = mcpFindProject(data, id)
		if err != nil {
			return nil, err
		}
	}
	description := current.Description
	if value, ok := args["description"].(string); ok {
		description = value
	}
	if patches, ok := args["patch"].([]any); ok {
		description, err = applyTextPatches(description, patches)
		if err != nil {
			return nil, err
		}
	}
	teamIDs, err := mergeResolvedIDs(current.TeamIDs, args, "addTeams", "removeTeams", "setTeams", func(value string) (string, error) { team, err := mcpFindTeam(data, value); return team.ID, err })
	if err != nil {
		return nil, err
	}
	initiativeIDs, err := mergeResolvedIDs(current.Initiatives, args, "addInitiatives", "removeInitiatives", "setInitiatives", func(value string) (string, error) { item, err := mcpFindInitiative(data, value); return item.ID, err })
	if err != nil {
		return nil, err
	}
	// Teams and initiatives that the call does not name are not sent: the caller
	// may edit the project without access to each of them.
	input := domain.ProjectMutationInput{}
	if hasAnyArg(args, "addTeams", "removeTeams", "setTeams") {
		input.TeamIDs = teamIDs
	}
	if hasAnyArg(args, "addInitiatives", "removeInitiatives", "setInitiatives") {
		input.Initiatives = initiativeIDs
	}
	if value, ok := args["name"].(string); ok {
		input.Name = &value
	}
	if value, ok := args["summary"].(string); ok {
		input.Summary = &value
	}
	if _, ok := args["description"]; ok || args["patch"] != nil {
		input.Description = &description
	}
	if value, ok := args["icon"].(string); ok {
		input.Icon = &value
	}
	if value, ok := args["color"].(string); ok {
		input.Color = &value
	}
	if hasNumberArg(args, "priority") {
		value := intArg(args, "priority", 0)
		input.Priority = &value
	}
	if input.StartDate, err = mcpDateArg(args, "startDate"); err != nil {
		return nil, err
	}
	if value, ok := args["startDateResolution"].(string); ok {
		input.StartDateResolution = &value
	}
	if input.TargetDate, err = mcpDateArg(args, "targetDate"); err != nil {
		return nil, err
	}
	if value, ok := args["targetDateResolution"].(string); ok {
		input.TargetDateResolution = &value
	}
	if lead, present := nullableStringArg(args, "lead"); present {
		if lead == "" {
			input.LeadID = &lead
		} else {
			user, err := mcpFindUser(data, lead)
			if err != nil {
				return nil, err
			}
			input.LeadID = &user.ID
		}
	}
	if _, present := args["state"]; present {
		state := stringArg(args, "state")
		if state == "" {
			return nil, fmt.Errorf("state must be a project status name, id or type")
		}
		for _, status := range data.ProjectStatuses {
			if equalFoldAny(state, status.ID, status.Name, status.Type) {
				input.StatusID = &status.ID
				break
			}
		}
		if input.StatusID == nil {
			names := []string{}
			for _, status := range data.ProjectStatuses {
				names = append(names, status.Name)
			}
			return nil, fmt.Errorf("project status %q not found; use one of: %s", state, strings.Join(names, ", "))
		}
	}
	if labels, present := args["labels"]; present {
		_ = labels
		input.LabelIDs, err = resolveLabelIDs(data, stringsArg(args, "labels"), "project")
		if err != nil {
			return nil, err
		}
	}
	if id == "" && (input.Name == nil || strings.TrimSpace(*input.Name) == "") {
		return nil, fmt.Errorf("name is required when creating a project")
	}
	if id == "" && len(input.TeamIDs) == 0 {
		return nil, fmt.Errorf("at least one team is required when creating a project")
	}
	// The REST input uses omitempty slices. Preserve explicit empty arrays so
	// removing the last label, team or initiative is still sent as a mutation.
	var payload map[string]any
	if err := jsonClone(input, &payload); err != nil {
		return nil, err
	}
	for field, values := range map[string][]string{"labelIds": input.LabelIDs, "teamIds": input.TeamIDs, "initiatives": input.Initiatives} {
		present := field == "labelIds" && hasAnyArg(args, "labels") || field == "teamIds" && hasAnyArg(args, "addTeams", "removeTeams", "setTeams") || field == "initiatives" && hasAnyArg(args, "addInitiatives", "removeInitiatives", "setInitiatives")
		if present {
			if values == nil {
				values = []string{}
			}
			payload[field] = values
		}
	}
	var links []domain.ProjectResourceMutationInput
	if raw, present := args["links"]; present {
		if err := jsonClone(raw, &links); err != nil {
			return nil, err
		}
		for i := range links {
			if links[i].URL == nil || strings.TrimSpace(*links[i].URL) == "" {
				return nil, fmt.Errorf("resource URL is required")
			}
			resourceType := "link"
			links[i].Type = &resourceType
		}
	}
	var result any
	if id == "" {
		result, err = s.invokeMCPRouteFor(ctx, actor, http.MethodPost, "/api/projects", nil, payload, s.createProject)
	} else {
		if target := ctx.Value(agentReplayKey{}); target != nil && (current.ID != target || derefString(input.StatusID) != stringArg(args, "state") ||
			derefString(input.LeadID) != stringArg(args, "lead") || !slices.Equal(input.LabelIDs, stringsArg(args, "labels")) ||
			!slices.Equal(input.TeamIDs, stringsArg(args, "setTeams")) || !slices.Equal(input.Initiatives, stringsArg(args, "setInitiatives"))) {
			return nil, errNotFound
		}
		ctx := context.WithValue(ctx, projectTeamsSeenKey{}, slices.Clone(current.TeamIDs))
		result, err = s.invokeMCPRouteFor(ctx, actor, http.MethodPatch, "/api/projects/"+pathID(current.ID), map[string]string{"id": current.ID}, payload, s.updateProject)
	}
	if err != nil {
		return nil, err
	}
	var saved domain.Project
	if err := jsonClone(result, &saved); err != nil {
		return nil, err
	}
	if id != "" {
		// Teams of the project that the caller does not see stay out of the answer.
		saved.TeamIDs = slices.DeleteFunc(saved.TeamIDs, func(teamID string) bool { return !slices.Contains(teamIDs, teamID) })
	}
	for _, link := range links {
		result, err := s.invokeMCPRouteFor(ctx, actor, http.MethodPost, "/api/projects/"+pathID(saved.ID)+"/resources", map[string]string{"id": saved.ID}, link, s.createProjectResource)
		if err != nil {
			return nil, err
		}
		var resource domain.ProjectResource
		if err := jsonClone(result, &resource); err != nil {
			return nil, err
		}
		saved.Resources = append(saved.Resources, resource)
		saved.UpdatedAt = resource.CreatedAt
	}
	receipt := projectAnswer(result, mcpProjectWriteReceipt(saved, data, actor.APIKey))
	record := receipt
	if known, ok := receipt.(projectWithoutLinks); ok {
		// What the edit itself set is known without reading it, so undo covers it.
		if known.TeamIDs == nil && payload["teamIds"] != nil {
			known.TeamIDs = &teamIDs
		}
		if known.Initiatives == nil && payload["initiatives"] != nil {
			known.Initiatives = &initiativeIDs
		}
		record = known
	}
	captureAgentPostimage(ctx, record, "")
	return receipt, nil
}

func mcpProjectWriteReceipt(project domain.Project, visible domain.Bootstrap, key domain.APIKey) domain.Project {
	// The write returns the stored project. Use the tool's authorized input
	// projection to redact references without loading the workspace again.
	allowedTeam := func(id string) bool {
		return slices.ContainsFunc(visible.Teams, func(team domain.Team) bool { return team.ID == id })
	}
	project.TeamIDs = slices.DeleteFunc(project.TeamIDs, func(id string) bool { return !allowedTeam(id) })
	project.DependencyIDs = slices.DeleteFunc(project.DependencyIDs, func(id string) bool {
		return id != project.ID && !slices.ContainsFunc(visible.Projects, func(item domain.Project) bool { return item.ID == id })
	})
	project.Initiatives = slices.DeleteFunc(project.Initiatives, func(id string) bool {
		return !slices.ContainsFunc(visible.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
	})
	project.LabelIDs = slices.DeleteFunc(project.LabelIDs, func(id string) bool {
		return !slices.ContainsFunc(visible.Labels, func(item domain.IssueLabel) bool { return item.ID == id })
	})
	for i := range project.Resources {
		project.Resources[i].PinnedTeamIDs = slices.DeleteFunc(project.Resources[i].PinnedTeamIDs, func(id string) bool { return !allowedTeam(id) })
	}
	if apiKeyTeamRestrictionSelected(key) {
		for _, user := range []*domain.User{project.Creator, project.Lead} {
			if user != nil {
				store.RedactUserTeams(user, allowedTeam)
			}
		}
		children := store.ChildrenOf(&project)
		comments, revisions := children.Comments(), children.Revisions()
		for i := range comments {
			store.RedactUserTeams(&comments[i].User, allowedTeam)
		}
		for i := range revisions {
			store.RedactUserTeams(&revisions[i].Author, allowedTeam)
		}
	}
	projection := domain.Bootstrap{Projects: []domain.Project{project}}
	filterApplicationScopeProjection(&projection, key)
	project = projection.Projects[0]
	project.IssueCount = 0 // The MCP metadata projection excludes issue rows.
	store.OmitProjectProgress(&project)
	return project
}

// mcpDateArg reads an optional date argument: absent leaves the field
// alone, null or "" clears it, and anything else must be a YYYY-MM-DD date
// (an RFC 3339 timestamp is cut to its date). A value that can't be read is
// an error, so a write never silently skips it.
func mcpDateArg(args map[string]any, key string) (*string, error) {
	value, present := args[key]
	if !present {
		return nil, nil
	}
	empty := ""
	if value == nil {
		return &empty, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%s must be a date (YYYY-MM-DD) or null", key)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return &empty, nil
	}
	if parsed, err := time.Parse(time.RFC3339, text); err == nil {
		text = parsed.Format(time.DateOnly)
	}
	if _, err := time.Parse(time.DateOnly, text); err != nil {
		return nil, fmt.Errorf("%s must be a date (YYYY-MM-DD) or null, got %q", key, text)
	}
	return &text, nil
}

// mcpDateApplied checks that a saved date matches the requested one.
func mcpDateApplied(key string, requested, saved *string) error {
	if requested == nil {
		return nil
	}
	got := ""
	if saved != nil {
		got = *saved
	}
	if got != *requested {
		return fmt.Errorf("%s was not applied (still %q)", key, got)
	}
	return nil
}

func (s *server) saveMCPInitiative(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	id := stringArg(args, "id")
	var current domain.Initiative
	var err error
	if id != "" {
		current, err = mcpFindInitiative(data, id)
		if err != nil {
			return nil, err
		}
	}
	description := current.Description
	if value, ok := args["description"].(string); ok {
		description = value
	}
	if patches, ok := args["patch"].([]any); ok {
		description, err = applyTextPatches(description, patches)
		if err != nil {
			return nil, err
		}
	}
	input := domain.InitiativeMutationInput{}
	if value, ok := args["name"].(string); ok {
		input.Name = &value
	}
	if value, ok := args["summary"].(string); ok {
		input.Summary = &value
	}
	if _, ok := args["description"]; ok || args["patch"] != nil {
		input.Description = &description
	}
	if value, ok := args["icon"].(string); ok {
		input.Icon = &value
	}
	if value, ok := args["color"].(string); ok {
		input.Color = &value
	}
	if value, ok := args["status"].(string); ok {
		input.Status = &value
	}
	if hasNumberArg(args, "priority") {
		value := intArg(args, "priority", 0)
		input.Priority = &value
	}
	if input.TargetDate, err = mcpDateArg(args, "targetDate"); err != nil {
		return nil, err
	}
	if owner, present := nullableStringArg(args, "owner"); present {
		if owner == "" {
			input.OwnerID = &owner
		} else {
			user, err := mcpFindUser(data, owner)
			if err != nil {
				return nil, err
			}
			input.OwnerID = &user.ID
		}
	}
	if team, present := nullableStringArg(args, "leadTeam"); present {
		if team == "" {
			input.LeadTeamID = &team
		} else {
			found, err := mcpFindTeam(data, team)
			if err != nil {
				return nil, err
			}
			input.LeadTeamID = &found.ID
		}
	}
	if _, present := args["labels"]; present {
		ids, err := resolveLabelIDs(data, stringsArg(args, "labels"), "initiative")
		if err != nil {
			return nil, err
		}
		input.LabelIDs = &ids
	}
	if _, present := args["parentInitiatives"]; present {
		ids := []string{}
		for _, query := range stringsArg(args, "parentInitiatives") {
			parent, err := mcpFindInitiative(data, query)
			if err != nil {
				return nil, err
			}
			ids = append(ids, parent.ID)
		}
		input.ParentInitiativeIDs = &ids
	}
	if id == "" && (input.Name == nil || strings.TrimSpace(*input.Name) == "") {
		return nil, fmt.Errorf("name is required when creating an initiative")
	}
	method, path, values, handler := http.MethodPost, "/api/initiatives", map[string]string(nil), s.createInitiative
	if id != "" {
		if target := ctx.Value(agentReplayKey{}); target != nil && (current.ID != target || derefString(input.OwnerID) != stringArg(args, "owner") ||
			derefString(input.LeadTeamID) != stringArg(args, "leadTeam") || input.LabelIDs != nil && !slices.Equal(*input.LabelIDs, stringsArg(args, "labels"))) {
			return nil, errNotFound
		}
		method, path, values, handler = http.MethodPatch, "/api/initiatives/"+pathID(current.ID), map[string]string{"id": current.ID}, s.updateInitiative
	}
	result, err := s.invokeMCPRouteFor(ctx, actor, method, path, values, input, handler)
	if err != nil {
		return nil, err
	}
	var saved domain.Initiative
	if err := jsonClone(result, &saved); err != nil {
		return nil, err
	}
	if input.Status != nil && !strings.EqualFold(saved.Status, strings.TrimSpace(*input.Status)) {
		return nil, fmt.Errorf("initiative status was not applied (still %q)", saved.Status)
	}
	if err := mcpDateApplied("targetDate", input.TargetDate, saved.TargetDate); err != nil {
		return nil, err
	}
	captureAgentPostimage(ctx, saved, "")
	return result, nil
}

func (s *server) saveMCPMilestone(ctx context.Context, _ mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	project, err := mcpFindProject(data, stringArg(args, "project"))
	if err != nil {
		return nil, err
	}
	id := stringArg(args, "id")
	if ctx.Value(agentReplayKey{}) != nil && project.ID != stringArg(args, "project") {
		return nil, errNotFound
	}
	input := domain.ProjectMilestoneMutationInput{}
	if value, ok := args["name"].(string); ok {
		input.Name = &value
	}
	if value, ok := args["description"].(string); ok {
		input.Description = &value
	}
	if input.TargetDate, err = mcpDateArg(args, "targetDate"); err != nil {
		return nil, err
	}
	if id == "" {
		if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
			return nil, fmt.Errorf("name is required when creating a milestone")
		}
		return invokeJSONHandler(ctx, http.MethodPost, map[string]string{"id": project.ID}, input, s.createProjectMilestone)
	}
	for _, item := range store.ChildrenOf(&project).Milestones() {
		if item.ID == id || ctx.Value(agentReplayKey{}) == nil && equalFoldAny(id, item.ID, item.Name) {
			result, err := invokeJSONHandler(ctx, http.MethodPatch, map[string]string{"id": project.ID, "milestoneId": item.ID}, input, s.updateProjectMilestone)
			if err == nil {
				var saved domain.ProjectMilestone
				if jsonClone(result, &saved) == nil {
					captureAgentPostimage(ctx, saved, project.ID)
				}
			}
			return result, err
		}
	}
	return nil, fmt.Errorf("milestone not found")
}

func (s *server) saveMCPRelease(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	for _, field := range []string{"createdAt", "startDate", "startedAt", "completedAt"} {
		value, present := nullableStringArg(args, field)
		if !present || value == "" {
			continue
		}
		layout := time.RFC3339
		if field == "startDate" {
			layout = "2006-01-02"
		}
		if _, err := time.Parse(layout, value); err != nil {
			return nil, fmt.Errorf("invalid %s", field)
		}
	}
	id := stringArg(args, "id")
	var current domain.Release
	if id != "" {
		var found bool
		for _, item := range data.Releases {
			if equalFoldAny(id, item.ID, item.SlugID) {
				current = item
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("release not found")
		}
	}
	input := releaseInput{}
	if value, ok := args["name"].(string); ok {
		input.Name = &value
	}
	if value, ok := args["version"].(string); ok {
		input.Version = &value
	}
	if value, ok := args["description"].(string); ok {
		input.Description = &value
	}
	if value, ok := args["commitSha"].(string); ok {
		input.CommitSHA = &value
	}
	if value, present := nullableStringArg(args, "targetDate"); present {
		input.TargetDate = &value
	}
	if pipeline := stringArg(args, "pipeline"); pipeline != "" {
		for _, item := range data.ReleasePipelines {
			if equalFoldAny(pipeline, item.ID, item.SlugID, item.Name) {
				input.PipelineID = &item.ID
				break
			}
		}
		if input.PipelineID == nil {
			return nil, fmt.Errorf("release pipeline not found")
		}
	}
	if stage := stringArg(args, "stage"); stage != "" {
		pipelineID := current.PipelineID
		if input.PipelineID != nil {
			pipelineID = *input.PipelineID
		}
		var pipeline *domain.ReleasePipeline
		for index := range data.ReleasePipelines {
			if data.ReleasePipelines[index].ID == pipelineID {
				pipeline = &data.ReleasePipelines[index]
				break
			}
		}
		if pipeline == nil {
			return nil, fmt.Errorf("release pipeline is required when setting a stage")
		}
		if slices.ContainsFunc(pipeline.Stages, func(value string) bool { return strings.EqualFold(value, stage) }) {
			for _, value := range pipeline.Stages {
				if strings.EqualFold(value, stage) {
					input.Stage = &value
					status := pipeline.StageStatuses[value]
					if status != "" {
						input.Status = &status
					}
					break
				}
			}
		} else {
			wanted := map[string]string{"planned": "planned", "started": "inProgress", "completed": "released", "canceled": "canceled"}[stage]
			for _, value := range pipeline.Stages {
				if pipeline.StageStatuses[value] == wanted {
					input.Stage = &value
					status := wanted
					input.Status = &status
					break
				}
			}
			if input.Stage == nil {
				return nil, fmt.Errorf("release stage not found")
			}
		}
	}
	var result any
	var err error
	if id == "" {
		if input.Name == nil || input.PipelineID == nil {
			return nil, fmt.Errorf("name and pipeline are required when creating a release")
		}
		result, err = invokeJSONHandler(ctx, http.MethodPost, nil, input, s.createRelease)
	} else {
		result, err = invokeJSONHandler(ctx, http.MethodPatch, map[string]string{"id": current.ID}, input, s.updateRelease)
	}
	if err != nil {
		return nil, err
	}
	var saved domain.Release
	if err := jsonClone(result, &saved); err != nil {
		return nil, err
	}
	if hasAnyArg(args, "createdAt", "startDate", "startedAt", "completedAt") {
		releaseID := saved.ID
		ctx, read := store.WithReleaseLinkRead(ctx)
		request := (&http.Request{}).WithContext(ctx)
		err = s.store.MutateWorkspace(ctx, actor.WorkspaceKey, "release.timestamps_updated", releaseID, args, func(next *domain.Bootstrap) error {
			saved = domain.Release{}
			index := slices.IndexFunc(next.Releases, func(item domain.Release) bool { return item.ID == releaseID })
			if index < 0 {
				return errNotFound
			}
			release := &next.Releases[index]
			if value := stringArg(args, "createdAt"); value != "" {
				parsed, err := time.Parse(time.RFC3339, value)
				if err != nil {
					return errInvalid
				}
				release.CreatedAt = parsed.UTC()
			}
			if value, present := nullableStringArg(args, "startDate"); present {
				if value == "" {
					release.StartDate = nil
				} else if _, err := time.Parse("2006-01-02", value); err != nil {
					return errInvalid
				} else {
					release.StartDate = &value
				}
			}
			if value, present := nullableStringArg(args, "startedAt"); present {
				parsed, err := nullableRFC3339(value)
				if err != nil {
					return errInvalid
				}
				release.StartedAt = parsed
			}
			if value, present := nullableStringArg(args, "completedAt"); present {
				parsed, err := nullableRFC3339(value)
				if err != nil {
					return errInvalid
				}
				release.ReleasedAt = parsed
			}
			release.UpdatedAt = time.Now().UTC()
			view, err := s.releaseLinks(request, read, next, release.IssueIDs)
			if err != nil {
				return err
			}
			saved = view.reply(*release)
			return nil
		})
	}
	return saved, err
}

func nullableRFC3339(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, err
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

var commentParents = []string{"issueId", "projectId", "initiativeId", "documentId", "milestoneId", "statusUpdateId"}

func (s *server) saveMCPComment(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	body := stringArg(args, "body")
	if body == "" {
		return nil, fmt.Errorf("body is required")
	}
	id, reply := stringArg(args, "id"), stringArg(args, "parentId")
	ref, only := firstNonEmpty(id, reply), stringArg(args, "statusUpdateType")
	doc, update, initiative := stringArg(args, "documentId"), stringArg(args, "statusUpdateId"), stringArg(args, "initiativeId")
	var parent, field string
	for _, key := range commentParents {
		if value := stringArg(args, key); value != "" {
			if parent != "" {
				return nil, fmt.Errorf("provide exactly one comment parent")
			}
			parent, field = value, key
		}
	}
	var release func()
	check := func(event, owner, updateID string) error {
		run, loop := codingLoopRunFrom(ctx)
		mixed := parent != "" && (id != "" || reply != "")
		actual := firstNonEmpty(updateID, owner)
		if loop && !run.loop.AllowChangesOutsideTrigger && run.trigger.EntityID != "" && actual != run.trigger.EntityID {
			return fmt.Errorf("This loop can only change the %s that triggered it", run.trigger.EntityType)
		}
		if mixed {
			expected := ""
			switch {
			case updateID != "" && field == "statusUpdateId":
				expected = parent
			case field == "issueId" && strings.HasPrefix(event, "comment."):
				issue, _ := mcpFindIssue(data, parent)
				expected = issue.ID
			case field == "documentId" && strings.HasPrefix(event, "document."):
				item, _ := mcpFindDocument(data, parent)
				expected = item.ID
			case field == "initiativeId" && updateID == "":
				item, _ := mcpFindInitiative(data, parent)
				expected = item.ID
			case field == "projectId" && updateID == "":
				item, _ := mcpFindProject(data, parent)
				expected = item.ID
			}
			if actual != expected {
				return fmt.Errorf("comment parent does not match")
			}
		}
		if release != nil {
			release()
		}
		return nil
	}
	save := func(target, operation string) (any, error) {
		return s.mutateAnyComment(ctx, actor, data, target, body, objectArg(args, "bodyData"), operation, check)
	}
	missing, operation := errors.New("comment parent not found"), "create"
	var comment domain.Comment
	if ref != "" {
		operation, missing = "reply", errors.New("comment not found")
		if id != "" {
			operation = "update"
		}
		if mcpCommentVisible(data, ref) {
			return save(ref, operation)
		}
		// Models sometimes pass an issue ID or identifier as the comment ID.
		if issue, err := mcpFindIssue(data, ref); reply == "" && err == nil {
			return save(issue.ID, "create")
		}
		var err error
		doc, comment, err = s.store.CommentResource(ctx, actor.WorkspaceKey, ref)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, workspaceProjectionError{cause: err}
		}
		update, initiative = "", ""
	} else {
		ref = parent
		if ref == "" {
			return nil, fmt.Errorf("comment parent is required")
		}
		if doc == "" && initiative == "" && update == "" {
			if field == "projectId" {
				project, err := mcpFindProject(data, ref)
				if err != nil {
					return nil, missing
				}
				ref = project.ID
			} else if issue, err := mcpFindIssue(data, ref); err == nil {
				ref = issue.ID
			}
			return save(ref, "create")
		}
	}
	if doc != "" {
		request := store.DocumentReadRequest{Ref: doc, PointPolicy: true, AuthorizationOnly: true, SkipProjects: true}
		read, err := s.beginDocumentPolicyRead(ctx, actor.WorkspaceKey, actor.User.ID, &actor.APIKey, request, documentPolicyCommentTool)
		if errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrAccessPolicyMoved) {
			return nil, store.ErrResourceAccessChanged
		}
		if err != nil {
			return nil, toolAccessError(err, missing)
		}
		release = read.Close
		defer release()
		item, err := documentByID(&read.Data, doc)
		if err != nil || s.requestDocumentRole(ctx, read.Data, *item) == "none" {
			return nil, missing
		}
		data.Documents = []domain.Document{*item}
		if operation == "create" {
			ref = item.ID
		} else {
			data.Comments[item.ID] = []domain.Comment{comment}
		}
	} else {
		read, ok, err := s.store.BeginPulseSourceRead(ctx, actor.WorkspaceKey)
		if err != nil || !ok {
			return nil, toolAccessError(err, missing)
		}
		release = read.Close
		defer release()
		if err := read.LoadCommentTargets(ctx, update, firstNonEmpty(id, reply)); err != nil {
			return nil, workspaceProjectionError{cause: err}
		}
		access := toolAccess(ctx)
		if access == nil {
			access = &toolWriteAccess{view: data, key: actor.APIKey}
		}
		projectVisible := func(id string) bool { return resourceExists(&data, "project", id) }
		for _, item := range read.Snapshot.Initiatives {
			if access.view.ViewerRole != "guest" && initiativeInTeams(item, access.view.ViewerRole, access.team, projectVisible) {
				data.Initiatives = append(data.Initiatives, item)
			}
		}
		data.ProjectUpdates, data.InitiativeUpdates = read.Snapshot.ProjectUpdates, read.Snapshot.InitiativeUpdates
		filterApplicationScopeProjection(&data, actor.APIKey)
		if initiative != "" {
			item, err := mcpFindInitiative(data, initiative)
			if err != nil {
				return nil, missing
			}
			ref = item.ID
		} else if update != "" && !slices.ContainsFunc(appendProjectAndInitiativeUpdates(data), func(u mcpStatusUpdate) bool {
			return u.ID == update && (only == "" || only == u.Type) && resourceExists(&data, u.Type, u.ParentID)
		}) {
			return nil, missing
		}
	}
	return save(ref, operation)
}

func (s *server) deleteMCPComment(ctx context.Context, actor mcpActor, id string) (any, error) {
	data, err := s.mcpWorkspaceData(ctx, actor)
	if err != nil {
		return nil, err
	}
	if err := s.hydrateMCPIssueArguments(ctx, actor, &data, map[string]any{"id": id}); err != nil {
		return nil, err
	}
	return s.mutateAnyComment(ctx, actor, data, id, "", nil, "delete", nil)
}

func (s *server) mutateAnyComment(ctx context.Context, actor mcpActor, data domain.Bootstrap, targetID, body string, bodyData map[string]any, operation string, check func(string, string, string) error) (any, error) {
	var appMentions *mentionAppPolicy
	if bodyData == nil && operation != "delete" {
		// Markdown-only bodies get the editor document beside them when they
		// reference workspace resources, so the mentions are real nodes. An
		// @<app name> the author may start becomes the structured mention that
		// starts the app's session; the others are explained in the result.
		bodyData, appMentions = s.mcpCommentMentionDocument(ctx, actor, &data, targetID, body)
	}
	// Check visibility before comparing any supplied parent with the stored one.
	comment, visible := mcpVisibleComment(data, targetID)
	if operation == "create" {
		if !mcpCommentParentVisible(data, targetID) {
			return nil, fmt.Errorf("comment parent not found")
		}
		if issue, err := mcpFindIssue(data, targetID); err == nil {
			ctx = store.WithIssueDiscussionMutation(ctx, issue.ID, "")
		}
	} else if !visible {
		return nil, fmt.Errorf("comment not found")
	} else {
		for resource, comments := range data.Comments {
			if slices.ContainsFunc(comments, func(c domain.Comment) bool { return c.ID == targetID }) {
				if _, err := s.store.IssueRecord(ctx, data.Workspace.URLKey, resource); err == nil {
					ctx = store.WithIssueDiscussionMutation(ctx, resource, targetID)
				}
				break
			}
		}
	}
	var result domain.Comment
	// The route and loop check use the same event owner and update.
	eventType, aggregateID, updateID := mcpCommentEvent(data, targetID, operation)
	if check != nil {
		if updateID != "" || strings.HasPrefix(eventType, "document.") || strings.HasPrefix(eventType, "initiative.") {
			// Mention nodes already own their target strings. Copy the IDs and authorship too.
			targetID, aggregateID, updateID = strings.Clone(targetID), strings.Clone(aggregateID), strings.Clone(updateID)
			comment = domain.Comment{ID: strings.Clone(comment.ID), User: domain.User{ID: strings.Clone(comment.User.ID)}}
		}
		if err := check(eventType, aggregateID, updateID); err != nil {
			return nil, err
		}
	}
	payload := &commentEventPayload{Body: body, UpdateID: updateID}
	if operation != "create" {
		payload.CommentID = targetID
	}
	// The tool needs what the REST route for the write needs.
	var write commentToolWrite
	var err error
	switch operation {
	case "update":
		write, err = s.authorizeCommentTool(ctx, actor, data, comment, eventType, aggregateID, "", http.MethodPatch, domain.CommentUpdateInput{Body: body, BodyData: bodyData})
	case "delete":
		write, err = s.authorizeCommentTool(ctx, actor, data, comment, eventType, aggregateID, "", http.MethodDelete, nil)
	default:
		var input any = map[string]any{"body": body}
		if updateID != "" || eventType == "initiative.commented" || eventType == "document.comment_created" {
			input = domain.CommentCreateInput{Body: body, BodyData: bodyData, ParentID: optionalString(payload.CommentID)}
		}
		write, err = s.authorizeCommentTool(ctx, actor, data, comment, eventType, aggregateID, updateID, http.MethodPost, input)
	}
	if err != nil {
		return nil, err
	}
	if eventType == "comment.updated" {
		// This callback replaces text without creating a notification.
		ctx = store.WithIssueCommentEdit(ctx, store.DiscussionWrite{PlainEdit: true})
	}
	if operation == "delete" && s.store.BoundedMetadataEnabled() && store.IsIssueDiscussionMutation(ctx) &&
		!write.allows(s, &data, aggregateID, comment, operation) {
		return nil, mcpForbidden()
	}
	if operation != "delete" && (updateID != "" || strings.HasPrefix(eventType, "document.") || strings.HasPrefix(eventType, "initiative.")) {
		handlers := map[string]http.HandlerFunc{
			"document.comment_created": s.createDocumentComment, "initiative.commented": s.createInitiativeComment,
			"project.update_commented": s.createProjectUpdateComment, "initiative.update_commented": s.createInitiativeUpdateComment,
			"document.comment_updated": s.updateDocumentComment, "initiative.comment_updated": s.updateInitiativeComment,
		}
		if handler := handlers[eventType]; handler != nil && (operation != "update" || write.person == nil) {
			response := newToolRecorder(write.request)
			handler(response, write.request)
			if response.Code >= 400 {
				return response.result()
			}
			var out struct {
				domain.Comment
				Comments []domain.Comment
			}
			if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil {
				return nil, err
			}
			if len(out.Comments) > 0 {
				out.Comment = out.Comments[len(out.Comments)-1]
			}
			return s.mentionReport(ctx, data, out.Comment, appMentions), nil
		}
	}
	if (operation == "create" || operation == "reply") && store.IsIssueDiscussionMutation(ctx) {
		ctx = store.WithIssueAncestorInputs(ctx)
	} else if strings.HasPrefix(eventType, "document.") {
		ctx = documentContentScope(ctx, aggregateID)
	} else if eventType == "initiative.comment_updated" {
		ctx = projectRecordScope(ctx, "initiative", "comment", aggregateID, payload)
	} else if updateID != "" && (operation == "update" || operation == "delete") {
		kind, _, _ := strings.Cut(eventType, ".")
		ctx = projectRecordScope(ctx, kind, "update", aggregateID, payload)
	}
	err = s.store.MutateWorkspace(ctx, actor.WorkspaceKey, eventType, aggregateID, payload, func(next *domain.Bootstrap) error {
		if (operation == "create" || operation == "reply") && !toolAccess(ctx).comment(s, next, eventType, aggregateID) {
			return store.ErrAuthForbidden
		}
		defer func() {
			if operation == "create" || operation == "reply" {
				payload.CommentID, payload.ParentID = result.ID, result.ParentID
			}
		}()
		findIn := func(resource string, items store.CommentList) (bool, error) {
			comment := items.Comment(targetID)
			if comment == nil {
				return false, nil
			}
			if !write.allows(s, next, resource, *comment, operation) {
				return false, store.ErrAuthForbidden
			}
			switch operation {
			case "update":
				now := time.Now().UTC()
				comment.Body = body
				comment.BodyData = bodyData
				comment.EditedAt = &now
				comment.Version++
				result = *comment
			case "reply":
				parent := comment.ID
				result = newMCPComment(next.Viewer, body, bodyData, &parent)
				items.AddComment(result)
			case "delete":
				items.DeleteComment(targetID)
			}
			return true, nil
		}
		for key, items := range next.Comments {
			copy := items
			if found, err := findIn(key, store.CommentsOf(&copy)); found || err != nil {
				next.Comments[key] = copy
				return err
			}
		}
		for index := range next.Projects {
			if found, err := findIn("", store.ChildrenOf(&next.Projects[index]).CommentList); found || err != nil {
				return err
			}
		}
		for index := range next.Initiatives {
			if found, err := findIn("", store.CommentsOf(&next.Initiatives[index].Comments)); found || err != nil {
				return err
			}
		}
		for i := range next.ProjectUpdates[aggregateID] {
			if update := &next.ProjectUpdates[aggregateID][i]; update.ID == updateID {
				if found, err := findIn("", store.CommentsOf(&update.Comments)); found || err != nil {
					return err
				}
			}
		}
		for i := range next.InitiativeUpdates[aggregateID] {
			if update := &next.InitiativeUpdates[aggregateID][i]; update.ID == updateID {
				if found, err := findIn("", store.CommentsOf(&update.Comments)); found || err != nil {
					return err
				}
			}
		}
		if operation == "create" {
			if issue, err := issueByID(next, targetID); err == nil {
				result = newMCPComment(next.Viewer, body, bodyData, nil)
				next.Comments[issue.ID] = append(next.Comments[issue.ID], result)
				return nil
			}
			if project, err := fullProjectByID(next, targetID); err == nil {
				result = newMCPComment(next.Viewer, body, bodyData, nil)
				store.ChildrenOf(project).AddComment(result)
				return nil
			}
			for _, project := range next.Projects {
				for _, milestone := range store.ChildrenOf(&project).Milestones() {
					if milestone.ID == targetID {
						result = newMCPComment(next.Viewer, body, bodyData, nil)
						next.Comments[targetID] = append(next.Comments[targetID], result)
						return nil
					}
				}
			}
		}
		return errNotFound
	})
	if errors.Is(err, store.ErrAuthForbidden) {
		return nil, mcpForbidden()
	}
	if err != nil {
		return nil, err
	}
	if operation == "delete" {
		return map[string]any{"deleted": true, "id": targetID}, nil
	}
	return s.mentionReport(ctx, data, result, appMentions), nil
}

func newMCPComment(user domain.User, body string, bodyData map[string]any, parentID *string) domain.Comment {
	return domain.Comment{ID: idgen.New("comment_"), Version: 1, Body: body, BodyData: bodyData, ParentID: parentID, Reactions: map[string][]string{}, CreatedAt: time.Now().UTC(), User: user, BotActor: revisionBotActor(user)}
}

type reviewToolAccessKey struct{}

// Review writes can run with metadata alone. Check the stored review's
// links against the issue IDs visible to this caller at admission.
type reviewToolAccess struct {
	id       string
	unlinked bool
	visible  map[string]bool
}

func (s *server) checkStoredReview(ctx context.Context, stored *domain.Bootstrap, review domain.CodeReview) error {
	access, tool := ctx.Value(reviewToolAccessKey{}).(reviewToolAccess)
	if !tool {
		return nil
	}
	if review.ID != access.id {
		return store.ErrAuthForbidden
	}
	if len(review.IssueIDs) == 0 && access.unlinked {
		return nil
	}
	for _, id := range review.IssueIDs {
		if access.visible[id] {
			issue, err := issueByID(stored, id)
			if err != nil || toolAccess(ctx).issue(s, *issue, "viewer") {
				return nil
			}
		}
	}
	return store.ErrAuthForbidden
}

func (s *server) reviewToolContext(ctx context.Context, actor mcpActor, data domain.Bootstrap, review domain.CodeReview, memberOnly bool) (context.Context, error) {
	if memberOnly && (data.ViewerRole == "guest" || actor.requester != nil && actor.requester.ViewerRole == "guest") {
		return nil, fmt.Errorf("Guests cannot change reviews")
	}
	access := reviewToolAccess{id: review.ID, unlinked: !apiKeyTeamRestrictionSelected(actor.APIKey)}
	if len(review.IssueIDs) > 0 {
		query, err := s.mcpIssueQuery(ctx, actor)
		if err != nil {
			return nil, err
		}
		access.visible, err = s.store.VisibleIssueRecordIDs(ctx, query, review.IssueIDs)
		if err != nil {
			return nil, err
		}
	}
	ctx = context.WithValue(ctx, reviewToolAccessKey{}, access)
	return ctx, s.checkStoredReview(ctx, &data, review)
}

func (s *server) updateMCPReview(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any, action string) (any, error) {
	review, err := mcpFindReview(data, stringArg(args, "urlOrId"))
	if err != nil {
		return nil, err
	}
	ctx, err = s.reviewToolContext(ctx, actor, data, review, action == "merge" || stringArg(args, "decision") != "commented")
	if err != nil {
		return nil, err
	}
	path := "/api/reviews/" + pathID(review.ID)
	if action == "merge" {
		status := "merged"
		input := reviewInput{Status: &status}
		if method := lowerArg(args, "mergeMethod"); method != "" {
			input.MergeMethod = &method
		}
		return s.invokeMCPRoute(ctx, actor, http.MethodPatch, path, map[string]string{"id": review.ID}, input, s.updateReview)
	}
	decision := stringArg(args, "decision")
	mapped := map[string]string{"approved": "approve", "changesRequested": "requestChanges", "commented": "comment"}[decision]
	if mapped == "" {
		return nil, fmt.Errorf("invalid review decision")
	}
	return s.invokeMCPRoute(ctx, actor, http.MethodPost, path+"/submit", map[string]string{"id": review.ID}, map[string]string{"decision": mapped, "body": stringArg(args, "body")}, s.submitReview)
}

func (s *server) resolveMCPDiffThread(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	threadID := stringArg(args, "threadId")
	review, _, err := mcpReviewEvent(data, threadID)
	if err != nil {
		return nil, err
	}
	resolved := !hasBoolArg(args, "resolved") || boolArg(args, "resolved")
	ctx, err = s.reviewCommentToolContext(ctx, actor, data, review, threadID, http.MethodPatch, map[string]bool{"resolved": resolved})
	if err != nil {
		return nil, err
	}
	var updated domain.ReviewEvent
	err = s.store.MutateWorkspace(ctx, actor.WorkspaceKey, "review.thread_resolved", threadID, args, func(next *domain.Bootstrap) error {
		for reviewIndex := range next.Reviews {
			if next.Reviews[reviewIndex].ID != review.ID {
				continue
			}
			if err := s.checkStoredReview(ctx, next, next.Reviews[reviewIndex]); err != nil {
				return err
			}
			for eventIndex := range next.Reviews[reviewIndex].Events {
				if next.Reviews[reviewIndex].Events[eventIndex].ID == threadID {
					next.Reviews[reviewIndex].Events[eventIndex].Resolved = resolved
					updated = next.Reviews[reviewIndex].Events[eventIndex]
					return nil
				}
			}
		}
		return errNotFound
	})
	return updated, err
}

func (s *server) deleteMCPDiffComment(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	id := stringArg(args, "commentId")
	if id == "" {
		id = stringArg(args, "draftId")
	}
	if id == "" {
		return nil, fmt.Errorf("commentId or draftId is required")
	}
	review, event, err := mcpReviewEvent(data, id)
	if err != nil {
		return nil, err
	}
	if event.Actor.ID != actor.User.ID {
		return nil, fmt.Errorf("only the comment author can delete it")
	}
	ctx, err = s.reviewCommentToolContext(ctx, actor, data, review, id, http.MethodDelete, nil)
	if err != nil {
		return nil, err
	}
	err = s.store.MutateWorkspace(ctx, actor.WorkspaceKey, "review.comment_deleted", id, nil, func(next *domain.Bootstrap) error {
		for index := range next.Reviews {
			if next.Reviews[index].ID != review.ID {
				continue
			}
			if err := s.checkStoredReview(ctx, next, next.Reviews[index]); err != nil {
				return err
			}
			before := len(next.Reviews[index].Events)
			next.Reviews[index].Events = slices.DeleteFunc(next.Reviews[index].Events, func(item domain.ReviewEvent) bool {
				return item.ID == id && item.Actor.ID == actor.User.ID && item.Type == event.Type
			})
			if len(next.Reviews[index].Events) != before {
				return nil
			}
		}
		return errNotFound
	})
	return map[string]any{"deleted": err == nil, "id": id}, err
}

// Comment deletion has no REST handler. Both local event edits use
// the review route's visibility and member checks.
func (s *server) reviewCommentToolContext(ctx context.Context, actor mcpActor, data domain.Bootstrap, review domain.CodeReview, id, method string, input any) (context.Context, error) {
	ctx, err := s.reviewToolContext(ctx, actor, data, review, true)
	if err != nil {
		return nil, err
	}
	path := "/api/reviews/" + pathID(review.ID) + "/comments/" + pathID(id)
	request, err := internalJSONRequest(mcpRouteContext(ctx, actor), method, path, map[string]string{"id": review.ID, "commentId": id}, input)
	if err != nil {
		return nil, err
	}
	return ctx, s.authorizeMCPRequest(request, actor)
}

func mcpReviewEvent(data domain.Bootstrap, id string) (domain.CodeReview, domain.ReviewEvent, error) {
	for _, review := range data.Reviews {
		for _, event := range review.Events {
			if event.ID == id && slices.Contains([]string{"comment", "commented"}, event.Type) {
				return review, event, nil
			}
		}
	}
	return domain.CodeReview{}, domain.ReviewEvent{}, errNotFound
}

func invokeJSONHandler(ctx context.Context, method string, pathValues map[string]string, input any, handler http.HandlerFunc) (any, error) {
	request, err := internalJSONRequest(ctx, method, "", pathValues, input)
	if err != nil {
		return nil, err
	}
	if err := authorizeInternalJSONHandler(request, pathValues, handler); err != nil {
		return nil, err
	}
	response := newToolRecorder(request)
	handler(response, request)
	return response.result()
}

func applyTextPatches(value string, patches []any) (string, error) {
	for _, raw := range patches {
		patch, ok := raw.(map[string]any)
		if !ok {
			return value, fmt.Errorf("invalid text patch")
		}
		op, _ := patch["op"].(string)
		switch op {
		case "replace":
			old, _ := patch["old_string"].(string)
			next, _ := patch["new_string"].(string)
			if old == "" || !strings.Contains(value, old) {
				return value, fmt.Errorf("patch text not found")
			}
			if replaceAll, _ := patch["replace_all"].(bool); replaceAll {
				value = strings.ReplaceAll(value, old, next)
			} else {
				value = strings.Replace(value, old, next, 1)
			}
		case "insert_before":
			anchor, _ := patch["anchor"].(string)
			text, _ := patch["text"].(string)
			index := strings.Index(value, anchor)
			if index < 0 {
				return value, fmt.Errorf("patch anchor not found")
			}
			value = value[:index] + text + value[index:]
		case "insert_after":
			anchor, _ := patch["anchor"].(string)
			text, _ := patch["text"].(string)
			index := strings.Index(value, anchor)
			if index < 0 {
				return value, fmt.Errorf("patch anchor not found")
			}
			index += len(anchor)
			value = value[:index] + text + value[index:]
		case "prepend":
			text, _ := patch["text"].(string)
			value = text + value
		case "append":
			text, _ := patch["text"].(string)
			value += text
		case "replace_range":
			from, _ := patch["from"].(string)
			to, _ := patch["to"].(string)
			next, _ := patch["new_string"].(string)
			start := strings.Index(value, from)
			if start < 0 {
				return value, fmt.Errorf("patch range start not found")
			}
			endOffset := strings.Index(value[start+len(from):], to)
			if endOffset < 0 {
				return value, fmt.Errorf("patch range end not found")
			}
			end := start + len(from) + endOffset + len(to)
			value = value[:start] + next + value[end:]
		default:
			return value, fmt.Errorf("unsupported text patch %q", op)
		}
	}
	return value, nil
}

func nullableStringArg(args map[string]any, key string) (string, bool) {
	value, present := args[key]
	if !present {
		return "", false
	}
	if value == nil {
		return "", true
	}
	text, ok := value.(string)
	return strings.TrimSpace(text), ok
}
func hasAnyArg(args map[string]any, keys ...string) bool {
	return slices.ContainsFunc(keys, func(key string) bool { _, ok := args[key]; return ok })
}

func (s *server) resolveMCPStateID(ctx context.Context, workspace, teamID, query string) (string, error) {
	states, err := s.issueWorkflow(ctx, workspace, teamID)
	if err != nil {
		return "", err
	}
	state, err := resolveMCPState(states, query)
	if err != nil {
		return "", err
	}
	return state.ID, nil
}

func resolveMCPState(states []domain.WorkflowState, query string) (*domain.WorkflowState, error) {
	if state := findWorkflowState(states, query, query); state != nil {
		return state, nil
	}
	// An alias or type picks the first non-reserved state in workflow order
	// (position, then name, then ID).
	stateType := normalizeFlowStatus(query)
	for index := range states {
		if !states[index].Reserved && strings.EqualFold(states[index].Type, stateType) {
			return &states[index], nil
		}
	}
	names := make([]string, 0, len(states))
	for _, state := range states {
		names = append(names, state.Name)
	}
	return nil, fmt.Errorf("issue state %q not found in this team's workflow; use one of: %s", query, strings.Join(names, ", "))
}
func resolveNullableUserID(data domain.Bootstrap, args map[string]any, key string) (*string, error) {
	value, present := nullableStringArg(args, key)
	if !present {
		return nil, nil
	}
	if value == "" {
		return &value, nil
	}
	user, err := mcpFindUser(data, value)
	if err != nil {
		return nil, err
	}
	return &user.ID, nil
}
func resolveNullableProjectID(data domain.Bootstrap, args map[string]any, key string) (*string, error) {
	value, present := nullableStringArg(args, key)
	if !present {
		return nil, nil
	}
	if value == "" {
		return &value, nil
	}
	item, err := mcpFindProject(data, value)
	if err != nil {
		return nil, err
	}
	return &item.ID, nil
}
func resolveNullableIssueID(data domain.Bootstrap, args map[string]any, key string) (*string, error) {
	value, present := nullableStringArg(args, key)
	if !present {
		return nil, nil
	}
	if value == "" {
		return &value, nil
	}
	item, err := mcpFindIssue(data, value)
	if err != nil {
		return nil, err
	}
	return &item.ID, nil
}
func resolveNullableCycleID(data domain.Bootstrap, args map[string]any, key string) (*string, error) {
	value, present := nullableStringArg(args, key)
	if !present {
		return nil, nil
	}
	if value == "" {
		return &value, nil
	}
	item, err := mcpFindCycle(data, value, stringArg(args, "team"))
	if err != nil {
		return nil, err
	}
	return &item.ID, nil
}
func resolveLabelIDs(data domain.Bootstrap, queries []string, resourceType string) ([]string, error) {
	ids := []string{}
	for _, query := range queries {
		found := ""
		for _, item := range data.Labels {
			itemType := item.ResourceType
			if itemType == "" {
				itemType = "issue"
			}
			if itemType == resourceType && equalFoldAny(query, item.ID, item.Name) {
				found = item.ID
				break
			}
		}
		if found == "" {
			choices := make([]string, 0)
			for _, item := range data.Labels {
				itemType := item.ResourceType
				if itemType == "" {
					itemType = "issue"
				}
				if itemType == resourceType && item.Name != "" {
					choices = append(choices, item.Name)
				}
			}
			return nil, fmt.Errorf("label %q not found; use a label ID or name%s", query, mcpChoiceHint(choices))
		}
		ids = append(ids, found)
	}
	return normalizedStrings(ids), nil
}
func resolveMilestoneID(data domain.Bootstrap, projectID *string, query string) (string, error) {
	if projectID == nil || *projectID == "" {
		return "", fmt.Errorf("project is required when setting a milestone")
	}
	project, err := mcpFindProject(data, *projectID)
	if err != nil {
		return "", err
	}
	for _, item := range store.ChildrenOf(&project).Milestones() {
		if equalFoldAny(query, item.ID, item.Name) {
			return item.ID, nil
		}
	}
	return "", fmt.Errorf("milestone not found")
}

func mergeResolvedIDs(current []string, args map[string]any, addKey, removeKey, setKey string, resolve func(string) (string, error)) ([]string, error) {
	result := slices.Clone(current)
	if _, present := args[setKey]; present {
		result = []string{}
		for _, value := range stringsArg(args, setKey) {
			id, err := resolve(value)
			if err != nil {
				return nil, err
			}
			result = append(result, id)
		}
	}
	for _, value := range stringsArg(args, addKey) {
		id, err := resolve(value)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(result, id) {
			result = append(result, id)
		}
	}
	for _, value := range stringsArg(args, removeKey) {
		id, err := resolve(value)
		if err != nil {
			return nil, err
		}
		result = slices.DeleteFunc(result, func(item string) bool { return item == id })
	}
	return normalizedStrings(result), nil
}

func (s *server) addMCPIssueRelation(ctx context.Context, issue *domain.Issue, relatedID, relationType string) error {
	result, err := invokeJSONHandler(ctx, http.MethodPost, map[string]string{"id": issue.ID}, domain.RelationCreateInput{Type: relationType, RelatedIssueID: relatedID}, s.createRelation)
	if err != nil {
		return err
	}
	var relation domain.IssueRelation
	if err := jsonClone(result, &relation); err != nil {
		return err
	}
	issue.Relations = append(issue.Relations, relation)
	return nil
}

func (s *server) updateMCPIssueRelations(ctx context.Context, data domain.Bootstrap, issue *domain.Issue, args map[string]any) error {
	before := slices.Clone(issue.Relations)
	for key, relationType := range map[string]string{"blockedBy": "blocked_by", "blocks": "blocks", "relatedTo": "related"} {
		for _, query := range stringsArg(args, key) {
			related, err := mcpFindIssue(data, query)
			if err != nil {
				return err
			}
			if err := s.addMCPIssueRelation(ctx, issue, related.ID, relationType); err != nil {
				return err
			}
		}
	}
	for key, relationType := range map[string]string{"removeBlockedBy": "blocked_by", "removeBlocks": "blocks", "removeRelatedTo": "related"} {
		for _, query := range stringsArg(args, key) {
			related, err := mcpFindIssue(data, query)
			if err != nil {
				return err
			}
			for _, relation := range before {
				if relation.Type == relationType && relation.RelatedIssueID == related.ID {
					if _, err := invokeJSONHandler(ctx, http.MethodDelete, map[string]string{"id": issue.ID, "relationId": relation.ID}, nil, s.deleteRelation); err != nil {
						return err
					}
					issue.Relations = slices.DeleteFunc(issue.Relations, func(item domain.IssueRelation) bool { return item.ID == relation.ID })
				}
			}
		}
	}
	return nil
}

type issueReleaseToolKey struct{}

func (s *server) updateMCPIssueReleases(ctx context.Context, actor mcpActor, data domain.Bootstrap, issueID string, args map[string]any) error {
	resolve := func(query string) (string, error) {
		for _, item := range data.Releases {
			if equalFoldAny(query, item.ID, item.SlugID, item.Name, item.Version) {
				return item.ID, nil
			}
		}
		return "", fmt.Errorf("release %q not found", query)
	}
	apply := func(current []string) ([]string, error) {
		return mergeResolvedIDs(current, args, "addReleases", "removeReleases", "setReleases", resolve)
	}
	// Authorize the requested additions. The writer already selects every
	// release linked to the issue, including those being removed.
	ids, err := apply(nil)
	if err != nil {
		return err
	}
	// Only the associations in the tool's view are being replaced.
	// Check the current pipeline as well, including on a transaction retry.
	teams := map[string]bool{}
	for _, team := range data.Teams {
		teams[team.ID] = true
	}
	visible := map[string]bool{}
	for _, release := range data.Releases {
		visible[release.ID] = true
	}
	ctx = context.WithValue(store.WithIssueRecordMutations(ctx, issueID), issueReleaseToolKey{}, issueReleaseChange{teams: teams, visible: visible, apply: apply})
	_, err = s.invokeMCPRouteFor(ctx, actor, http.MethodPut, "/api/issue-records/"+pathID(issueID)+"/releases", map[string]string{"id": issueID}, issueReleasesInput{ReleaseIDs: ids}, s.setIssueReleases)
	return err
}
